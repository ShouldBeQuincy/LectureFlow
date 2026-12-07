// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/codexusage"
	"lectureflow/internal/db"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
)

// oai-step7 (.claude/oai-brief-6.md T7a): the account usage and the reset
// credits of the Codex-compatible track behind the routes, with the fake
// Codex endpoints (llmtest.CodexServer, in process: nothing leaves this
// computer) and the sign-in manager faked.

// Obviously fake sign-in values of these tests.
const (
	codexTestToken   = "tok_test_codex_access_0001"
	codexTestAccount = "acct_test_codex_0001"
	codexTestLabel   = "codex.student@example.invalid"
)

// codexAuth is the codexusage.Auth of a test (fail: a temporary failure
// before anything is sent).
type codexAuth struct {
	fail           *atomic.Bool
	login          context.Context
	token, account string
}

func (a codexAuth) LoginMarker(context.Context) (<-chan struct{}, error) {
	return a.login.Done(), nil
}

func (a codexAuth) RequestCredentials(ctx context.Context, login <-chan struct{}, _ string) (codexauth.RequestCredentials, error) {
	if login != a.login.Done() || a.login.Err() != nil {
		return codexauth.RequestCredentials{}, codexauth.ErrLoginChanged
	}
	token, err := a.Token(ctx)
	return codexauth.RequestCredentials{AccessToken: token, AccountID: a.account, Login: a.login}, err
}

func (a codexAuth) Token(context.Context) (string, error) {
	if a.fail != nil && a.fail.Load() {
		return "", errors.New("test: the sign-in service cannot be reached")
	}
	return a.token, nil
}
func (a codexAuth) Rejected(context.Context, string) (string, error) { return a.token, nil }
func (a codexAuth) AccountID(context.Context) (string, error)        { return a.account, nil }

// cutTransport fails the requests whose path ends in cut (a network
// failure after the request may have left), passing the others on.
type cutTransport struct {
	next http.RoundTripper
	mu   sync.Mutex
	cut  string
	// hold (set): each consume request waits for a value on it after
	// sending started (on started); inflight / maxInflight count them.
	hold        chan struct{}
	started     chan struct{}
	inflight    int
	maxInflight int
}

// holdConsumes makes each consume wait for release (started gets a value
// when one waits).
func (c *cutTransport) holdConsumes() (release, started chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hold, c.started = make(chan struct{}), make(chan struct{}, 8)
	return c.hold, c.started
}

func (c *cutTransport) setCut(suffix string) {
	c.mu.Lock()
	c.cut = suffix
	c.mu.Unlock()
}

func (c *cutTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	cut := c.cut
	c.mu.Unlock()
	if cut != "" && strings.HasSuffix(r.URL.Path, cut) {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, errors.New("test: connection reset")
	}
	c.mu.Lock()
	hold, started := c.hold, c.started
	if hold != nil && strings.HasSuffix(r.URL.Path, "/consume") {
		c.inflight++
		c.maxInflight = max(c.maxInflight, c.inflight)
		c.mu.Unlock()
		started <- struct{}{}
		<-hold
		res, err := c.next.RoundTrip(r)
		c.mu.Lock()
		c.inflight--
		c.mu.Unlock()
		return res, err
	}
	c.mu.Unlock()
	return c.next.RoundTrip(r)
}

// testClock is a settable clock for planusage.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// codexEnv is an env with a codex_compat provider signed in (fake manager),
// the account usage service and the account clients over the fake server.
type codexEnv struct {
	*env
	fake  *fakeSubs
	cx    *llmtest.CodexServer
	cut   *cutTransport
	clk   *testClock
	usage *planusage.Service
	auth  *atomic.Bool // Auth fails before sending
	p     ProviderView
}

func newCodexEnv(t *testing.T) *codexEnv {
	t.Helper()
	srv := llmtest.NewCodex(t)
	srv.RequireAuth("Bearer " + codexTestToken)
	ce := &codexEnv{fake: newFakeSubs(), cx: srv, cut: &cutTransport{next: srv.Transport()},
		clk: &testClock{t: time.Now()}, auth: &atomic.Bool{}}
	clients := sync.Map{}
	client := func(p model.Provider) *codexusage.Client {
		if v, ok := clients.Load(p.ID); ok {
			return v.(*codexusage.Client)
		}
		c := codexusage.New(codexusage.Options{Auth: codexAuth{fail: ce.auth, login: t.Context(), token: codexTestToken, account: codexTestAccount}, Transport: ce.cut, UserAgent: codexusage.UserAgent("test")})
		v, _ := clients.LoadOrStore(p.ID, c)
		return v.(*codexusage.Client)
	}
	ce.usage = planusage.New(planusage.Options{Now: ce.clk.Now, Sources: map[string]planusage.SourceFunc{
		model.AuthOAuthCodex: func(p model.Provider) (planusage.Source, bool) { return client(p), true },
	}})
	t.Cleanup(ce.usage.Close)
	ce.env = newSubEnv(t, ce.fake, func(s *Server) {
		s.usage, s.codex = ce.usage, client
		s.now = ce.clk.Now // the age of a usage answer (accountReadMaxAge)
	})
	ce.p = ce.codexProvider("Codex")
	ce.fake.setAccount(subauth.Account{ProviderID: ce.p.ID, State: subauth.AuthSignedIn, Label: codexTestLabel, Plan: "plus",
		Since: time.Date(2026, 11, 23, 8, 0, 0, 0, time.UTC)})
	return ce
}

// hits counts the fake server's requests to a path suffix.
func (ce *codexEnv) hits(suffix string) int {
	n := 0
	for _, h := range ce.cx.Hits() {
		if strings.HasSuffix(h.Path, suffix) {
			n++
		}
	}
	return n
}

func (ce *codexEnv) path(rest string) string { return "/api/providers/" + ce.p.ID + rest }

// unack withdraws the confirmation behind the API's back (an imported
// database without it, or a newer notice text).
func (ce *codexEnv) unack() {
	ce.t.Helper()
	if err := ce.st.SetKV(context.Background(), "experimental.codex_compat.ack", ""); err != nil {
		ce.t.Fatal(err)
	}
	if err := ce.set.Load(context.Background()); err != nil {
		ce.t.Fatal(err)
	}
}

