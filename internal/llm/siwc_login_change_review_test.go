// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

// Review P2-SIWC (2026-12-01): a chatgpt_plan ("Sign in with ChatGPT")
// request admitted while one ChatGPT account (A) is signed in, when before it
// is sent — or before its answer is read — the user signs out, signs in to
// another account (B), or the token is renewed. The codex_compat track pins
// every attempt to the sign-in it was admitted with (codexSession,
// Manager.CodexLoginMarker); these tests ask the same questions of the
// official track.
//
// Everything real except the two servers: chatgptauth.Client inside
// subauth.Manager over a real database, HTTPClient.Complete / ProbeCatalog /
// TestConnection, and the scheduler's real API pool (sched.Pool) behind a
// thin gate. auth.openai.com is a loopback fake with two accounts whose
// tokens say which account (and which sign-in) they belong to;
// api.openai.com is llmtest's in-process Responses endpoint. Every value is
// an obvious fake.
//
// An error marked "DEFECT" is raised only when the behaviour it names
// happens (red on the code reviewed: the defect is real); "CONTROL" checks
// must pass whatever a fix does; "RECORD" pins the current behaviour; the
// "SIBLING" test asks the same of codex_compat with its own fake sign-in.
// The sign-out windows of (b1) and (f2) are opened with test hooks (the sent
// hook, a wrapper after Token); every other window is a real wait: the API
// pool's slot, the retry's backoff, an answer still on the wire.

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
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
	"lectureflow/internal/config"
	"lectureflow/internal/db"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/oauthkit"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
)

// ---- two accounts at a fake auth.openai.com ----

const (
	p2sAuthHost = "auth.openai.com"
	p2sIssued   = "oaiapp_test_client_p2s_0001"
	p2sKID      = "test-p2s-key-1"
)

type p2sAccount struct{ name, sub, email string }

var (
	p2sA = p2sAccount{"A", "sub_test_p2s_account_a", "p2s_account_a@example.invalid"}
	p2sB = p2sAccount{"B", "sub_test_p2s_account_b", "p2s_account_b@example.invalid"}
)

var (
	p2sKeyOnce sync.Once
	p2sKey     *rsa.PrivateKey
)

func p2sSigningKey() *rsa.PrivateKey {
	p2sKeyOnce.Do(func() {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		p2sKey = k
	})
	return p2sKey
}

func p2sB64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func p2sJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type p2sCode struct {
	clientID, challenge, redirect, nonce string
	acct                                 p2sAccount
}

// p2sAuth is auth.openai.com for two accounts: discovery, keys, the code
// exchange (the account is the one the authorization page was played as),
// refresh with rotation, revocation. Every sign-in is a grant; a grant's
// tokens all name its account, and revoking its refresh token revokes it.
type p2sAuth struct {
	srv *httptest.Server

	mu        sync.Mutex
	n         int
	codes     map[string]p2sCode
	live      map[string]int // live refresh token → grant
	grantAcct map[int]string // grant → account name
	grantOf   map[string]int // every access token handed out → grant
	revoked   map[int]bool   // grants whose refresh token was revoked
	refreshes int
}

func newP2SAuth(t *testing.T) *p2sAuth {
	t.Helper()
	f := &p2sAuth{codes: map[string]p2sCode{}, live: map[string]int{}, grantAcct: map[int]string{}, grantOf: map[string]int{}, revoked: map[int]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		base := "https://" + p2sAuthHost
		p2sJSON(w, http.StatusOK, map[string]any{"issuer": base, "token_endpoint": base + "/api/accounts/oauth/token",
			"jwks_uri": base + "/.well-known/jwks.json", "revocation_endpoint": base + "/oauth/revoke"})
	})
	mux.HandleFunc("/.well-known/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		pub := p2sSigningKey().PublicKey
		p2sJSON(w, http.StatusOK, map[string]any{"keys": []map[string]any{{"kty": "RSA", "kid": p2sKID, "use": "sig", "alg": "RS256",
			"n": p2sB64(pub.N.Bytes()), "e": p2sB64(big.NewInt(int64(pub.E)).Bytes())}}})
	})
	mux.HandleFunc("/api/accounts/oauth/token", f.token)
	mux.HandleFunc("/oauth/revoke", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		if g, ok := f.live[r.PostForm.Get("token")]; ok {
			delete(f.live, r.PostForm.Get("token"))
			f.revoked[g] = true
		}
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *p2sAuth) issueLocked(grant int) (refresh, access string) {
	acct := f.grantAcct[grant]
	f.n++
	refresh = fmt.Sprintf("tok_test_p2s_refresh_%s_%d", acct, f.n)
	f.n++
	access = fmt.Sprintf("tok_test_p2s_access_%s_%d", acct, f.n)
	f.live[refresh] = grant
	f.grantOf[access] = grant
	return refresh, access
}

