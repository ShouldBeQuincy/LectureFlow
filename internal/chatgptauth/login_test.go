// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package chatgptauth

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/oauthkit"
)

func TestDefaultsAreTheOfficialEndpoints(t *testing.T) {
	d := DefaultEndpoints()
	for _, s := range []string{d.Issuer, d.Authorize, d.Token, d.Discovery} {
		u, err := url.Parse(s)
		if err != nil || u.Scheme != "https" || u.Host != officialHost {
			t.Fatalf("endpoint %q is not on https://auth.openai.com", s)
		}
	}
	if d.Authorize != "https://auth.openai.com/api/accounts/authorize" ||
		d.Token != "https://auth.openai.com/api/accounts/oauth/token" ||
		d.Discovery != "https://auth.openai.com/.well-known/openid-configuration" {
		t.Fatalf("endpoints %+v", d)
	}
	if Scope != "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct" || Resource != "https://api.openai.com/v1" {
		t.Fatal("scope or resource changed")
	}
}

func TestFirstSignInRegisters(t *testing.T) {
	changes := &changeCounter{}
	h := newHarness(t, func(c *Config) { c.OnChange = changes.on })
	authURL := h.start(LoginOptions{})

	u, _ := url.Parse(authURL)
	if u.Scheme != "https" || u.Host != officialHost || u.Path != "/api/accounts/authorize" {
		t.Fatalf("authorization URL %s://%s%s", u.Scheme, u.Host, u.Path)
	}
	q := u.Query()
	want := map[string]string{
		"response_type": "code", "client_id": DynamicClientID, "agent_name_hint": "LectureFlow",
		"scope": Scope, "resource": Resource, "code_challenge_method": "S256",
	}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, q.Get(k), v)
		}
	}
	if q.Has("prompt") || q.Has("id_token_hint") || q.Has("login_hint") {
		t.Errorf("unexpected re-authorization parameters: %v", q)
	}
	redirect, _ := url.Parse(q.Get("redirect_uri"))
	if redirect.Scheme != "http" || redirect.Hostname() != "127.0.0.1" || redirect.Path != CallbackPath || redirect.Port() == "" {
		t.Fatalf("redirect_uri %q", q.Get("redirect_uri"))
	}
	if !validHostID(q.Get("ext_agent_host_id")) {
		t.Fatalf("ext_agent_host_id %q", q.Get("ext_agent_host_id"))
	}
	if h.host.id != q.Get("ext_agent_host_id") || h.host.saves != 1 {
		t.Fatalf("host id not persisted: %q (%d saves)", h.host.id, h.host.saves)
	}
	if len(q.Get("state")) < 43 || len(q.Get("nonce")) < 43 || len(q.Get("code_challenge")) != 43 || q.Get("state") == q.Get("nonce") {
		t.Fatal("weak state, nonce or challenge")
	}

	browserGet(t, h.f.authorize(t, authURL))
	st := h.finish()
	if st.State != oauthkit.StateDone || st.Err != nil {
		t.Fatalf("sign-in ended %+v", st)
	}
	// The listener is gone.
	if c, err := net.DialTimeout("tcp4", redirect.Host, time.Second); err == nil {
		c.Close()
		t.Fatal("callback port still open")
	}

	// The code exchange used the issued client id, the verifier, the same
	// redirect URI and the resource.
	ex := h.f.tokenRequests("authorization_code")
	if len(ex) != 1 {
		t.Fatalf("%d code exchanges", len(ex))
	}
	f := ex[0].form
	if f.Get("client_id") != testIssuedClientID || f.Get("redirect_uri") != q.Get("redirect_uri") || f.Get("resource") != Resource || f.Get("code_verifier") == "" {
		t.Fatalf("exchange form keys %v", keys(f))
	}
	if oauthkit.ChallengeS256(f.Get("code_verifier")) != q.Get("code_challenge") {
		t.Fatal("verifier does not match the challenge")
	}

	// The credential.
	s := h.creds.stored(t)
	if s == nil || s.ClientID != testIssuedClientID || s.Subject != testSub || s.AccountLabel != testEmail ||
		!strings.HasPrefix(s.RefreshToken, "tok_test_refresh_") || !s.hasPlanScope() || s.SignedInAt.IsZero() || s.IssuedAt.IsZero() {
		t.Fatalf("stored credential %+v", *s)
	}
	var raw map[string]any
	_ = json.Unmarshal(h.creds.data, &raw)
	for _, k := range []string{"v", "refresh_token", "client_id", "sub", "account_label", "scopes", "signed_in_at", "issued_at"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("credential JSON lacks %q", k)
		}
	}
	for k := range raw {
		if strings.Contains(k, "access") || strings.Contains(k, "id_token") {
			t.Errorf("credential JSON keeps %q", k)
		}
	}
	// The registration is kept apart; dynamic_agent_client never stored.
	id, saved := h.cid.get()
	if id != testIssuedClientID || slices.Contains(saved, DynamicClientID) {
		t.Fatalf("registration %q, saves %v", id, saved)
	}

	// The access token is in memory: no refresh.
	tok, err := h.c.AccessToken(ctx10(t))
	if err != nil || !strings.HasPrefix(tok, "tok_test_access_") {
		t.Fatalf("AccessToken = %q, %v", tok, err)
	}
	if n := len(h.f.tokenRequests("refresh_token")); n != 0 {
		t.Fatalf("%d refreshes", n)
	}
	acct, err := h.c.Account(ctx10(t))
	if err != nil || !acct.SignedIn || acct.Label != testEmail || !acct.PlanUsage || acct.Warning != nil || acct.Since.IsZero() {
		t.Fatalf("account %+v, %v", acct, err)
	}
	changes.waitAbove(t, 0)
	if !strings.Contains(h.logs.String(), "chatgptauth: signed in") {
		t.Fatal("the logger captured nothing: the leak check would be empty")
	}
	h.assertNoLeak()
}