// The account route asks for the usage (not again within MinInterval);
// "重新查询" forces it (not twice within 5 s); a failure is 200 with the
// error and the older answer marked stale; only the service's values.
func TestCodexAccountUsage(t *testing.T) {
	ce := newCodexEnv(t)
	logs := logCapture(t)
	var acc ProviderAccountView
	ce.call("GET", ce.path("/account"), nil, http.StatusOK, &acc)
	u := acc.PlanUsage
	if acc.Auth.State != AuthStateSignedIn || acc.Auth.Plan != "plus" || acc.Auth.PlanUsage != nil || u == nil || !u.Available ||
		u.Plan != "plus" || u.Stale || u.Passive || u.Error != nil || u.FetchedAt == "" || u.ManageURL != codexusage.ManageURL {
		t.Fatalf("account: %+v %+v", acc.Auth, u)
	}
	if len(u.Windows) != 2 || u.Windows[0].ID != "primary" || *u.Windows[0].UsedPercent != 12 || u.Windows[0].WindowSeconds != 18000 ||
		u.Windows[0].ResetsAt == nil || u.Windows[0].ResetsAt.Unix() != 1764000000 || u.Windows[1].ID != "secondary" || u.Windows[1].Label != "" {
		t.Fatalf("windows: %+v", u.Windows)
	}
	if u.Credits == nil || u.Credits.HasCredits || u.Credits.Balance != "0" {
		t.Fatalf("credits: %+v", u.Credits)
	}
	if ce.hits("/wham/usage") != 1 {
		t.Fatalf("usage queries: %d", ce.hits("/wham/usage"))
	}
	// the page again within MinInterval, the provider list, the resource
	// bar and the dashboard: no query
	ce.clk.add(10 * time.Second)
	ce.call("GET", ce.path("/account"), nil, http.StatusOK, &acc)
	ce.provider(ce.p.ID)
	var d Dashboard
	ce.call("GET", "/api/dashboard", nil, http.StatusOK, &d)
	if ce.hits("/wham/usage") != 1 {
		t.Fatalf("asked again: %d", ce.hits("/wham/usage"))
	}
	for _, row := range d.UsageToday {
		if row.ProviderID == ce.p.ID && (row.PlanUsage == nil || !row.PlanUsage.Available || len(row.PlanUsage.Windows) != 2 || row.PlanUsage.Error != nil) {
			t.Fatalf("dashboard row: %+v", row.PlanUsage)
		}
	}
	// "重新查询": forced, but not twice within 5 s
	ce.call("POST", ce.path("/account/refresh"), nil, http.StatusOK, &acc)
	ce.call("POST", ce.path("/account/refresh"), nil, http.StatusOK, &acc)
	if ce.hits("/wham/usage") != 2 {
		t.Fatalf("forced queries: %d", ce.hits("/wham/usage"))
	}
	// a failure: 200, the older answer stale, the reason
	ce.cx.SetUsage(llmtest.WhamAnswer{Status: http.StatusServiceUnavailable, Body: `{"error":"busy"}`})
	ce.clk.add(6 * time.Second)
	acc = ProviderAccountView{}
	ce.call("POST", ce.path("/account/refresh"), nil, http.StatusOK, &acc)
	if u := acc.PlanUsage; !u.Available || !u.Stale || u.Error == nil || u.Error.Code != codexusage.CodeTemporary || len(u.Windows) != 2 {
		t.Fatalf("failed query: %+v", u)
	}
	// a minimal answer: only what it gives
	ce.cx.SetUsage(llmtest.WhamAnswer{Body: `{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":null}}}`})
	ce.clk.add(6 * time.Second)
	acc = ProviderAccountView{}
	ce.call("POST", ce.path("/account/refresh"), nil, http.StatusOK, &acc)
	b, _ := json.Marshal(acc.PlanUsage)
	if u := acc.PlanUsage; u.Stale || u.Error != nil || u.Plan != "" || u.Credits != nil || strings.Contains(string(b), "window_seconds") ||
		strings.Contains(string(b), "resets_at") || strings.Contains(string(b), "balance") {
		t.Fatalf("minimal answer: %s", b)
	}
	for _, bad := range []string{codexTestToken, codexTestAccount, codexTestLabel} {
		if strings.Contains(logs.String(), bad) {
			t.Errorf("logged %q:\n%s", bad, logs.String())
		}
	}
	// the requests carried the account id header and LectureFlow's own User-Agent only
	for _, h := range ce.cx.Hits() {
		if h.Header.Get("chatgpt-account-id") != codexTestAccount || !strings.HasPrefix(h.Header.Get("User-Agent"), "LectureFlow/") {
			t.Fatalf("headers: %v", h.Header)
		}
	}
}

// A provider that never answered: available false with the reason; one not
// signed in: GET does not ask, the refresh is refused with why; a sign-out
// drops the snapshot.
func TestCodexAccountNotSignedInAndForget(t *testing.T) {
	ce := newCodexEnv(t)
	ce.cx.SetUsage(llmtest.WhamAnswer{Status: http.StatusBadGateway})
	var acc ProviderAccountView
	ce.call("GET", ce.path("/account"), nil, http.StatusOK, &acc)
	if u := acc.PlanUsage; u.Available || u.Stale || u.FetchedAt != "" || u.Error == nil || u.Error.Code != codexusage.CodeTemporary {
		t.Fatalf("never answered: %+v", u)
	}
	ce.cx.SetUsage(llmtest.WhamAnswer{Body: llmtest.DefaultCodexUsage})
	ce.clk.add(6 * time.Second)
	acc = ProviderAccountView{}
	ce.call("POST", ce.path("/account/refresh"), nil, http.StatusOK, &acc)
	if !acc.PlanUsage.Available || acc.PlanUsage.Error != nil {
		t.Fatalf("answered: %+v %+v", acc.PlanUsage, acc.PlanUsage.Error)
	}
	// sign out: the snapshot is gone
	ce.fake.logoutRes = subauth.LogoutResult{HadCredential: true, Revoked: true}
	ce.call("DELETE", ce.path("/auth"), nil, http.StatusOK, nil)
	if _, ok := ce.usage.Get(ce.p.ID); ok {
		t.Fatal("the snapshot survived the sign-out")
	}
	ce.fake.setAccount(subauth.Account{ProviderID: ce.p.ID, State: subauth.AuthNone})
	before := ce.hits("/wham/usage")
	ce.clk.add(time.Hour)
	acc = ProviderAccountView{}
	ce.call("GET", ce.path("/account"), nil, http.StatusOK, &acc)
	if ce.hits("/wham/usage") != before || acc.PlanUsage.Available || acc.PlanUsage.Error != nil {
		t.Fatalf("not signed in: %d queries, %+v", ce.hits("/wham/usage")-before, acc.PlanUsage)
	}
	if info := ce.callErrInfo("POST", ce.path("/account/refresh"), nil, http.StatusConflict); info.Code != codeSignInRequired || info.Params["provider"] != "Codex" {
		t.Fatalf("refresh not signed in: %+v", info)
	}
	for _, path := range []string{"/reset-credits"} {
		if info := ce.callErrInfo("GET", ce.path(path), nil, http.StatusConflict); info.Code != codeSignInRequired {
			t.Fatalf("%s not signed in: %+v", path, info)
		}
	}
	// expired: its own error
	ce.fake.setAccount(subauth.Account{ProviderID: ce.p.ID, State: subauth.AuthExpired,
		Err: &subauth.Error{Kind: subauth.KindReauth, Code: "invalid_grant", ProviderID: ce.p.ID}})
	if info := ce.callErrInfo("POST", ce.path("/account/refresh"), nil, http.StatusConflict); info.Code != subauth.CodeErrReauth {
		t.Fatalf("refresh expired: %+v", info)
	}
	// deleting the provider drops its snapshot too
	ce.fake.setAccount(subauth.Account{ProviderID: ce.p.ID, State: subauth.AuthSignedIn, Label: codexTestLabel})
	ce.clk.add(time.Hour)
	ce.call("POST", ce.path("/account/refresh"), nil, http.StatusOK, nil)
	ce.call("DELETE", ce.path(""), nil, http.StatusOK, nil)
	if _, ok := ce.usage.Get(ce.p.ID); ok {
		t.Fatal("the snapshot survived the deletion")
	}
}

