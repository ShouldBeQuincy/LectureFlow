// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

// oai-step5 W6a: the official subscription track ("Use your ChatGPT plan")
// end to end through the real application: buildApp's wiring of the
// sign-in manager, the LLM client's Responses wire and the scheduler, the
// real glossary_seed stage and the HTTP API. Only fakes are reached: a
// fake authorization server for auth.openai.com (injected through
// AppOptions.SubAuth) and llmtest's Responses server for api.openai.com
// (in process, never dialled). Every other host is refused and recorded.
// All values are obvious fakes (tok_test_…, oaiapp_test_…).

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/api"
	"lectureflow/internal/chatgptauth"
	"lectureflow/internal/config"
	"lectureflow/internal/llm"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/oauthkit"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
	"lectureflow/internal/tariff"
)

const (
	e2eAuthHost      = "auth.openai.com"
	e2eResponsesHost = "api.openai.com"
	e2eIssued        = "oaiapp_test_client_e2e_0001"
	e2eSub           = "sub_test_e2e_user_0001"
	e2eEmail         = "e2e_user_test@example.invalid"
	e2eKID           = "test-e2e-key-1"
	e2eModel         = "gpt-6.1-sol" // in the public price table (openai)
	e2eSeedAnswer    = `{"terms":[{"en":"cache line","zh":"缓存行"},{"en":"write-back","zh":"写回"}]}`
	e2ePlanLimitBody = `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"llmtest: plan used up"}}`
)

// ---- the fake authorization server ----

type e2eGrant struct{ clientID, challenge, redirect, nonce string }

// e2eAuth is a minimal auth.openai.com: discovery, keys, the token endpoint
// (code exchange, refresh with rotation) and revocation.
type e2eAuth struct {
	t   *testing.T
	srv *httptest.Server
	key *rsa.PrivateKey

	mu          sync.Mutex
	n           int
	codes       map[string]e2eGrant
	live        map[string]string // live refresh token → client id
	handed      []string          // every code and token handed out
	authParams  []url.Values
	refreshes   int
	failRefresh string // refreshes answer 400 with this error code
}

