// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexauth

import (
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/oauthkit"
)

func TestDefaultsAreTheCodexEndpoints(t *testing.T) {
	d := DefaultEndpoints()
	for _, s := range []string{d.Issuer, d.Authorize, d.Token, d.Revoke} {
		u, err := url.Parse(s)
		if err != nil || u.Scheme != "https" || u.Host != officialHost {
			t.Fatalf("endpoint %q is not on https://auth.openai.com", s)
		}
	}
	if d.Authorize != "https://auth.openai.com/oauth/authorize" || d.Token != "https://auth.openai.com/oauth/token" ||
		d.Revoke != "https://auth.openai.com/oauth/revoke" {
		t.Fatalf("endpoints %+v", d)
	}
	if ClientID != "app_EMoamEEZ73f0CkXaXp7hrann" || Scope != "openid profile email offline_access api.connectors.read api.connectors.invoke" ||
		Originator != "lectureflow" || CallbackPath != "/auth/callback" {
		t.Fatal("client id, scope, originator or callback path changed")
	}
	if p := RegisteredPorts(); !slices.Equal(p, []int{1455, 1457}) {
		t.Fatalf("ports %v", p)
	}
	// A client without CallbackPorts uses exactly the registered ports.
	c, err := New(Config{Credentials: &memCreds{}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if !slices.Equal(c.ports, []int{1455, 1457}) || c.userAgent != "LectureFlow" {
		t.Fatalf("ports %v, user agent %q", c.ports, c.userAgent)
	}
}

func TestSignIn(t *testing.T) {
	changes := &changeCounter{}
	h := newHarness(t, func(c *Config) { c.OnChange = changes.on; c.UserAgent = "LectureFlow/3.3.0 (windows; amd64)" })
	authURL := h.start()

	u, _ := url.Parse(authURL)
	if u.Scheme != "https" || u.Host != officialHost || u.Path != "/oauth/authorize" {
		t.Fatalf("authorization URL %s://%s%s", u.Scheme, u.Host, u.Path)
	}
	// The Codex CLI's parameters, in its order, with LectureFlow's originator.
	var order []string
	for _, kv := range strings.Split(u.RawQuery, "&") {
		order = append(order, strings.SplitN(kv, "=", 2)[0])
	}
	wantOrder := []string{"response_type", "client_id", "redirect_uri", "code_challenge", "code_challenge_method", "state", "scope",
		"id_token_add_organizations", "codex_cli_simplified_flow", "originator"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("parameters %v", order)
	}
	if !strings.Contains(u.RawQuery, "scope=openid+profile+email+offline_access+api.connectors.read+api.connectors.invoke") {
		t.Fatal("scope not form-encoded with '+'")
	}
	q := u.Query()
	want := map[string]string{
		"response_type": "code", "client_id": ClientID, "code_challenge_method": "S256", "scope": Scope,
		"id_token_add_organizations": "true", "codex_cli_simplified_flow": "true", "originator": "lectureflow",
	}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, q.Get(k), v)
		}
	}
	for _, k := range []string{"allowed_workspace_id", "login_hint", "prompt", "nonce", "resource"} {
		if q.Has(k) {
			t.Errorf("unexpected parameter %s", k)
		}
	}
	redirect, _ := url.Parse(q.Get("redirect_uri"))
	if redirect.Scheme != "http" || redirect.Hostname() != "127.0.0.1" || redirect.Path != CallbackPath || redirect.Port() == "" {
		t.Fatalf("redirect_uri %q", q.Get("redirect_uri"))
	}
	if len(q.Get("state")) != 43 || len(q.Get("code_challenge")) != 43 {
		t.Fatal("weak state or challenge")
	}

	browserGet(t, h.f.authorize(t, authURL))
	st := h.finish()
	if st.State != oauthkit.StateDone || st.Err != nil {
		t.Fatalf("sign-in ended %v", st)
	}
	// The listener is gone.
	if c, err := net.DialTimeout("tcp4", redirect.Host, time.Second); err == nil {
		c.Close()
		t.Fatal("callback port still open")
	}

	// The code exchange: a form in the CLI's order, the 86-character verifier,
	// the same redirect URI; LectureFlow's User-Agent, no originator header.
	ex := h.f.exchanges()
	if len(ex) != 1 {
		t.Fatalf("%d code exchanges", len(ex))
	}
	f := ex[0].form
	var keys []string
	for _, kv := range strings.Split(ex[0].raw, "&") {
		keys = append(keys, strings.SplitN(kv, "=", 2)[0])
	}
	if !slices.Equal(keys, []string{"grant_type", "client_id", "code", "redirect_uri", "code_verifier"}) {
		t.Fatalf("exchange fields %v", keys)
	}
	if f.Get("client_id") != ClientID || f.Get("redirect_uri") != q.Get("redirect_uri") || len(f.Get("code_verifier")) != 86 {
		t.Fatal("exchange form")
	}
	if oauthkit.ChallengeS256(f.Get("code_verifier")) != q.Get("code_challenge") {
		t.Fatal("verifier does not match the challenge")
	}
	if ua := ex[0].header.Get("User-Agent"); ua != "LectureFlow/3.3.0 (windows; amd64)" {
		t.Fatalf("User-Agent %q", ua)
	}
	if ex[0].header.Get("originator") != "" {
		t.Fatal("the code exchange carries an originator header")
	}

	// The credential.
	s := h.creds.stored(t)
	if s == nil || s.ClientID != ClientID || s.AccountID != testAccountID || s.UserID != testUserID || s.Plan != "plus" ||
		s.AccountLabel != testEmail || !strings.HasPrefix(s.RefreshToken, "tok_test_refresh_") || s.SignedInAt.IsZero() || s.IssuedAt.IsZero() {
		t.Fatal("stored credential")
	}
	var raw map[string]any
	h.creds.mu.Lock()
	_ = json.Unmarshal(h.creds.data, &raw)
	h.creds.mu.Unlock()
	for _, k := range []string{"v", "refresh_token", "client_id", "account_id", "user_id", "plan", "account_label", "signed_in_at", "issued_at"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("credential JSON lacks %q", k)
		}
	}
	if len(raw) != 9 {
		t.Errorf("credential JSON has %d fields", len(raw))
	}
	for k := range raw {
		if strings.Contains(k, "access") || strings.Contains(k, "id_token") {
			t.Errorf("credential JSON keeps %q", k)
		}
	}

	// The access token is in memory: no refresh.
	tok, err := h.c.AccessToken(ctx10(t))
	if err != nil || !h.f.isAccess(tok) {
		t.Fatalf("AccessToken: %v", err)
	}
	if n := len(h.f.refreshes()); n != 0 {
		t.Fatalf("%d refreshes", n)
	}
	acct, err := h.c.Account(ctx10(t))
	h.note(acct)
	if err != nil || !acct.SignedIn || acct.Label != testEmail || acct.AccountID != testAccountID || acct.Plan != "plus" ||
		acct.Warning != nil || acct.Since.IsZero() {
		t.Fatalf("account %v, %v", acct, err)
	}
	if id, err := h.c.AccountID(ctx10(t)); err != nil || id != testAccountID {
		t.Fatalf("AccountID: %v", err)
	}
	changes.waitAbove(t, 0)
	if !strings.Contains(h.logs.String(), "codexauth: signed in") {
		t.Fatal("the logger captured nothing: the leak check would be empty")
	}
	// The only host reached.
	for _, host := range h.tr.seenHosts() {
		if host != officialHost {
			t.Fatalf("request to %q", host)
		}
	}
}