// The routes of types without the capability, and of the experimental type
// while its notice is not confirmed here: nothing is asked or sent; the
// account says "confirm again"; signing out still works; confirming again
// lets the provider_auth wait go.
func TestCodexRoutesRefusals(t *testing.T) {
	ce := newCodexEnv(t)
	gpt := ce.chatgptProvider("ChatGPT")
	api := ce.apiKeyProvider()
	for _, tc := range []struct{ method, path, capability string }{
		{"POST", "/api/providers/" + gpt.ID + "/account/refresh", capAccountUsage},
		{"POST", "/api/providers/" + api.ID + "/account/refresh", capAccountUsage},
		{"GET", "/api/providers/" + gpt.ID + "/reset-credits", capResetCredits},
		{"POST", "/api/providers/" + gpt.ID + "/reset-credits/consume", capResetCredits},
		{"POST", "/api/providers/" + api.ID + "/reset-credits/consume", capResetCredits},
	} {
		if info := ce.callErrInfo(tc.method, tc.path, map[string]any{"redeem_request_id": "1b4e28ba-2fa1-11d2-883f-0016d3cca427"}, http.StatusConflict); info.Code != codeCapabilityUnavailable || info.Params["capability"] != tc.capability {
			t.Errorf("%s %s: %+v", tc.method, tc.path, info)
		}
	}
	if info := ce.callErrInfo("POST", "/api/providers/nope/account/refresh", nil, http.StatusNotFound); info.Code != "provider.not_found" {
		t.Errorf("gone: %+v", info)
	}
	if info := ce.callErrInfo("POST", ce.path("/reset-credits"), nil, http.StatusMethodNotAllowed); info.Code != "request.method_not_allowed" {
		t.Errorf("POST reset-credits: %+v", info)
	}
	// chatgpt_plan's account answer is what it was: {available: false, manage_url}
	_, b := ce.do("GET", "/api/providers/"+gpt.ID+"/account", nil)
	if !strings.Contains(string(b), `"plan_usage":{"available":false,"manage_url":"https://chatgpt.com/settings/usage"}`) || strings.Contains(string(b), `"error"`) {
		t.Fatalf("chatgpt_plan account: %s", b)
	}
	// a provider waiting for a sign-in when the notice stops counting
	ce.sc.Pool().NoteProviderWait(sched.ProviderAuth(ce.p.ID, errors.New("not acked")))
	ce.unack()
	pv := ce.provider(ce.p.ID)
	if pv.Auth == nil || pv.Auth.State != AuthStateError || pv.Auth.Error == nil || pv.Auth.Error.Code != subauth.CodeErrExperimentalNotAcked ||
		pv.Auth.Error.Params["type"] != model.ProviderCodexCompat || pv.Auth.Error.Params["provider"] != ce.p.ID || pv.Auth.AccountLabel != "" {
		t.Fatalf("auth while not acked: %+v", pv.Auth)
	}
	before := len(ce.cx.Hits())
	for _, tc := range []struct{ method, path string }{
		{"GET", "/account"}, {"POST", "/account/refresh"}, {"GET", "/reset-credits"}, {"POST", "/reset-credits/consume"},
		{"POST", "/auth/login"}, {"GET", "/auth/login"}, {"POST", "/auth/reset-registration"}, {"POST", "/test"}, {"POST", "/models"},
	} {
		if info := ce.callErrInfo(tc.method, ce.path(tc.path), map[string]any{"redeem_request_id": "1b4e28ba-2fa1-11d2-883f-0016d3cca427"}, http.StatusConflict); info.Code != settings.CodeExperimentalNotAcked {
			t.Errorf("%s %s while not acked: %+v", tc.method, tc.path, info)
		}
	}
	if len(ce.cx.Hits()) != before || len(ce.fake.pages) != 0 {
		t.Fatalf("something was sent while not acked")
	}
	ce.call("DELETE", ce.path("/auth/login"), nil, http.StatusOK, nil)
	ce.call("DELETE", ce.path("/auth"), nil, http.StatusOK, nil)
	if got := ce.fake.loggedOut(); len(got) != 1 {
		t.Fatalf("sign-out while not acked: %v", got)
	}
	if pv := ce.provider(ce.p.ID); pv.Wait == nil || pv.Wait.Reason != model.WaitProviderAuth {
		t.Fatalf("wait: %+v", pv.Wait)
	}
	// confirmed again: the wait ends (one job tries first, as after a sign-in)
	ce.call("POST", "/api/experimental/codex_compat/ack", map[string]any{"text_version": settings.ExperimentalTextVersion}, http.StatusNoContent, nil)
	if pv := ce.provider(ce.p.ID); pv.Wait != nil || pv.Auth.Error != nil {
		t.Fatalf("after the ack: %+v %+v", pv.Wait, pv.Auth)
	}
	// without the services: 503
	bare := newSubEnv(t, newFakeSubs())
	cx := bare.codexProvider("Codex")
	bare.call("GET", "/api/providers/"+cx.ID+"/account", nil, http.StatusOK, nil)
	if info := bare.callErrInfo("POST", "/api/providers/"+cx.ID+"/account/refresh", nil, http.StatusServiceUnavailable); info.Code != "server.unavailable" || info.Params["service"] != capAccountUsage {
		t.Errorf("no usage service: %+v", info)
	}
	if info := bare.callErrInfo("GET", "/api/providers/"+cx.ID+"/reset-credits", nil, http.StatusServiceUnavailable); info.Code != "server.unavailable" || info.Params["service"] != capResetCredits {
		t.Errorf("no account client: %+v", info)
	}
}

// The credits as the service lists them: the soonest to expire first, those
// without an expiry last; counts only when given (with their flags); the
// service's texts as they are.
func TestCodexResetCreditsList(t *testing.T) {
	ce := newCodexEnv(t)
	var v ResetCreditsView
	ce.call("GET", ce.path("/reset-credits"), nil, http.StatusOK, &v)
	if v.AccountBinding == "" {
		t.Fatal("listed credits must carry their local account binding")
	}
	ce.callErrInfo("POST", ce.path("/reset-credits/consume"), map[string]any{"account_binding": "different-account", "credit_id": "credit-1", "redeem_request_id": "e0e0e0e0-1111-4222-8333-444444444444"}, http.StatusPreconditionFailed)
	if ce.hits("/consume") != 0 {
		t.Fatal("mismatched credit binding reached the service")
	}
	if v.Available != 2 || !v.AvailableExact || v.TotalEarned == nil || *v.TotalEarned != 4 || !v.TotalEarnedKnown || len(v.Credits) != 2 {
		t.Fatalf("list: %+v", v)
	}
	if c := v.Credits[0]; c.ID != "credit-1" || c.Type != "codex_rate_limits" || c.Status != codexusage.CreditAvailable || c.Title != "Full reset" ||
		c.GrantedAt != "2026-06-17T00:00:00Z" || c.ExpiresAt != "2026-07-17T00:00:00Z" {
		t.Fatalf("first: %+v", c)
	}
	if c := v.Credits[1]; c.ID != "credit-2" || c.ExpiresAt != "" {
		t.Fatalf("no expiry last: %+v", c)
	}
	ce.cx.SetResetCredits(llmtest.WhamAnswer{Body: `{"credits":[` +
		`{"id":"c-late","reset_type":"codex_rate_limits","status":"available","granted_at":"2026-11-01T00:00:00Z","expires_at":null},` +
		`{"id":"c-soon","reset_type":"codex_rate_limits","status":"redeeming","expires_at":"2026-11-30T00:00:00Z","title":"Réinitialisation"},` +
		`{"id":"c-mid","status":"available","granted_at":"2026-11-02T00:00:00Z","expires_at":"2026-12-24T00:00:00Z"}]}`})
	v = ResetCreditsView{}
	_, b := ce.do("GET", ce.path("/reset-credits"), nil)
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if v.AvailableExact || v.TotalEarnedKnown || v.TotalEarned != nil || v.Available != 2 || strings.Contains(string(b), `"total_earned":`) {
		t.Fatalf("no counts given: %s", b)
	}
	if len(v.Credits) != 3 || v.Credits[0].ID != "c-soon" || v.Credits[1].ID != "c-mid" || v.Credits[2].ID != "c-late" {
		t.Fatalf("order: %s", b)
	}
	if c := v.Credits[0]; c.GrantedAt != "" || c.Title != "Réinitialisation" || c.Status != "redeeming" {
		t.Fatalf("soon: %+v", c)
	}
	if v.Credits[1].Type != "" || strings.Contains(string(b), `"type":""`) {
		t.Fatalf("type omitted when not given: %s", b)
	}
	// none at all: an empty array, not null
	ce.cx.SetResetCredits(llmtest.WhamAnswer{Body: `{"credits":[],"available_count":0,"total_earned_count":0}`})
	_, b = ce.do("GET", ce.path("/reset-credits"), nil)
	if !strings.Contains(string(b), `"credits":[]`) || !strings.Contains(string(b), `"available":0,"available_exact":true,"total_earned":0,"total_earned_known":true`) {
		t.Fatalf("empty: %s", b)
	}
	// failures keep their codes
	for _, tc := range []struct {
		a      llmtest.WhamAnswer
		status int
		code   string
	}{
		{llmtest.WhamAnswer{Status: http.StatusServiceUnavailable}, http.StatusServiceUnavailable, codexusage.CodeTemporary},
		{llmtest.WhamAnswer{Status: http.StatusForbidden, Body: "<html>Cloudflare: Sorry, you have been blocked</html>", Header: http.Header{"Content-Type": {"text/html"}}}, http.StatusBadGateway, codexusage.CodeBlocked},
		{llmtest.WhamAnswer{Status: http.StatusBadRequest, Body: `{"error":{"code":"nope"}}`}, http.StatusConflict, codexusage.CodeRejected},
		{llmtest.WhamAnswer{Body: `not json`}, http.StatusBadGateway, codexusage.CodeBadAnswer},
	} {
		ce.cx.SetResetCredits(tc.a)
		if info := ce.callErrInfo("GET", ce.path("/reset-credits"), nil, tc.status); info.Code != tc.code {
			t.Errorf("%d: %+v", tc.a.Status, info)
		}
	}
}