func newE2EAuth(t *testing.T) *e2eAuth {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &e2eAuth{t: t, key: k, codes: map[string]e2eGrant{}, live: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", f.discovery)
	mux.HandleFunc("/.well-known/jwks.json", f.jwks)
	mux.HandleFunc("/api/accounts/oauth/token", f.token)
	mux.HandleFunc("/oauth/revoke", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		delete(f.live, r.PostForm.Get("token"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func e2eWriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func e2eB64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (f *e2eAuth) next(prefix string) string {
	f.n++
	v := fmt.Sprintf("%s_%04d", prefix, f.n)
	f.handed = append(f.handed, v)
	return v
}

func (f *e2eAuth) discovery(w http.ResponseWriter, _ *http.Request) {
	base := "https://" + e2eAuthHost
	e2eWriteJSON(w, http.StatusOK, map[string]any{
		"issuer": base, "token_endpoint": base + "/api/accounts/oauth/token",
		"jwks_uri": base + "/.well-known/jwks.json", "revocation_endpoint": base + "/oauth/revoke",
	})
}

func (f *e2eAuth) jwks(w http.ResponseWriter, _ *http.Request) {
	pub := f.key.PublicKey
	e2eWriteJSON(w, http.StatusOK, map[string]any{"keys": []map[string]any{
		{"kty": "RSA", "kid": e2eKID, "use": "sig", "alg": "RS256", "n": e2eB64(pub.N.Bytes()), "e": e2eB64(big.NewInt(int64(pub.E)).Bytes())},
	}})
}

func (f *e2eAuth) idToken(clientID, nonce string) string {
	hdr, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": e2eKID, "typ": "JWT"})
	now := time.Now()
	cl, _ := json.Marshal(map[string]any{"iss": "https://" + e2eAuthHost, "aud": clientID, "sub": e2eSub, "email": e2eEmail,
		"exp": now.Add(time.Hour).Unix(), "iat": now.Unix(), "nonce": nonce})
	input := e2eB64(hdr) + "." + e2eB64(cl)
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	tok := input + "." + e2eB64(sig)
	f.handed = append(f.handed, tok)
	return tok
}

func (f *e2eAuth) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	form := r.PostForm
	f.mu.Lock()
	defer f.mu.Unlock()
	switch form.Get("grant_type") {
	case "authorization_code":
		g, ok := f.codes[form.Get("code")]
		delete(f.codes, form.Get("code"))
		switch {
		case !ok:
			e2eWriteJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
			return
		case form.Get("client_id") != g.clientID:
			e2eWriteJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid_client"})
			return
		case oauthkit.ChallengeS256(form.Get("code_verifier")) != g.challenge || form.Get("redirect_uri") != g.redirect:
			e2eWriteJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
			return
		}
		f.handed = append(f.handed, form.Get("code_verifier"))
		rt := f.next("tok_test_e2e_refresh")
		f.live[rt] = g.clientID
		e2eWriteJSON(w, http.StatusOK, map[string]any{"token_type": "Bearer", "expires_in": 3600,
			"access_token": f.next("tok_test_e2e_access"), "refresh_token": rt,
			"id_token": f.idToken(g.clientID, g.nonce), "scope": chatgptauth.Scope})
	case "refresh_token":
		f.refreshes++
		if f.failRefresh != "" {
			e2eWriteJSON(w, http.StatusBadRequest, map[string]any{"error": f.failRefresh})
			return
		}
		old := form.Get("refresh_token")
		cid, ok := f.live[old]
		if !ok {
			e2eWriteJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
			return
		}
		delete(f.live, old)
		rt := f.next("tok_test_e2e_refresh")
		f.live[rt] = cid
		e2eWriteJSON(w, http.StatusOK, map[string]any{"token_type": "Bearer", "expires_in": 3600,
			"access_token": f.next("tok_test_e2e_access"), "refresh_token": rt})
	default:
		e2eWriteJSON(w, http.StatusBadRequest, map[string]any{"error": "unsupported_grant_type"})
	}
}

// authorize plays the authorization page: the callback URL the browser is
// sent to (a first sign-in gets the issued client id in the callback).
func (f *e2eAuth) authorize(t *testing.T, authURL string) string {
	t.Helper()
	u, err := url.Parse(authURL)
	if err != nil || u.Host != e2eAuthHost {
		t.Fatalf("authorization URL host: %v", err)
	}
	q := u.Query()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.authParams = append(f.authParams, q)
	clientID := q.Get("client_id")
	cb := url.Values{"state": {q.Get("state")}, "scope": {chatgptauth.Scope}}
	if clientID == chatgptauth.DynamicClientID {
		clientID = e2eIssued
		cb.Set("client_id", e2eIssued)
	}
	code := f.next("code_test_e2e")
	f.codes[code] = e2eGrant{clientID: clientID, challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri"), nonce: q.Get("nonce")}
	cb.Set("code", code)
	return q.Get("redirect_uri") + "?" + cb.Encode()
}

func (f *e2eAuth) set(fn func(f *e2eAuth)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

func (f *e2eAuth) refreshCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refreshes
}

// accessTokens are the access tokens handed out so far.
func (f *e2eAuth) accessTokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, h := range f.handed {
		if strings.HasPrefix(h, "tok_test_e2e_access") {
			out = append(out, h)
		}
	}
	return out
}

// secrets are the values that must never reach a log line or a log file.
func (f *e2eAuth) secrets() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]string{e2eIssued, e2eSub, e2eEmail}, f.handed...)
	for _, h := range f.handed {
		out = append(out, strings.Split(h, ".")...) // an ID token's parts too
	}
	for _, q := range f.authParams {
		out = append(out, q.Get("state"), q.Get("nonce"), q.Get("code_challenge"), q.Get("ext_agent_host_id"))
	}
	var keep []string
	for _, s := range out {
		if len(s) >= 8 {
			keep = append(keep, s)
		}
	}
	return keep
}

// e2eHostGuard sends one host to one round tripper and refuses (and
// records) every other: these tests never reach a network.
type e2eHostGuard struct {
	routes map[string]http.RoundTripper // lower-case host → round tripper
	mu     sync.Mutex
	others []string
}

func (g *e2eHostGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt, ok := g.routes[strings.ToLower(req.URL.Hostname())]; ok {
		return rt.RoundTrip(req)
	}
	if req.Body != nil {
		req.Body.Close()
	}
	g.mu.Lock()
	g.others = append(g.others, req.URL.Host)
	g.mu.Unlock()
	return nil, errors.New("test: no network")
}

func (g *e2eHostGuard) refused() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.others)
}

// e2eMapTo rewrites a request onto the fake server at target.
type e2eMapTo struct {
	target *url.URL
	base   http.RoundTripper
}

func (m e2eMapTo) RoundTrip(req *http.Request) (*http.Response, error) {
	r2 := req.Clone(req.Context())
	r2.URL.Scheme, r2.URL.Host, r2.Host = m.target.Scheme, m.target.Host, m.target.Host
	return m.base.RoundTrip(r2)
}

// ---- the application ----

type subE2E struct {
	*e2e
	ctx      context.Context
	auth     *e2eAuth
	resp     *llmtest.ResponsesServer
	llmGuard *e2eHostGuard
	auGuard  *e2eHostGuard
	logs     *syncBuf
	signedIn chan string
}

func newSubE2E(t *testing.T) *subE2E {
	t.Helper()
	logs := &syncBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	fake := llmtest.New(t)
	return startSubE2E(t, t.TempDir(), fake, llmtest.NewResponses(t), newE2EAuth(t), logs)
}

// restart stops s's app and starts another on the same data directory and
// the same fakes (a restart of LectureFlow).
func (s *subE2E) restart() *subE2E {
	s.t.Helper()
	s.app.Close()
	return startSubE2E(s.t, s.dir, s.fake, s.resp, s.auth, s.logs)
}