// portHold is a registered port this test holds: a listener that counts
// the connections it receives (there must be none: a taken port is never
// contacted, unlike the Codex CLI's GET /cancel).
type portHold struct {
	port  int
	l     net.Listener
	conns atomic.Int32
	done  chan struct{}
}

// holdPort binds port on 127.0.0.1; nil when another program holds it.
func holdPort(port int) *portHold {
	l, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil
	}
	h := &portHold{port: port, l: l, done: make(chan struct{})}
	go func() {
		defer close(h.done)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			h.conns.Add(1)
			c.Close()
		}
	}()
	return h
}

// release closes the hold and checks that nothing connected to it.
func (h *portHold) release(t *testing.T) {
	t.Helper()
	if h == nil {
		return
	}
	h.l.Close()
	<-h.done
	if n := h.conns.Load(); n != 0 {
		t.Errorf("%d connections reached the taken port %d", n, h.port)
	}
}

// portFree reports whether port can be bound right now.
func portFree(port int) bool {
	l, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	l.Close()
	return true
}

// The registered ports: 1455 first, 1457 when it is taken, an explicit
// error when both are; never another port, and a taken port is never
// contacted. The ports are bound for real on 127.0.0.1 (this is the only
// test that does). Another program may hold them: then the phases that
// need this test to hold them are skipped (logged), and an outcome that a
// change of the ports' state from outside explains is logged, not failed.
func TestRegisteredPorts(t *testing.T) {
	newClient := func() *harness {
		return newHarness(t, func(c *Config) { c.CallbackPorts = nil })
	}
	redirectPort := func(authURL string) string {
		u, _ := url.Parse(authURL)
		r, _ := url.Parse(u.Query().Get("redirect_uri"))
		if r.Host != "127.0.0.1:"+r.Port() || r.Path != CallbackPath {
			t.Fatalf("redirect_uri %q", r)
		}
		return r.Port()
	}

	// Both taken: an explicit error, and no third port tried.
	h1, h2 := holdPort(PrimaryPort), holdPort(FallbackPort)
	defer func() { h1.release(t); h2.release(t) }() // whichever this test still holds
	ours := h1 != nil && h2 != nil
	h := newClient()
	st, err := h.c.StartLogin(ctx10(t), LoginOptions{})
	if err == nil {
		h.c.CancelLogin(5 * time.Second)
		if ours {
			t.Fatalf("both ports held by this test, yet the sign-in started on %s", redirectPort(st.AuthURL))
		}
		t.Logf("phase 1: a port another program held was freed meanwhile; the sign-in started (%v)", st.State)
	} else {
		e := wantKind(t, err, KindPortUnavailable)
		if !errors.Is(e, oauthkit.ErrPortUnavailable) || st.State != oauthkit.StateFailed || st.AuthURL != "" {
			t.Fatalf("both taken: %v %v", st, e)
		}
		wantKind(t, st.Err, KindPortUnavailable)
	}
	if !ours {
		t.Logf("phases 2 and 3 skipped: another program holds port %d or %d", PrimaryPort, FallbackPort)
		return
	}

	// 1455 taken (by this test): 1457.
	h2.release(t)
	h2 = nil
	hb := newClient()
	if st, err := hb.c.StartLogin(ctx10(t), LoginOptions{}); err != nil {
		hb.note(err)
		if portFree(FallbackPort) || KindOf(err) != KindPortUnavailable {
			t.Fatalf("fallback: %v", err)
		}
		t.Logf("phase 2: another program took port %d meanwhile (%v)", FallbackPort, err)
	} else {
		if p := redirectPort(st.AuthURL); p != "1457" {
			t.Fatalf("fallback port %s", p)
		}
		hb.c.CancelLogin(5 * time.Second)
	}
	h1.release(t)
	h1 = nil

	// Both free: 1455, and the whole sign-in works on it.
	hc := newClient()
	st, err = hc.c.StartLogin(ctx10(t), LoginOptions{})
	switch {
	case err != nil:
		hc.note(err)
		if portFree(PrimaryPort) || portFree(FallbackPort) || KindOf(err) != KindPortUnavailable {
			t.Fatalf("both free: %v", err)
		}
		t.Logf("phase 3: other programs took both ports meanwhile (%v)", err)
	case redirectPort(st.AuthURL) != "1455":
		hc.c.CancelLogin(5 * time.Second)
		if portFree(PrimaryPort) {
			t.Fatalf("primary port free, yet the sign-in started on %s", redirectPort(st.AuthURL))
		}
		t.Logf("phase 3: another program took port %d meanwhile; the sign-in started on %d", PrimaryPort, FallbackPort)
	default:
		browserGet(t, hc.f.authorize(t, st.AuthURL))
		if st := hc.finish(); st.State != oauthkit.StateDone {
			t.Fatalf("sign-in on 1455 ended %v", st)
		}
	}
}