func (f *p2sAuth) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	form := r.PostForm
	f.mu.Lock()
	defer f.mu.Unlock()
	switch form.Get("grant_type") {
	case "authorization_code":
		g, ok := f.codes[form.Get("code")]
		delete(f.codes, form.Get("code"))
		if !ok || form.Get("client_id") != g.clientID || oauthkit.ChallengeS256(form.Get("code_verifier")) != g.challenge || form.Get("redirect_uri") != g.redirect {
			p2sJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
			return
		}
		f.n++
		grant := f.n
		f.grantAcct[grant] = g.acct.name
		rt, at := f.issueLocked(grant)
		p2sJSON(w, http.StatusOK, map[string]any{"token_type": "Bearer", "expires_in": 3600, "access_token": at, "refresh_token": rt,
			"id_token": f.idToken(g.clientID, g.nonce, g.acct), "scope": chatgptauth.Scope})
	case "refresh_token":
		f.refreshes++
		grant, ok := f.live[form.Get("refresh_token")]
		if !ok {
			p2sJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
			return
		}
		delete(f.live, form.Get("refresh_token"))
		rt, at := f.issueLocked(grant)
		p2sJSON(w, http.StatusOK, map[string]any{"token_type": "Bearer", "expires_in": 3600, "access_token": at, "refresh_token": rt})
	default:
		p2sJSON(w, http.StatusBadRequest, map[string]any{"error": "unsupported_grant_type"})
	}
}

func (f *p2sAuth) idToken(clientID, nonce string, acct p2sAccount) string {
	hdr, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": p2sKID, "typ": "JWT"})
	now := time.Now()
	cl, _ := json.Marshal(map[string]any{"iss": "https://" + p2sAuthHost, "aud": clientID, "sub": acct.sub, "email": acct.email,
		"exp": now.Add(time.Hour).Unix(), "iat": now.Unix(), "nonce": nonce})
	input := p2sB64(hdr) + "." + p2sB64(cl)
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p2sSigningKey(), crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	return input + "." + p2sB64(sig)
}

// authorize plays the authorization page as acct: the callback URL the
// browser is sent to.
func (f *p2sAuth) authorize(t *testing.T, authURL string, acct p2sAccount) string {
	t.Helper()
	u, err := url.Parse(authURL)
	if err != nil || u.Host != p2sAuthHost {
		t.Fatalf("authorization URL: %v", err)
	}
	q := u.Query()
	f.mu.Lock()
	defer f.mu.Unlock()
	clientID := q.Get("client_id")
	cb := url.Values{"state": {q.Get("state")}, "scope": {chatgptauth.Scope}}
	if clientID == chatgptauth.DynamicClientID {
		clientID = p2sIssued
		cb.Set("client_id", p2sIssued)
	}
	f.n++
	code := fmt.Sprintf("code_test_p2s_%d", f.n)
	f.codes[code] = p2sCode{clientID: clientID, challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri"), nonce: q.Get("nonce"), acct: acct}
	cb.Set("code", code)
	return q.Get("redirect_uri") + "?" + cb.Encode()
}

// who is the account an access token was issued to ("" = none of this
// server's) and whether that sign-in has been revoked.
func (f *p2sAuth) who(access string) (acct string, revoked bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g, ok := f.grantOf[access]
	if !ok {
		return "", false
	}
	return f.grantAcct[g], f.revoked[g]
}

func (f *p2sAuth) refreshCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refreshes
}

// p2sMapTransport sends https://auth.openai.com to the fake server.
type p2sMapTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (m p2sMapTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.EqualFold(req.URL.Host, p2sAuthHost) {
		return nil, fmt.Errorf("p2s test transport: unexpected host %q", req.URL.Host)
	}
	r2 := req.Clone(req.Context())
	r2.URL.Scheme, r2.URL.Host, r2.Host = m.target.Scheme, m.target.Host, m.target.Host
	return m.base.RoundTrip(r2)
}

// ---- gates ----

// p2sGate stops the code that passes it until the test opens it.
type p2sGate struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func newP2SGate() *p2sGate {
	return &p2sGate{entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *p2sGate) pass(ctx context.Context) error {
	g.once.Do(func() { close(g.entered) })
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *p2sGate) await(t *testing.T, what string) {
	t.Helper()
	select {
	case <-g.entered:
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func (g *p2sGate) open() { close(g.release) }

// p2sPool is the scheduler's real API pool with a gate in front of chosen
// Acquire calls (a request waiting for its slot) and a record of the wait
// signals the wire noted.
type p2sPool struct {
	real  *sched.Pool
	phase func() string

	mu       sync.Mutex
	acquires int
	gates    map[int]*p2sGate
	seen     map[int]chan struct{}
	waits    []string
}

func (p *p2sPool) gate(n int) *p2sGate {
	g := newP2SGate()
	p.mu.Lock()
	p.gates[n] = g
	p.mu.Unlock()
	return g
}

// entered is closed when Acquire number n is called.
func (p *p2sPool) entered(n int) <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seen[n] == nil {
		p.seen[n] = make(chan struct{})
	}
	return p.seen[n]
}

func (p *p2sPool) Acquire(ctx context.Context, provider string) (func(), error) {
	p.mu.Lock()
	p.acquires++
	n := p.acquires
	g := p.gates[n]
	if p.seen[n] == nil {
		p.seen[n] = make(chan struct{})
	}
	close(p.seen[n])
	p.mu.Unlock()
	if g != nil {
		if err := g.pass(ctx); err != nil {
			return nil, err
		}
	}
	return p.real.Acquire(ctx, provider)
}

func (p *p2sPool) NoteProviderWait(err error) bool {
	if w, ok := sched.AsProviderWait(err); ok {
		p.mu.Lock()
		p.waits = append(p.waits, w.Reason+"@"+p.phase())
		p.mu.Unlock()
	}
	return p.real.NoteProviderWait(err)
}

func (p *p2sPool) Throttled(provider string, sent time.Time) { p.real.Throttled(provider, sent) }
func (p *p2sPool) Succeeded(provider string)                 { p.real.Succeeded(provider) }

func (p *p2sPool) noted() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.waits...)
}

