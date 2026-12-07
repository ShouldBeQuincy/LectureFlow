// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package subauth

// A minimal fake of the experimental track's authorization server (no
// network), on a server of its own, apart from the official track's fake:
// the form code exchange, the JSON refresh, the JSON revocation of the
// Codex CLI's sign-in. codexauth's own fixture lives in its _test.go files;
// this one only does what the Manager's tests need. All values are obvious
// fakes.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/db"
	"lectureflow/internal/oauthkit"
)

const (
	cxAccount   = "acct_test_subauth_codex_1"
	cxUser      = "user_test_subauth_codex_1"
	cxEmail     = "subauth_codex_user_test@example.invalid"
	cxSeed      = "tok_test_refresh_codex_seed_0001"
	cxSeed2     = "tok_test_refresh_codex_seed_0002"
	cxSeedStale = "tok_test_refresh_codex_unknown_0003"
)

type cxRequest struct {
	path, ua, originator string
	form                 url.Values
	json                 map[string]any
}

type fakeCodex struct {
	t   *testing.T
	srv *httptest.Server

	mu         sync.Mutex
	n          int
	codes      map[string]grant  // code → challenge, redirect
	live       map[string]string // live refresh token → account
	handed     []string          // every code and token handed out
	verifiers  []string
	reqs       []cxRequest
	revoked    []string
	authParams []url.Values
	refreshes  int
	// gate / entered / refreshDelay / inflight as the official fake's
	gate                  chan struct{}
	entered               chan struct{}
	refreshDelay          time.Duration
	inflight, maxInflight int
	rejected              int
	exchangeErr           string // code exchanges answer 401 with this error code
}

func newFakeCodex(t *testing.T) *fakeCodex {
	t.Helper()
	f := &fakeCodex{t: t, codes: map[string]grant{}, live: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/token", f.token)
	mux.HandleFunc("/oauth/revoke", f.revoke)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCodex) next(prefix string) string {
	f.n++
	v := fmt.Sprintf("%s_%d", prefix, f.n)
	f.handed = append(f.handed, v)
	return v
}

func cxJWT(claims map[string]any) string {
	h, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT"})
	c, _ := json.Marshal(claims)
	return b64(h) + "." + b64(c) + "." + b64([]byte("sig_test_codex"))
}

// tokens is a token answer (f.mu held).
func (f *fakeCodex) tokens(refresh string, withID bool) map[string]any {
	jti := f.next("tok_test_codex_access")
	access := cxJWT(map[string]any{"jti": jti, "exp": time.Now().Add(time.Hour).Unix()})
	f.handed = append(f.handed, access)
	out := map[string]any{"access_token": access, "refresh_token": refresh}
	if withID {
		id := cxJWT(map[string]any{"email": cxEmail, "https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": cxAccount, "chatgpt_user_id": cxUser, "chatgpt_plan_type": "plus"}})
		f.handed = append(f.handed, id)
		out["id_token"] = id
	}
	return out
}

func (f *fakeCodex) token(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	req := cxRequest{path: r.URL.Path, ua: r.Header.Get("User-Agent"), originator: r.Header.Get("originator")}
	switch r.Header.Get("Content-Type") {
	case "application/x-www-form-urlencoded":
		form, _ := url.ParseQuery(string(body))
		req.form = form
		f.mu.Lock()
		defer f.mu.Unlock()
		f.reqs = append(f.reqs, req)
		f.verifiers = append(f.verifiers, form.Get("code_verifier"))
		g, ok := f.codes[form.Get("code")]
		delete(f.codes, form.Get("code"))
		switch {
		case f.exchangeErr != "":
			writeJSON(w, 401, map[string]any{"error": f.exchangeErr})
		case !ok || form.Get("client_id") != codexauth.ClientID ||
			oauthkit.ChallengeS256(form.Get("code_verifier")) != g.challenge || form.Get("redirect_uri") != g.redirect:
			writeJSON(w, 400, map[string]any{"error": "invalid_grant"})
		default:
			rt := f.next("tok_test_codex_refresh")
			f.live[rt] = cxAccount
			writeJSON(w, 200, f.tokens(rt, true))
		}
	case "application/json":
		var js map[string]any
		_ = json.Unmarshal(body, &js)
		req.json = js
		f.mu.Lock()
		f.reqs = append(f.reqs, req)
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
		old, _ := js["refresh_token"].(string)
		acct, ok := f.live[old]
		if !ok || js["client_id"] != codexauth.ClientID || req.originator != codexauth.Originator {
			f.rejected++
			writeJSON(w, 400, map[string]any{"error": "invalid_grant"})
			return
		}
		delete(f.live, old) // rotated: the old one is dead
		rt := f.next("tok_test_codex_refresh")
		f.live[rt] = acct
		writeJSON(w, 200, f.tokens(rt, false))
	default:
		writeJSON(w, 400, map[string]any{"error": "invalid_request"})
	}
}

