// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package subauth

// A minimal fake auth.openai.com (no network): an httptest server reached
// through a transport that maps https://auth.openai.com onto it, so the
// production endpoints and the login package's host guard are the ones in
// use. chatgptauth's own fixture lives in its _test.go files; this one only
// does what the Manager's tests need. All values are obvious fakes.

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
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/chatgptauth"
	"lectureflow/internal/codexauth"
	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/oauthkit"
	"lectureflow/internal/secrets"
)

const (
	authHost      = "auth.openai.com"
	testIssued    = "oaiapp_test_client_subauth_1"
	testSub       = "sub_test_subauth_user_1"
	testEmail     = "subauth_user_test@example.invalid"
	testKID       = "test-subauth-key-1"
	seedRefresh   = "tok_test_refresh_seed_0001"
	seedRefresh2  = "tok_test_refresh_seed_0002"
	unknownRefres = "tok_test_refresh_unknown_0003"
)

var (
	keyOnce sync.Once
	rsaKey  *rsa.PrivateKey
)

func signingKey() *rsa.PrivateKey {
	keyOnce.Do(func() {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		rsaKey = k
	})
	return rsaKey
}

type grant struct{ clientID, challenge, redirect, nonce string }

type fakeAuth struct {
	t   *testing.T
	srv *httptest.Server

	mu          sync.Mutex
	subject     string // optional account for a subsequent local sign-in
	email       string
	n           int
	codes       map[string]grant
	live        map[string]string // live refresh token → client id
	handed      []string          // every code and token handed out
	authParams  []url.Values
	verifiers   []string
	refreshes   int
	revoked     []string
	omitPlan    bool          // the token answer's scope lacks the plan scope
	failToken   string        // refreshes answer 400 with this error code
	exchangeErr string        // code exchanges answer 401 with this error code
	gate        chan struct{} // a refresh waits for it
	entered     chan struct{} // closed when a refresh reaches the gate (once)
	// refreshDelay: every refresh answer waits this long (concurrency
	// probes); inflight / maxInflight count refreshes the server works on at
	// once; rejected counts refresh tokens it did not know (rotated away).
	refreshDelay          time.Duration
	inflight, maxInflight int
	rejected              int
}