// p2sSend is one request as it was handed to the transport.
type p2sSend struct {
	method, path string
	acct         string // the account its access token was issued to
	revoked      bool   // that sign-in was already revoked at the server
	phase        string // the sign-in as the test last completed it: none, A, signed-out, B
	token        string
}

// p2sWire is api.openai.com: it records every request and passes it to
// llmtest's Responses endpoint; a request can be held there (its answer
// comes late), and with rejectRevoked a token of a revoked sign-in gets 401.
type p2sWire struct {
	inner         http.RoundTripper
	auth          *p2sAuth
	phase         func() string
	rejectRevoked bool

	mu    sync.Mutex
	sends []p2sSend
	holds map[int]*p2sGate
}

func (w *p2sWire) hold(n int) *p2sGate {
	g := newP2SGate()
	w.mu.Lock()
	w.holds[n] = g
	w.mu.Unlock()
	return g
}

func (w *p2sWire) RoundTrip(req *http.Request) (*http.Response, error) {
	tok := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	acct, revoked := w.auth.who(tok)
	w.mu.Lock()
	w.sends = append(w.sends, p2sSend{method: req.Method, path: req.URL.Path, acct: acct, revoked: revoked, phase: w.phase(), token: tok})
	g := w.holds[len(w.sends)]
	reject := w.rejectRevoked
	w.mu.Unlock()
	if g != nil {
		if err := g.pass(req.Context()); err != nil {
			return nil, err
		}
	}
	if _, nowRevoked := w.auth.who(tok); reject && nowRevoked {
		if req.Body != nil {
			_, _ = io.Copy(io.Discard, req.Body)
			req.Body.Close()
		}
		return &http.Response{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header:  http.Header{"Content-Type": {"application/json"}},
			Body:    io.NopCloser(strings.NewReader(`{"error":{"code":"invalid_token","message":"p2s: the sign-in was revoked"}}`)),
			Request: req}, nil
	}
	return w.inner.RoundTrip(req)
}

func (w *p2sWire) all() []p2sSend {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]p2sSend(nil), w.sends...)
}

func p2sDescribe(sends []p2sSend) string {
	var b strings.Builder
	for i, s := range sends {
		fmt.Fprintf(&b, "[#%d %s %s token_of=%q sign_in_revoked=%t phase_at_send=%s] ", i+1, s.method, s.path, s.acct, s.revoked, s.phase)
	}
	if b.Len() == 0 {
		return "none"
	}
	return b.String()
}

// ---- the environment ----

type p2sEnv struct {
	t      *testing.T
	ctx    context.Context
	st     db.Store
	set    *settings.Service
	p      model.Provider
	auth   *p2sAuth
	m      *subauth.Manager
	resp   *llmtest.ResponsesServer
	wire   *p2sWire
	pool   *p2sPool
	hc     *http.Client
	c      *HTTPClient
	rec    *fakeSubRecorder
	phaseV atomic.Value
	offset atomic.Int64 // the login clients' clock, ahead of the wall clock by this
	binds  atomic.Int32 // calls of the passive plan usage binder
}

func newP2SEnv(t *testing.T, maxConcurrency int) *p2sEnv {
	t.Helper()
	return newP2SEnvPool(t, maxConcurrency, false)
}