// Using a reset credit: the four result codes, the usage read again (also
// within the 5 s floor), the wait ended; the redeem request id must be a
// UUID; a network failure is unknown, a retry's 4xx for the same id too,
// another id's 4xx is a refusal; nothing is ever sent twice by itself.
func TestCodexConsumeResetCredit(t *testing.T) {
	ce := newCodexEnv(t)
	logs := logCapture(t)
	consume := func(key, credit string) (int, []byte) {
		body := map[string]any{"redeem_request_id": key}
		if credit != "" {
			body["credit_id"] = credit
		}
		res, b := ce.do("POST", ce.path("/reset-credits/consume"), body)
		return res.StatusCode, b
	}
	for _, bad := range []string{"", "not-a-uuid", "1b4e28ba2fa111d2883f0016d3cca427", "1b4e28ba-2fa1-11d2-883f-0016d3cca42g"} {
		if info := ce.callErrInfo("POST", ce.path("/reset-credits/consume"), map[string]any{"redeem_request_id": bad}, http.StatusBadRequest); info.Code != "request.bad_param" || info.Params["name"] != "redeem_request_id" {
			t.Errorf("%q: %+v", bad, info)
		}
	}
	if info := ce.callErrInfo("POST", ce.path("/reset-credits/consume"), map[string]any{"redeem_request_id": "1b4e28ba-2fa1-11d2-883f-0016d3cca427", "credit_id": "bad id with spaces"}, http.StatusBadRequest); info.Code != codexusage.CodeInvalidRequest {
		t.Errorf("bad credit id: %+v", info)
	}
	if ce.hits("/consume") != 0 {
		t.Fatal("an invalid request was sent")
	}
	// the page opened a moment ago (the usage was read), then "reset"
	var acc ProviderAccountView
	ce.call("GET", ce.path("/account"), nil, http.StatusOK, &acc)
	ce.sc.Pool().NoteProviderWait(sched.PlanLimit(ce.p.ID, time.Now().Add(time.Hour), "", errors.New("limit")))
	ce.cx.SetUsage(llmtest.WhamAnswer{Body: `{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000}}}`})
	key := "6f9619ff-8b86-4011-b42d-00c04fc964ff"
	status, b := consume(key, "credit-2")
	var out ResetCreditConsumeView
	if err := json.Unmarshal(b, &out); err != nil || status != http.StatusOK {
		t.Fatalf("reset: %d %s", status, b)
	}
	if out.Code != codexusage.ConsumeReset || out.CreditID != "credit-2" || out.WindowsReset == nil || *out.WindowsReset != 2 || !out.WindowsResetKnown {
		t.Fatalf("reset: %s", b)
	}
	if out.PlanUsage == nil || len(out.PlanUsage.Windows) != 1 || *out.PlanUsage.Windows[0].UsedPercent != 0 || ce.hits("/wham/usage") != 2 {
		t.Fatalf("usage not read again: %d queries, %+v", ce.hits("/wham/usage"), out.PlanUsage)
	}
	if pv := ce.provider(ce.p.ID); pv.Wait != nil {
		t.Fatalf("the plan limit wait did not end: %+v", pv.Wait)
	}
	// the same id again: already_redeemed, read again, nothing more used
	status, b = consume(key, "credit-2")
	out = ResetCreditConsumeView{}
	if json.Unmarshal(b, &out) != nil || status != http.StatusOK || out.Code != codexusage.ConsumeAlreadyRedeemed || ce.hits("/wham/usage") != 3 {
		t.Fatalf("already redeemed: %d %s (%d queries)", status, b, ce.hits("/wham/usage"))
	}
	// nothing_to_reset (read again), no_credit (not read), windows_reset not given
	ce.cx.NextConsume(llmtest.WhamAnswer{Body: `{"code":"nothing_to_reset"}`}, llmtest.WhamAnswer{Body: `{"code":"no_credit"}`})
	status, b = consume("0f8fad5b-d9cb-469f-a165-70867728950e", "")
	if status != http.StatusOK || !strings.Contains(string(b), `"code":"nothing_to_reset"`) || strings.Contains(string(b), `"windows_reset":`) ||
		!strings.Contains(string(b), `"windows_reset_known":false`) || ce.hits("/wham/usage") != 4 {
		t.Fatalf("nothing to reset: %d %s", status, b)
	}
	status, b = consume("7c9e6679-7425-40de-944b-e07fc1f90ae7", "")
	if status != http.StatusOK || !strings.Contains(string(b), `"code":"no_credit"`) || ce.hits("/wham/usage") != 4 || !strings.Contains(string(b), `"plan_usage":{"available":true`) {
		t.Fatalf("no credit: %d %s", status, b)
	}
	// a network failure: unknown, the usage read again in the background
	sent := ce.hits("/consume")
	ce.cut.setCut("/consume")
	unknownKey := "e5ad3e4a-36e0-4a7c-9a35-7d7c7d5f2b11"
	if info := ce.callErrInfo("POST", ce.path("/reset-credits/consume"), map[string]any{"redeem_request_id": unknownKey}, http.StatusBadGateway); info.Code != codexusage.CodeConsumeUnknown {
		t.Fatalf("network failure: %+v", info)
	}
	ce.cut.setCut("")
	deadline := time.Now().Add(5 * time.Second)
	for ce.hits("/wham/usage") < 5 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if ce.hits("/wham/usage") != 5 {
		t.Fatalf("the usage was not read again after the unknown outcome: %d", ce.hits("/wham/usage"))
	}
	if ce.hits("/consume") != sent {
		t.Fatalf("the failed consume reached the fake server: %d", ce.hits("/consume")-sent)
	}
	// the user retries with the same id and the service answers 4xx: still unknown
	ce.cx.NextConsume(llmtest.WhamAnswer{Status: http.StatusBadRequest, Body: `{"error":{"code":"invalid_request"}}`})
	if info := ce.callErrInfo("POST", ce.path("/reset-credits/consume"), map[string]any{"redeem_request_id": unknownKey}, http.StatusBadGateway); info.Code != codexusage.CodeConsumeUnknown {
		t.Fatalf("retry 4xx: %+v", info)
	}
	// another id's 4xx is the service's refusal
	ce.cx.NextConsume(llmtest.WhamAnswer{Status: http.StatusBadRequest, Body: `{"error":{"code":"invalid_request"}}`})
	if info := ce.callErrInfo("POST", ce.path("/reset-credits/consume"), map[string]any{"redeem_request_id": "16fd2706-8baf-433b-82eb-8c7fada847da"}, http.StatusConflict); info.Code != codexusage.CodeRejected {
		t.Fatalf("other 4xx: %+v", info)
	}
	// a 5xx may have reached the service: unknown
	ce.cx.NextConsume(llmtest.WhamAnswer{Status: http.StatusInternalServerError})
	if info := ce.callErrInfo("POST", ce.path("/reset-credits/consume"), map[string]any{"redeem_request_id": "9b2e4a6c-1d3f-4e5a-8b7c-0d1e2f3a4b5c"}, http.StatusBadGateway); info.Code != codexusage.CodeConsumeUnknown {
		t.Fatalf("5xx: %+v", info)
	}
	// the sign-in failing before anything is sent: temporary, nothing used
	ce.auth.Store(true)
	before := ce.hits("/consume")
	if info := ce.callErrInfo("POST", ce.path("/reset-credits/consume"), map[string]any{"redeem_request_id": "3d0f3e1a-5b6c-4d7e-8f90-a1b2c3d4e5f6"}, http.StatusServiceUnavailable); info.Code != codexusage.CodeTemporary {
		t.Fatalf("auth failure: %+v", info)
	}
	ce.auth.Store(false)
	if ce.hits("/consume") != before {
		t.Fatal("a consume was sent without a token")
	}
	// every consume the fake server saw was one the test sent (no retries):
	// each carries the redeem request id it was sent with
	keys := map[string]int{}
	for _, h := range ce.cx.Hits() {
		if strings.HasSuffix(h.Path, "/consume") {
			var req ResetCreditConsumeRequest
			if err := json.Unmarshal(h.Body, &req); err != nil {
				t.Fatal(err)
			}
			keys[req.RedeemRequestID]++
		}
	}
	if keys[key] != 2 || keys[unknownKey] != 1 || len(keys) != 6 {
		t.Fatalf("consumes sent: %v", keys)
	}
	for _, bad := range []string{codexTestToken, codexTestAccount} {
		if strings.Contains(logs.String(), bad) {
			t.Errorf("logged %q", bad)
		}
	}
}