func TestSignInDenied(t *testing.T) {
	h := newHarness(t)
	authURL := h.start()
	q, _ := url.ParseQuery(strings.SplitN(authURL, "?", 2)[1])
	cb := q.Get("redirect_uri") + "?" + url.Values{"error": {"access_denied"}, "state": {q.Get("state")}}.Encode()
	if code := browserGet(t, cb); code != 400 {
		t.Fatalf("page status %d", code)
	}
	st := h.finish()
	if st.State != oauthkit.StateFailed {
		t.Fatalf("ended %v", st)
	}
	wantKind(t, st.Err, KindDenied)
	if !errors.Is(st.Err, ErrDenied) {
		t.Fatal("errors.Is ErrDenied")
	}
	if n := len(h.f.requests("/oauth/token")); n != 0 {
		t.Fatalf("%d token requests after a denial", n)
	}
	if h.creds.stored(t) != nil {
		t.Fatal("credential stored")
	}
}

// access_denied with missing_codex_entitlement: the workspace turned Codex
// off for the account (not the user declining).
func TestSignInNotEntitled(t *testing.T) {
	h := newHarness(t)
	authURL := h.start()
	q, _ := url.ParseQuery(strings.SplitN(authURL, "?", 2)[1])
	browserGet(t, q.Get("redirect_uri")+"?"+url.Values{
		"error": {"access_denied"}, "error_description": {"missing_codex_entitlement"}, "state": {q.Get("state")},
	}.Encode())
	e := wantKind(t, h.finish().Err, KindNotEntitled)
	if e.Code != CodeNotEntitled || !errors.Is(e, ErrNotEntitled) {
		t.Fatalf("err %v", e)
	}
	if n := len(h.f.requests("/oauth/token")); n != 0 {
		t.Fatalf("%d token requests", n)
	}
}