// newP2SEnvPool is newP2SEnv; direct gives the client the scheduler's real
// *sched.Pool itself, as the application does (cmd/lectureflow/app.go), with
// no gate in front of it (e.pool.gate and e.pool.noted then see nothing).
func newP2SEnvPool(t *testing.T, maxConcurrency int, direct bool) *p2sEnv {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	st, err := db.Open(filepath.Join(t.TempDir(), "p2s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.SetKV(ctx, model.KVSettingsImported, "1"); err != nil {
		t.Fatal(err)
	}
	set, err := settings.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	set.Config().DataDir = t.TempDir()
	name, typ := "Plan (P2-SIWC review)", model.ProviderChatGPTPlan
	in := settings.ProviderInput{Name: &name, Type: &typ}
	if maxConcurrency > 0 {
		in.MaxConcurrency = &maxConcurrency
	}
	p, err := set.CreateProvider(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	e := &p2sEnv{t: t, ctx: ctx, st: st, set: set, p: p, auth: newP2SAuth(t)}
	e.phaseV.Store("none")
	target, _ := url.Parse(e.auth.srv.URL)
	e.m = subauth.New(subauth.Options{
		Store: st, Settings: set, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		ChatGPT: func(_ string, cfg *chatgptauth.Config) {
			cfg.Transport = p2sMapTransport{target: target, base: &http.Transport{Proxy: nil}}
			cfg.Sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
			cfg.LoginTimeout = 30 * time.Second
			cfg.Now = func() time.Time { return time.Now().Add(time.Duration(e.offset.Load())) }
		},
	})
	t.Cleanup(e.m.Close)
	e.resp = llmtest.NewResponses(t)
	e.wire = &p2sWire{inner: e.resp.Transport(), auth: e.auth, phase: e.phase, holds: map[int]*p2sGate{}}
	e.hc = &http.Client{Transport: e.wire}
	e.pool = &p2sPool{real: sched.NewPoolWithSettings(st, set, sched.PoolOptions{}), phase: e.phase,
		gates: map[int]*p2sGate{}, seen: map[int]chan struct{}{}}
	var api sched.APIPool = e.pool
	if direct {
		api = e.pool.real
	}
	e.c = NewWithSettings(set, api, nil, "", e.hc)
	e.c.Backoff = []time.Duration{time.Millisecond, time.Millisecond}
	e.c.SetSubscriptionAuth(e.m)
	t.Cleanup(func() { e.c.SetSubscriptionAuth(nil) })
	e.rec = &fakeSubRecorder{}
	e.c.SetSubscriptionRecorder(e.rec)
	e.c.SetPlanUsageLoginBinder(func(string, <-chan struct{}) (func(model.PlanUsage), func() bool) {
		e.binds.Add(1)
		return nil, nil
	})
	old := probeHTTP
	probeHTTP = e.hc
	t.Cleanup(func() { probeHTTP = old })
	return e
}

func (e *p2sEnv) phase() string { return e.phaseV.Load().(string) }

// signIn runs a whole sign-in through the fake authorization page as acct
// (over whatever is signed in now) and checks the account shown after it.
func (e *p2sEnv) signIn(acct p2sAccount) {
	e.t.Helper()
	st, err := e.m.StartLogin(e.ctx, e.p.ID, oauthkit.PageText{})
	if err != nil || st.State != subauth.LoginWaiting || st.AuthURL == "" {
		e.t.Fatalf("StartLogin as %s: %v %v", acct.name, st, err)
	}
	cb := e.auth.authorize(e.t, st.AuthURL, acct)
	cl := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 10 * time.Second}
	r, err := cl.Get(cb) // the browser following the redirect to the loopback listener
	if err != nil {
		e.t.Fatalf("browser: %v", err)
	}
	_, _ = io.Copy(io.Discard, r.Body)
	r.Body.Close()
	deadline := time.Now().Add(20 * time.Second)
	for {
		ls := e.m.LoginStatus(e.p.ID)
		if !ls.Active() {
			if ls.State != subauth.LoginDone {
				e.t.Fatalf("the sign-in as %s ended %v", acct.name, ls)
			}
			break
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("the sign-in as %s did not end", acct.name)
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.wantAccount(acct)
	e.phaseV.Store(acct.name)
}

func (e *p2sEnv) wantAccount(acct p2sAccount) {
	e.t.Helper()
	a, err := e.m.Account(e.ctx, e.p.ID)
	if err != nil || a.State != subauth.AuthSignedIn || a.Label != acct.email {
		e.t.Fatalf("want signed in as %s: state %s, is it %s: %t, err %v", acct.name, a.State, acct.name, a.Label == acct.email, err)
	}
}

// signOut signs the provider out (revocation confirmed, credential cleared).
func (e *p2sEnv) signOut() {
	e.t.Helper()
	res, err := e.m.Logout(e.ctx, e.p.ID)
	if err != nil || !res.HadCredential || !res.Revoked {
		e.t.Fatalf("sign-out: had %t revoked %t err %v", res.HadCredential, res.Revoked, err)
	}
	e.phaseV.Store("signed-out")
}

// switchToB: the user signs in to account B, after signing out of A or
// directly over A (the page offers "sign in again" while signed in).
func (e *p2sEnv) switchToB(signOutFirst bool) {
	e.t.Helper()
	if signOutFirst {
		e.signOut()
	}
	e.signIn(p2sB)
}

type p2sResult struct {
	res Result
	err error
}

func (e *p2sEnv) goComplete(ctx context.Context) <-chan p2sResult {
	ch := make(chan p2sResult, 1)
	go func() {
		res, err := e.c.Complete(WithTarget(ctx, model.LLMSnapshot{ProviderID: e.p.ID, Model: subModel}), "summary", "SYSTEM", "USER", false)
		ch <- p2sResult{res, err}
	}()
	return ch
}

func (e *p2sEnv) wait(ch <-chan p2sResult) p2sResult {
	e.t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(60 * time.Second):
		e.t.Fatal("the call did not return")
		return p2sResult{}
	}
}

func (e *p2sEnv) posts() []p2sSend {
	var out []p2sSend
	for _, s := range e.wire.all() {
		if s.method == http.MethodPost {
			out = append(out, s)
		}
	}
	return out
}

// waitOf is the provider's hold in the real API pool ("" = none).
func (e *p2sEnv) waitOf() string {
	if w, ok := e.pool.real.ProviderWaits()[e.p.ID]; ok {
		return w.WaitingFor()
	}
	return ""
}

func (e *p2sEnv) log(r p2sResult) {
	e.t.Helper()
	e.t.Logf("call: err code %q (permanent %t); requests: %s; wait signals noted: %v; provider hold now: %q",
		codeOf(r.err), sched.IsPermanent(r.err), p2sDescribe(e.wire.all()), e.pool.noted(), e.waitOf())
}

// noPostWithB fails when any inference request carried account B's token.
func (e *p2sEnv) noPostWithB(what string) {
	e.t.Helper()
	for _, s := range e.posts() {
		if s.acct == p2sB.name {
			e.t.Errorf("DEFECT P2-SIWC%s: a request admitted while account A was signed in went out with account B's access token (phase at send %s)", what, s.phase)
			return
		}
	}
}

// noAAfterSignOut fails when a request carrying A's token was handed to the
// transport after A's sign-out had returned.
func (e *p2sEnv) noAAfterSignOut(what string) {
	e.t.Helper()
	for _, s := range e.wire.all() {
		if s.acct == p2sA.name && (s.phase == "signed-out" || s.phase == p2sB.name) {
			e.t.Errorf("DEFECT P2-SIWC%s: %s %s carrying account A's access token was handed to the transport after A's sign-out had completed (phase %s; A's sign-in already revoked at the server: %t)",
				what, s.method, s.path, s.phase, s.revoked)
			return
		}
	}
}

var (
	p2s401       = llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: http.StatusUnauthorized, Body: `{"error":{"code":"invalid_token","message":"p2s"}}`}
	p2s500       = llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: http.StatusInternalServerError, Body: `{"error":{"code":"server_error","message":"p2s"}}`}
	p2sPlanLimit = llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: http.StatusTooManyRequests,
		Body: `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"p2s: plan used up"}}`}
)