func (f *fakeCodex) revoke(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var js map[string]any
	_ = json.Unmarshal(body, &js)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, cxRequest{path: r.URL.Path, ua: r.Header.Get("User-Agent"), json: js})
	tok, _ := js["token"].(string)
	delete(f.live, tok)
	f.revoked = append(f.revoked, tok)
	w.WriteHeader(200)
}

// authorize plays the authorization page: the callback URL the browser
// would be sent to (or, with errorCode, an error callback).
func (f *fakeCodex) authorize(t *testing.T, authURL string, errorParams url.Values) string {
	t.Helper()
	u, err := url.Parse(authURL)
	if err != nil || u.Host != authHost || u.Path != "/oauth/authorize" {
		t.Fatalf("authorization URL %v", err)
	}
	q := u.Query()
	if q.Get("client_id") != codexauth.ClientID || q.Get("originator") != "lectureflow" {
		t.Fatal("authorization URL of another client or originator")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.authParams = append(f.authParams, q)
	cb := url.Values{"state": {q.Get("state")}}
	if errorParams != nil {
		for k, v := range errorParams {
			cb[k] = v
		}
	} else {
		code := f.next("code_test_codex")
		f.codes[code] = grant{challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri")}
		cb.Set("code", code)
	}
	return q.Get("redirect_uri") + "?" + cb.Encode()
}

func (f *fakeCodex) seed(refresh string) {
	f.mu.Lock()
	f.live[refresh] = cxAccount
	f.mu.Unlock()
}

func (f *fakeCodex) set(fn func(f *fakeCodex)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

func (f *fakeCodex) requests() []cxRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]cxRequest(nil), f.reqs...)
}

func (f *fakeCodex) refreshCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refreshes
}

func (f *fakeCodex) revokedTokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.revoked...)
}

// secrets are the values that must never appear in a log or error text.
func (f *fakeCodex) secrets() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]string{codexauth.ClientID, cxAccount, cxUser, cxEmail, cxSeed, cxSeed2, cxSeedStale}, f.handed...)
	out = append(out, f.verifiers...)
	for _, h := range f.handed {
		out = append(out, strings.Split(h, ".")...)
	}
	for _, q := range f.authParams {
		out = append(out, q.Get("state"), q.Get("code_challenge"))
	}
	var keep []string
	for _, s := range out {
		if len(s) >= 8 && s != b64([]byte(`{"alg":"RS256","typ":"JWT"}`)) {
			keep = append(keep, s)
		}
	}
	return keep
}

// cxStored is a credential JSON as codexauth stores it.
func cxStored(refresh string) []byte {
	now := time.Now().UTC().Format(time.RFC3339)
	b, _ := json.Marshal(map[string]any{"v": 1, "refresh_token": refresh, "client_id": codexauth.ClientID, "account_id": cxAccount,
		"user_id": cxUser, "plan": "plus", "account_label": cxEmail, "signed_in_at": now, "issued_at": now})
	return b
}

// seedCodexCredential stores a signed-in experimental-track credential for
// id (its refresh token live at the codex fake unless it is cxSeedStale).
func (e *env) seedCodexCredential(id, refresh string) {
	e.t.Helper()
	if refresh != cxSeedStale {
		e.cx.seed(refresh)
	}
	if err := e.raw.(db.OAuthCredentialStore).PutOAuthCredential(context.Background(),
		db.OAuthCredential{ProviderID: id, Track: db.OAuthTrackCodex, Secret: cxStored(refresh)}); err != nil {
		e.t.Fatal(err)
	}
}

// codexLogin runs a whole sign-in of an experimental-track provider through
// the codex fake (errorParams: an error callback instead of a code) and
// waits for its end.
func (e *env) codexLogin(id string, errorParams url.Values) LoginStatus {
	e.t.Helper()
	st, err := e.m.StartLogin(ctxT(e.t), id, oauthkit.PageText{})
	if err != nil || st.State != LoginWaiting || st.AuthURL == "" {
		e.note(err)
		e.t.Fatalf("StartLogin: %v %v", st, err)
	}
	e.note(st)
	browserGet(e.t, e.cx.authorize(e.t, st.AuthURL, errorParams))
	return e.waitLogin(id)
}