func newFakeAuth(t *testing.T) *fakeAuth {
	t.Helper()
	f := &fakeAuth{t: t, codes: map[string]grant{}, live: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", f.discovery)
	mux.HandleFunc("/.well-known/jwks.json", f.jwks)
	mux.HandleFunc("/api/accounts/oauth/token", f.token)
	mux.HandleFunc("/oauth/revoke", f.revoke)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAuth) next(prefix string) string {
	f.n++
	v := fmt.Sprintf("%s_%d", prefix, f.n)
	f.handed = append(f.handed, v)
	return v
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (f *fakeAuth) discovery(w http.ResponseWriter, _ *http.Request) {
	base := "https://" + authHost
	writeJSON(w, 200, map[string]any{
		"issuer": base, "token_endpoint": base + "/api/accounts/oauth/token",
		"jwks_uri": base + "/.well-known/jwks.json", "revocation_endpoint": base + "/oauth/revoke",
	})
}

func (f *fakeAuth) jwks(w http.ResponseWriter, _ *http.Request) {
	pub := signingKey().PublicKey
	writeJSON(w, 200, map[string]any{"keys": []map[string]any{
		{"kty": "RSA", "kid": testKID, "use": "sig", "alg": "RS256", "n": b64(pub.N.Bytes()), "e": b64(big.NewInt(int64(pub.E)).Bytes())},
	}})
}

func (f *fakeAuth) idToken(clientID, nonce string) string {
	subject, email := testSub, testEmail
	if f.subject != "" {
		subject = f.subject
	}
	if f.email != "" {
		email = f.email
	}
	hdr, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": testKID, "typ": "JWT"})
	now := time.Now()
	cl, _ := json.Marshal(map[string]any{"iss": "https://" + authHost, "aud": clientID, "sub": subject, "email": email,
		"exp": now.Add(time.Hour).Unix(), "iat": now.Unix(), "nonce": nonce})
	input := b64(hdr) + "." + b64(cl)
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, signingKey(), crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	tok := input + "." + b64(sig)
	f.handed = append(f.handed, tok)
	return tok
}

func (f *fakeAuth) scope() string {
	if f.omitPlan {
		return strings.Replace(chatgptauth.Scope, " "+chatgptauth.PlanScope, "", 1)
	}
	return chatgptauth.Scope
}

func (f *fakeAuth) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	form := r.PostForm
	switch form.Get("grant_type") {
	case "authorization_code":
		f.mu.Lock()
		defer f.mu.Unlock()
		f.verifiers = append(f.verifiers, form.Get("code_verifier"))
		g, ok := f.codes[form.Get("code")]
		delete(f.codes, form.Get("code"))
		switch {
		case f.exchangeErr != "":
			writeJSON(w, 401, map[string]any{"error": f.exchangeErr})
			return
		case !ok:
			writeJSON(w, 400, map[string]any{"error": "invalid_grant"})
			return
		case form.Get("client_id") != g.clientID:
			writeJSON(w, 401, map[string]any{"error": "invalid_client"})
			return
		case oauthkit.ChallengeS256(form.Get("code_verifier")) != g.challenge || form.Get("redirect_uri") != g.redirect:
			writeJSON(w, 400, map[string]any{"error": "invalid_request"})
			return
		}
		rt := f.next("tok_test_refresh")
		f.live[rt] = g.clientID
		writeJSON(w, 200, map[string]any{"token_type": "Bearer", "expires_in": 3600, "access_token": f.next("tok_test_access"),
			"refresh_token": rt, "id_token": f.idToken(g.clientID, g.nonce), "scope": f.scope()})
	case "refresh_token":
		f.mu.Lock()
		gate, entered, delay := f.gate, f.entered, f.refreshDelay
		f.entered = nil
		f.refreshes++
		f.inflight++
		f.maxInflight = max(f.maxInflight, f.inflight)
		f.mu.Unlock()
		if gate != nil {
			if entered != nil {
				close(entered)
			}
			<-gate
		}
		if delay > 0 {
			time.Sleep(delay)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.inflight--
		if f.failToken != "" {
			writeJSON(w, 400, map[string]any{"error": f.failToken})
			return
		}
		old := form.Get("refresh_token")
		cid, ok := f.live[old]
		if !ok {
			f.rejected++
			writeJSON(w, 400, map[string]any{"error": "invalid_grant"})
			return
		}
		if cid != form.Get("client_id") {
			writeJSON(w, 401, map[string]any{"error": "invalid_client"})
			return
		}
		delete(f.live, old) // rotated: the old one is dead
		rt := f.next("tok_test_refresh")
		f.live[rt] = cid
		writeJSON(w, 200, map[string]any{"token_type": "Bearer", "expires_in": 3600, "access_token": f.next("tok_test_access"), "refresh_token": rt})
	default:
		writeJSON(w, 400, map[string]any{"error": "unsupported_grant_type"})
	}
}

func (f *fakeAuth) revoke(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	f.mu.Lock()
	tok := r.PostForm.Get("token")
	delete(f.live, tok)
	f.revoked = append(f.revoked, tok)
	f.mu.Unlock()
	w.WriteHeader(200)
}

// seed makes refresh a live token of the issued client.
func (f *fakeAuth) seed(refresh string) {
	f.mu.Lock()
	f.live[refresh] = testIssued
	f.mu.Unlock()
}

func (f *fakeAuth) set(fn func(f *fakeAuth)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

func (f *fakeAuth) refreshCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refreshes
}

// authorize plays the authorization page: the callback URL the browser
// would be sent to.
func (f *fakeAuth) authorize(t *testing.T, authURL string) string {
	t.Helper()
	u, err := url.Parse(authURL)
	if err != nil || u.Host != authHost {
		t.Fatalf("authorization URL host %v", err)
	}
	q := u.Query()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.authParams = append(f.authParams, q)
	clientID := q.Get("client_id")
	cb := url.Values{"state": {q.Get("state")}, "scope": {f.scope()}}
	if clientID == chatgptauth.DynamicClientID {
		clientID = testIssued
		cb.Set("client_id", testIssued)
	}
	code := f.next("code_test")
	f.codes[code] = grant{clientID: clientID, challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri"), nonce: q.Get("nonce")}
	cb.Set("code", code)
	return q.Get("redirect_uri") + "?" + cb.Encode()
}

func (f *fakeAuth) lastAuthParams(t *testing.T) url.Values {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.authParams) == 0 {
		t.Fatal("no authorization request")
	}
	return f.authParams[len(f.authParams)-1]
}

// secrets are the values that must never appear in a log or error text.
func (f *fakeAuth) secrets() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]string{testIssued, testSub, testEmail, seedRefresh, seedRefresh2, unknownRefres}, f.handed...)
	out = append(out, f.subject, f.email)
	out = append(out, f.verifiers...)
	for _, h := range f.handed {
		out = append(out, strings.Split(h, ".")...) // the parts of an ID token too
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

// mapTransport sends https://auth.openai.com to the fake server; any other
// host fails the request.
type mapTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (m *mapTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.EqualFold(req.URL.Host, authHost) {
		return nil, fmt.Errorf("test transport: unexpected host %q", req.URL.Host)
	}
	r2 := req.Clone(req.Context())
	r2.URL.Scheme, r2.URL.Host, r2.Host = m.target.Scheme, m.target.Host, m.target.Host
	return m.base.RoundTrip(r2)
}

// browserGet is the user's browser following the redirect to the loopback
// listener.
func browserGet(t *testing.T, rawURL string) {
	t.Helper()
	cl := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 10 * time.Second}
	resp, err := cl.Get(rawURL)
	if err != nil {
		t.Fatalf("browser: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
}

// ---- the database ----

// dbProviders is ProviderSource over the database (a deleted provider is
// gone at once).
type dbProviders struct{ st db.Store }

func (p dbProviders) Provider(id string) (model.Provider, bool) {
	pr, err := p.st.GetProvider(context.Background(), id)
	return pr, err == nil
}

// faultStore wraps the database to make the credential store fail.
type faultStore struct {
	db.Store
	inner db.OAuthCredentialStore

	mu      sync.Mutex
	getErr  error
	putErr  error
	gets    int
	deletes int
}

func (s *faultStore) GetOAuthCredential(ctx context.Context, id, track string) (db.OAuthCredential, error) {
	s.mu.Lock()
	err := s.getErr
	s.gets++
	s.mu.Unlock()
	if err != nil {
		return db.OAuthCredential{}, err
	}
	return s.inner.GetOAuthCredential(ctx, id, track)
}

func (s *faultStore) PutOAuthCredential(ctx context.Context, c db.OAuthCredential) error {
	s.mu.Lock()
	err := s.putErr
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.inner.PutOAuthCredential(ctx, c)
}

func (s *faultStore) DeleteOAuthCredential(ctx context.Context, id string) error {
	s.mu.Lock()
	s.deletes++
	s.mu.Unlock()
	return s.inner.DeleteOAuthCredential(ctx, id)
}

func (s *faultStore) HasOAuthCredential(ctx context.Context, id string) (bool, error) {
	return s.inner.HasOAuthCredential(ctx, id)
}

func (s *faultStore) SetSecretKV(ctx context.Context, key, value string) error {
	return s.Store.(secretKV).SetSecretKV(ctx, key, value)
}

func (s *faultStore) set(fn func(s *faultStore)) {
	s.mu.Lock()
	fn(s)
	s.mu.Unlock()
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

type env struct {
	t       *testing.T
	raw     db.Store
	st      *faultStore
	fa      *fakeAuth
	cx      *fakeCodex // the experimental track's fake server
	m       *Manager
	logs    *syncBuf
	made    sync.Map // provider id → *atomic.Int32 (official-track clients made)
	cxMade  sync.Map // provider id → *atomic.Int32 (experimental-track clients made)
	changes sync.Map // provider id → *atomic.Int32 (OnChange calls)
	// acked is what Options.ExperimentalAcked answers (true unless a test
	// says otherwise); ackAsked counts the questions.
	acked    atomic.Bool
	ackAsked atomic.Int32
	// portsSet: a Codex hook saw CallbackPorts already set by the Manager
	portsSet atomic.Bool
	// signedIn: provider id → *atomic.Int32 (OnSignedIn calls)
	signedIn sync.Map
	// loginTimeout of the clients made from now on (0 = 30 s)
	loginTimeout atomic.Int64
	seen         []any // errors and values looked at: checked for leaks at the end
	seenMu       sync.Mutex
}

// newEnv opens a database with the given providers (id → type) and a
// Manager over it. Without a data key (tests that want one set it first).
func newEnv(t *testing.T, providers map[string]string) *env {
	t.Helper()
	raw, err := db.Open(filepath.Join(t.TempDir(), "lectureflow.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	ctx := context.Background()
	for id, typ := range providers {
		p := model.Provider{ID: id, Name: "Provider " + id, Type: typ, MaxConcurrency: 2, RPM: 60, BalanceAPI: model.BalanceNone}
		if typ == model.ProviderOpenAI || typ == model.ProviderAnthropic {
			p.BaseURL, p.APIKey = "https://llm.example.invalid", "sk-test-not-a-real-key"
		}
		if err := raw.InsertProvider(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	e := &env{t: t, raw: raw, fa: newFakeAuth(t), cx: newFakeCodex(t), logs: &syncBuf{}}
	e.acked.Store(true)
	e.st = &faultStore{Store: raw, inner: raw.(db.OAuthCredentialStore)}
	target, _ := url.Parse(e.fa.srv.URL)
	e.m = New(Options{
		Store: e.st, Settings: dbProviders{st: raw},
		Logger: slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		ExperimentalAcked: func(ptype string) bool {
			e.ackAsked.Add(1)
			return ptype == model.ProviderCodexCompat && e.acked.Load()
		},
		Codex: e.codexHook,
		OnChange: func(id string) {
			c, _ := e.changes.LoadOrStore(id, new(atomic.Int32))
			c.(*atomic.Int32).Add(1)
		},
		OnSignedIn: func(id string) {
			c, _ := e.signedIn.LoadOrStore(id, new(atomic.Int32))
			c.(*atomic.Int32).Add(1)
		},
		ChatGPT: func(id string, cfg *chatgptauth.Config) {
			c, _ := e.made.LoadOrStore(id, new(atomic.Int32))
			c.(*atomic.Int32).Add(1)
			cfg.Transport = &mapTransport{target: target, base: &http.Transport{Proxy: nil}}
			cfg.Sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
			cfg.LoginTimeout = 30 * time.Second
			if d := e.loginTimeout.Load(); d > 0 {
				cfg.LoginTimeout = time.Duration(d)
			}
		},
	})
	t.Cleanup(e.m.Close)
	// registered after the Manager's Close, so it runs first: every test is
	// checked for leaks in its logs and in what it looked at
	t.Cleanup(e.assertNoLeak)
	return e
}

func (e *env) clients(id string) int32 {
	if c, ok := e.made.Load(id); ok {
		return c.(*atomic.Int32).Load()
	}
	return 0
}

// codexHook is Options.Codex of the env: the codex fake server, instant
// sleeps, any free callback port (the registered ports are codexauth's own
// test); it records whether the Manager had set the ports.
func (e *env) codexHook(id string, cfg *codexauth.Config) {
	c, _ := e.cxMade.LoadOrStore(id, new(atomic.Int32))
	c.(*atomic.Int32).Add(1)
	if cfg.CallbackPorts != nil {
		e.portsSet.Store(true)
	}
	target, _ := url.Parse(e.cx.srv.URL)
	cfg.Transport = &mapTransport{target: target, base: &http.Transport{Proxy: nil}}
	cfg.Sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	cfg.CallbackPorts = []int{0}
	cfg.LoginTimeout = 30 * time.Second
	if d := e.loginTimeout.Load(); d > 0 {
		cfg.LoginTimeout = time.Duration(d)
	}
}

func (e *env) codexClients(id string) int32 {
	if c, ok := e.cxMade.Load(id); ok {
		return c.(*atomic.Int32).Load()
	}
	return 0
}

func (e *env) signedInOf(id string) int32 {
	if c, ok := e.signedIn.Load(id); ok {
		return c.(*atomic.Int32).Load()
	}
	return 0
}

func (e *env) changesOf(id string) int32 {
	if c, ok := e.changes.Load(id); ok {
		return c.(*atomic.Int32).Load()
	}
	return 0
}

// note records v (an error, an Account, a LoginStatus, …) for the leak
// check and returns it.
func (e *env) note(v any) {
	e.seenMu.Lock()
	e.seen = append(e.seen, v)
	e.seenMu.Unlock()
}

// assertNoLeak: no secret in the logs, nor in any text of what the test
// looked at (errors with their Unwrap chains, statuses, accounts).
func (e *env) assertNoLeak() {
	t := e.t
	e.seenMu.Lock()
	vals := append([]any(nil), e.seen...)
	e.seenMu.Unlock()
	texts := []string{e.logs.String()}
	for _, v := range vals {
		texts = append(texts, fmt.Sprintf("%v %+v %#v %s", v, v, v, v))
		var buf bytes.Buffer
		slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "v", v)
		texts = append(texts, buf.String())
		if err, ok := v.(error); ok {
			for x := err; x != nil; x = errors.Unwrap(x) {
				texts = append(texts, x.Error(), fmt.Sprintf("%+v %#v", x, x))
			}
		}
	}
	for _, s := range append(e.fa.secrets(), e.cx.secrets()...) {
		for _, txt := range texts {
			if strings.Contains(txt, s) {
				t.Errorf("secret %q leaked into %q", s, txt)
				return
			}
		}
	}
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// stored is a credential JSON as chatgptauth stores it.
func stored(refresh string) []byte {
	scopes := strings.Fields(chatgptauth.Scope)
	sortStrings(scopes)
	b, _ := json.Marshal(map[string]any{"v": 1, "refresh_token": refresh, "client_id": testIssued, "sub": testSub,
		"account_label": testEmail, "scopes": scopes, "signed_in_at": time.Now().UTC().Format(time.RFC3339),
		"issued_at": time.Now().UTC().Format(time.RFC3339)})
	return b
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// seedCredential stores a signed-in credential for id (its refresh token
// live at the fake server unless it is unknownRefres).
func (e *env) seedCredential(id, refresh string) {
	e.t.Helper()
	if refresh != unknownRefres {
		e.fa.seed(refresh)
	}
	if err := e.raw.(db.OAuthCredentialStore).PutOAuthCredential(context.Background(),
		db.OAuthCredential{ProviderID: id, Track: db.OAuthTrackSIWC, Secret: stored(refresh)}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) hasCredential(id string) bool {
	e.t.Helper()
	ok, err := e.raw.(db.OAuthCredentialStore).HasOAuthCredential(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return ok
}

// login runs a whole sign-in of id through the fake authorization page and
// waits for its end.
func (e *env) login(id string) LoginStatus {
	e.t.Helper()
	st, err := e.m.StartLogin(ctxT(e.t), id, oauthkit.PageText{})
	if err != nil || st.State != LoginWaiting || st.AuthURL == "" {
		e.t.Fatalf("StartLogin: %v %v", st, err)
	}
	e.note(st)
	browserGet(e.t, e.fa.authorize(e.t, st.AuthURL))
	return e.waitLogin(id)
}

// waitLogin waits until id's sign-in is no longer in progress.
func (e *env) waitLogin(id string) LoginStatus {
	e.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		st := e.m.LoginStatus(id)
		if !st.Active() {
			e.note(st)
			if st.Err != nil {
				e.note(st.Err)
			}
			return st
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("the sign-in of %s did not end: %v", id, st)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// eventually waits for cond.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// wantKind fails unless err is an *Error of kind; it records err.
func (e *env) wantKind(err error, kind Kind) *Error {
	e.t.Helper()
	e.note(err)
	var se *Error
	if !errors.As(err, &se) || se.Kind != kind {
		e.t.Fatalf("err = %v, want kind %s", err, kind)
	}
	return se
}

// withKey sets the process's data key for one test.
func withKey(t *testing.T, b byte) {
	t.Helper()
	if err := secrets.SetKey(bytes.Repeat([]byte{b}, secrets.KeySize)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(secrets.ResetForTest)
}
