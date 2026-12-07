// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package chatgptauth

// A fake auth.openai.com for the tests (no network): an httptest server
// reached through a transport that maps https://auth.openai.com onto it,
// so the production endpoints, origin check and redirect policy are the
// ones under test. All values are obvious fakes (tok_test_…, oaiapp_test…).

import (
	"bytes"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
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
	testIssuedClientID = "oaiapp_test_client_1"
	testSub            = "sub_test_user_1"
	testSub2           = "sub_test_user_2"
	testEmail          = "user_test@example.invalid"
	testKID            = "test-key-1"
	officialHost       = "auth.openai.com"
)

var (
	keysOnce          sync.Once
	testKey, otherKey *rsa.PrivateKey
)

func rsaKeys(t *testing.T) (*rsa.PrivateKey, *rsa.PrivateKey) {
	t.Helper()
	keysOnce.Do(func() {
		var err error
		if testKey, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic(err)
		}
		if otherKey, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic(err)
		}
	})
	return testKey, otherKey
}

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
	clientID, challenge, redirect, nonce string
	used                                 bool
}

type refreshState struct {
	clientID string
	used     bool // rotated away or revoked
}

type reply struct {
	status int
	body   string
	header map[string]string
}

type recorded struct {
	method, path string
	form         url.Values
}

type fakeAuth struct {
	t     *testing.T
	srv   *httptest.Server
	base  string // the origin the documents name
	clock *fakeClock
	key   *rsa.PrivateKey
	other *rsa.PrivateKey

	mu         sync.Mutex
	codes      map[string]*grant
	refresh    map[string]*refreshState
	revoked    []string
	n          int
	reqs       []recorded
	authParams []url.Values
	idTokens   []string // every ID token handed out

	// knobs (set before use, under mu when changed during a test)
	issueClientID    string // handed out to dynamic_agent_client sign-ins
	echoClientID     bool   // also put client_id into the callback of a reused registration
	sub              string // the account signing in
	rotate           bool
	reuseKillsFamily bool    // a reused refresh token ends every refresh token
	scope            *string // nil: the requested scope; else this
	omitScope        bool
	expiresIn        any
	tokenType        any // nil: "Bearer"
	omitAccess       bool
	earliest         any
	mutateID         func(hdr, claims map[string]any) (key *rsa.PrivateKey, raw string)
	tokenReplies     []reply // consumed before the normal token answer
	revokeReplies    []reply // consumed before the normal revocation answer
	discReplies      []reply
	jwksReplies      []reply
	discDoc          func(map[string]any)
	noRefresh        bool
	noIDToken        bool
	refreshBlock     chan struct{} // a refresh waits for it (concurrency tests)
}

