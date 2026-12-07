// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexauth

// A fake auth.openai.com for the tests (no network): an httptest server
// reached through a transport that maps https://auth.openai.com onto it,
// so the production endpoints, origin check and redirect policy are the
// ones under test. It speaks the Codex CLI's dialect: a form code
// exchange, a JSON refresh with the originator header, a JSON revocation.
// All values are obvious fakes (tok_test_…, acct_test_…).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/oauthkit"
)

const (
	testAccountID  = "acct_test_codex_0001"
	testAccountID2 = "acct_test_codex_0002"
	testUserID     = "user_test_codex_0001"
	testUserID2    = "user_test_codex_0002"
	testEmail      = "codex_user_test@example.invalid"
	testEmail2     = "codex_user2_test@example.invalid"
	officialHost   = "auth.openai.com"
)

// ---- clock ----

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Now().Truncate(time.Second)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// ---- the fake server ----

type grant struct {
	challenge, redirect string
	used                bool
}

type refreshState struct {
	used    bool // rotated away or revoked
	account string
}

type reply struct {
	status int
	body   string
	header map[string]string
}

type recorded struct {
	method, path string
	header       http.Header
	raw          string         // the request body as sent
	form         url.Values     // a form body
	json         map[string]any // a JSON body
}

type fakeAuth struct {
	t     *testing.T
	srv   *httptest.Server
	base  string // the issuer the ID tokens name
	clock *fakeClock

	mu           sync.Mutex
	codes        map[string]*grant
	refresh      map[string]*refreshState
	revoked      []string
	n            int
	reqs         []recorded
	authParams   []url.Values
	idTokens     []string // every ID token handed out
	accessTokens []string // every access token handed out
	jtis         []string // the tok_test_access_… inside them

	// knobs (set before use, under mu when changed during a test)
	account, user, email string // the account signing in
	plan                 string
	fedramp              any  // chatgpt_account_is_fedramp (nil: omitted)
	rotate               bool // a refresh rotates the refresh token
	reuseKillsFamily     bool // a reused refresh token ends every refresh token
	accessLife           time.Duration
	opaqueAccess         bool // access tokens are not JWTs (no exp)
	expiresIn            any  // expires_in of token answers (nil: omitted)
	tokenType            any  // token_type (nil: omitted)
	omitAccess           bool
	refreshIDToken       bool                               // refresh answers carry an ID token
	mutateID             func(claims map[string]any) string // a raw ID token instead of the normal one ("" = normal, claims changed)
	tokenReplies         []reply                            // consumed before the normal token answer
	revokeReplies        []reply                            // consumed before the normal revocation answer
	noRefresh            bool
	noIDToken            bool
	refreshBlock         chan struct{} // a refresh waits for it (concurrency tests)
}

func newFakeIssuer(t *testing.T, clock *fakeClock) *fakeAuth {
	return &fakeAuth{
		t: t, clock: clock, base: "https://" + officialHost,
		codes: map[string]*grant{}, refresh: map[string]*refreshState{},
		account: testAccountID, user: testUserID, email: testEmail, plan: "plus",
		rotate: true, accessLife: time.Hour,
	}
}

func (f *fakeAuth) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/token", f.handleToken)
	mux.HandleFunc("/oauth/revoke", f.handleRevoke)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		f.record(r, "", nil, nil)
		http.NotFound(w, r)
	})
	return mux
}

func newFakeAuth(t *testing.T, clock *fakeClock) *fakeAuth {
	t.Helper()
	f := newFakeIssuer(t, clock)
	f.srv = httptest.NewServer(f.handler())
	t.Cleanup(f.srv.Close)
	return f
}

// handlerTransport delivers a request directly to the test issuer.
type handlerTransport struct{ http.Handler }

func (h handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	if r.Body != nil {
		defer r.Body.Close()
	}
	h.ServeHTTP(w, r)
	return w.Result(), nil
}

func (f *fakeAuth) record(r *http.Request, raw string, form url.Values, js map[string]any) {
	f.mu.Lock()
	f.reqs = append(f.reqs, recorded{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), raw: raw, form: form, json: js})
	f.mu.Unlock()
}

// requests returns the recorded requests to path.
func (f *fakeAuth) requests(path string) []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recorded
	for _, r := range f.reqs {
		if r.path == path {
			out = append(out, r)
		}
	}
	return out
}