func TestSignInCallbackErrors(t *testing.T) {
	for _, tc := range []struct {
		code string
		kind Kind
	}{
		{"invalid_client", KindConfig},
		{"unauthorized_client", KindConfig},
		{"server_error", KindProtocol},
		{"<script>", KindProtocol},
	} {
		h := newHarness(t)
		authURL := h.start()
		q, _ := url.ParseQuery(strings.SplitN(authURL, "?", 2)[1])
		browserGet(t, q.Get("redirect_uri")+"?"+url.Values{"error": {tc.code}, "state": {q.Get("state")}}.Encode())
		e := wantKind(t, h.finish().Err, tc.kind)
		if strings.ContainsAny(e.Code, "<>") {
			t.Fatalf("unsafe code %q", e.Code)
		}
	}
}

func TestSignInStateMismatch(t *testing.T) {
	h := newHarness(t)
	authURL := h.start()
	good := h.f.authorize(t, authURL)
	bad := strings.Replace(good, "state=", "state=x", 1)
	// A wrong state is answered and ignored: the sign-in goes on.
	if code := browserGet(t, bad); code != 400 {
		t.Fatalf("page status %d", code)
	}
	if st := h.c.LoginStatus(); st.State != oauthkit.StateWaiting {
		t.Fatalf("one wrong state ended the sign-in: %v", st)
	}
	browserGet(t, good)
	if st := h.finish(); st.State != oauthkit.StateDone {
		t.Fatalf("ended %v", st)
	}

	// Too many wrong states end it.
	h2 := newHarness(t)
	authURL = h2.start()
	bad = strings.Replace(h2.f.authorize(t, authURL), "state=", "state=x", 1)
	for i := 0; i <= 16; i++ {
		browserGet(t, bad)
	}
	wantKind(t, h2.finish().Err, KindStateMismatch)
	if n := len(h2.f.requests("/oauth/token")); n != 0 {
		t.Fatalf("%d token requests", n)
	}
}