func newFakeAuth(t *testing.T, clock *fakeClock) *fakeAuth {
	t.Helper()
	k, o := rsaKeys(t)
	f := &fakeAuth{
		t: t, clock: clock, key: k, other: o, base: "https://" + officialHost,
		codes: map[string]*grant{}, refresh: map[string]*refreshState{},
		issueClientID: testIssuedClientID, sub: testSub, rotate: true, expiresIn: 3600,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", f.handleDiscovery)
	mux.HandleFunc("/.well-known/jwks.json", f.handleJWKS)
	mux.HandleFunc("/api/accounts/oauth/token", f.handleToken)
	mux.HandleFunc("/oauth/revoke", f.handleRevoke)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		f.record(r, nil)
		http.NotFound(w, r)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAuth) record(r *http.Request, form url.Values) {
	f.mu.Lock()
	f.reqs = append(f.reqs, recorded{r.Method, r.URL.Path, form})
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

func (f *fakeAuth) tokenRequests(grantType string) []recorded {
	var out []recorded
	for _, r := range f.requests("/api/accounts/oauth/token") {
		if r.form.Get("grant_type") == grantType {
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

func (f *fakeAuth) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	f.record(r, nil)
	if rep, ok := f.pop(&f.discReplies); ok {
		writeReply(w, rep)
		return
	}
	doc := map[string]any{
		"issuer":                 f.base,
		"authorization_endpoint": f.base + "/api/accounts/authorize",
		"token_endpoint":         f.base + "/api/accounts/oauth/token",
		"jwks_uri":               f.base + "/.well-known/jwks.json",
		"revocation_endpoint":    f.base + "/oauth/revoke",
	}
	f.mu.Lock()
	mod := f.discDoc
	f.mu.Unlock()
	if mod != nil {
		mod(doc)
	}
	writeJSON(w, 200, doc)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (f *fakeAuth) handleJWKS(w http.ResponseWriter, r *http.Request) {
	f.record(r, nil)
	if rep, ok := f.pop(&f.jwksReplies); ok {
		writeReply(w, rep)
		return
	}
	pub := f.key.PublicKey
	writeJSON(w, 200, map[string]any{"keys": []map[string]any{
		{"kty": "EC", "kid": "ec-ignored", "crv": "P-256", "x": "AA", "y": "AA"},
		{"kty": "RSA", "kid": testKID, "use": "sig", "alg": "RS256", "n": b64(pub.N.Bytes()), "e": b64(big.NewInt(int64(pub.E)).Bytes())},
	}})
}

func (f *fakeAuth) nextID(prefix string) string {
	f.n++
	return fmt.Sprintf("%s_%d", prefix, f.n)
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
		t.Fatalf("authorization URL %q", authURL)
	}
	q := u.Query()
	for _, k := range []string{"response_type", "client_id", "redirect_uri", "scope", "resource", "state", "nonce", "code_challenge", "code_challenge_method", "ext_agent_host_id"} {
		if len(q[k]) != 1 || q.Get(k) == "" {
			t.Fatalf("authorization URL lacks %s", k)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.authParams = append(f.authParams, q)
	clientID := q.Get("client_id")
	issued := ""
	if clientID == DynamicClientID {
		issued = f.issueClientID
		clientID = issued
	} else if f.echoClientID {
		issued = clientID
	}
	code := f.nextID("code_test")
	f.codes[code] = &grant{clientID: clientID, challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri"), nonce: q.Get("nonce")}
	cb := url.Values{"code": {code}, "state": {q.Get("state")}}
	if issued != "" {
		cb.Set("client_id", issued)
	}
	if f.scope != nil {
		cb.Set("scope", *f.scope)
	} else {
		cb.Set("scope", Scope)
	}
	return q.Get("redirect_uri") + "?" + cb.Encode()
}

func (f *fakeAuth) signIDToken(clientID, nonce string) string {
	now := f.clock.Now()
	hdr := map[string]any{"alg": "RS256", "kid": testKID, "typ": "JWT"}
	claims := map[string]any{
		"iss": f.base, "aud": clientID, "sub": f.sub, "email": testEmail,
		"exp": now.Add(time.Hour).Unix(), "iat": now.Unix(), "nonce": nonce,
	}
	key := f.key
	raw := ""
	if f.mutateID != nil {
		var k *rsa.PrivateKey
		k, raw = f.mutateID(hdr, claims)
		if k != nil {
			key = k
		}
	}
	if raw == "" {
		raw = signJWT(hdr, claims, key)
	}
	f.idTokens = append(f.idTokens, raw)
	return raw
}

func signJWT(hdr, claims map[string]any, key *rsa.PrivateKey) string {
	hb, _ := json.Marshal(hdr)
	cb, _ := json.Marshal(claims)
	input := b64(hb) + "." + b64(cb)
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	return input + "." + b64(sig)
}

func hmacJWT(hdr, claims map[string]any, secret []byte) string {
	hb, _ := json.Marshal(hdr)
	cb, _ := json.Marshal(claims)
	input := b64(hb) + "." + b64(cb)
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(input))
	return input + "." + b64(m.Sum(nil))
}

func (f *fakeAuth) handleToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		f.record(r, nil)
		writeJSON(w, 400, map[string]any{"error": "invalid_request"})
		return
	}
	_ = r.ParseForm()
	form := r.PostForm
	f.record(r, form)
	if rep, ok := f.pop(&f.tokenReplies); ok {
		writeReply(w, rep)
		return
	}
	switch form.Get("grant_type") {
	case "authorization_code":
		f.codeGrant(w, form)
	case "refresh_token":
		f.mu.Lock()
		block := f.refreshBlock
		f.mu.Unlock()
		if block != nil {
			<-block
		}
		f.refreshGrant(w, form)
	default:
		writeJSON(w, 400, map[string]any{"error": "unsupported_grant_type"})
	}
}

func (f *fakeAuth) tokenBody(clientID, refreshToken, idToken string) map[string]any {
	body := map[string]any{"token_type": "Bearer"}
	if f.expiresIn != nil {
		body["expires_in"] = f.expiresIn
	}
	if f.tokenType != nil {
		body["token_type"] = f.tokenType
	}
	if !f.omitAccess {
		body["access_token"] = f.nextID("tok_test_access")
	}
	if refreshToken != "" {
		body["refresh_token"] = refreshToken
	}
	if idToken != "" && !f.noIDToken {
		body["id_token"] = idToken
	}
	if !f.omitScope {
		if f.scope != nil {
			body["scope"] = *f.scope
		} else {
			body["scope"] = Scope
		}
	}
	if f.earliest != nil {
		body["earliest_refresh_at"] = f.earliest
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
	case form.Get("client_id") != g.clientID:
		writeJSON(w, 401, map[string]any{"error": "invalid_client"})
		return
	case oauthkit.ChallengeS256(form.Get("code_verifier")) != g.challenge:
		writeJSON(w, 400, map[string]any{"error": "invalid_grant", "error_description": "pkce"})
		return
	case form.Get("redirect_uri") != g.redirect || form.Get("resource") != Resource:
		writeJSON(w, 400, map[string]any{"error": "invalid_request"})
		return
	}
	g.used = true
	rt := ""
	if !f.noRefresh {
		rt = f.nextID("tok_test_refresh")
		f.refresh[rt] = &refreshState{clientID: g.clientID}
	}
	writeJSON(w, 200, f.tokenBody(g.clientID, rt, f.signIDToken(g.clientID, g.nonce)))
}

func (f *fakeAuth) refreshGrant(w http.ResponseWriter, form url.Values) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, has := form["scope"]; has {
		writeJSON(w, 400, map[string]any{"error": "invalid_request", "error_description": "scope sent"})
		return
	}
	st := f.refresh[form.Get("refresh_token")]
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
		writeJSON(w, 400, map[string]any{"error": "refresh_token_reused"})
		return
	case form.Get("client_id") != st.clientID || form.Get("resource") != Resource:
		writeJSON(w, 401, map[string]any{"error": "invalid_client"})
		return
	}
	rt := ""
	if f.rotate {
		st.used = true
		rt = f.nextID("tok_test_refresh")
		f.refresh[rt] = &refreshState{clientID: st.clientID}
	}
	writeJSON(w, 200, f.tokenBody(st.clientID, rt, ""))
}

func (f *fakeAuth) handleRevoke(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	f.record(r, r.PostForm)
	if rep, ok := f.pop(&f.revokeReplies); ok {
		writeReply(w, rep)
		return
	}
	f.mu.Lock()
	tok := r.PostForm.Get("token")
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

// ---- stores ----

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

type memHost struct {
	mu       sync.Mutex
	id       string
	saves    int
	failSave error
}

func (m *memHost) Load(context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.id, nil
}

func (m *memHost) Save(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failSave != nil {
		return m.failSave
	}
	m.id = id
	m.saves++
	return nil
}

type memClientID struct {
	mu      sync.Mutex
	id      string
	saved   []string
	cleared int
}

func (m *memClientID) Load(context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.id, nil
}

func (m *memClientID) Save(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.id = id
	m.saved = append(m.saved, id)
	return nil
}

func (m *memClientID) Clear(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.id = ""
	m.cleared++
	return nil
}

func (m *memClientID) get() (string, []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.id, append([]string(nil), m.saved...)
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
	host   *memHost
	cid    *memClientID
	logs   *syncBuf
	c      *Client
	sleeps []time.Duration
	mu     sync.Mutex
}

// Every error a test looked at (wantKind, harness.note), per test, for the
// leak check that runs when the test ends.
var (
	seenMu   sync.Mutex
	seenErrs = map[*testing.T][]error{}
)

func recordErr(t *testing.T, err error) {
	if err == nil {
		return
	}
	seenMu.Lock()
	seenErrs[t] = append(seenErrs[t], err)
	seenMu.Unlock()
}

func newHarness(t *testing.T, mod ...func(*Config)) *harness {
	t.Helper()
	clock := newClock()
	h := &harness{t: t, clock: clock, creds: &memCreds{}, host: &memHost{}, cid: &memClientID{}, logs: &syncBuf{}}
	// Registered first, so it runs last: every test is checked for leaks
	// in its logs and in every error it looked at.
	t.Cleanup(func() {
		h.assertNoLeak()
		seenMu.Lock()
		delete(seenErrs, t)
		seenMu.Unlock()
	})
	h.f = newFakeAuth(t, clock)
	h.tr = &mapTransport{f: h.f, base: &http.Transport{Proxy: nil}}
	cfg := Config{
		Credentials: h.creds, HostID: h.host, ClientID: h.cid,
		Transport: h.tr,
		Logger:    slog.New(slog.NewJSONHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Now:       clock.Now,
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

func ctx10(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func (h *harness) note(err error) error {
	recordErr(h.t, err)
	return err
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
func (h *harness) start(o LoginOptions) string {
	h.t.Helper()
	st, err := h.c.StartLogin(ctx10(h.t), o)
	if err != nil {
		h.t.Fatalf("StartLogin: %v", err)
	}
	if st.State != oauthkit.StateWaiting || st.AuthURL == "" {
		h.t.Fatalf("status %+v", st)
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
	authURL := h.start(LoginOptions{})
	browserGet(h.t, h.f.authorize(h.t, authURL))
	return h.finish()
}

func (h *harness) mustLogin() {
	h.t.Helper()
	if st := h.login(); st.State != oauthkit.StateDone {
		h.t.Fatalf("sign-in ended %+v", st)
	}
}

// secretsSeen are every token-like value the fake server handed out, the
// sign-in's parameters and the identity values: none may appear in logs or
// error texts.
func (h *harness) secretsSeen() []string {
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	out := []string{testIssuedClientID, testSub, testSub2, testEmail, h.f.sub, h.f.issueClientID}
	for code := range h.f.codes {
		out = append(out, code)
	}
	for rt := range h.f.refresh {
		out = append(out, rt)
	}
	for i := 1; i <= h.f.n; i++ {
		out = append(out, fmt.Sprintf("tok_test_access_%d", i))
	}
	for _, q := range h.f.authParams {
		out = append(out, q.Get("state"), q.Get("nonce"), q.Get("code_challenge"), q.Get("ext_agent_host_id"), q.Get("client_id"))
	}
	for _, r := range h.f.reqs {
		if r.form != nil {
			out = append(out, r.form.Get("code_verifier"), r.form.Get("code"), r.form.Get("refresh_token"), r.form.Get("token"))
		}
	}
	out = append(out, h.f.idTokens...)
	for _, idt := range h.f.idTokens { // the signed parts alone too
		out = append(out, strings.Split(idt, ".")...)
	}
	h.host.mu.Lock()
	out = append(out, h.host.id)
	h.host.mu.Unlock()
	var keep []string
	for _, s := range out {
		// Too short to mean anything (an empty JWT part, "dynamic_agent_client" is public).
		if len(s) >= 8 && s != DynamicClientID {
			keep = append(keep, s)
		}
	}
	return keep
}

// assertNoLeak checks the logs and every error the test looked at (with
// its whole Unwrap chain).
func (h *harness) assertNoLeak() {
	h.t.Helper()
	seenMu.Lock()
	errs := append([]error(nil), seenErrs[h.t]...)
	seenMu.Unlock()
	texts := []string{h.logs.String()}
	for _, top := range errs {
		for e := top; e != nil; e = errors.Unwrap(e) {
			texts = append(texts, e.Error(), fmt.Sprintf("%v %+v %#v", e, e, e))
			var buf bytes.Buffer
			slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "err", e)
			texts = append(texts, buf.String())
		}
	}
	for _, s := range h.secretsSeen() {
		if s == "" {
			continue
		}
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
	recordErr(t, err)
	var e *Error
	if !errors.As(err, &e) || e.Kind != kind {
		t.Fatalf("err = %v, want kind %s", err, kind)
	}
	return e
}