func keys(v url.Values) []string {
	var out []string
	for k := range v {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestSignInReusesRegistrationAndHostID(t *testing.T) {
	h := newHarness(t)
	h.host.id = "urn:uuid:0f8fad5b-d9cb-469f-a165-70867728950e"
	h.cid.id = "oaiapp_test_existing"
	authURL := h.start(LoginOptions{ForceConsent: true})
	q, _ := url.ParseQuery(strings.SplitN(authURL, "?", 2)[1])
	if q.Get("client_id") != "oaiapp_test_existing" || q.Has("agent_name_hint") {
		t.Fatalf("client_id %q, agent_name_hint present %v", q.Get("client_id"), q.Has("agent_name_hint"))
	}
	if q.Get("ext_agent_host_id") != "urn:uuid:0f8fad5b-d9cb-469f-a165-70867728950e" || h.host.saves != 0 {
		t.Fatalf("host id %q, saves %d", q.Get("ext_agent_host_id"), h.host.saves)
	}
	if q.Get("prompt") != "consent" {
		t.Fatalf("prompt %q", q.Get("prompt"))
	}
	browserGet(t, h.f.authorize(t, authURL)) // no client_id in the callback
	if st := h.finish(); st.State != oauthkit.StateDone {
		t.Fatalf("ended %+v", st)
	}
	if s := h.creds.stored(t); s.ClientID != "oaiapp_test_existing" {
		t.Fatalf("credential client id %q", s.ClientID)
	}
	if _, saved := h.cid.get(); len(saved) != 0 {
		t.Fatalf("registration saved again: %v", saved)
	}
	if ex := h.f.tokenRequests("authorization_code"); ex[0].form.Get("client_id") != "oaiapp_test_existing" {
		t.Fatal("exchange used another client id")
	}
}

func TestHostIDSurvivesSignOutAndSecondSignIn(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	first := h.host.id
	if _, err := h.c.Logout(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	authURL := h.start(LoginOptions{})
	q, _ := url.ParseQuery(strings.SplitN(authURL, "?", 2)[1])
	if q.Get("ext_agent_host_id") != first || h.host.saves != 1 {
		t.Fatalf("host id changed: %q vs %q (%d saves)", q.Get("ext_agent_host_id"), first, h.host.saves)
	}
	if q.Get("client_id") != testIssuedClientID || q.Has("agent_name_hint") {
		t.Fatalf("second sign-in client_id %q", q.Get("client_id"))
	}
	h.c.CancelLogin(5 * time.Second)

	// A new client (restart) over the same stores.
	c2, err := New(Config{Credentials: h.creds, HostID: h.host, ClientID: h.cid, Transport: h.tr, Now: h.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	st, err := c2.StartLogin(ctx10(t), LoginOptions{})
	if err != nil {
		t.Fatal(err)
	}
	q2, _ := url.ParseQuery(strings.SplitN(st.AuthURL, "?", 2)[1])
	if q2.Get("ext_agent_host_id") != first {
		t.Fatal("host id changed after restart")
	}
	c2.CancelLogin(5 * time.Second)
}

func TestInvalidStoredHostIDReplaced(t *testing.T) {
	h := newHarness(t)
	h.host.id = "user@example.invalid"
	authURL := h.start(LoginOptions{})
	q, _ := url.ParseQuery(strings.SplitN(authURL, "?", 2)[1])
	if !validHostID(q.Get("ext_agent_host_id")) || h.host.id != q.Get("ext_agent_host_id") {
		t.Fatalf("host id %q", q.Get("ext_agent_host_id"))
	}
	h.c.CancelLogin(5 * time.Second)
}

func TestHostIDSaveFailureStopsSignIn(t *testing.T) {
	h := newHarness(t)
	h.host.failSave = errors.New("disk full")
	_, err := h.c.StartLogin(ctx10(t), LoginOptions{})
	wantKind(t, h.note(err), KindStorage)
	if h.c.LoginStatus().State != oauthkit.StateIdle {
		t.Fatal("sign-in started")
	}
}

func TestStoredDynamicClientIDIgnored(t *testing.T) {
	h := newHarness(t)
	h.cid.id = DynamicClientID
	authURL := h.start(LoginOptions{})
	q, _ := url.ParseQuery(strings.SplitN(authURL, "?", 2)[1])
	if q.Get("client_id") != DynamicClientID || q.Get("agent_name_hint") != "LectureFlow" {
		t.Fatal("a stored dynamic_agent_client was used as a registration")
	}
	browserGet(t, h.f.authorize(t, authURL))
	if st := h.finish(); st.State != oauthkit.StateDone {
		t.Fatalf("ended %+v", st)
	}
	if id, _ := h.cid.get(); id != testIssuedClientID {
		t.Fatalf("registration %q", id)
	}
}

func TestSignInDenied(t *testing.T) {
	h := newHarness(t)
	authURL := h.start(LoginOptions{})
	q, _ := url.ParseQuery(strings.SplitN(authURL, "?", 2)[1])
	cb := q.Get("redirect_uri") + "?" + url.Values{"error": {"access_denied"}, "state": {q.Get("state")}}.Encode()
	if code := browserGet(t, cb); code != 400 {
		t.Fatalf("page status %d", code)
	}
	st := h.finish()
	if st.State != oauthkit.StateFailed {
		t.Fatalf("ended %+v", st)
	}
	wantKind(t, st.Err, KindDenied)
	if !errors.Is(st.Err, ErrDenied) {
		t.Fatal("errors.Is ErrDenied")
	}
	if n := len(h.f.requests("/api/accounts/oauth/token")); n != 0 {
		t.Fatalf("%d token requests after a denial", n)
	}
	if h.creds.stored(t) != nil {
		t.Fatal("credential stored")
	}
	h.assertNoLeak()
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
		authURL := h.start(LoginOptions{})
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
	authURL := h.start(LoginOptions{})
	good := h.f.authorize(t, authURL)
	bad := strings.Replace(good, "state=", "state=x", 1)
	// A wrong state is answered and ignored: the sign-in goes on.
	if code := browserGet(t, bad); code != 400 {
		t.Fatalf("page status %d", code)
	}
	if st := h.c.LoginStatus(); st.State != oauthkit.StateWaiting {
		t.Fatalf("one wrong state ended the sign-in: %+v", st)
	}
	browserGet(t, good)
	if st := h.finish(); st.State != oauthkit.StateDone {
		t.Fatalf("ended %+v", st)
	}

	// Too many wrong states end it.
	h2 := newHarness(t)
	authURL = h2.start(LoginOptions{})
	bad = strings.Replace(h2.f.authorize(t, authURL), "state=", "state=x", 1)
	for i := 0; i <= 16; i++ {
		browserGet(t, bad)
	}
	st := h2.finish()
	wantKind(t, st.Err, KindStateMismatch)
	if n := len(h2.f.requests("/api/accounts/oauth/token")); n != 0 {
		t.Fatalf("%d token requests", n)
	}
}

func TestSignInDuplicateCallback(t *testing.T) {
	h := newHarness(t)
	authURL := h.start(LoginOptions{})
	cb := h.f.authorize(t, authURL)
	browserGet(t, cb)
	if st := h.finish(); st.State != oauthkit.StateDone {
		t.Fatalf("ended %+v", st)
	}
	// The listener is closed: the same callback again reaches nothing.
	if _, err := (netGetter{}).get(cb); err == nil {
		t.Fatal("a second callback was answered")
	}
	if n := len(h.f.tokenRequests("authorization_code")); n != 1 {
		t.Fatalf("%d code exchanges", n)
	}
}

func TestSignInTimeoutAndCancel(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		h := newHarness(t, func(c *Config) { c.LoginTimeout = 50 * time.Millisecond })
		h.start(LoginOptions{})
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
		h.start(LoginOptions{})
		st := h.c.CancelLogin(5 * time.Second)
		if st.State != oauthkit.StateCancelled || st.Err != nil {
			t.Fatalf("status %+v", st)
		}
		if len(states) != 2 || states[1] != oauthkit.StateCancelled {
			t.Fatalf("states %v", states)
		}
	})
	t.Run("one at a time", func(t *testing.T) {
		h := newHarness(t)
		h.start(LoginOptions{})
		_, err := h.c.StartLogin(ctx10(t), LoginOptions{})
		wantKind(t, err, KindLoginRunning)
		h.c.CancelLogin(5 * time.Second)
	})
	t.Run("close", func(t *testing.T) {
		h := newHarness(t)
		h.start(LoginOptions{})
		h.c.Close()
		if st := h.c.LoginStatus(); st.State != oauthkit.StateCancelled {
			t.Fatalf("status %+v", st)
		}
		_, err := h.c.StartLogin(ctx10(t), LoginOptions{})
		wantKind(t, err, KindCancelled)
	})
}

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
		t.Fatalf("status %+v", st)
	}
	wantKind(t, st.Err, KindPortUnavailable)

	// With a fallback port the sign-in starts on another port.
	h2 := newHarness(t, func(c *Config) { c.CallbackPorts = []int{port, 0} })
	authURL := h2.start(LoginOptions{})
	q, _ := url.ParseQuery(strings.SplitN(authURL, "?", 2)[1])
	r, _ := url.Parse(q.Get("redirect_uri"))
	if r.Port() == "" || r.Port() == strconv.Itoa(port) {
		t.Fatalf("redirect_uri %q", q.Get("redirect_uri"))
	}
	h2.c.CancelLogin(5 * time.Second)
}

func TestSignInMissingPlanScope(t *testing.T) {
	h := newHarness(t)
	narrow := "openid profile email offline_access resource.invoke"
	h.f.scope = &narrow
	st := h.login()
	e := wantKind(t, st.Err, KindMissingPlanScope)
	if !errors.Is(e, ErrMissingPlanScope) {
		t.Fatal("errors.Is")
	}
	if h.creds.stored(t) != nil {
		t.Fatal("credential stored without the plan scope")
	}
	// The unused refresh token was revoked.
	if r := h.f.revokedTokens(); len(r) != 1 || !strings.HasPrefix(r[0], "tok_test_refresh_") {
		t.Fatalf("revoked %v", r)
	}
	if _, err := h.c.AccessToken(ctx10(t)); KindOf(err) != KindNotSignedIn {
		t.Fatalf("AccessToken err %v", err)
	}
	h.assertNoLeak()
}

func TestGrantedScopeFallbacks(t *testing.T) {
	// No scope in the token answer: the callback's scope counts.
	h := newHarness(t)
	h.f.omitScope = true
	narrow := "openid offline_access"
	h.f.scope = &narrow // callback only (omitScope hides it from the token answer)
	wantKind(t, h.login().Err, KindMissingPlanScope)

	// Neither: RFC 6749 §5.1, the requested scope was granted.
	got := grantedScopes(nil, "")
	if !slices.Contains(got, PlanScope) {
		t.Fatalf("scopes %v", got)
	}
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
		t.Fatalf("unsaved refresh token not revoked: %v", r)
	}
	if _, err := h.c.AccessToken(ctx10(t)); KindOf(err) != KindNotSignedIn {
		t.Fatalf("AccessToken err %v", err)
	}
	h.assertNoLeak()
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
		{"invalid_client", func(f *fakeAuth) { f.tokenReplies = []reply{{status: 401, body: `{"error":"invalid_client"}`}} }, KindConfig, "invalid_client"},
		{"not json", func(f *fakeAuth) { f.tokenReplies = []reply{{status: 200, body: `<html>`}} }, KindProtocol, "not_json"},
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
			h.assertNoLeak()
		})
	}
}