// withState is the callback URL cb with its state replaced.
func withState(t *testing.T, cb, state string) string {
	t.Helper()
	u, err := url.Parse(cb)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("state", state)
	u.RawQuery = q.Encode()
	return u.String()
}

// Review R112 S5: the server may append the suffix the Codex CLI strips;
// exactly that suffix is accepted, nothing else.
func TestSignInStateSuffix(t *testing.T) {
	h := newHarness(t)
	authURL := h.start()
	state := u(t, authURL).Query().Get("state")
	good := h.f.authorize(t, authURL)
	for _, bad := range []string{state + ".onboarding_entrypoint=other", state + onboardingStateSuffix + "x", state + ".onboarding_entrypoint"} {
		if code := browserGet(t, withState(t, good, bad)); code != 400 {
			t.Fatalf("%d for a state with another suffix", code)
		}
	}
	if code := browserGet(t, withState(t, good, state+onboardingStateSuffix)); code != 200 {
		t.Fatalf("page status %d", code)
	}
	if st := h.finish(); st.State != oauthkit.StateDone {
		t.Fatalf("ended %v", st)
	}
	if n := strings.Count(h.logs.String(), "without this sign-in's state was ignored"); n != 3 {
		t.Fatalf("%d log lines for 3 ignored callbacks", n)
	}
}

// Every ignored callback is logged without its content, and a sign-in that
// timed out tells how many there were.
func TestSignInTimeoutCountsIgnoredCallbacks(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.LoginTimeout = 400 * time.Millisecond })
	authURL := h.start()
	good := h.f.authorize(t, authURL)
	browserGet(t, withState(t, good, "state_test_stale_tab_1"))
	browserGet(t, withState(t, good, "state_test_stale_tab_2"))
	st := h.finish()
	wantKind(t, st.Err, KindTimeout)
	if n := oauthkit.IgnoredCallbacks(st.Err); n != 2 {
		t.Fatalf("%d ignored callbacks counted", n)
	}
	logs := h.logs.String()
	if strings.Count(logs, "without this sign-in's state was ignored") != 2 || strings.Contains(logs, "stale_tab") {
		t.Fatalf("log %s", logs)
	}
}

func u(t *testing.T, raw string) *url.URL {
	t.Helper()
	p, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSignInDuplicateCallback(t *testing.T) {
	h := newHarness(t)
	authURL := h.start()
	cb := h.f.authorize(t, authURL)
	browserGet(t, cb)
	if st := h.finish(); st.State != oauthkit.StateDone {
		t.Fatalf("ended %v", st)
	}
	// The listener is closed: the same callback again reaches nothing.
	if _, err := (netGetter{}).get(cb); err == nil {
		t.Fatal("a second callback was answered")
	}
	if n := len(h.f.exchanges()); n != 1 {
		t.Fatalf("%d code exchanges", n)
	}
}

func TestSignInTimeoutAndCancel(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		h := newHarness(t, func(c *Config) { c.LoginTimeout = 50 * time.Millisecond })
		h.start()
		st := h.finish()
		wantKind(t, st.Err, KindTimeout)
		if st.State != oauthkit.StateFailed {
			t.Fatalf("state %s", st.State)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		var states []oauthkit.LoginState
		h := newHarness(t, func(c *Config) {
			c.OnLoginChange = func(st LoginStatus) { states = append(states, st.State) }
		})
		h.start()
		st := h.c.CancelLogin(5 * time.Second)
		if st.State != oauthkit.StateCancelled || st.Err != nil {
			t.Fatalf("status %v", st)
		}
		if len(states) != 2 || states[1] != oauthkit.StateCancelled {
			t.Fatalf("states %v", states)
		}
	})
	t.Run("one at a time", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		_, err := h.c.StartLogin(ctx10(t), LoginOptions{})
		wantKind(t, err, KindLoginRunning)
		h.c.CancelLogin(5 * time.Second)
	})
	t.Run("close", func(t *testing.T) {
		h := newHarness(t)
		h.start()
		h.c.Close()
		if st := h.c.LoginStatus(); st.State != oauthkit.StateCancelled {
			t.Fatalf("status %v", st)
		}
		_, err := h.c.StartLogin(ctx10(t), LoginOptions{})
		wantKind(t, err, KindCancelled)
	})
}