// exchanges are the code exchanges received.
func (f *fakeAuth) exchanges() []recorded {
	var out []recorded
	for _, r := range f.requests("/oauth/token") {
		if r.form != nil && r.form.Get("grant_type") == "authorization_code" {
			out = append(out, r)
		}
	}
	return out
}

// refreshes are the refresh requests received.
func (f *fakeAuth) refreshes() []recorded {
	var out []recorded
	for _, r := range f.requests("/oauth/token") {
		if r.json != nil && r.json["grant_type"] == "refresh_token" {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeAuth) set(fn func(f *fakeAuth)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeReply(w http.ResponseWriter, r reply) {
	if r.status < 0 { // the connection breaks after the request arrived
		if hj, ok := w.(http.Hijacker); ok {
			if c, _, err := hj.Hijack(); err == nil {
				_ = c.Close()
				return
			}
		}
		panic(http.ErrAbortHandler)
	}
	for k, v := range r.header {
		w.Header().Set(k, v)
	}
	if r.body != "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(r.status)
	_, _ = io.WriteString(w, r.body)
}

func (f *fakeAuth) pop(q *[]reply) (reply, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(*q) == 0 {
		return reply{}, false
	}
	r := (*q)[0]
	*q = (*q)[1:]
	return r, true
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// fakeJWT is a compact JWS with a fake signature (nothing checks it).
func fakeJWT(claims map[string]any, sig string) string {
	hb, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT"})
	cb, _ := json.Marshal(claims)
	return b64(hb) + "." + b64(cb) + "." + b64([]byte(sig))
}

func (f *fakeAuth) nextID(prefix string) string {
	f.n++
	return fmt.Sprintf("%s_%d", prefix, f.n)
}

// newAccess hands out an access token (f.mu held).
func (f *fakeAuth) newAccess() string {
	jti := f.nextID("tok_test_access")
	f.jtis = append(f.jtis, jti)
	tok := jti
	if !f.opaqueAccess {
		claims := map[string]any{"jti": jti, claimAuth: map[string]any{"chatgpt_plan_type": f.plan}}
		if f.accessLife > 0 {
			claims["exp"] = f.clock.Now().Add(f.accessLife).Unix()
		}
		tok = fakeJWT(claims, "sig_test_"+jti)
	}
	f.accessTokens = append(f.accessTokens, tok)
	return tok
}

// newIDToken hands out an ID token of the current account (f.mu held).
func (f *fakeAuth) newIDToken() string {
	now := f.clock.Now()
	auth := map[string]any{"chatgpt_account_id": f.account, "chatgpt_user_id": f.user, "chatgpt_plan_type": f.plan}
	if f.fedramp != nil {
		auth["chatgpt_account_is_fedramp"] = f.fedramp
	}
	claims := map[string]any{
		"iss": f.base, "aud": []string{ClientID}, "sub": "auth0|" + f.user, "email": f.email,
		"exp": now.Add(time.Hour).Unix(), "iat": now.Unix(), claimAuth: auth,
	}
	raw := ""
	if f.mutateID != nil {
		raw = f.mutateID(claims)
	}
	if raw == "" {
		raw = fakeJWT(claims, "sig_test_id_"+f.nextID("n"))
	}
	f.idTokens = append(f.idTokens, raw)
	return raw
}

// authorize plays the authorization page: it checks the request and
// returns the callback URL the browser would be sent to.
func (f *fakeAuth) authorize(t *testing.T, authURL string) string {
	t.Helper()
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "https" && !strings.HasPrefix(authURL, f.srv.URL) {
		t.Fatalf("authorization URL scheme %q", u.Scheme)
	}
	q := u.Query()
	for _, k := range []string{"response_type", "client_id", "redirect_uri", "code_challenge", "code_challenge_method", "state", "scope", "originator"} {
		if len(q[k]) != 1 || q.Get(k) == "" {
			t.Fatalf("authorization URL lacks %s", k)
		}
	}
	if q.Get("client_id") != ClientID || q.Get("code_challenge_method") != "S256" {
		t.Fatal("authorization URL with another client or challenge method")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.authParams = append(f.authParams, q)
	code := f.nextID("code_test")
	f.codes[code] = &grant{challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri")}
	cb := url.Values{"code": {code}, "state": {q.Get("state")}}
	return q.Get("redirect_uri") + "?" + cb.Encode()
}

func (f *fakeAuth) handleToken(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	ct := r.Header.Get("Content-Type")
	switch {
	case r.Method != http.MethodPost:
		f.record(r, string(body), nil, nil)
		writeJSON(w, 405, map[string]any{"error": "invalid_request"})
		return
	case ct == "application/x-www-form-urlencoded":
		form, err := url.ParseQuery(string(body))
		if err != nil {
			form = url.Values{}
		}
		f.record(r, string(body), form, nil)
		if rep, ok := f.pop(&f.tokenReplies); ok {
			writeReply(w, rep)
			return
		}
		if form.Get("grant_type") != "authorization_code" {
			writeJSON(w, 400, map[string]any{"error": "unsupported_grant_type"})
			return
		}
		f.codeGrant(w, form)
	case ct == "application/json":
		var js map[string]any
		if json.Unmarshal(body, &js) != nil || js == nil {
			js = map[string]any{}
		}
		f.record(r, string(body), nil, js)
		if rep, ok := f.pop(&f.tokenReplies); ok {
			writeReply(w, rep)
			return
		}
		if js["grant_type"] != "refresh_token" {
			writeJSON(w, 400, map[string]any{"error": "unsupported_grant_type"})
			return
		}
		f.mu.Lock()
		block := f.refreshBlock
		f.mu.Unlock()
		if block != nil {
			<-block
		}
		f.refreshGrant(w, r, js)
	default:
		f.record(r, string(body), nil, nil)
		writeJSON(w, 400, map[string]any{"error": "invalid_request", "error_description": "content type"})
	}
}

func (f *fakeAuth) tokenBody(refreshToken string, withID bool) map[string]any {
	body := map[string]any{}
	if f.tokenType != nil {
		body["token_type"] = f.tokenType
	}
	if f.expiresIn != nil {
		body["expires_in"] = f.expiresIn
	}
	if !f.omitAccess {
		body["access_token"] = f.newAccess()
	}
	if refreshToken != "" {
		body["refresh_token"] = refreshToken
	}
	if withID && !f.noIDToken {
		body["id_token"] = f.newIDToken()
	}
	return body
}

func (f *fakeAuth) codeGrant(w http.ResponseWriter, form url.Values) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g := f.codes[form.Get("code")]
	switch {
	case g == nil || g.used:
		writeJSON(w, 400, map[string]any{"error": "invalid_grant"})
		return
	case form.Get("client_id") != ClientID:
		writeJSON(w, 401, map[string]any{"error": "invalid_client"})
		return
	case oauthkit.ChallengeS256(form.Get("code_verifier")) != g.challenge:
		writeJSON(w, 400, map[string]any{"error": "invalid_grant", "error_description": "pkce"})
		return
	case form.Get("redirect_uri") != g.redirect:
		writeJSON(w, 400, map[string]any{"error": "invalid_request"})
		return
	}
	g.used = true
	rt := ""
	if !f.noRefresh {
		rt = f.nextID("tok_test_refresh")
		f.refresh[rt] = &refreshState{account: f.account}
	}
	writeJSON(w, 200, f.tokenBody(rt, true))
}

// refreshKeys are the exact keys of a refresh request.
var refreshKeys = []string{"client_id", "grant_type", "refresh_reason", "refresh_token"}

func (f *fakeAuth) refreshGrant(w http.ResponseWriter, r *http.Request, js map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(js) != len(refreshKeys) || r.Header.Get("originator") != Originator {
		writeJSON(w, 400, map[string]any{"error": "invalid_request", "error_description": "fields or originator"})
		return
	}
	for _, k := range refreshKeys {
		if _, ok := js[k].(string); !ok {
			writeJSON(w, 400, map[string]any{"error": "invalid_request", "error_description": "fields"})
			return
		}
	}
	st := f.refresh[js["refresh_token"].(string)]
	switch {
	case st == nil:
		writeJSON(w, 400, map[string]any{"error": "invalid_grant"})
		return
	case st.used:
		if f.reuseKillsFamily {
			for _, other := range f.refresh {
				other.used = true
			}
		}
		writeJSON(w, 401, map[string]any{"error": map[string]any{"message": "Your refresh token has already been used.", "type": "invalid_request_error", "param": nil, "code": "refresh_token_reused"}})
		return
	case js["client_id"] != ClientID:
		writeJSON(w, 401, map[string]any{"error": "invalid_client"})
		return
	}
	rt := ""
	if f.rotate {
		st.used = true
		rt = f.nextID("tok_test_refresh")
		f.refresh[rt] = &refreshState{account: st.account}
	}
	writeJSON(w, 200, f.tokenBody(rt, f.refreshIDToken))
}

// revokeKeys are the exact keys of a revocation request.
var revokeKeys = []string{"client_id", "token", "token_type_hint"}

func (f *fakeAuth) handleRevoke(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var js map[string]any
	if json.Unmarshal(body, &js) != nil || js == nil {
		js = map[string]any{}
	}
	f.record(r, string(body), nil, js)
	if rep, ok := f.pop(&f.revokeReplies); ok {
		writeReply(w, rep)
		return
	}
	if r.Header.Get("Content-Type") != "application/json" || len(js) != len(revokeKeys) {
		writeJSON(w, 400, map[string]any{"error": "invalid_request"})
		return
	}
	f.mu.Lock()
	tok, _ := js["token"].(string)
	if st := f.refresh[tok]; st != nil {
		st.used = true
	}
	f.revoked = append(f.revoked, tok)
	f.mu.Unlock()
	w.WriteHeader(200)
}

func (f *fakeAuth) revokedTokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.revoked...)
}

// isAccess reports whether tok is an access token the server handed out.
func (f *fakeAuth) isAccess(tok string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.accessTokens {
		if a == tok {
			return true
		}
	}
	return false
}

// ---- transport ----

// mapTransport sends requests for https://auth.openai.com to the fake
// server; any other host is a test failure (the client's guard must have
// refused it before).
type mapTransport struct {
	f       *fakeAuth
	mu      sync.Mutex
	hosts   []string
	refused int // the next n requests fail to connect
	base    http.RoundTripper
}

// refuse makes the next n requests fail as a refused connection (never
// reaching the server).
func (m *mapTransport) refuse(n int) {
	m.mu.Lock()
	m.refused = n
	m.mu.Unlock()
}

func (m *mapTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	m.mu.Lock()
	m.hosts = append(m.hosts, req.URL.Host)
	refuse := m.refused > 0
	if refuse {
		m.refused--
	}
	m.mu.Unlock()
	if refuse {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	}
	if !strings.EqualFold(req.URL.Host, officialHost) && !strings.HasPrefix("http://"+req.URL.Host, m.f.srv.URL) {
		return nil, fmt.Errorf("test transport: request to unexpected host %q", req.URL.Host)
	}
	target, _ := url.Parse(m.f.srv.URL)
	r2 := req.Clone(req.Context())
	r2.URL.Scheme, r2.URL.Host, r2.Host = target.Scheme, target.Host, target.Host
	return m.base.RoundTrip(r2)
}

func (m *mapTransport) seenHosts() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.hosts...)
}

// ---- the store ----

// errTestStore is a store's sentinel (like db's "not found"): errors.Is
// must still find it through the client's errors.
var errTestStore = errors.New("test store failure")

type memCreds struct {
	mu        sync.Mutex
	data      []byte
	saves     [][]byte
	failSave  error
	echoSave  bool // a careless store whose error quotes the value
	failLoad  error
	failClear error
	clears    int
	// loadGate: the next Load reads the data, closes loadEntered and waits
	// for loadGate before returning it (once).
	loadGate    chan struct{}
	loadEntered chan struct{}
}

func (m *memCreds) Load(context.Context) ([]byte, error) {
	m.mu.Lock()
	gate, entered := m.loadGate, m.loadEntered
	m.loadGate, m.loadEntered = nil, nil
	failLoad, data := m.failLoad, bytes.Clone(m.data)
	m.mu.Unlock()
	if gate != nil {
		close(entered)
		<-gate
	}
	if failLoad != nil {
		return nil, failLoad
	}
	return data, nil
}

func (m *memCreds) Save(_ context.Context, b []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.echoSave {
		return fmt.Errorf("%w: cannot store %s", errTestStore, b)
	}
	if m.failSave != nil {
		return m.failSave
	}
	m.data = bytes.Clone(b)
	m.saves = append(m.saves, bytes.Clone(b))
	return nil
}

func (m *memCreds) Clear(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failClear != nil {
		return m.failClear
	}
	m.data = nil
	m.clears++
	return nil
}

func (m *memCreds) set(fn func(m *memCreds)) {
	m.mu.Lock()
	fn(m)
	m.mu.Unlock()
}

func (m *memCreds) saveCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.saves)
}