func p2sModes() []struct {
	name         string
	signOutFirst bool
} {
	return []struct {
		name         string
		signOutFirst bool
	}{{"sign_out_then_sign_in_as_B", true}, {"sign_in_as_B_over_A", false}}
}

// ---- (a) admitted under A, sent after the switch to B ----

// The request entered Complete and waits for its API pool slot while A is
// signed in; the user switches to B; then the slot comes.
func TestP2SIWCAdmittedUnderANotSentWithB(t *testing.T) {
	for _, mode := range p2sModes() {
		t.Run(mode.name, func(t *testing.T) {
			e := newP2SEnv(t, 0)
			e.signIn(p2sA)
			g := e.pool.gate(1)
			done := e.goComplete(e.ctx)
			g.await(t, "the admitted request at its API pool slot")
			e.switchToB(mode.signOutFirst)
			g.open()
			r := e.wait(done)
			e.log(r)
			e.noPostWithB("(a)")
		})
	}
}

// Production reachability of (a) with nothing but the real pool: concurrency
// 1, one request streams under A, a second one of the same provider queues
// for the slot; the user switches to B before the first answer ends.
func TestP2SIWCQueuedBehindSlotSentWithB(t *testing.T) {
	e := newP2SEnv(t, 1)
	e.signIn(p2sA)
	first := e.wire.hold(1) // its answer is still coming
	r1c := e.goComplete(e.ctx)
	first.await(t, "the first request on the wire")
	r2c := e.goComplete(e.ctx)
	select {
	case <-e.pool.entered(2):
	case <-time.After(20 * time.Second):
		t.Fatal("the second request did not ask for a slot")
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(e.wire.all()); n != 1 {
		t.Fatalf("precondition: %d requests sent while the provider's only slot was taken", n)
	}
	e.switchToB(true)
	first.open()
	r1, r2 := e.wait(r1c), e.wait(r2c)
	t.Logf("first: err %q; second: err %q", codeOf(r1.err), codeOf(r2.err))
	e.log(r2)
	e.noPostWithB("(a, real pool queue)")
}

// ---- (b) sign-out only ----

func TestP2SIWCNothingSentWithAAfterSignOut(t *testing.T) {
	// The request was built with A's token (the sent hook runs right before
	// the hand-off); the sign-out completes before the hand-off.
	t.Run("token_read_then_sign_out_before_handoff", func(t *testing.T) {
		e := newP2SEnv(t, 0)
		e.signIn(p2sA)
		g := newP2SGate()
		ctx := WithSentHook(e.ctx, func() { _ = g.pass(e.ctx) })
		done := e.goComplete(ctx)
		g.await(t, "the request built with A's token")
		e.signOut()
		g.open()
		r := e.wait(done)
		e.log(r)
		e.noAAfterSignOut("(b1)")
	})
	// A 401 under A, the renewal (same account) gives a new token kept in the
	// call for its resend; the resend waits for a slot; the sign-out completes
	// meanwhile (optionally B signs in too).
	for _, then := range []string{"sign_out", "sign_out_and_sign_in_as_B"} {
		t.Run("renewed_token_kept_across_"+then, func(t *testing.T) {
			e := newP2SEnv(t, 0)
			e.signIn(p2sA)
			e.resp.Next(p2s401)
			g := e.pool.gate(2) // the resend's slot
			done := e.goComplete(e.ctx)
			g.await(t, "the resend after A's renewal")
			e.signOut()
			if then != "sign_out" {
				e.signIn(p2sB)
			}
			g.open()
			r := e.wait(done)
			e.log(r)
			e.noAAfterSignOut("(b2)")
		})
	}
}

// ---- (c) controls: the same account's renewal must keep working ----

func TestP2SIWCSameAccountRenewalStillWorks(t *testing.T) {
	t.Run("401_renewed_and_resent", func(t *testing.T) {
		e := newP2SEnv(t, 0)
		e.signIn(p2sA)
		e.resp.Next(p2s401)
		r := e.wait(e.goComplete(e.ctx))
		e.log(r)
		ps := e.posts()
		if r.err != nil || len(ps) != 2 || ps[0].acct != p2sA.name || ps[1].acct != p2sA.name || ps[0].token == ps[1].token {
			t.Errorf("CONTROL (c1) broken: err %v, requests %s", r.err, p2sDescribe(ps))
		}
	})
	t.Run("expired_while_queued_refreshed", func(t *testing.T) {
		e := newP2SEnv(t, 0)
		e.signIn(p2sA)
		g := e.pool.gate(1)
		done := e.goComplete(e.ctx)
		g.await(t, "the admitted request at its slot")
		before := e.auth.refreshCount()
		e.offset.Store(int64(2 * time.Hour)) // A's access token ended while the request waited
		g.open()
		r := e.wait(done)
		e.log(r)
		ps := e.posts()
		if r.err != nil || len(ps) != 1 || ps[0].acct != p2sA.name || e.auth.refreshCount() != before+1 {
			t.Errorf("CONTROL (c2) broken: err %v, refreshes %d → %d, requests %s", r.err, before, e.auth.refreshCount(), p2sDescribe(ps))
		}
	})
}

// ---- (d) retry after a retryable failure ----

// The first attempt under A gets HTTP 500; while the call waits for its
// retry the user switches to B.
func TestP2SIWCRetryAfterSwitchNotSentWithB(t *testing.T) {
	for _, mode := range p2sModes() {
		t.Run(mode.name, func(t *testing.T) {
			e := newP2SEnv(t, 0)
			e.signIn(p2sA)
			e.resp.Next(p2s500)
			g := newP2SGate()
			e.c.Sleep = func(ctx context.Context, _ time.Duration) error { return g.pass(ctx) }
			done := e.goComplete(e.ctx)
			g.await(t, "the backoff after A's failed attempt")
			e.switchToB(mode.signOutFirst)
			g.open()
			r := e.wait(done)
			e.log(r)
			e.noPostWithB("(d)")
		})
	}
}

// ---- (e) A's answers that arrive after B signed in ----

func TestP2SIWCLateAnswerOfAAfterB(t *testing.T) {
	// A used-up plan answered to A's request after B signed in.
	t.Run("plan_limit_does_not_hold_B", func(t *testing.T) {
		e := newP2SEnv(t, 0)
		e.signIn(p2sA)
		e.resp.Next(p2sPlanLimit)
		h := e.wire.hold(1)
		done := e.goComplete(e.ctx)
		h.await(t, "A's request on the wire")
		e.switchToB(true)
		h.open()
		r := e.wait(done)
		e.log(r)
		e.wantAccount(p2sB) // B is not signed out
		// A fix may stop the call some other way; what must not happen is
		// A's used-up plan holding the provider that B's sign-in now serves.
		if w := e.waitOf(); strings.HasPrefix(w, model.WaitPlanLimit) {
			t.Errorf("DEFECT P2-SIWC(e1): A's late plan-limit answer put the provider, now signed in as B, into the wait %q", w)
		}
	})
	// A 401 answered to A's request after B signed in: the renewal is asked
	// with A's rejected token.
	t.Run("401_not_resent_with_B", func(t *testing.T) {
		e := newP2SEnv(t, 0)
		e.signIn(p2sA)
		e.resp.Next(p2s401)
		h := e.wire.hold(1)
		done := e.goComplete(e.ctx)
		h.await(t, "A's request on the wire")
		e.switchToB(true)
		h.open()
		r := e.wait(done)
		e.log(r)
		e.wantAccount(p2sB) // B is not signed out
		e.noPostWithB("(e2)")
	})
	// A's renewed token, kept for the resend across the switch, is refused by
	// the service (its sign-in was revoked at the sign-out).
	t.Run("stale_renewed_token_of_A_does_not_put_B_into_provider_auth", func(t *testing.T) {
		e := newP2SEnv(t, 0)
		e.wire.rejectRevoked = true
		e.signIn(p2sA)
		e.resp.Next(p2s401)
		g := e.pool.gate(2) // the resend's slot
		done := e.goComplete(e.ctx)
		g.await(t, "the resend after A's renewal")
		e.switchToB(true)
		g.open()
		r := e.wait(done)
		e.log(r)
		e.wantAccount(p2sB)
		// The defect is the refusal of A's stale token (sent while B is
		// signed in) being taken as B's sign-in refused; a fix that stops the
		// call before sending may still choose a sign-in wait of its own.
		staleSent := false
		for _, s := range e.posts() {
			staleSent = staleSent || s.acct == p2sA.name && s.phase == p2sB.name
		}
		if w := e.waitOf(); staleSent && w == model.WaitProviderAuth {
			t.Errorf("DEFECT P2-SIWC(e3): the provider, signed in as B, now waits for %q because A's stale token, sent after B signed in, was refused", w)
		}
	})
	// An answer with usage read after B signed in: what is recorded.
	t.Run("usage_of_late_answer", func(t *testing.T) {
		e := newP2SEnv(t, 0)
		e.signIn(p2sA)
		h := e.wire.hold(1)
		done := e.goComplete(e.ctx)
		h.await(t, "A's request on the wire")
		e.switchToB(true)
		h.open()
		r := e.wait(done)
		e.log(r)
		recs := e.rec.all()
		for _, u := range recs {
			t.Logf("recorded: this provider %t, prompt %d, cached %d, completion %d, missing %t, equiv cost set %t", u.ProviderID == e.p.ID,
				u.PromptTokens, u.CacheHitTokens, u.CompletionTokens, u.UsageMissing, u.EquivCost != nil)
		}
		t.Logf("passive plan usage binder calls: %d", e.binds.Load())
		// Record of the current behaviour: one provider-level record, no
		// sign-in in it, no account usage asked for.
		if r.err != nil || len(recs) != 1 || recs[0].ProviderID != e.p.ID || recs[0].UsageMissing || e.binds.Load() != 0 {
			t.Errorf("RECORD (e4) changed: err %v, %d records, binder calls %d", r.err, len(recs), e.binds.Load())
		}
	})
	// Control: a 401 after a plain sign-out (no other account) asks for a
	// sign-in and sends nothing more.
	t.Run("control_401_after_sign_out_only", func(t *testing.T) {
		e := newP2SEnv(t, 0)
		e.signIn(p2sA)
		e.resp.Next(p2s401)
		h := e.wire.hold(1)
		done := e.goComplete(e.ctx)
		h.await(t, "A's request on the wire")
		e.signOut()
		h.open()
		r := e.wait(done)
		e.log(r)
		if len(e.posts()) != 1 || codeOf(r.err) != CodeSubSignInNeeded || e.waitOf() != model.WaitProviderAuth {
			t.Errorf("CONTROL (e5) broken: %d requests, code %q, hold %q", len(e.posts()), codeOf(r.err), e.waitOf())
		}
	})
}

// ---- (f) the catalog and "测试连接" ----

// p2sAfterToken is the real sign-in manager with a hook after each token
// read (the probes have no sent hook). Phase 2 fixture fix: the admitted
// official path reads its token with SIWCRequestToken (bound to the admitted
// sign-in), no longer with Token; both are wrapped, so the hook runs after
// whichever read the wire makes, and the manager's own checks stay as they
// are.
type p2sAfterToken struct {
	*subauth.Manager
	after func()
}

func (s p2sAfterToken) Token(ctx context.Context, id string) (string, error) {
	tok, err := s.Manager.Token(ctx, id)
	if s.after != nil {
		s.after()
	}
	return tok, err
}

func (s p2sAfterToken) SIWCRequestToken(ctx context.Context, id string, login <-chan struct{}, rejected string) (string, error) {
	tok, err := s.Manager.SIWCRequestToken(ctx, id, login, rejected)
	if s.after != nil {
		s.after()
	}
	return tok, err
}

func TestP2SIWCCatalogAcrossSignIns(t *testing.T) {
	// "探测模型" started while A is signed in; its answer comes after the
	// switch to B; the API handler stores what it got (SetProbedModelsFor,
	// r4 D3, with the provider as read when the click arrived).
	t.Run("late_catalog_of_A_stored_after_B", func(t *testing.T) {
		e := newP2SEnv(t, 0)
		e.signIn(p2sA)
		from := e.p
		h := e.wire.hold(1)
		type out struct {
			cat []model.CatalogModel
			err error
		}
		ch := make(chan out, 1)
		go func() {
			cat, err := ProbeCatalog(e.ctx, from)
			ch <- out{cat, err}
		}()
		h.await(t, "the catalog request under A")
		e.switchToB(true)
		h.open()
		var o out
		select {
		case o = <-ch:
		case <-time.After(30 * time.Second):
			t.Fatal("the probe did not return")
		}
		ids := make([]string, 0, len(o.cat))
		for _, m := range o.cat {
			ids = append(ids, m.ID)
		}
		stored, err := e.set.SetProbedModelsFor(e.ctx, from, model.ProbedModels{Models: ids, Catalog: o.cat})
		t.Logf("probe: err %v, models %v; stored after the switch: %t (err %v); requests: %s", o.err, ids, stored, err, p2sDescribe(e.wire.all()))
		if o.err == nil && stored {
			t.Errorf("DEFECT P2-SIWC(f1): a model catalog read with account A's sign-in was stored as the provider's after B signed in")
		}
	})
	// "测试连接": the token is read under A, the sign-out completes before the
	// GET is handed off.
	t.Run("test_connection_token_read_then_sign_out", func(t *testing.T) {
		e := newP2SEnv(t, 0)
		e.signIn(p2sA)
		g := newP2SGate()
		e.c.SetSubscriptionAuth(p2sAfterToken{Manager: e.m, after: func() { _ = g.pass(e.ctx) }})
		ch := make(chan TestResult, 1)
		go func() { ch <- TestConnection(e.ctx, e.p, "") }()
		g.await(t, "the test's token read under A")
		e.signOut()
		g.open()
		var res TestResult
		select {
		case res = <-ch:
		case <-time.After(30 * time.Second):
			t.Fatal("the test did not return")
		}
		t.Logf("test connection: ok %t; requests: %s", res.OK, p2sDescribe(e.wire.all()))
		e.noAAfterSignOut("(f2)")
	})
}

// ---- sibling comparison: codex_compat ----

// p2sNoter is an API pool that grants at once and records the wait signals.
type p2sNoter struct {
	mu    sync.Mutex
	waits []*sched.ProviderWaitError
}

func (p *p2sNoter) Acquire(context.Context, string) (func(), error) { return func() {}, nil }

func (p *p2sNoter) NoteProviderWait(err error) bool {
	w, ok := sched.AsProviderWait(err)
	if ok {
		p.mu.Lock()
		p.waits = append(p.waits, w)
		p.mu.Unlock()
	}
	return ok
}

// Not the subject of P2-SIWC, asked only to see whether "do what codex_compat
// does" would cover (e1): a Codex request admitted with one login is on the
// wire when the next login begins, and its answer is the plan's usage limit
// with a reset time (its own fake sign-in, codex_test.go). D57: an old
// login's windows or errors are never counted to the new login.
func TestP2SIWCSiblingCodexLatePlanLimitAfterLoginChange(t *testing.T) {
	setVersion(t, codexVersion)
	cs := llmtest.NewCodex(t)
	g := newP2SGate()
	var posts atomic.Int32
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && posts.Add(1) == 1 {
			if err := g.pass(req.Context()); err != nil {
				return nil, err
			}
		}
		return cs.Transport().RoundTrip(req)
	})
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	pool := &p2sNoter{}
	c := New(cfg, pool, "", &http.Client{Transport: tr})
	c.Backoff = nil
	auth := &fakeCodexAuth{fakeSubAuth: &fakeSubAuth{token: subTokA, renewed: subTokB}, account: codexAcct}
	c.SetSubscriptionAuth(auth)
	t.Cleanup(func() { c.SetSubscriptionAuth(nil) })
	resets := time.Now().Add(72 * time.Hour).Unix()
	cs.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: http.StatusTooManyRequests,
		Body: fmt.Sprintf(`{"error":{"type":"usage_limit_reached","message":"p2s","resets_at":%d}}`, resets)})
	tg := target{providerID: codexProvider, providerName: codexName, ptype: model.ProviderCodexCompat, model: subModel}
	done := make(chan error, 1)
	go func() {
		_, err := c.completeResponses(context.Background(), tg, model.RoleTranslate, "SYSTEM", "USER", false)
		done <- err
	}()
	g.await(t, "the admitted Codex request on the wire")
	auth.startNextLogin()
	g.open()
	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the call did not return")
	}
	pool.mu.Lock()
	waits := append([]*sched.ProviderWaitError(nil), pool.waits...)
	pool.mu.Unlock()
	t.Logf("call: code %q; posts %d; waits noted %d", codeOf(err), posts.Load(), len(waits))
	for _, w := range waits {
		t.Logf("noted: %s until %s", w.Reason, w.Until.UTC().Format(time.RFC3339))
		if w.Reason == model.WaitPlanLimit {
			t.Errorf("SIBLING DEFECT (codex_compat): the old login's usage limit was told to the pool after the next login began; the provider waits until %s",
				w.Until.UTC().Format(time.RFC3339))
		}
	}
}