// With injected ports (tests only): a taken port is an error, a fallback is
// used in order.
func TestSignInPortBusy(t *testing.T) {
	busy, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	port := busy.Addr().(*net.TCPAddr).Port
	h := newHarness(t, func(c *Config) { c.CallbackPorts = []int{port} })
	st, err := h.c.StartLogin(ctx10(t), LoginOptions{})
	wantKind(t, err, KindPortUnavailable)
	if st.State != oauthkit.StateFailed {
		t.Fatalf("status %v", st)
	}

	h2 := newHarness(t, func(c *Config) { c.CallbackPorts = []int{port, 0} })
	authURL := h2.start()
	q, _ := url.ParseQuery(strings.SplitN(authURL, "?", 2)[1])
	r, _ := url.Parse(q.Get("redirect_uri"))
	if r.Port() == "" || r.Port() == strconv.Itoa(port) {
		t.Fatalf("redirect_uri %q", q.Get("redirect_uri"))
	}
	h2.c.CancelLogin(5 * time.Second)
}

func TestSignInSaveFailure(t *testing.T) {
	h := newHarness(t)
	h.creds.failSave = errors.New("database is locked")
	st := h.login()
	e := wantKind(t, st.Err, KindStorage)
	if !strings.Contains(e.Error(), "database is locked") {
		t.Fatalf("store error lost: %v", e)
	}
	if r := h.f.revokedTokens(); len(r) != 1 {
		t.Fatalf("unsaved refresh token not revoked: %d", len(r))
	}
	if _, err := h.c.AccessToken(ctx10(t)); KindOf(err) != KindNotSignedIn {
		t.Fatalf("AccessToken err %v", err)
	}
}

func TestSignInTokenAnswerProblems(t *testing.T) {
	cases := []struct {
		name string
		mod  func(f *fakeAuth)
		kind Kind
		code string
	}{
		{"no refresh token", func(f *fakeAuth) { f.noRefresh = true }, KindProtocol, "incomplete_tokens"},
		{"5xx", func(f *fakeAuth) { f.tokenReplies = []reply{{status: 503}} }, KindTemporary, "server_error"},
		{"invalid_grant", func(f *fakeAuth) { f.tokenReplies = []reply{{status: 400, body: `{"error":"invalid_grant"}`}} }, KindProtocol, "invalid_grant"},
		{"401 without code", func(f *fakeAuth) { f.tokenReplies = []reply{{status: 401}} }, KindProtocol, "unexpected_status"},
		{"invalid_client", func(f *fakeAuth) { f.tokenReplies = []reply{{status: 401, body: `{"error":"invalid_client"}`}} }, KindConfig, "invalid_client"},
		{"not json", func(f *fakeAuth) { f.tokenReplies = []reply{{status: 200, body: `<html>`}} }, KindProtocol, "not_json"},
		{"connection lost", func(f *fakeAuth) { f.tokenReplies = []reply{{status: -1}} }, KindTemporary, "network"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.f.set(tc.mod)
			e := wantKind(t, h.login().Err, tc.kind)
			if e.Code != tc.code {
				t.Fatalf("code %q, want %q", e.Code, tc.code)
			}
			if h.creds.stored(t) != nil {
				t.Fatal("credential stored")
			}
			// the code is sent once, never again
			if n := len(h.f.exchanges()); n != 1 {
				t.Fatalf("%d code exchanges", n)
			}
		})
	}
}