// The account of a Codex provider: the plan type as the service names it,
// no plan usage scope; the diagnostics row says signed in (never "the plan
// was not allowed"), without asking for the usage; the diagnostics zip
// leaves the account's label out.
func TestCodexAuthViewAndDiagnostics(t *testing.T) {
	ce := newCodexEnv(t)
	ce.env.srv.diag.waitStartup()
	pv := ce.provider(ce.p.ID)
	if a := pv.Auth; a.State != AuthStateSignedIn || a.Plan != "plus" || a.PlanUsage != nil || a.AccountLabel != codexTestLabel || a.Error != nil {
		t.Fatalf("auth: %+v", a)
	}
	var sys System
	ce.call("POST", "/api/system/recheck", nil, http.StatusOK, &sys)
	c, i := rowNamed(sys.Checks, checkAuthPrefix+"Codex")
	if i < 0 || c.Status != statusOK {
		t.Fatalf("row: %+v", c)
	}
	wantCheck(t, c, codeAuthSignedIn, "")
	if ce.hits("/wham/usage") != 0 {
		t.Fatal("the diagnostics asked for the usage")
	}
	res, body := ce.do("POST", "/api/app/diagnostics", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("diagnostics: %d", res.StatusCode)
	}
	for name, content := range unzipAll(t, body) {
		for _, bad := range []string{codexTestLabel, codexTestToken, codexTestAccount} {
			if strings.Contains(content, bad) {
				t.Errorf("%s contains %q", name, bad)
			}
		}
	}
}

// goSources are LectureFlow's own Go files (tests excluded), from the
// repository root: the files git tracks plus the new ones it does not
// ignore. Without git, a walk that skips every directory whose name starts
// with "." or "_" (other worktrees under .claude, .git, _parts, …) and
// testdata. Directories starting with "." or "_" and testdata are skipped
// in git's list too.
func goSources(t *testing.T, root string) []string {
	t.Helper()
	skipped := func(rel string) bool {
		parts := strings.Split(filepath.ToSlash(rel), "/")
		for _, p := range parts[:len(parts)-1] {
			if strings.HasPrefix(p, ".") || strings.HasPrefix(p, "_") || p == "testdata" {
				return true
			}
		}
		return false
	}
	keep := func(rel string) bool {
		return strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go") && !skipped(rel)
	}
	var files []string
	cmd := exec.Command("git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "*.go")
	cmd.Dir = root
	if out, err := cmd.Output(); err == nil {
		for _, rel := range strings.Split(string(out), "\x00") {
			if rel != "" && keep(rel) {
				files = append(files, filepath.Join(root, filepath.FromSlash(rel)))
			}
		}
		if len(files) > 0 {
			return files
		}
	}
	t.Log("git ls-files unavailable: walking the tree")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); path != root && (strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") || n == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if rel, err := filepath.Rel(root, path); err == nil && keep(rel) {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// The one way in: nothing in LectureFlow's code but the consume route's
// handler names codexusage.(*Client).ConsumeResetCredit — called or taken
// as a value (a method value, a function literal or a struct field would
// each be a second way in), tests and the definition aside; the handler is
// named twice in internal/api (its definition and its route), and neither
// name is in a string literal. The mock never imports codexusage.
func TestConsumeResetCreditHasOneCaller(t *testing.T) {
	root := filepath.Join("..", "..")
	type site struct {
		file string
		pos  token.Pos
		fn   string // the enclosing function declaration ("" = none)
	}
	var sites []site
	handlerNames := 0
	fset := token.NewFileSet()
	files := goSources(t, root)
	if len(files) < 100 {
		t.Fatalf("only %d Go files found under %s", len(files), root)
	}
	for _, path := range files {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.ToLower(string(src)), "consumeresetcredit") {
			continue
		}
		f, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		rel := filepath.ToSlash(path)
		inAPI := strings.Contains(rel, "/internal/api/") && !strings.Contains(rel, "/internal/api/mockserve/")
		enclosing := func(p token.Pos) string {
			for _, d := range f.Decls {
				if fd, ok := d.(*ast.FuncDecl); ok && fd.Pos() <= p && p < fd.End() {
					return fd.Name.Name
				}
			}
			return ""
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				if x.Sel.Name == "ConsumeResetCredit" {
					sites = append(sites, site{rel, x.Pos(), enclosing(x.Pos())})
				}
			case *ast.Ident:
				if x.Name == "consumeResetCredit" && inAPI {
					handlerNames++
				}
			case *ast.BasicLit:
				if x.Kind == token.STRING && strings.Contains(strings.ToLower(x.Value), "consumeresetcredit") {
					t.Errorf("%s: the name in a string literal: %s", fset.Position(x.Pos()), x.Value)
				}
			}
			return true
		})
	}
	if len(sites) != 1 || !strings.HasSuffix(sites[0].file, "internal/api/codex_account.go") || sites[0].fn != "consumeResetCredit" {
		for _, s := range sites {
			t.Logf("%s in %q", fset.Position(s.pos), s.fn)
		}
		t.Fatalf("%d references to ConsumeResetCredit outside tests, want exactly the handler's one", len(sites))
	}
	if handlerNames != 2 {
		t.Fatalf("consumeResetCredit is named %d times in internal/api, want 2 (its definition and its route)", handlerNames)
	}
	mock, err := os.ReadFile(filepath.Join("mockserve", "oai_codex.go"))
	if err != nil || strings.Contains(string(mock), "internal/codexusage\"") {
		t.Errorf("the mock imports the real client (%v)", err)
	}
}