func startSubE2E(t *testing.T, dir string, fake *llmtest.Server, resp *llmtest.ResponsesServer, auth *e2eAuth, logs *syncBuf) *subE2E {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "data")
	fakeASR, err := filepath.Abs(filepath.Join("..", "..", "testdata", "fake_asr.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ASR.FakeResult = fakeASR // test mode: no power request, no power reading
	cfg.LogLevel = "debug"       // the LLM debug log is written too (and checked for secrets)
	fake.Configure(cfg)          // the API-key providers of the config: the loopback fake

	llmTarget, _ := url.Parse(fake.URL)
	llmGuard := &e2eHostGuard{routes: map[string]http.RoundTripper{
		e2eResponsesHost:                      resp.Transport(),
		strings.ToLower(llmTarget.Hostname()): &http.Transport{Proxy: nil},
	}}
	authTarget, _ := url.Parse(auth.srv.URL)
	auGuard := &e2eHostGuard{routes: map[string]http.RoundTripper{
		e2eAuthHost: e2eMapTo{target: authTarget, base: &http.Transport{Proxy: nil}},
	}}
	signedIn := make(chan string, 16)

	ctx, cancel := context.WithCancel(context.Background())
	app, err := buildApp(ctx, cfg, AppOptions{
		HTTPClient: &http.Client{Transport: llmGuard},
		Sched: func(o *sched.Options) {
			o.GPUQuery = func(context.Context) (sched.GPUMem, error) {
				return sched.GPUMem{FreeMB: 20000, TotalMB: 24000, UsedMB: 1000}, nil
			}
			o.ScanInterval = 10 * time.Millisecond
			o.ProgressMinInterval = 10 * time.Millisecond
			o.IncrementalDebounce = 50 * time.Millisecond
			o.FilenameRuleDebounce = time.Hour
		},
		SubAuth: func(o *subauth.Options) {
			resume := o.OnSignedIn
			if resume == nil {
				t.Error("the sign-in manager's OnSignedIn is not wired to the scheduler")
			}
			o.OnSignedIn = func(id string) {
				select {
				case signedIn <- id:
				default:
				}
				if resume != nil {
					resume(id) // the app's own wiring (Scheduler.ResumeProvider)
				}
			}
			o.ChatGPT = func(_ string, c *chatgptauth.Config) {
				c.Transport = auGuard
				c.Sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
				c.LoginTimeout = 30 * time.Second
			}
		},
	})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := app.Start(ctx); err != nil {
		cancel()
		app.Close()
		t.Fatal(err)
	}
	srv := httptest.NewServer(app.Server.Handler())
	t.Cleanup(func() {
		app.Hub.Close()
		srv.Close()
		cancel()
		app.Close()
	})
	return &subE2E{
		e2e: &e2e{t: t, app: app, srv: srv, fake: fake, cfg: cfg, dir: dir},
		ctx: ctx, auth: auth, resp: resp, llmGuard: llmGuard, auGuard: auGuard, logs: logs, signedIn: signedIn,
	}
}

// signIn runs a whole sign-in of the provider through the fake
// authorization page and waits for its end.
func (s *subE2E) signIn(providerID string) {
	s.t.Helper()
	st, err := s.app.Subs.StartLogin(s.ctx, providerID, oauthkit.PageText{})
	if err != nil || st.State != subauth.LoginWaiting || st.AuthURL == "" {
		s.t.Fatalf("StartLogin: %v %v", st, err)
	}
	cb := s.auth.authorize(s.t, st.AuthURL)
	cl := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 10 * time.Second}
	r, err := cl.Get(cb) // the browser following the redirect to the loopback listener
	if err != nil {
		s.t.Fatalf("browser: %v", err)
	}
	_, _ = io.Copy(io.Discard, r.Body)
	r.Body.Close()
	deadline := time.Now().Add(20 * time.Second)
	for {
		st := s.app.Subs.LoginStatus(providerID)
		if !st.Active() {
			if st.State != subauth.LoginDone {
				s.t.Fatalf("the sign-in ended %v", st)
			}
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("the sign-in did not end: %v", st)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// course creates a course and uploads its syllabus: its glossary_seed job
// starts.
func (s *subE2E) course(name string) string {
	s.t.Helper()
	var c api.Course
	s.postJSON("/api/courses", map[string]string{"name": name}, &c)
	s.upload("/api/courses/"+c.ID+"/syllabus", nil, "syllabus.md",
		[]byte("# "+name+"\nCaches: cache line, write-back, LRU replacement, set associative caches.\n"), nil)
	return c.ID
}

// seed is the course's glossary_seed stage as the API shows it.
func (s *subE2E) seed(courseID string) api.StageView {
	s.t.Helper()
	var c api.Course
	s.do(http.MethodGet, "/api/courses/"+courseID, nil, "", &c)
	for _, st := range c.Stages {
		if st.Stage == model.StageGlossarySeed {
			return st
		}
	}
	return api.StageView{}
}

// waitSeed waits until the course's glossary_seed satisfies cond.
func (s *subE2E) waitSeed(courseID, what string, cond func(api.StageView) bool) api.StageView {
	s.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		st := s.seed(courseID)
		if cond(st) {
			return st
		}
		if st.Status == model.StatusFailed {
			s.t.Fatalf("%s: glossary_seed failed: %v %+v", what, deref(st.Error), st.ErrorInfo)
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("timed out: %s; glossary_seed %s waiting_for %q error %v", what, st.Status, deref(st.WaitingFor), deref(st.Error))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func seedDone(st api.StageView) bool { return st.Status == model.StatusDone }

// waitingFor reports a queued stage that waits for reason (or reason:…).
func waitingFor(reason string) func(api.StageView) bool {
	return func(st api.StageView) bool {
		return st.Status == model.StatusQueued && st.WaitingFor != nil &&
			(*st.WaitingFor == reason || strings.HasPrefix(*st.WaitingFor, reason+":"))
	}
}

// posts is the number of requests the fake Responses endpoint got.
func (s *subE2E) posts() int {
	n := 0
	for _, h := range s.resp.Hits() {
		if h.Method == http.MethodPost {
			n++
		}
	}
	return n
}

// usageRow is today's usage_daily row of the provider.
func (s *subE2E) usageRow(providerID string) model.UsageDaily {
	s.t.Helper()
	day := time.Now().Format("2006-01-02")
	rows, err := s.app.Store.ListUsageDaily(s.ctx, day)
	if err != nil {
		s.t.Fatal(err)
	}
	for _, r := range rows {
		if r.ProviderID == providerID && r.Day == day {
			return r
		}
	}
	return model.UsageDaily{}
}

// stays checks for a while that n stays what it is (no request is sent
// while the provider waits).
func (s *subE2E) staysAt(what string, want int) {
	s.t.Helper()
	for i := 0; i < 30; i++ { // ~30 scans at the test interval
		if got := s.posts(); got != want {
			s.t.Fatalf("%s: %d requests to the Responses endpoint, want %d", what, got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestSubscriptionPlanEndToEnd: a chatgpt_plan provider signs in and runs a
// real LLM stage; its usage is recorded outside the daily budget; a used-up
// plan makes the provider's jobs wait (one request, not one per job) until
// ResumeProvider; a rejected refresh token makes them wait for a new
// sign-in, after which they go on by themselves; an answer without usage is
// counted as such.
func TestSubscriptionPlanEndToEnd(t *testing.T) {
	s := newSubE2E(t)
	ctx := s.ctx
	set := s.app.Settings
	pool := s.app.Sched.Pool()

	// -- a chatgpt_plan provider (no base_url, no key) --
	name, typ := "ChatGPT plan (e2e)", model.ProviderChatGPTPlan
	plan, err := set.CreateProvider(ctx, settings.ProviderInput{Name: &name, Type: &typ})
	if err != nil {
		t.Fatal(err)
	}
	if a, err := s.app.Subs.Account(ctx, plan.ID); err != nil || a.State != subauth.AuthNone {
		t.Fatalf("before the sign-in: %v %v", a, err)
	}

	// -- the daily budget is used up by an API-key provider: a subscription
	// request must not be held by it (nor move it) --
	var keyed model.Provider
	for _, p := range set.Providers() {
		if p.Caps().Auth == model.AuthAPIKey && p.Caps().DailyBudget {
			keyed = p
			break
		}
	}
	if keyed.ID == "" {
		t.Fatal("precondition: no API-key provider in the test configuration")
	}
	if !settings.HasAnyPrice(keyed) {
		pin, pch, pout := 1.0, 0.1, 2.0
		if keyed, err = set.UpdateProvider(ctx, keyed.ID, settings.ProviderInput{PriceInput: &pin, PriceCacheHit: &pch, PriceOutput: &pout}); err != nil {
			t.Fatal(err)
		}
	}
	day := time.Now().Format("2006-01-02")
	if err := s.app.Store.AddUsageDaily(ctx, model.UsageDaily{ProviderID: keyed.ID, Day: day, Requests: 1,
		PromptTokens: 1000, CompletionTokens: 1000, EstimatedCost: 5}); err != nil {
		t.Fatal(err)
	}
	if err := set.UpdateGeneral(ctx, func(g *model.GeneralSettings) error { g.DailyBudget = 0.01; return nil }); err != nil {
		t.Fatal(err)
	}
	if !pool.BudgetExceeded(ctx) {
		t.Fatal("precondition: the daily budget is not used up")
	}

	// -- sign in --
	s.signIn(plan.ID)
	select {
	case id := <-s.signedIn:
		if id != plan.ID {
			t.Fatalf("OnSignedIn %q", id)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no OnSignedIn after the sign-in")
	}
	acc, err := s.app.Subs.Account(ctx, plan.ID)
	if err != nil || acc.State != subauth.AuthSignedIn || acc.Label != e2eEmail || !acc.PlanUsage {
		t.Fatalf("account after the sign-in: %v %v", acc, err)
	}
	if err := set.SetRole(ctx, model.RoleGlossary, plan.ID, e2eModel, model.RoleParams{}); err != nil {
		t.Fatal(err)
	}

	// -- scenario 1: one LLM stage on the plan --
	s.resp.SetDefault(llmtest.ResponsesAnswer{Text: e2eSeedAnswer, OmitContentType: true})
	c1 := s.course("Plan course 1")
	s.waitSeed(c1, "the first stage on the plan", seedDone)
	hits := s.resp.Hits()
	if len(hits) != 1 {
		t.Fatalf("%d requests to the Responses endpoint, want 1", len(hits))
	}
	tokens := s.auth.accessTokens()
	for _, h := range hits {
		keys := make([]string, 0, len(h.Header))
		for k := range h.Header {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if h.Method != http.MethodPost || !strings.EqualFold(h.Host, e2eResponsesHost) || h.Path != "/v1/responses" ||
			!slices.Equal(keys, []string{"Authorization", "Content-Type"}) {
			t.Fatalf("request %s %s%s with headers %v", h.Method, h.Host, h.Path, keys)
		}
		auth := strings.TrimPrefix(h.Header.Get("Authorization"), "Bearer ")
		if !slices.Contains(tokens, auth) {
			t.Fatal("the request did not carry an access token of the sign-in")
		}
		var body map[string]any
		if err := json.Unmarshal(h.Body, &body); err != nil || body["model"] != e2eModel {
			t.Fatalf("request body: %v (model %v)", err, body["model"])
		}
	}
	u := s.usageRow(plan.ID)
	du := llmtest.DefaultResponsesUsage
	wantCost, cur, ok := tariff.EquivCost(model.FamilyOpenAI, e2eModel, tariff.Tokens{Prompt: du.Input, CacheHit: du.Cached, Completion: du.Output})
	if !ok {
		t.Fatalf("precondition: %s is not in the public price table", e2eModel)
	}
	if u.Requests != 1 || u.PromptTokens != du.Input || u.CacheHitTokens != du.Cached || u.CompletionTokens != du.Output ||
		u.EstimatedCost != 0 || u.EquivCost == nil || math.Abs(*u.EquivCost-wantCost) > 1e-12 || u.EquivCurrency != cur ||
		u.UsageMissingRequests != 0 || u.EquivUnpricedRequests != 0 {
		t.Fatalf("usage_daily of the plan: %+v (equiv %v), want %d/%d/%d tokens and equiv %v %s", u, deref64(u.EquivCost),
			du.Input, du.Cached, du.Output, wantCost, cur)
	}
	if j, err := s.app.Store.GetCurrentJob(ctx, model.ScopeCourse, c1, model.StageGlossarySeed); err != nil ||
		j.Stats.Requests != 1 || j.Stats.PromptTokens != du.Input || j.Stats.CompletionTokens != du.Output ||
		j.Stats.CacheHitTokens != du.Cached || j.Stats.EstimatedCost != 0 {
		t.Fatalf("job stats %+v %v", j.Stats, err)
	}
	today, err := pool.UsageToday(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if today.EstimatedCost == nil || *today.EstimatedCost != 5 || today.Unpriced != 0 || pool.BudgetUnpriced(ctx) != 0 || !pool.BudgetExceeded(ctx) {
		t.Fatalf("the daily budget moved: %+v (cost %v)", today, deref64(today.EstimatedCost))
	}

	// -- scenario 2: the plan is used up --
	s.resp.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: http.StatusTooManyRequests, Body: e2ePlanLimitBody})
	c2 := s.course("Plan course 2")
	st := s.waitSeed(c2, "the plan limit wait", waitingFor(model.WaitPlanLimit))
	if s.posts() != 2 {
		t.Fatalf("%d requests after the plan limit, want 2", s.posts())
	}
	if st.ErrorInfo == nil || st.ErrorInfo.Code != llm.CodeSubPlanLimit {
		t.Fatalf("the waiting stage's error: %v %+v", deref(st.Error), st.ErrorInfo)
	}
	if w, ok := s.app.Sched.ProviderWaits()[plan.ID]; !ok || w.Reason != model.WaitPlanLimit || !w.Until.IsZero() {
		t.Fatalf("provider waits: %+v", s.app.Sched.ProviderWaits())
	}
	c3, c4 := s.course("Plan course 3"), s.course("Plan course 4")
	s.waitSeed(c3, "course 3 waits for the plan", waitingFor(model.WaitPlanLimit))
	s.waitSeed(c4, "course 4 waits for the plan", waitingFor(model.WaitPlanLimit))
	s.staysAt("while the plan is used up", 2)
	if u := s.usageRow(plan.ID); u.Requests != 1 {
		t.Fatalf("the plan limit answer was recorded as a request: %+v", u)
	}
	// "现在重试" too early: one job tries (one request), the others wait again
	s.app.Sched.ResumeProvider(plan.ID)
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, held := s.app.Sched.ProviderWaits()[plan.ID]
		if held && s.posts() == 3 {
			break
		}
		if time.Now().After(deadline) || s.posts() > 3 {
			t.Fatalf("after an early resume: %d requests, waits %+v", s.posts(), s.app.Sched.ProviderWaits())
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, c := range []string{c2, c3, c4} {
		s.waitSeed(c, "waiting again after the early resume", waitingFor(model.WaitPlanLimit))
	}
	s.staysAt("after the early resume", 3)

	s.resp.SetDefault(llmtest.ResponsesAnswer{Text: e2eSeedAnswer})
	s.app.Sched.ResumeProvider(plan.ID)
	for _, c := range []string{c2, c3, c4} {
		s.waitSeed(c, "after ResumeProvider", seedDone)
	}
	if s.posts() != 6 {
		t.Fatalf("%d requests after the resume, want 6", s.posts())
	}
	if w := s.app.Sched.ProviderWaits(); len(w) != 0 {
		t.Fatalf("still waiting: %+v", w)
	}
	if u := s.usageRow(plan.ID); u.Requests != 4 || u.PromptTokens != 4*du.Input {
		t.Fatalf("usage after the resume: %+v", u)
	}

	// -- scenario 2b: used up, with the reset time the service gave --
	resets := time.Now().Add(2 * time.Hour).Truncate(time.Second).UTC()
	s.resp.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: http.StatusTooManyRequests,
		Body: fmt.Sprintf(`{"error":{"code":"subscription_sharing_usage_limit_exceeded","resets_at":%d}}`, resets.Unix())})
	c2b := s.course("Plan course 2b")
	st = s.waitSeed(c2b, "the plan limit wait with a reset time", waitingFor(model.WaitPlanLimit))
	if st.WaitingFor == nil || *st.WaitingFor != model.WaitPlanLimitUntil(resets) {
		t.Fatalf("waiting_for %v, want %s", st.WaitingFor, model.WaitPlanLimitUntil(resets))
	}
	if w, ok := s.app.Sched.ProviderWaits()[plan.ID]; !ok || w.Reason != model.WaitPlanLimit || !w.Until.Equal(resets) {
		t.Fatalf("provider waits: %+v", s.app.Sched.ProviderWaits())
	}
	if s.posts() != 7 {
		t.Fatalf("%d requests, want 7", s.posts())
	}
	s.resp.SetDefault(llmtest.ResponsesAnswer{Text: e2eSeedAnswer})
	s.app.Sched.ResumeProvider(plan.ID) // before the reset time: the user's "try now"
	s.waitSeed(c2b, "after ResumeProvider", seedDone)
	if s.posts() != 8 || len(s.app.Sched.ProviderWaits()) != 0 {
		t.Fatalf("%d requests, waits %+v", s.posts(), s.app.Sched.ProviderWaits())
	}
	requests := int64(5) // answered requests recorded so far

	// -- scenario 3: the refresh token is rejected --
	for len(s.signedIn) > 0 {
		<-s.signedIn
	}
	s.auth.set(func(f *e2eAuth) { f.failRefresh = "invalid_grant" })
	s.resp.RequireAuth("Bearer tok_test_e2e_not_any_token") // every access token is refused: 401
	refreshes := s.auth.refreshCount()
	base := s.posts()
	c5 := s.course("Plan course 5")
	st = s.waitSeed(c5, "the sign-in wait", waitingFor(model.WaitProviderAuth))
	if s.posts() != base+1 || s.auth.refreshCount() != refreshes+1 {
		t.Fatalf("%d requests, %d refreshes after the rejection", s.posts()-base, s.auth.refreshCount()-refreshes)
	}
	if st.ErrorInfo == nil || st.ErrorInfo.Code != llm.CodeSubSignInNeeded {
		t.Fatalf("the waiting stage's error: %v %+v", deref(st.Error), st.ErrorInfo)
	}
	if w, ok := s.app.Sched.ProviderWaits()[plan.ID]; !ok || w.Reason != model.WaitProviderAuth {
		t.Fatalf("provider waits: %+v", s.app.Sched.ProviderWaits())
	}
	if a, _ := s.app.Subs.Account(ctx, plan.ID); a.State != subauth.AuthExpired {
		t.Fatalf("account after the rejected refresh token: %v", a)
	}
	c6 := s.course("Plan course 6")
	s.waitSeed(c6, "course 6 waits for the sign-in", waitingFor(model.WaitProviderAuth))
	s.staysAt("while the sign-in is needed", base+1)

	// a new sign-in: the jobs go on by themselves (OnSignedIn → ResumeProvider)
	s.auth.set(func(f *e2eAuth) { f.failRefresh = "" })
	s.resp.RequireAuth("")
	s.signIn(plan.ID)
	select {
	case id := <-s.signedIn:
		if id != plan.ID {
			t.Fatalf("OnSignedIn %q", id)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no OnSignedIn after the new sign-in")
	}
	for _, c := range []string{c5, c6} {
		s.waitSeed(c, "after the new sign-in", seedDone)
	}
	if s.posts() != base+3 {
		t.Fatalf("%d requests after the new sign-in, want %d", s.posts(), base+3)
	}
	requests += 2
	if u := s.usageRow(plan.ID); u.Requests != requests {
		t.Fatalf("usage after the new sign-in: %+v, want %d requests", u, requests)
	}

	// -- scenario 4: an answer without usage --
	s.resp.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesNoUsage, Text: e2eSeedAnswer})
	c7 := s.course("Plan course 7")
	s.waitSeed(c7, "the answer without usage", seedDone)
	u = s.usageRow(plan.ID)
	if u.Requests != requests+1 || u.UsageMissingRequests != 1 || u.PromptTokens != requests*du.Input ||
		u.CompletionTokens != requests*du.Output || u.EquivUnpricedRequests != 0 || u.EstimatedCost != 0 {
		t.Fatalf("usage after an answer without usage: %+v", u)
	}
	if j, err := s.app.Store.GetCurrentJob(ctx, model.ScopeCourse, c7, model.StageGlossarySeed); err != nil ||
		j.Stats.Requests != 1 || j.Stats.PromptTokens != 0 || j.Stats.CompletionTokens != 0 {
		t.Fatalf("job stats of the answer without usage %+v %v", j.Stats, err)
	}
	requests++

	// -- scenario 5: signed out: the jobs wait without a request, and a
	// sign-in lets them go on --
	s.resp.SetDefault(llmtest.ResponsesAnswer{Text: e2eSeedAnswer})
	res, err := s.app.Subs.Logout(ctx, plan.ID)
	if err != nil || !res.HadCredential || !res.Revoked {
		t.Fatalf("Logout %v %v", res, err)
	}
	for len(s.signedIn) > 0 {
		<-s.signedIn
	}
	base = s.posts()
	c8 := s.course("Plan course 8")
	st = s.waitSeed(c8, "signed out", waitingFor(model.WaitProviderAuth))
	if st.ErrorInfo == nil || st.ErrorInfo.Code != llm.CodeSubSignInNeeded {
		t.Fatalf("the waiting stage's error: %v %+v", deref(st.Error), st.ErrorInfo)
	}
	s.staysAt("while signed out", base)
	s.signIn(plan.ID)
	s.waitSeed(c8, "after signing in again", seedDone)
	if s.posts() != base+1 {
		t.Fatalf("%d requests, want %d", s.posts(), base+1)
	}
	if u := s.usageRow(plan.ID); u.Requests != requests+1 {
		t.Fatalf("usage at the end: %+v", u)
	}

	// -- nothing reached a network; no secret in the logs --
	if r := s.llmGuard.refused(); len(r) != 0 {
		t.Fatalf("LLM requests to other hosts: %v", r)
	}
	if r := s.auGuard.refused(); len(r) != 0 {
		t.Fatalf("sign-in requests to other hosts: %v", r)
	}
	s.app.Close() // the call log's files are complete
	s.assertNoSecrets()
}

func deref64(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// assertNoSecrets: no token, code, client id, account id or e-mail address
// in the service log or in any file under the data directory's logs.
func (s *subE2E) assertNoSecrets() {
	s.t.Helper()
	texts := map[string]string{"service log": s.logs.String()}
	root := filepath.Join(s.cfg.DataDir, "logs")
	responsesLogged := 0
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if b, err := os.ReadFile(p); err == nil {
			texts[p] = string(b)
			responsesLogged += strings.Count(string(b), "/v1/responses")
		}
		return nil
	})
	if responsesLogged == 0 {
		s.t.Errorf("no log file under %s mentions the Responses requests: the check below would prove nothing", root)
	}
	for _, sec := range s.auth.secrets() {
		for where, txt := range texts {
			if strings.Contains(txt, sec) {
				s.t.Errorf("a secret (%d bytes) is in %s", len(sec), where)
			}
		}
	}
}

// The recorder hands every field of llm.SubscriptionUsage to the scheduler:
// both structs have the same fields (names and types), and each value
// arrives.
func TestSubscriptionRecorderCopiesEveryField(t *testing.T) {
	lt, st := reflect.TypeOf(llm.SubscriptionUsage{}), reflect.TypeOf(sched.SubscriptionUsage{})
	if lt.NumField() != st.NumField() {
		t.Fatalf("llm has %d fields, sched %d", lt.NumField(), st.NumField())
	}
	var in llm.SubscriptionUsage
	v := reflect.ValueOf(&in).Elem()
	for i := 0; i < lt.NumField(); i++ {
		f := lt.Field(i)
		sf, ok := st.FieldByName(f.Name)
		if !ok || sf.Type != f.Type {
			t.Fatalf("field %s (%s) has no counterpart in sched.SubscriptionUsage", f.Name, f.Type)
		}
		fv := v.Field(i)
		switch fv.Kind() {
		case reflect.String:
			fv.SetString("value_" + f.Name)
		case reflect.Int64:
			fv.SetInt(int64(100 + i))
		case reflect.Bool:
			fv.SetBool(true)
		case reflect.Pointer:
			x := 0.25 + float64(i)
			fv.Set(reflect.ValueOf(&x))
		case reflect.Struct:
			if f.Type != reflect.TypeOf(time.Time{}) {
				t.Fatalf("field %s: type %s not covered", f.Name, f.Type)
			}
			fv.Set(reflect.ValueOf(time.Date(2026, 11, 24, 10, 0, i, 0, time.UTC)))
		default:
			t.Fatalf("field %s: kind %s not covered", f.Name, fv.Kind())
		}
	}
	out := reflect.ValueOf(toSchedUsage(in))
	for i := 0; i < lt.NumField(); i++ {
		name := lt.Field(i).Name
		got, want := out.FieldByName(name).Interface(), v.Field(i).Interface()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("field %s: %v, want %v", name, got, want)
		}
	}
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(toSchedUsage(in)) // no panic on a nil cost either
	in.EquivCost = nil
	if toSchedUsage(in).EquivCost != nil {
		t.Fatal("a nil cost became a value")
	}
}

// Without a sign-in manager the subscription wires answer
// llm.wire_unavailable; buildApp sets it, and the app's stop takes it out
// again (a stopped manager is never asked).
func TestSubscriptionWiringFollowsTheApp(t *testing.T) {
	s := newSubE2E(t)
	ctx := s.ctx
	name, typ := "ChatGPT plan (wiring)", model.ProviderChatGPTPlan
	plan, err := s.app.Settings.CreateProvider(ctx, settings.ProviderInput{Name: &name, Type: &typ})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.app.Settings.SetRole(ctx, model.RoleSyllabusFormat, plan.ID, e2eModel, model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	// not signed in: the wire asks the manager, which says so (no request)
	_, err = s.app.llm.Complete(ctx, model.RoleSyllabusFormat, "system", "user", false)
	var ce *model.CodedError
	if !errors.As(err, &ce) || ce.Info.Code != llm.CodeSubSignInNeeded {
		t.Fatalf("before the sign-in: %v", err)
	}
	if w, ok := sched.AsProviderWait(err); !ok || w.Reason != model.WaitProviderAuth || w.ProviderID != plan.ID {
		t.Fatalf("not a provider_auth wait: %v", err)
	}
	s.signIn(plan.ID)
	s.resp.SetDefault(llmtest.ResponsesAnswer{Text: "# Syllabus"})
	res, err := s.app.llm.Complete(ctx, model.RoleSyllabusFormat, "system", "user", false)
	if err != nil || res.Text != "# Syllabus" {
		t.Fatalf("signed in: %q %v", res.Text, err)
	}
	if u := s.usageRow(plan.ID); u.Requests != 1 || u.EquivCost == nil {
		t.Fatalf("an interactive request's usage: %+v", u)
	}
	s.app.Close()
	_, err = s.app.llm.Complete(context.Background(), model.RoleSyllabusFormat, "system", "user", false)
	if !errors.As(err, &ce) || ce.Info.Code != llm.CodeWireUnavailable {
		t.Fatalf("after the app's stop: %v", err)
	}
	if n := s.posts(); n != 1 {
		t.Fatalf("%d requests", n)
	}
}

// A restart keeps the sign-in: the next process reads the stored
// credential and refreshes it (the rotated refresh token is saved before it
// is used: a third process refreshes with it; the fake server rejects a
// rotated-away one).
func TestSubscriptionPlanSurvivesRestart(t *testing.T) {
	s := newSubE2E(t)
	ctx := s.ctx
	name, typ := "ChatGPT plan (restart)", model.ProviderChatGPTPlan
	plan, err := s.app.Settings.CreateProvider(ctx, settings.ProviderInput{Name: &name, Type: &typ})
	if err != nil {
		t.Fatal(err)
	}
	s.signIn(plan.ID)
	if err := s.app.Settings.SetRole(ctx, model.RoleGlossary, plan.ID, e2eModel, model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	s.resp.SetDefault(llmtest.ResponsesAnswer{Text: e2eSeedAnswer})
	s.waitSeed(s.course("Restart course 1"), "before the restart", seedDone)
	if s.auth.refreshCount() != 0 {
		t.Fatalf("%d refreshes with a fresh access token", s.auth.refreshCount())
	}

	for i := 2; i <= 3; i++ {
		s = s.restart()
		ctx = s.ctx
		a, err := s.app.Subs.Account(ctx, plan.ID)
		if err != nil || a.State != subauth.AuthSignedIn || a.Label != e2eEmail {
			t.Fatalf("start %d: account %v %v", i, a, err)
		}
		before, refreshes := s.posts(), s.auth.refreshCount()
		c := s.course(fmt.Sprintf("Restart course %d", i))
		s.waitSeed(c, fmt.Sprintf("after start %d", i), seedDone)
		// the access token lived only in the last process: one refresh, with
		// the refresh token the last one saved (an older one is rejected)
		if s.posts() != before+1 || s.auth.refreshCount() != refreshes+1 {
			t.Fatalf("start %d: %d requests, %d refreshes", i, s.posts()-before, s.auth.refreshCount()-refreshes)
		}
		if a, err := s.app.Subs.Account(ctx, plan.ID); err != nil || a.State != subauth.AuthSignedIn {
			t.Fatalf("start %d: after the refresh: %v %v", i, a, err)
		}
	}
	if r := s.llmGuard.refused(); len(r) != 0 {
		t.Fatalf("requests to other hosts: %v", r)
	}
	s.app.Close()
	s.assertNoSecrets()
}

// The service refuses the renewed token too (HTTP 401 after Rejected gave a
// new one): the job waits for provider_auth after exactly two requests and
// one refresh — no loop — while the sign-in itself still works (the
// account reads signed_in; see the delivery report: the page shows both).
func TestSubscriptionTokenRefusedAfterRenewal(t *testing.T) {
	s := newSubE2E(t)
	ctx := s.ctx
	name, typ := "ChatGPT plan (refused)", model.ProviderChatGPTPlan
	plan, err := s.app.Settings.CreateProvider(ctx, settings.ProviderInput{Name: &name, Type: &typ})
	if err != nil {
		t.Fatal(err)
	}
	s.signIn(plan.ID)
	if err := s.app.Settings.SetRole(ctx, model.RoleGlossary, plan.ID, e2eModel, model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	s.resp.SetDefault(llmtest.ResponsesAnswer{Text: e2eSeedAnswer})
	s.resp.RequireAuth("Bearer tok_test_e2e_not_any_token")
	c := s.course("Refused course")
	// the gap between the refused request and the one with the renewed
	// token (logged: see the delivery report on the trial's trialSettle)
	var first time.Time
	deadline := time.Now().Add(60 * time.Second)
	for s.posts() < 2 && time.Now().Before(deadline) {
		if first.IsZero() && s.posts() == 1 {
			first = time.Now()
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !first.IsZero() {
		t.Logf("the request with the renewed token went out %v after the refused one", time.Since(first).Round(100*time.Millisecond))
	}
	st := s.waitSeed(c, "the sign-in wait", waitingFor(model.WaitProviderAuth))
	if st.ErrorInfo == nil || st.ErrorInfo.Code != llm.CodeSubSignInNeeded {
		t.Fatalf("the waiting stage's error: %v %+v", deref(st.Error), st.ErrorInfo)
	}
	s.staysAt("after the second refusal", 2)
	if s.auth.refreshCount() != 1 {
		t.Fatalf("%d refreshes, want 1", s.auth.refreshCount())
	}
	a, err := s.app.Subs.Account(ctx, plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("account while the provider waits for provider_auth: %s", a.State)
	// "现在重试" once the service accepts the token again
	s.resp.RequireAuth("")
	s.app.Sched.ResumeProvider(plan.ID)
	s.waitSeed(c, "after ResumeProvider", seedDone)
	if s.posts() != 3 {
		t.Fatalf("%d requests, want 3", s.posts())
	}
}