// The ID token is decoded (not verified, as the Codex CLI does); without a
// usable account id the requests cannot be made, so the sign-in fails and
// the unused refresh token is revoked.
func TestSignInIDTokenProblems(t *testing.T) {
	cases := []struct {
		name string
		mod  func(claims map[string]any) string
		code string
	}{
		{"not a JWT", func(map[string]any) string { return "not.a-jwt" }, "malformed"},
		{"payload not JSON", func(map[string]any) string {
			return b64([]byte(`{}`)) + "." + b64([]byte("nope")) + "." + b64([]byte("s"))
		}, "malformed"},
		{"no account id", func(c map[string]any) string { delete(c[claimAuth].(map[string]any), "chatgpt_account_id"); return "" }, "no_account_id"},
		{"no auth claims", func(c map[string]any) string { delete(c, claimAuth); return "" }, "no_account_id"},
		{"account id not a string", func(c map[string]any) string { c[claimAuth].(map[string]any)["chatgpt_account_id"] = 42; return "" }, "no_account_id"},
		{"account id with a space", func(c map[string]any) string {
			c[claimAuth].(map[string]any)["chatgpt_account_id"] = "acct test"
			return ""
		}, "bad_account_id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.f.set(func(f *fakeAuth) { f.mutateID = tc.mod })
			e := wantKind(t, h.login().Err, KindIDToken)
			if e.Code != tc.code {
				t.Fatalf("code %q", e.Code)
			}
			if h.creds.stored(t) != nil {
				t.Fatal("credential stored")
			}
			if r := h.f.revokedTokens(); len(r) != 1 || !strings.HasPrefix(r[0], "tok_test_refresh_") {
				t.Fatalf("revoked %d", len(r))
			}
		})
	}
}

// A FedRAMP account's requests go to another host than chatgpt.com: it
// cannot sign in here.
func TestSignInFedRAMP(t *testing.T) {
	for _, v := range []any{true, "true", "TRUE"} {
		h := newHarness(t)
		h.f.set(func(f *fakeAuth) { f.fedramp = v })
		e := wantKind(t, h.login().Err, KindNotEntitled)
		if e.Code != CodeFedRAMP {
			t.Fatalf("code %q", e.Code)
		}
		if h.creds.stored(t) != nil || len(h.f.revokedTokens()) != 1 {
			t.Fatal("stored, or the unused refresh token not revoked")
		}
	}
	h := newHarness(t)
	h.f.set(func(f *fakeAuth) { f.fedramp = false })
	h.mustLogin()
}

// Same account again: the credential is replaced, the previous refresh
// token is not revoked.
func TestSecondSignInReplacesCredential(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	first := h.creds.stored(t).RefreshToken
	h.mustLogin()
	if s := h.creds.stored(t); s.RefreshToken == first {
		t.Fatal("credential not replaced")
	}
	if r := h.f.revokedTokens(); len(r) != 0 {
		t.Fatalf("revoked %d tokens on a same-account sign-in", len(r))
	}
	if tok, err := h.c.AccessToken(ctx10(t)); err != nil || tok == "" {
		t.Fatal(err)
	}
}

// The User-Agent is LectureFlow's own on every request; New refuses one
// that says "codex".
func TestUserAgentIsLectureFlows(t *testing.T) {
	for _, ua := range []string{"codex_cli_rs/0.166.0", "LectureFlow (Codex)", "LectureFlow\n", strings.Repeat("x", 300)} {
		if _, err := New(Config{Credentials: &memCreds{}, UserAgent: ua}); err == nil {
			t.Fatalf("User-Agent %q accepted", ua)
		}
	}
	h := newHarness(t)
	h.mustLogin()
	h.clock.Advance(2 * time.Hour)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.c.Logout(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	h.f.mu.Lock()
	reqs := append([]recorded(nil), h.f.reqs...)
	h.f.mu.Unlock()
	if len(reqs) != 3 {
		t.Fatalf("%d requests", len(reqs))
	}
	for _, r := range reqs {
		if ua := r.header.Get("User-Agent"); ua != "LectureFlow" {
			t.Fatalf("%s: User-Agent %q", r.path, ua)
		}
		for k := range r.header {
			if strings.Contains(strings.ToLower(k), "attestation") || strings.Contains(strings.ToLower(k), "luna") || strings.EqualFold(k, "Cookie") {
				t.Fatalf("%s: header %s", r.path, k)
			}
		}
	}
}