// R115: after a result the provider's wait ends before the usage is read
// again with a time limit of its own, plan_usage_refreshed says whether
// that reading answered; the outcome is logged without the credit, the
// redeem request id or the account; a retry of an unknown attempt is
// unknown again only for a refusal (KindRejected), a refused token or a
// limit keep their codes.
func TestCodexConsumeRefreshedAndLogged(t *testing.T) {
	ce := newCodexEnv(t)
	logs := logCapture(t)
	consume := func(key, credit string) (int, ResetCreditConsumeView, []byte) {
		t.Helper()
		body := map[string]any{"redeem_request_id": key}
		if credit != "" {
			body["credit_id"] = credit
		}
		res, b := ce.do("POST", ce.path("/reset-credits/consume"), body)
		var out ResetCreditConsumeView
		_ = json.Unmarshal(b, &out)
		return res.StatusCode, out, b
	}
	ce.sc.Pool().NoteProviderWait(sched.PlanLimit(ce.p.ID, time.Now().Add(time.Hour), "", errors.New("limit")))
	key := "a0a0a0a0-1111-4222-8333-444444444444"
	if status, out, b := consume(key, "credit-2"); status != http.StatusOK || out.Code != codexusage.ConsumeReset || !out.PlanUsageRefreshed ||
		!out.PlanUsage.Available || out.PlanUsage.Stale {
		t.Fatalf("reset: %d %s", status, b)
	}
	if pv := ce.provider(ce.p.ID); pv.Wait != nil {
		t.Fatalf("still waiting: %+v", pv.Wait)
	}
	line := ""
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, "reset credit: result") {
			line = l
		}
	}
	for _, want := range []string{"provider_id=" + ce.p.ID, "code=reset", "windows_reset_known=true", "windows_reset=2"} {
		if !strings.Contains(line, want) {
			t.Errorf("log line %q lacks %q", line, want)
		}
	}
	for _, bad := range []string{"credit-2", key, codexTestAccount, codexTestToken, codexTestLabel} {
		if strings.Contains(logs.String(), bad) {
			t.Errorf("logged %q", bad)
		}
	}
	// no reading for no_credit
	ce.cx.NextConsume(llmtest.WhamAnswer{Body: `{"code":"no_credit"}`})
	if status, out, b := consume("b0b0b0b0-1111-4222-8333-444444444444", ""); status != http.StatusOK || out.PlanUsageRefreshed ||
		!strings.Contains(string(b), `"plan_usage_refreshed":false`) {
		t.Fatalf("no credit: %d %s", status, b)
	}
	// the reading fails: not refreshed, the usage from before marked stale
	ce.cx.SetUsage(llmtest.WhamAnswer{Status: http.StatusServiceUnavailable})
	if status, out, b := consume("c0c0c0c0-1111-4222-8333-444444444444", ""); status != http.StatusOK || out.PlanUsageRefreshed ||
		!out.PlanUsage.Stale || out.PlanUsage.Error == nil || out.PlanUsage.Error.Code != codexusage.CodeTemporary {
		t.Fatalf("reading failed: %d %s", status, b)
	}
	ce.cx.SetUsage(llmtest.WhamAnswer{Body: llmtest.DefaultCodexUsage})
	// an unknown attempt, then its retries
	unknown := "d0d0d0d0-1111-4222-8333-444444444444"
	ce.cut.setCut("/consume")
	if info := ce.callErrInfo("POST", ce.path("/reset-credits/consume"), map[string]any{"redeem_request_id": unknown}, http.StatusBadGateway); info.Code != codexusage.CodeConsumeUnknown {
		t.Fatalf("unknown: %+v", info)
	}
	ce.cut.setCut("")
	if !strings.Contains(logs.String(), "reset credit: outcome unknown") {
		t.Errorf("the unknown outcome was not logged")
	}
	ce.cx.NextConsume(llmtest.WhamAnswer{Status: http.StatusTooManyRequests})
	if info := ce.callErrInfo("POST", ce.path("/reset-credits/consume"), map[string]any{"redeem_request_id": unknown}, http.StatusServiceUnavailable); info.Code != codexusage.CodeTemporary {
		t.Fatalf("retry 429: %+v", info)
	}
	ce.cx.NextConsume(llmtest.WhamAnswer{Status: http.StatusUnauthorized}, llmtest.WhamAnswer{Status: http.StatusUnauthorized})
	if info := ce.callErrInfo("POST", ce.path("/reset-credits/consume"), map[string]any{"redeem_request_id": unknown}, http.StatusConflict); info.Code != codexusage.CodeSignInNeeded {
		t.Fatalf("retry 401: %+v", info)
	}
	ce.cx.NextConsume(llmtest.WhamAnswer{Status: http.StatusBadRequest, Body: `{"error":{"code":"invalid_request"}}`})
	if info := ce.callErrInfo("POST", ce.path("/reset-credits/consume"), map[string]any{"redeem_request_id": unknown}, http.StatusBadGateway); info.Code != codexusage.CodeConsumeUnknown {
		t.Fatalf("retry 400: %+v", info)
	}
	// the retries' failures never say "not used": the first attempt may have used one
	if strings.Contains(logs.String(), "reset credit: not used") || !strings.Contains(logs.String(), "reset credit: not sent or refused") ||
		!strings.Contains(logs.String(), "after_unknown=true") {
		t.Errorf("the retries' log lines:\n%s", logs.String())
	}
	// a failure of a first attempt does
	ce.cx.NextConsume(llmtest.WhamAnswer{Status: http.StatusTooManyRequests})
	ce.callErrInfo("POST", ce.path("/reset-credits/consume"), map[string]any{"redeem_request_id": "e0e0e0e0-1111-4222-8333-444444444444"}, http.StatusServiceUnavailable)
	if !strings.Contains(logs.String(), "reset credit: not used") {
		t.Errorf("a first attempt's failure was not logged")
	}
}

// R115: after a reset whose reading of the usage failed (stale), the page's
// read asks again once planusage's MinInterval has passed, not only after
// accountReadMaxAge.
func TestCodexAccountReadAfterFailedReread(t *testing.T) {
	ce := newCodexEnv(t)
	ce.clk.mu.Lock()
	ce.clk.t = time.Now() // the answers' fetched_at is the real time
	ce.clk.mu.Unlock()
	ce.call("GET", ce.path("/account"), nil, http.StatusOK, nil)
	ce.cx.SetUsage(llmtest.WhamAnswer{Status: http.StatusServiceUnavailable})
	var out ResetCreditConsumeView
	ce.call("POST", ce.path("/reset-credits/consume"), map[string]any{"redeem_request_id": "f0f0f0f0-1111-4222-8333-444444444444"}, http.StatusOK, &out)
	if out.Code != codexusage.ConsumeReset || out.PlanUsageRefreshed || !out.PlanUsage.Stale || ce.hits("/wham/usage") != 2 {
		t.Fatalf("reset with a failed reading: %+v (%d queries)", out, ce.hits("/wham/usage"))
	}
	ce.cx.SetUsage(llmtest.WhamAnswer{Body: llmtest.DefaultCodexUsage})
	ce.clk.add(planusage.DefaultMinInterval + time.Second) // well within accountReadMaxAge of the last answer
	var acc ProviderAccountView
	ce.call("GET", ce.path("/account"), nil, http.StatusOK, &acc)
	if ce.hits("/wham/usage") != 3 || acc.PlanUsage.Stale || acc.PlanUsage.Error != nil {
		t.Fatalf("the read after the failed reading: %d queries, %+v", ce.hits("/wham/usage"), acc.PlanUsage)
	}
}