func TestCallbackWithoutIssuedClientID(t *testing.T) {
	h := newHarness(t)
	h.f.issueClientID = ""
	e := wantKind(t, h.login().Err, KindProtocol)
	if e.Code != "no_client_id" {
		t.Fatalf("code %q", e.Code)
	}
	if id, saved := h.cid.get(); id != "" || len(saved) != 0 {
		t.Fatalf("registration %q %v", id, saved)
	}
}

func TestCallbackWithBadClientID(t *testing.T) {
	h := newHarness(t)
	h.f.issueClientID = DynamicClientID // the server echoes the placeholder
	e := wantKind(t, h.login().Err, KindProtocol)
	if e.Code != "bad_client_id" {
		t.Fatalf("code %q", e.Code)
	}
	if id, _ := h.cid.get(); id != "" {
		t.Fatal("dynamic_agent_client stored as a registration")
	}
}

func TestResetRegistration(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	if err := h.c.ResetRegistration(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if id, _ := h.cid.get(); id != "" {
		t.Fatal("registration kept")
	}
	if h.host.id == "" {
		t.Fatal("host id cleared")
	}
	// The signed-in credential keeps working with its own client id.
	h.clock.Advance(2 * time.Hour)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if r := h.f.tokenRequests("refresh_token"); r[0].form.Get("client_id") != testIssuedClientID {
		t.Fatal("refresh used another client id")
	}
	authURL := h.start(LoginOptions{})
	if !strings.Contains(authURL, "client_id="+DynamicClientID) {
		t.Fatal("did not register again")
	}
	h.c.CancelLogin(5 * time.Second)
}

// Same account again: the credential is replaced, the previous refresh
// token is not revoked (whether that would end the new grant too is not
// documented).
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
	tok, err := h.c.AccessToken(ctx10(t))
	if err != nil || tok == "" {
		t.Fatal(err)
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