func (m *memCreds) clearCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.clears
}

func (m *memCreds) stored(t *testing.T) *secret {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data == nil {
		return nil
	}
	s, err := parseSecret(m.data)
	if err != nil {
		t.Fatalf("stored credential: %v", err)
	}
	return s
}

// ---- logs ----

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// ---- harness ----

type harness struct {
	t      *testing.T
	f      *fakeAuth
	tr     *mapTransport
	clock  *fakeClock
	creds  *memCreds
	logs   *syncBuf
	c      *Client
	mu     sync.Mutex
	sleeps []time.Duration
}

// Every error and value a test looked at (wantKind, harness.note), per
// test, for the leak check that runs when the test ends.
var (
	seenMu   sync.Mutex
	seenVals = map[*testing.T][]any{}
)

func recordSeen(t *testing.T, v any) {
	if v == nil {
		return
	}
	if err, ok := v.(error); ok && err == nil {
		return
	}
	seenMu.Lock()
	seenVals[t] = append(seenVals[t], v)
	seenMu.Unlock()
}

// newHarness makes a client over a fake server and an in-memory store. Its
// callback listens on any free port (CallbackPorts {0}): the registered
// ports are tested on their own (TestRegisteredPorts).
func newHarness(t *testing.T, mod ...func(*Config)) *harness {
	t.Helper()
	clock := newClock()
	h := &harness{t: t, clock: clock, creds: &memCreds{}, logs: &syncBuf{}}
	// Registered first, so it runs last: every test is checked for leaks
	// in its logs and in every error and value it looked at.
	t.Cleanup(func() {
		h.assertNoLeak()
		seenMu.Lock()
		delete(seenVals, t)
		seenMu.Unlock()
	})
	h.f = newFakeAuth(t, clock)
	h.tr = &mapTransport{f: h.f, base: &http.Transport{Proxy: nil}}
	cfg := Config{
		Credentials:   h.creds,
		Transport:     h.tr,
		CallbackPorts: []int{0},
		Logger:        slog.New(slog.NewJSONHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Now:           clock.Now,
		Sleep: func(ctx context.Context, d time.Duration) error {
			h.mu.Lock()
			h.sleeps = append(h.sleeps, d)
			h.mu.Unlock()
			return ctx.Err()
		},
	}
	for _, m := range mod {
		m(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	h.c = c
	return h
}

// secondClient is another client on the harness's store (another process,
// or a stale cache).
func secondClient(t *testing.T, h *harness) *Client {
	t.Helper()
	b, err := New(Config{Credentials: h.creds, Transport: h.tr, CallbackPorts: []int{0},
		Logger: slog.New(slog.NewJSONHandler(h.logs, nil)), Now: h.clock.Now,
		Sleep: func(ctx context.Context, d time.Duration) error { return ctx.Err() }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return b
}

func ctx10(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func (h *harness) note(v any) {
	recordSeen(h.t, v)
}

func (h *harness) sleepCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.sleeps)
}

// browserGet is the user's browser following the redirect.
func browserGet(t *testing.T, rawURL string) int {
	t.Helper()
	cl := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 10 * time.Second}
	resp, err := cl.Get(rawURL)
	if err != nil {
		t.Fatalf("browser: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

// start begins a sign-in and returns its authorization URL.
func (h *harness) start() string {
	h.t.Helper()
	st, err := h.c.StartLogin(ctx10(h.t), LoginOptions{})
	if err != nil {
		h.t.Fatalf("StartLogin: %v", err)
	}
	if st.State != oauthkit.StateWaiting || st.AuthURL == "" {
		h.t.Fatalf("status %v", st)
	}
	return st.AuthURL
}

// finish waits for the sign-in to end.
func (h *harness) finish() LoginStatus {
	h.t.Helper()
	st, err := h.c.WaitLogin(ctx10(h.t))
	if err != nil {
		h.t.Fatalf("WaitLogin: %v", err)
	}
	h.note(st.Err)
	return st
}

// login runs a whole sign-in through the fake authorization page.
func (h *harness) login() LoginStatus {
	h.t.Helper()
	authURL := h.start()
	browserGet(h.t, h.f.authorize(h.t, authURL))
	return h.finish()
}

func (h *harness) mustLogin() {
	h.t.Helper()
	if st := h.login(); st.State != oauthkit.StateDone {
		h.t.Fatalf("sign-in ended %v", st)
	}
}

// secretsSeen are every token-like value the fake server handed out, the
// sign-in's parameters and the identity values: none may appear in logs or
// error texts. The client id is public, but is kept out of them too.
func (h *harness) secretsSeen() []string {
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	out := []string{ClientID, testAccountID, testAccountID2, testUserID, testUserID2, testEmail, testEmail2, h.f.account, h.f.user, h.f.email}
	for code := range h.f.codes {
		out = append(out, code)
	}
	for rt := range h.f.refresh {
		out = append(out, rt)
	}
	out = append(out, h.f.jtis...)
	for _, q := range h.f.authParams {
		out = append(out, q.Get("state"), q.Get("code_challenge"))
	}
	for _, r := range h.f.reqs {
		if r.form != nil {
			out = append(out, r.form.Get("code_verifier"), r.form.Get("code"))
		}
		if r.json != nil {
			for _, k := range []string{"refresh_token", "token"} {
				if s, ok := r.json[k].(string); ok {
					out = append(out, s)
				}
			}
		}
	}
	for _, tok := range append(append([]string(nil), h.f.idTokens...), h.f.accessTokens...) {
		out = append(out, tok)
		out = append(out, strings.Split(tok, ".")...) // the parts alone too
	}
	var keep []string
	for _, s := range out {
		// Too short to mean anything (a JWT header part is the same for all).
		if len(s) >= 8 && s != b64([]byte(`{"alg":"RS256","typ":"JWT"}`)) {
			keep = append(keep, s)
		}
	}
	return keep
}

// assertNoLeak checks the logs and every error and value the test looked
// at (errors with their whole Unwrap chain).
func (h *harness) assertNoLeak() {
	h.t.Helper()
	seenMu.Lock()
	vals := append([]any(nil), seenVals[h.t]...)
	seenMu.Unlock()
	texts := []string{h.logs.String()}
	for _, v := range vals {
		texts = append(texts, fmt.Sprintf("%v %+v %#v %s", v, v, v, v))
		var buf bytes.Buffer
		slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "v", v)
		texts = append(texts, buf.String())
		if err, ok := v.(error); ok {
			for e := err; e != nil; e = errors.Unwrap(e) {
				texts = append(texts, e.Error(), fmt.Sprintf("%v %+v %#v", e, e, e))
			}
		}
	}
	for _, s := range h.secretsSeen() {
		for _, txt := range texts {
			if strings.Contains(txt, s) {
				h.t.Fatalf("secret %q leaked into %q", s, txt)
			}
		}
	}
}

// changeCounter counts OnChange calls (they arrive in goroutines).
type changeCounter struct{ n atomic.Int32 }

func (c *changeCounter) on() { c.n.Add(1) }

func (c *changeCounter) get() int32 { return c.n.Load() }

// waitAbove waits until more than before calls arrived.
func (c *changeCounter) waitAbove(t *testing.T, before int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for c.n.Load() <= before {
		if time.Now().After(deadline) {
			t.Fatal("OnChange not called")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func wantKind(t *testing.T, err error, kind Kind) *Error {
	t.Helper()
	recordSeen(t, err)
	var e *Error
	if !errors.As(err, &e) || e.Kind != kind {
		t.Fatalf("err = %v, want kind %s", err, kind)
	}
	return e
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// netGetter is a plain GET without proxy (a browser revisiting a URL).
type netGetter struct{}

func (netGetter) get(rawURL string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	d := net.Dialer{}
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0, err
	}
	c, err := d.DialContext(ctx, "tcp4", u.Host)
	if err != nil {
		return 0, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write([]byte("GET " + u.RequestURI() + " HTTP/1.1\r\nHost: " + u.Host + "\r\nConnection: close\r\n\r\n")); err != nil {
		return 0, err
	}
	buf := make([]byte, 64)
	n, err := c.Read(buf)
	if err != nil || n == 0 {
		return 0, errors.New("no answer")
	}
	return 200, nil
}