type unexpectedCreditTransport struct{ t *testing.T }

func (tr unexpectedCreditTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	tr.t.Errorf("a stale confirmation reached the transport: %s %s", r.Method, r.URL.Path)
	if r.Body != nil {
		r.Body.Close()
	}
	return nil, errors.New("unexpected credit request")
}

// A real credit handler with a fake sign-in, in-memory settings and no listener.
func creditHandler(t *testing.T, auth *codexAuth, tr http.RoundTripper) (*Server, db.Store, model.Provider) {
	t.Helper()
	ctx := t.Context()
	d, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	d.SetMaxOpenConns(1)
	if err := db.Migrate(ctx, d); err != nil {
		t.Fatal(err)
	}
	store := db.New(d)
	p := model.Provider{ID: "credit-test", Name: "credit test", Type: model.ProviderCodexCompat, MaxConcurrency: 1, RPM: 1, BalanceAPI: model.BalanceNone}
	if err := store.InsertProvider(ctx, p); err != nil {
		t.Fatal(err)
	}
	set := settings.New(store, nil)
	if err := set.AckExperimental(ctx, p.Type, settings.ExperimentalTextVersion); err != nil {
		t.Fatal(err)
	}
	c := codexusage.New(codexusage.Options{Auth: auth, Transport: tr})
	s := &Server{set: set, now: time.Now, codex: func(model.Provider) *codexusage.Client { return c }}
	subs := newFakeSubs()
	subs.setAccount(subauth.Account{ProviderID: p.ID, State: subauth.AuthSignedIn})
	s.setupAuthBackends(Deps{Subs: subs})
	return s, store, p
}

// A client without a list binding is pinned before its body is read.
func TestCreditPostKeepsEntryLoginAndBillingPath(t *testing.T) {
	ctx := t.Context()
	first, end := context.WithCancel(ctx)
	defer end()
	auth := &codexAuth{login: first, token: codexTestToken, account: codexTestAccount}
	s, store, p := creditHandler(t, auth, unexpectedCreditTransport{t})
	const legacy = `{"redeem_request_id":"11111111-2222-4333-8444-555555555555"}`
	post := func(body string, change func(), status int, code string) {
		t.Helper()
		b := strings.NewReader(body)
		var once sync.Once
		r := httptest.NewRequest(http.MethodPost, "/api/providers/credit-test/reset-credits/consume", nil)
		r.SetPathValue("id", p.ID)
		r.Body = io.NopCloser(readerFunc(func(p []byte) (int, error) {
			once.Do(change)
			return b.Read(p)
		}))
		w := httptest.NewRecorder()
		s.consumeResetCredit(w, r)
		var out ErrorBody
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != status || out.Error.Code != code {
			t.Fatalf("unexpected response after the change: %d %s", w.Code, w.Body.String())
		}
	}
	post(`{"redeem_request_id":"11111111-2222-4333-8444-555555555555","future_confirmation":"obsolete"}`, func() {}, http.StatusBadRequest, "request.bad_json")
	post(legacy, func() {
		end()
		auth.login = ctx // new sign-in, identical account and access token
	}, http.StatusBadRequest, codexusage.CodeInvalidRequest)
	post(legacy, func() {
		p.Type = model.ProviderChatGPTPlan
		if err := store.UpdateProvider(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err := s.set.Load(ctx); err != nil {
			t.Fatal(err)
		}
	}, http.StatusConflict, codeCapabilityUnavailable)
}

type creditBindingRoundTrip func(*http.Request) (*http.Response, error)

func (f creditBindingRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type creditListBody struct {
	io.ReadCloser
	afterClose func()
}

func (b creditListBody) Close() error {
	err := b.ReadCloser.Close()
	b.afterClose()
	return err
}

func TestCreditListAccountBinding(t *testing.T) {
	const other = "acct_test_other"
	for _, tc := range []struct {
		name, reloginAs string
		relist, legacy  bool
		late, loseReply bool
		want            int
	}{
		{name: "same login after token renewal", relist: true, want: 200},
		{name: "different account without relisting", reloginAs: other, want: 412},
		{name: "same account signed in again and relisted", reloginAs: codexTestAccount, relist: true, want: 412},
		{name: "legacy request follows only its entry login", reloginAs: other, legacy: true, want: 200},
		{name: "late old list after the new list", reloginAs: other, late: true, want: 412},
		{name: "unknown write outcome", loseReply: true, want: 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := logCapture(t)
			login, end := context.WithCancel(t.Context())
			t.Cleanup(end)
			auth := &codexAuth{login: login, token: codexTestToken, account: codexTestAccount}
			const key = "11111111-2222-4333-8444-555555555555"
			var afterList func()
			writes := 0
			tr := creditBindingRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "Bearer "+auth.token || r.Header.Get("Chatgpt-Account-Id") != auth.account {
					t.Error("the transport did not receive credentials from the selected login")
				}
				const endpoint = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits"
				w := httptest.NewRecorder()
				switch {
				case r.Method == http.MethodGet && r.URL.String() == endpoint && len(r.Header) == 3:
					w.WriteString(`{"available_count":1,"credits":[{"id":"test-credit","status":"available"}]}`)
					resp := w.Result()
					if afterList != nil {
						resp.Body = creditListBody{resp.Body, afterList}
						afterList = nil
					}
					return resp, nil
				case r.Method == http.MethodPost && r.URL.String() == endpoint+"/consume" && len(r.Header) == 4:
					writes++
					defer r.Body.Close()
					var body map[string]string
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 2 || body["redeem_request_id"] != key || body["credit_id"] != "test-credit" {
						t.Error("upstream must receive only the original request and credit IDs")
					}
					if tc.loseReply {
						end()
						return nil, errors.New("test: reply lost")
					}
					w.WriteString(`{"code":"no_credit"}`)
					return w.Result(), nil
				default:
					t.Error("unexpected billing path or additional request header")
					return nil, errors.New("unexpected request")
				}
			})
			s, _, p := creditHandler(t, auth, tr)
			path := "/api/providers/" + p.ID + "/reset-credits"
			list := func(want int) CreditAccountBinding {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.SetPathValue("id", p.ID)
				w := httptest.NewRecorder()
				s.listResetCredits(w, r)
				if w.Code != want {
					t.Fatalf("list status %d, want %d", w.Code, want)
				}
				var v ResetCreditsView
				if want == http.StatusOK {
					if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || v.AccountBinding == "" || strings.Contains(w.Body.String(), auth.account) || strings.Contains(w.Body.String(), auth.token) {
						t.Fatal("list did not return an opaque, local binding")
					}
				}
				return v.AccountBinding
			}
			post := func(binding any, want int) {
				t.Helper()
				body := map[string]any{"redeem_request_id": key, "credit_id": "test-credit"}
				if binding != nil {
					body["account_binding"] = binding
				}
				data, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				r := httptest.NewRequest(http.MethodPost, path+"/consume", strings.NewReader(string(data)))
				r.SetPathValue("id", p.ID)
				w := httptest.NewRecorder()
				before := writes
				s.consumeResetCredit(w, r)
				if w.Code != want {
					t.Fatalf("confirmation status %d, want %d", w.Code, want)
				}
				if want == http.StatusPreconditionFailed {
					if writes != before {
						t.Fatal("a stale confirmation reached the transport")
					}
				} else if writes != before+1 {
					t.Fatalf("sent %d writes, want one", writes-before)
				}
				if want == http.StatusBadGateway && !strings.Contains(w.Body.String(), codexusage.CodeConsumeUnknown) {
					t.Fatal("possibly sent write lost its unknown outcome")
				}
			}
			old := list(http.StatusOK)
			var fresh CreditAccountBinding
			relogin := func() {
				end()
				auth.login, end = context.WithCancel(t.Context())
				t.Cleanup(end)
				auth.account = tc.reloginAs
			}
			if tc.late {
				// Close the old GET's response body after reading it, before its
				// handler can publish it. Complete the new login's GET in that gap.
				afterList = func() { relogin(); fresh = list(http.StatusOK) }
				list(http.StatusPreconditionFailed)
			} else {
				if tc.reloginAs != "" {
					relogin()
				} else {
					auth.token = "tok_test_codex_renewed"
				}
				if tc.relist {
					fresh = list(http.StatusOK)
				}
			}
			if fresh != "" && (fresh == old) != (tc.reloginAs == "") {
				t.Fatal("list binding did not follow the explicit login lifetime")
			}
			if tc.legacy {
				post(nil, tc.want)
				post("", http.StatusPreconditionFailed)
				post(json.RawMessage("null"), http.StatusPreconditionFailed)
			} else {
				post(old, tc.want)
			}
			if fresh != "" && fresh != old {
				post(fresh, http.StatusOK)
				post(old, http.StatusPreconditionFailed)
			}
			if len(s.creditBindings.byProvider) != 1 || strings.Contains(logs.String(), string(old)) || fresh != "" && strings.Contains(logs.String(), string(fresh)) {
				t.Fatal("credit bindings grew with repeated lists or appeared in logs")
			}
		})
	}
}

// R115: two consumes at once are sent one after the other, each once; one
// that waited its turn while the provider was signed out sends nothing; a
// page that goes away does not stop a consume that was sent (it completes
// and is logged).
func TestCodexConsumeSerializedAndDetached(t *testing.T) {
	ce := newCodexEnv(t)
	logs := logCapture(t)
	release, started := ce.cut.holdConsumes()
	post := func(key string) chan int {
		done := make(chan int, 1)
		go func() {
			res, _ := ce.do("POST", ce.path("/reset-credits/consume"), map[string]any{"redeem_request_id": key})
			done <- res.StatusCode
		}()
		return done
	}
	waitStarted := func() {
		t.Helper()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("no consume was sent")
		}
	}
	a, b := post("e1e1e1e1-1111-4222-8333-444444444444"), post("e2e2e2e2-1111-4222-8333-444444444444")
	waitStarted()
	select {
	case <-started:
		t.Fatal("two consumes were sent at once")
	case <-time.After(100 * time.Millisecond):
	}
	release <- struct{}{}
	waitStarted()
	release <- struct{}{}
	if sa, sb := <-a, <-b; sa != http.StatusOK || sb != http.StatusOK {
		t.Fatalf("statuses %d %d", sa, sb)
	}
	ce.cut.mu.Lock()
	maxIn := ce.cut.maxInflight
	ce.cut.mu.Unlock()
	if maxIn != 1 || ce.hits("/consume") != 2 {
		t.Fatalf("in flight at most %d, %d sent", maxIn, ce.hits("/consume"))
	}
	// one is sent, the other waits its turn; meanwhile the provider is
	// signed out (which of the two goes first is the scheduler's)
	first, second := post("f1f1f1f1-1111-4222-8333-444444444444"), post("f2f2f2f2-1111-4222-8333-444444444444")
	waitStarted()
	time.Sleep(150 * time.Millisecond) // the other one reaches its turn's lock
	ce.fake.setAccount(subauth.Account{ProviderID: ce.p.ID, State: subauth.AuthNone})
	release <- struct{}{}
	s1, s2 := <-first, <-second
	if s1+s2 != http.StatusOK+http.StatusConflict || (s1 != http.StatusOK && s2 != http.StatusOK) || ce.hits("/consume") != 3 {
		t.Fatalf("after the sign-out: %d %d, %d sent", s1, s2, ce.hits("/consume"))
	}
	ce.fake.setAccount(subauth.Account{ProviderID: ce.p.ID, State: subauth.AuthSignedIn, Label: codexTestLabel})
	// the page goes away while the consume is sent
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, "POST", ce.ts.URL+ce.path("/reset-credits/consume"),
		strings.NewReader(`{"redeem_request_id":"0a0a0a0a-1111-4222-8333-444444444444"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	gone := make(chan error, 1)
	go func() {
		res, err := http.DefaultClient.Do(req)
		if err == nil {
			res.Body.Close()
		}
		gone <- err
	}()
	waitStarted()
	before := strings.Count(logs.String(), "reset credit: result")
	cancel()
	if err := <-gone; err == nil {
		t.Fatal("the page's request did not end")
	}
	release <- struct{}{}
	deadline := time.Now().Add(5 * time.Second)
	for strings.Count(logs.String(), "reset credit: result") == before && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if strings.Count(logs.String(), "reset credit: result") != before+1 || ce.hits("/consume") != 4 {
		t.Fatalf("the consume of a page that went away did not complete: %d sent\n%s", ce.hits("/consume"), logs.String())
	}
}

// R115: GET .../account does not ask while an active answer is at most
// five minutes old (a passive one does not count); "重新查询" still does;
// the Codex provider has ChatGPT's usage page also without a snapshot.
func TestCodexAccountReadDoesNotRequery(t *testing.T) {
	ce := newCodexEnv(t)
	if pv := ce.provider(ce.p.ID); pv.ManageUsageURL != "https://chatgpt.com/settings/usage" {
		t.Fatalf("manage_usage_url: %q", pv.ManageUsageURL)
	}
	ce.fake.setAccount(subauth.Account{ProviderID: ce.p.ID, State: subauth.AuthNone})
	_, b := ce.do("GET", ce.path("/account"), nil)
	if !strings.Contains(string(b), `"plan_usage":{"available":false,"manage_url":"https://chatgpt.com/settings/usage"}`) {
		t.Fatalf("no snapshot: %s", b)
	}
	ce.fake.setAccount(subauth.Account{ProviderID: ce.p.ID, State: subauth.AuthSignedIn, Label: codexTestLabel})
	ce.clk.mu.Lock()
	ce.clk.t = time.Now() // the answers' fetched_at is the real time
	ce.clk.mu.Unlock()
	ce.call("GET", ce.path("/account"), nil, http.StatusOK, nil)
	if ce.hits("/wham/usage") != 1 {
		t.Fatalf("first read: %d", ce.hits("/wham/usage"))
	}
	ce.clk.add(2 * time.Minute) // past MinInterval, the answer two minutes old
	ce.call("GET", ce.path("/account"), nil, http.StatusOK, nil)
	if ce.hits("/wham/usage") != 1 {
		t.Fatalf("asked again for a recent answer: %d", ce.hits("/wham/usage"))
	}
	ce.call("POST", ce.path("/account/refresh"), nil, http.StatusOK, nil)
	if ce.hits("/wham/usage") != 2 {
		t.Fatalf("refresh: %d", ce.hits("/wham/usage"))
	}
	ce.clk.add(accountReadMaxAge + time.Minute)
	ce.call("GET", ce.path("/account"), nil, http.StatusOK, nil)
	if ce.hits("/wham/usage") != 3 {
		t.Fatalf("an old answer: %d", ce.hits("/wham/usage"))
	}
	// only passive values: the read asks
	other := ce.codexProvider("Codex 2")
	ce.fake.setAccount(subauth.Account{ProviderID: other.ID, State: subauth.AuthSignedIn, Label: codexTestLabel})
	ce.usage.Note(other.ID, model.PlanUsage{Available: true, FetchedAt: ce.clk.Now(), Windows: []model.PlanWindow{{ID: "primary"}}})
	ce.call("GET", "/api/providers/"+other.ID+"/account", nil, http.StatusOK, nil)
	if ce.hits("/wham/usage") != 4 {
		t.Fatalf("passive only: %d", ce.hits("/wham/usage"))
	}
}
