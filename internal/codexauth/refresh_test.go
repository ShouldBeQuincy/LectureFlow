// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexauth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/oauthkit"
)

// Use the normal code-exchange commit, refresh and logout, with the issuer
// and credential store entirely in memory. The clock stays fixed across the
// two same-account sign-ins so their timestamps cannot tell them apart.
func TestRequestCredentialsLoginLifetime(t *testing.T) {
	clock := newClock()
	issuer := newFakeIssuer(t, clock)
	issuer.base = "https://issuer.invalid"
	store := &memCreds{}
	cfg := Config{Credentials: store, Now: clock.Now, Transport: handlerTransport{issuer.handler()},
		Endpoints: Endpoints{Issuer: issuer.base, Authorize: issuer.base + "/authorize", Token: issuer.base + "/oauth/token", Revoke: issuer.base + "/oauth/revoke"}}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	ctx := ctx10(t)
	signIn := func(account string) {
		t.Helper()
		const verifier, redirect, code = "test-verifier", "test-redirect", "test-code"
		issuer.set(func(f *fakeAuth) {
			f.account = account
			f.codes[code] = &grant{challenge: oauthkit.ChallengeS256(verifier), redirect: redirect}
		})
		if err := c.exchange(ctx, verifier, redirect, &oauthkit.Callback{Code: code}); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := func(client *Client, expected <-chan struct{}, rejected string) RequestCredentials {
		t.Helper()
		s, err := client.RequestCredentials(ctx, expected, rejected)
		if err != nil || s.Login == nil || s.Login.Done() == nil || s.Login.Err() != nil || !issuer.isAccess(s.AccessToken) {
			t.Fatalf("could not sign with a live login: %v", err)
		}
		return s
	}
	signIn(testAccountID)
	t.Run("replacement while loading the entry login", func(t *testing.T) {
		c.DropCache()
		entered, resume := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(resume) })
		defer release()
		store.set(func(m *memCreds) { m.loadGate, m.loadEntered = resume, entered })
		pinned := make(chan error, 1)
		go func() {
			_, err := c.LoginMarker(ctx)
			pinned <- err
		}()
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("the local credential read did not start")
		}
		signIn(testAccountID)
		release()
		select {
		case err := <-pinned:
			if !errors.Is(err, ErrLoginChanged) {
				t.Fatalf("an entry lookup adopted a replacement login: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("the local credential read did not finish")
		}
	})
	first := snapshot(c, nil, "")
	rotated := snapshot(c, first.Login.Done(), first.AccessToken)
	if rotated.AccountID != testAccountID || first.AccountID != rotated.AccountID || first.Login.Done() != rotated.Login.Done() || first.AccessToken == rotated.AccessToken || len(issuer.refreshes()) != 1 {
		t.Fatal("a rotation must replace the access token within the original sign-in")
	}
	checkEnded := func(old RequestCredentials) {
		t.Helper()
		if old.Login.Err() == nil {
			t.Fatal("old login is still live")
		}
		n := len(issuer.refreshes())
		for _, rejected := range []string{"", old.AccessToken} {
			if _, err := c.RequestCredentials(ctx, old.Login.Done(), rejected); !errors.Is(err, ErrLoginChanged) {
				t.Fatalf("previous login still allowed: %v", err)
			}
		}
		if len(issuer.refreshes()) != n {
			t.Fatal("an ended login initiated a refresh")
		}
	}
	signIn(testAccountID)
	checkEnded(rotated)
	second := snapshot(c, nil, "")
	if second.AccountID != first.AccountID || second.Login.Done() == first.Login.Done() {
		t.Fatal("same-account sign-in did not receive a new lifetime")
	}
	if _, err := c.Logout(ctx); err != nil {
		t.Fatal(err)
	}
	checkEnded(second)
	signIn(testAccountID)
	relogged := snapshot(c, nil, "")
	checkEnded(second)
	if relogged.AccountID != second.AccountID || relogged.Login.Done() == second.Login.Done() {
		t.Fatal("logout and login to the same account revived a previous confirmation")
	}
	signIn(testAccountID2)
	checkEnded(relogged)
	third := snapshot(c, nil, "")
	if third.AccountID != testAccountID2 || third.Login.Done() == relogged.Login.Done() {
		t.Fatal("new account did not receive its own credentials and lifetime")
	}
	c.Close()
	if third.Login.Err() == nil {
		t.Fatal("closing the provider left a login live")
	}
	restored, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.Close)
	current := snapshot(restored, nil, "")
	if current.AccountID != third.AccountID || current.Login.Done() == third.Login.Done() {
		t.Fatal("restored credential did not receive its own live scope")
	}
}

// D54 compares the account and, when both sides know it, the user.
func TestSameAccountIdentityLabels(t *testing.T) {
	const account = "orchard"
	for _, tc := range []struct {
		name, savedUser, account, user string
		want                           bool
	}{
		{"matching labels", "maple", account, "maple", true},
		{"different account", "maple", "meadow", "maple", false},
		{"different known user", "maple", account, "birch", false},
		{"user previously unknown", "", account, "maple", true},
		{"user now unknown", "maple", account, "", true},
		{"neither user known", "", account, "", true},
		{"different account without user labels", "", "meadow", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := secret{AccountID: account, UserID: tc.savedUser}
			if got := saved.sameAccount(tc.account, tc.user); got != tc.want {
				t.Errorf("sameAccount = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestRefreshRotates(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	first, _ := h.c.AccessToken(ctx10(t))
	rt1 := h.creds.stored(t).RefreshToken

	// Not yet within 5 minutes of the end (the access token's exp): no refresh.
	h.clock.Advance(50 * time.Minute)
	if tok, err := h.c.AccessToken(ctx10(t)); err != nil || tok != first {
		t.Fatalf("AccessToken: %v", err)
	}
	if n := len(h.f.refreshes()); n != 0 {
		t.Fatalf("%d refreshes", n)
	}
	// Within 5 minutes: refreshed.
	h.clock.Advance(6 * time.Minute)
	second, err := h.c.AccessToken(ctx10(t))
	if err != nil || second == first || !h.f.isAccess(second) {
		t.Fatalf("AccessToken: %v", err)
	}
	reqs := h.f.refreshes()
	if len(reqs) != 1 {
		t.Fatalf("%d refreshes", len(reqs))
	}
	// A JSON body with exactly the four keys, in alphabetical order, the
	// originator and LectureFlow's User-Agent.
	r := reqs[0]
	if r.json["client_id"] != ClientID || r.json["refresh_token"] != rt1 || r.json["grant_type"] != "refresh_token" ||
		r.json["refresh_reason"] != "proactive_expiry" || len(r.json) != 4 {
		t.Fatal("refresh body")
	}
	idx := func(k string) int { return strings.Index(r.raw, `"`+k+`":`) }
	if !(idx("client_id") < idx("grant_type") && idx("grant_type") < idx("refresh_reason") && idx("refresh_reason") < idx("refresh_token")) {
		t.Fatal("refresh keys not in alphabetical order")
	}
	if r.header.Get("Content-Type") != "application/json" || r.header.Get("originator") != "lectureflow" || r.header.Get("User-Agent") != "LectureFlow" {
		t.Fatalf("refresh headers %v", r.header)
	}
	rt2 := h.creds.stored(t).RefreshToken
	if rt2 == rt1 || !strings.HasPrefix(rt2, "tok_test_refresh_") {
		t.Fatal("rotated refresh token not saved")
	}
	// The next refresh sends the rotated one.
	h.clock.Advance(time.Hour)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	reqs = h.f.refreshes()
	if len(reqs) != 2 || reqs[1].json["refresh_token"] != rt2 {
		t.Fatal("second refresh did not use the rotated token")
	}
}

func TestRefreshWithoutRotationKeepsToken(t *testing.T) {
	h := newHarness(t)
	h.f.rotate = false
	h.mustLogin()
	rt := h.creds.stored(t).RefreshToken
	saves := h.creds.saveCount()
	h.clock.Advance(2 * time.Hour)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if h.creds.stored(t).RefreshToken != rt || h.creds.saveCount() != saves {
		t.Fatal("credential rewritten without rotation")
	}
}

// The lifetime comes from the access token's exp; else expires_in; else
// one hour with a warning; at most 24 hours.
func TestAccessTokenLifetime(t *testing.T) {
	cases := []struct {
		name    string
		mod     func(f *fakeAuth)
		before  time.Duration // still handed out at login + before
		after   time.Duration // refreshed at login + after
		warning bool
	}{
		{"exp wins over expires_in", func(f *fakeAuth) { f.accessLife = 2 * time.Hour; f.expiresIn = 600 }, 110 * time.Minute, 116 * time.Minute, false},
		{"expires_in without exp", func(f *fakeAuth) { f.opaqueAccess = true; f.expiresIn = "1800" }, 20 * time.Minute, 26 * time.Minute, false},
		{"exp in the past: expires_in", func(f *fakeAuth) { f.accessLife = -time.Minute; f.expiresIn = 1800 }, 20 * time.Minute, 26 * time.Minute, false},
		{"neither: one hour", func(f *fakeAuth) { f.opaqueAccess = true }, 50 * time.Minute, 56 * time.Minute, true},
		{"exp without a lifetime claim", func(f *fakeAuth) { f.accessLife = 0 }, 50 * time.Minute, 56 * time.Minute, true},
		{"capped at a day", func(f *fakeAuth) { f.accessLife = 10 * 24 * time.Hour }, 23 * time.Hour, 24 * time.Hour, false},
		{"short-lived: at half-life", func(f *fakeAuth) { f.accessLife = 2 * time.Minute }, 30 * time.Second, 70 * time.Second, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.f.set(tc.mod)
			h.mustLogin()
			first, _ := h.c.AccessToken(ctx10(t))
			acct, _ := h.c.Account(ctx10(t))
			if (acct.Warning != nil) != tc.warning || tc.warning && CodeOf(acct.Warning) != "no_expires_in" {
				t.Fatalf("warning %v", acct.Warning)
			}
			h.note(acct.Warning)
			h.clock.Advance(tc.before)
			if tok, _ := h.c.AccessToken(ctx10(t)); tok != first {
				t.Fatal("refreshed too early")
			}
			h.clock.Advance(tc.after - tc.before)
			if tok, _ := h.c.AccessToken(ctx10(t)); tok == first {
				t.Fatal("not refreshed")
			}
		})
	}
}

func TestConcurrentRefreshSendsOneRequest(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.clock.Advance(2 * time.Hour)
	block := make(chan struct{})
	h.f.set(func(f *fakeAuth) { f.refreshBlock = block })
	const n = 24
	var wg sync.WaitGroup
	toks := make([]string, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			toks[i], errs[i] = h.c.AccessToken(ctx10(t))
		}(i)
	}
	// Let them pile up on the one refresh, then answer it.
	waitFor(t, "the refresh reached the server", func() bool { return len(h.f.refreshes()) > 0 })
	time.Sleep(50 * time.Millisecond)
	close(block)
	wg.Wait()
	for i := range toks {
		if errs[i] != nil || toks[i] != toks[0] || toks[i] == "" {
			h.note(errs[i])
			t.Fatalf("caller %d: %v", i, errs[i])
		}
	}
	if got := len(h.f.refreshes()); got != 1 {
		t.Fatalf("%d refresh requests", got)
	}
}

func TestInvalidateRefreshesOnce(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	old, _ := h.c.AccessToken(ctx10(t))
	var wg sync.WaitGroup
	toks := make([]string, 10)
	for i := range toks {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tok, err := h.c.Invalidate(ctx10(t), old)
			if err != nil {
				h.note(err)
				t.Error(err)
			}
			toks[i] = tok
		}(i)
	}
	wg.Wait()
	reqs := h.f.refreshes()
	if len(reqs) != 1 || reqs[0].json["refresh_reason"] != "unauthorized_recovery" {
		t.Fatalf("%d refreshes for one rejected token", len(reqs))
	}
	for _, tok := range toks {
		if tok == old || tok != toks[0] {
			t.Fatal("tokens differ or the old one came back")
		}
	}
	// A late Invalidate with the old token does not refresh again.
	if tok, err := h.c.Invalidate(ctx10(t), old); err != nil || tok != toks[0] {
		t.Fatalf("late Invalidate: %v", err)
	}
	if n := len(h.f.refreshes()); n != 1 {
		t.Fatalf("%d refreshes", n)
	}
	// Rejecting the current one refreshes.
	if tok, err := h.c.Invalidate(ctx10(t), toks[0]); err != nil || tok == toks[0] {
		t.Fatalf("Invalidate(current): %v", err)
	}
}

func TestRefreshReauthCodesClearCredential(t *testing.T) {
	type tc struct{ name, body, code string }
	var cases []tc
	for _, code := range []string{"refresh_token_expired", "refresh_token_reused", "refresh_token_invalidated", "invalid_grant"} {
		for i, shape := range []string{`{"error":"%s","error_description":"x"}`, `{"error":{"code":"%s","message":"x","type":"invalid_request_error"}}`, `{"code":"%s"}`, `{"error":"%S"}`} {
			c := code
			if strings.Contains(shape, "%S") {
				c = strings.ToUpper(code)
			}
			cases = append(cases, tc{code + "-" + string(rune('a'+i)), strings.NewReplacer("%s", c, "%S", c).Replace(shape), code})
		}
	}
	cases = append(cases, tc{"401 without a code", "", "unauthorized"}, tc{"401 with an unknown code", `{"error":"whatever"}`, "whatever"})
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			changes := &changeCounter{}
			var h *harness
			reentered := make(chan error, 8)
			h = newHarness(t, func(cfg *Config) {
				cfg.OnChange = func() {
					changes.on()
					// Calling back into the client from the callback must not
					// deadlock (it is raised inside the refresh).
					_, err := h.c.AccessToken(context.Background())
					reentered <- err
				}
			})
			h.mustLogin()
			changes.waitAbove(t, 0)
			<-reentered
			before := changes.get()
			status := 400
			if strings.HasPrefix(c.name, "401") {
				status = 401
			}
			h.f.tokenReplies = []reply{{status: status, body: c.body}}
			h.clock.Advance(2 * time.Hour)
			_, err := h.c.AccessToken(ctx10(t))
			e := wantKind(t, err, KindReauth)
			if e.Code != c.code || !errors.Is(err, ErrReauth) {
				t.Fatalf("err %v", err)
			}
			if h.creds.stored(t) != nil || h.creds.clearCount() != 1 {
				t.Fatal("credential not cleared")
			}
			changes.waitAbove(t, before)
			select {
			case err := <-reentered:
				h.note(err)
				if k := KindOf(err); k != KindNotSignedIn && k != KindReauth {
					t.Fatalf("AccessToken from the callback: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the callback's call into the client deadlocked")
			}
			if _, err := h.c.AccessToken(ctx10(t)); KindOf(err) != KindNotSignedIn {
				t.Fatalf("after clearing: %v", err)
			}
			if acct, _ := h.c.Account(ctx10(t)); acct.SignedIn || KindOf(acct.Reauth) != KindReauth {
				t.Fatal("still signed in, or the reason lost")
			}
			if _, err := h.c.AccountID(ctx10(t)); KindOf(err) != KindNotSignedIn {
				t.Fatalf("AccountID after clearing: %v", err)
			}
			if n := len(h.f.refreshes()); n != 1 {
				t.Fatalf("%d refresh requests", n)
			}
		})
	}
}

// Start with one saved sign-in, as after a restart. The fake issuer's handler
// runs in process; this fixture never opens a listener or dials a host.
func newLocalRefreshFixture(t *testing.T) (*Client, *fakeAuth, *countingCreds, *syncBuf) {
	t.Helper()
	clock := newClock()
	issuer := newFakeIssuer(t, clock)
	issuer.base = "https://issuer.invalid"
	seed := secret{Version: secretVersion, ClientID: ClientID, RefreshToken: "orchard-local-state",
		AccountID: issuer.account, UserID: issuer.user, AccountLabel: issuer.email, Plan: issuer.plan,
		SignedInAt: clock.Now(), IssuedAt: clock.Now()}
	issuer.refresh[seed.RefreshToken] = &refreshState{account: seed.AccountID}
	b, err := seed.marshal()
	if err != nil {
		t.Fatal("could not encode the fixture")
	}
	store := &countingCreds{inner: &memCreds{data: b}}
	logs := &syncBuf{}
	c, err := New(Config{Credentials: store, Now: clock.Now, Transport: handlerTransport{issuer.handler()},
		Logger:    slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Endpoints: Endpoints{Issuer: issuer.base, Authorize: issuer.base + "/authorize", Token: issuer.base + "/oauth/token", Revoke: issuer.base + "/oauth/revoke"}})
	if err != nil {
		t.Fatal("could not create the fixture client")
	}
	t.Cleanup(c.Close)
	return c, issuer, store, logs
}

// Only the local disposition of an already-classified ordinary expiry is
// under test. It says nothing about how a refresh answer is classified.
func TestLocalReauthDisposition(t *testing.T) {
	c, issuer, store, logs := newLocalRefreshFixture(t)
	ctx := ctx10(t)
	old, err := c.LoginMarker(ctx)
	if err != nil || old == nil {
		t.Fatal("no initial login marker")
	}
	select {
	case <-old:
		t.Fatal("the original login was already over")
	default:
	}
	cred, err := c.ensureLoaded(ctx)
	if err != nil || cred == nil {
		t.Fatal("the original state was not loaded")
	}
	const code, note = "refresh_token_expired", "orchard-local-detail"
	why := &Error{Kind: KindReauth, Code: code, Status: http.StatusUnauthorized, detail: note}
	c.opMu.Lock()
	next, dispositionErr := c.reconcileRejected(ctx, cred, why)
	c.opMu.Unlock()
	if next != nil || KindOf(dispositionErr) != KindReauth || CodeOf(dispositionErr) != code {
		t.Error("the disposition did not return the ordinary reauthentication reason alone")
	}
	select {
	case <-old:
	default:
		t.Error("the original login did not end")
	}
	if store.clears.Load() != 1 {
		t.Error("the old state was not cleared exactly once")
	}
	if store.saves.Load() != 0 {
		t.Error("the disposition attempted to save other state")
	}
	if b, err := store.Load(ctx); err != nil || len(b) != 0 {
		t.Error("the store was not empty after the disposition")
	}
	issuer.set(func(f *fakeAuth) {
		if len(f.reqs) != 0 {
			t.Error("the local disposition made a request")
		}
	})
	raw := logs.String()
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var row struct {
		Time       time.Time
		Level, Msg string
		Err        struct {
			Kind   Kind
			Code   string
			Status int
		}
	}
	if dec.Decode(&row) != nil || dec.Decode(&struct{}{}) != io.EOF || row.Time.IsZero() || row.Level != "INFO" ||
		row.Msg != "codexauth: the refresh token was rejected; local credential cleared" ||
		row.Err.Kind != KindReauth || row.Err.Code != code || row.Err.Status != http.StatusUnauthorized {
		t.Error("expected one local disposition log with only the fixed message and structured reason")
	}
	for _, private := range []string{testAccountID, testUserID, testEmail, cred.RefreshToken, cred.Plan, note} {
		if strings.Contains(raw, private) {
			t.Error("a fixture identity, stored value or free-text detail appeared in the disposition log")
			break
		}
	}
}

// Positive control: the same account updates its display details, without
// ending the login or clearing the store. No result is used for another call.
func TestLocalSameAccountDetailUpdate(t *testing.T) {
	c, issuer, store, _ := newLocalRefreshFixture(t)
	ctx := ctx10(t)
	old, err := c.LoginMarker(ctx)
	before, acctErr := c.Account(ctx)
	if err != nil || old == nil || acctErr != nil || !before.SignedIn || before.Plan != "plus" || before.Label != testEmail {
		t.Fatal("missing the original account details")
	}
	issuer.set(func(f *fakeAuth) { f.refreshIDToken, f.rotate, f.plan, f.email = true, false, "pro", testEmail2 })
	if _, err := c.AccessToken(ctx); err != nil {
		t.Fatal("the ordinary same-account refresh failed")
	}
	if len(issuer.refreshes()) != 1 || store.saves.Load() != 1 || store.clears.Load() != 0 {
		t.Error("the same-account refresh did not save once without clearing")
	}
	if a, err := c.Account(ctx); err != nil || !a.SignedIn || a.AccountID != before.AccountID || a.Plan != "pro" || a.Label != testEmail2 {
		t.Error("the account view did not show the updated details")
	}
	b, err := store.Load(ctx)
	saved, parseErr := parseSecret(b)
	if err != nil || parseErr != nil || saved == nil || saved.AccountID != before.AccountID || saved.UserID != testUserID || saved.Plan != "pro" || saved.AccountLabel != testEmail2 {
		t.Error("the store did not retain the updated details of the same identity")
	}
	if current, err := c.LoginMarker(ctx); err != nil || current != old {
		t.Error("the ordinary refresh replaced the login marker")
	}
	select {
	case <-old:
		t.Error("the ordinary refresh ended the original login")
	default:
	}
}

func TestRefreshInvalidClientIsConfig(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.f.tokenReplies = []reply{{status: 401, body: `{"error":"invalid_client"}`}}
	h.clock.Advance(2 * time.Hour)
	_, err := h.c.AccessToken(ctx10(t))
	e := wantKind(t, err, KindConfig)
	if e.Code != "invalid_client" || e.Status != 401 {
		t.Fatalf("err %v", e)
	}
	if h.creds.stored(t) == nil {
		t.Fatal("credential cleared on a refused client")
	}
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
}

// Another 4xx is not "sign in again": the credential stays.
func TestRefreshOther4xxKeepsCredential(t *testing.T) {
	for _, rep := range []reply{{status: 400, body: `{"error":"invalid_request"}`}, {status: 403, body: `<html>blocked</html>`}} {
		h := newHarness(t)
		h.mustLogin()
		h.f.tokenReplies = []reply{rep}
		h.clock.Advance(2 * time.Hour)
		_, err := h.c.AccessToken(ctx10(t))
		wantKind(t, err, KindProtocol)
		if h.creds.stored(t) == nil || h.creds.clearCount() != 0 {
			t.Fatal("credential cleared")
		}
	}
}

func TestRefreshRetries5xx(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.f.tokenReplies = []reply{{status: 503}, {status: 502, body: `{"error":"server_error"}`}}
	h.clock.Advance(2 * time.Hour)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if n := len(h.f.refreshes()); n != 3 {
		t.Fatalf("%d refresh requests", n)
	}
	if h.sleepCount() != 2 || h.sleeps[0] != time.Second {
		t.Fatalf("back-off %v", h.sleeps)
	}

	h2 := newHarness(t)
	h2.mustLogin()
	h2.f.tokenReplies = []reply{{status: 503}, {status: 503}, {status: 429}, {status: 503}}
	h2.clock.Advance(2 * time.Hour)
	_, err := h2.c.AccessToken(ctx10(t))
	e := wantKind(t, err, KindTemporary)
	if !Retryable(e) || e.Status != 429 {
		t.Fatalf("err %v", e)
	}
	if n := len(h2.f.refreshes()); n != refreshAttempts {
		t.Fatalf("%d refresh requests", n)
	}
	if h2.creds.stored(t) == nil {
		t.Fatal("credential cleared on a temporary failure")
	}
}

// A connection that breaks after the request was sent is not retried: the
// server may have rotated the refresh token already.
func TestRefreshNetworkFailureNotRepeated(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.clock.Advance(2 * time.Hour)
	h.f.set(func(f *fakeAuth) { f.tokenReplies = []reply{{status: -1}} })
	_, err := h.c.AccessToken(ctx10(t))
	wantKind(t, err, KindTemporary)
	if n := len(h.f.refreshes()); n != 1 {
		t.Fatalf("%d refresh requests", n)
	}
}

func TestRefreshConnectionRefusedRetried(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.clock.Advance(2 * time.Hour)
	h.tr.refuse(2)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if n := len(h.f.refreshes()); n != 1 {
		t.Fatalf("%d refresh requests reached the server", n)
	}
}

func TestRotatedTokenSaveFailure(t *testing.T) {
	changes := &changeCounter{}
	h := newHarness(t, func(c *Config) { c.OnChange = changes.on })
	h.mustLogin()
	changes.waitAbove(t, 0)
	old, _ := h.c.AccessToken(ctx10(t))
	rtDisk := h.creds.stored(t).RefreshToken

	h.creds.set(func(m *memCreds) { m.failSave = errors.New("disk full") })
	h.clock.Advance(57 * time.Minute) // within 5 min of the end: refresh, rotation, save fails
	before := changes.get()
	tok, err := h.c.AccessToken(ctx10(t))
	if err != nil || tok != old {
		h.note(err)
		t.Fatalf("AccessToken: %v; want the old token while it is valid", err)
	}
	if n := len(h.f.refreshes()); n != 1 {
		t.Fatalf("%d refreshes", n)
	}
	if h.creds.stored(t).RefreshToken != rtDisk {
		t.Fatal("store changed")
	}
	acct, err := h.c.Account(ctx10(t))
	h.note(acct.Warning)
	if err != nil || acct.Warning == nil || KindOf(acct.Warning) != KindStorage || CodeOf(acct.Warning) != CodeRotatedUnsaved {
		t.Fatalf("account %v, %v", acct, err)
	}
	changes.waitAbove(t, before)

	// Still within the old token's life: the old one, no new refresh and
	// never the rotated-away refresh token again.
	h.clock.Advance(time.Minute)
	if tok, err := h.c.AccessToken(ctx10(t)); err != nil || tok != old {
		t.Fatalf("AccessToken: %v", err)
	}
	// After it ended: an explicit error, still no request with the old
	// refresh token.
	h.clock.Advance(5 * time.Minute)
	_, err = h.c.AccessToken(ctx10(t))
	e := wantKind(t, err, KindStorage)
	if e.Code != CodeRotatedUnsaved || !strings.Contains(e.Error(), "disk full") {
		t.Fatalf("err %v", e)
	}
	for _, r := range h.f.refreshes()[1:] {
		if r.json["refresh_token"] == rtDisk {
			t.Fatal("the rotated-away refresh token was sent again")
		}
	}
	// A 401 with the old token cannot be served either.
	_, err = h.c.Invalidate(ctx10(t), old)
	wantKind(t, err, KindStorage)

	// The store recovers: the held credential is saved, then the next
	// refresh uses the new refresh token; the server never saw a reuse.
	h.creds.set(func(m *memCreds) { m.failSave = nil })
	h.clock.Advance(time.Minute)
	tok, err = h.c.AccessToken(ctx10(t))
	if err != nil || tok == old {
		t.Fatalf("after recovery: %v", err)
	}
	if h.creds.stored(t).RefreshToken == rtDisk {
		t.Fatal("rotated credential still not saved")
	}
	if acct, _ := h.c.Account(ctx10(t)); acct.Warning != nil {
		t.Fatal("warning kept")
	}
	for i, r := range h.f.refreshes() {
		if i > 0 && r.json["refresh_token"] == rtDisk {
			t.Fatalf("refresh %d reused the rotated-away refresh token", i)
		}
	}
}

// The held credential is saved and its access token used directly when it
// is still fresh (no extra refresh).
func TestRotatedTokenSavedLaterWithoutNewRefresh(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	old, _ := h.c.AccessToken(ctx10(t))
	h.creds.set(func(m *memCreds) { m.failSave = errors.New("locked") })
	h.clock.Advance(56 * time.Minute)
	if tok, _ := h.c.AccessToken(ctx10(t)); tok != old {
		t.Fatal("not the old token")
	}
	h.creds.set(func(m *memCreds) { m.failSave = nil })
	h.clock.Advance(saveRetryInterval + time.Second)
	tok, err := h.c.AccessToken(ctx10(t))
	if err != nil || tok == old {
		t.Fatalf("AccessToken: %v", err)
	}
	if n := len(h.f.refreshes()); n != 1 {
		t.Fatalf("%d refreshes", n)
	}
}

func TestStoredCredentialLoadedAfterRestart(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	stored := h.creds.stored(t)
	c2 := secondClient(t, h)
	acct, err := c2.Account(ctx10(t))
	h.note(acct)
	if err != nil || !acct.SignedIn || acct.Label != testEmail || acct.AccountID != testAccountID || acct.Plan != "plus" {
		t.Fatalf("account %v %v", acct, err)
	}
	if _, err := c2.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	r := h.f.refreshes()
	if len(r) != 1 || r[0].json["refresh_token"] != stored.RefreshToken {
		t.Fatal("restart did not refresh with the stored credential")
	}
}

func TestStoredCredentialProblems(t *testing.T) {
	h := newHarness(t)
	if _, err := h.c.AccessToken(ctx10(t)); KindOf(err) != KindNotSignedIn || !errors.Is(err, ErrNotSignedIn) {
		t.Fatalf("empty store: %v", err)
	}
	if acct, err := h.c.Account(ctx10(t)); err != nil || acct.SignedIn {
		t.Fatalf("empty store account %v %v", acct, err)
	}
	if _, err := h.c.AccountID(ctx10(t)); KindOf(err) != KindNotSignedIn {
		t.Fatalf("empty store account id: %v", err)
	}

	for _, raw := range []string{
		`not json`,
		`{"v":2}`,
		`{"v":1,"refresh_token":"tok_test_r","client_id":"another_client","account_id":"acct_test_x"}`,
		`{"v":1,"refresh_token":"tok_test_r","client_id":"` + ClientID + `"}`,
		`{"v":1,"refresh_token":"tok_test_r","client_id":"` + ClientID + `","account_id":"acct test"}`,
		`{"v":1,"client_id":"` + ClientID + `","account_id":"acct_test_x"}`,
	} {
		h := newHarness(t)
		h.creds.data = []byte(raw)
		_, err := h.c.AccessToken(ctx10(t))
		e := wantKind(t, err, KindReauth)
		if e.Code != CodeCredentialInvalid {
			t.Fatalf("%s: %v", raw, e)
		}
		if _, err := h.c.Account(ctx10(t)); KindOf(err) != KindReauth {
			t.Fatalf("account: %v", err)
		}
		if n := len(h.f.requests("/oauth/token")); n != 0 {
			t.Fatalf("%d token requests", n)
		}
	}

	h2 := newHarness(t)
	h2.creds.failLoad = errors.New("key unreadable")
	_, err := h2.c.AccessToken(ctx10(t))
	wantKind(t, err, KindStorage)
	_, err = h2.c.AccountID(ctx10(t))
	wantKind(t, err, KindStorage)
}

func TestDropCacheRereadsStore(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.creds.set(func(m *memCreds) { m.data = nil }) // removed behind the client's back
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal("the cached token should still be handed out before DropCache")
	}
	h.c.DropCache()
	if _, err := h.c.AccessToken(ctx10(t)); KindOf(err) != KindNotSignedIn {
		t.Fatalf("after DropCache: %v", err)
	}
}

func TestAccessTokenCallerCancel(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.clock.Advance(2 * time.Hour)
	block := make(chan struct{})
	h.f.set(func(f *fakeAuth) { f.refreshBlock = block })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := h.c.AccessToken(ctx); done <- err }()
	waitFor(t, "the refresh reached the server", func() bool { return len(h.f.refreshes()) > 0 })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	// The refresh itself was not abandoned: its rotation is saved.
	rt := h.creds.stored(t).RefreshToken
	close(block)
	waitFor(t, "the rotation saved", func() bool { return h.creds.stored(t).RefreshToken != rt })
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if n := len(h.f.refreshes()); n != 1 {
		t.Fatalf("%d refreshes", n)
	}
}

// A refresh answer's ID token updates the plan and label of the same
// account (saved, OnChange). An incompatible answer ends the login.
func TestRefreshIDTokenUpdatesDetails(t *testing.T) {
	changes := &changeCounter{}
	h := newHarness(t, func(c *Config) { c.OnChange = changes.on })
	h.mustLogin()
	changes.waitAbove(t, 0)
	h.f.set(func(f *fakeAuth) { f.refreshIDToken, f.plan, f.email, f.rotate = true, "pro", testEmail2, false })
	before := changes.get()
	h.clock.Advance(2 * time.Hour)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	acct, _ := h.c.Account(ctx10(t))
	h.note(acct)
	if acct.Plan != "pro" || acct.Label != testEmail2 || acct.AccountID != testAccountID {
		t.Fatalf("account %v", acct)
	}
	if s := h.creds.stored(t); s.Plan != "pro" || s.AccountLabel != testEmail2 {
		t.Fatal("updated details not saved")
	}
	changes.waitAbove(t, before)

	// an unreadable one: ignored too
	h.f.set(func(f *fakeAuth) { f.mutateID = func(map[string]any) string { return "garbage" } })
	h.clock.Advance(2 * time.Hour)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if s := h.creds.stored(t); s.AccountID != testAccountID || s.Plan != "pro" {
		t.Fatal("an unreadable ID token changed the credential")
	}

	for _, tc := range []struct {
		name, account, user string
		restricted          bool
	}{
		{"another_account", "orchard-different-account", testUserID, false},
		{"another_known_user", testAccountID, "orchard-different-user", false},
		{"restricted_account", testAccountID, testUserID, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, issuer, store, logs := newLocalRefreshFixture(t)
			ctx := t.Context()
			old, err := c.LoginMarker(ctx)
			if err != nil || old == nil {
				t.Fatal("initial login unavailable")
			}
			before, err := store.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			cred, err := c.ensureLoaded(ctx)
			if err != nil {
				t.Fatal(err)
			}
			const access, refresh, label, plan = "orchard-answer-access", "orchard-answer-refresh", "orchard-label", "orchard-plan"
			id := fakeJWT(map[string]any{claimAuth: map[string]any{"chatgpt_account_id": tc.account, "chatgpt_user_id": tc.user, "chatgpt_plan_type": plan, "chatgpt_account_is_fedramp": tc.restricted}, "email": label}, "orchard-signature")
			c.opMu.Lock()
			tok, err := c.applyRefresh(ctx, cred, &tokenResponse{AccessToken: access, RefreshToken: refresh, IDToken: id}, c.now(), "", "")
			c.opMu.Unlock()
			if tok != "" || KindOf(err) != KindReauth {
				t.Fatal("incompatible answer must return only a reauthentication error")
			}
			select {
			case <-old:
			default:
				t.Fatal("previous login is still active")
			}
			if a, err := c.Account(ctx); err != nil || a.SignedIn || KindOf(a.Reauth) != KindReauth {
				t.Fatal("reauthentication not visible to the manager")
			}
			if marker, err := c.LoginMarker(ctx); marker != nil || err == nil {
				t.Fatal("old store reactivated the ended login")
			}
			if v, err := c.AccessToken(ctx); v != "" || err == nil {
				t.Fatal("ended login supplied an access value")
			}
			c.DropCache()
			if _, err := c.RequestCredentials(ctx, nil, ""); KindOf(err) != KindReauth {
				t.Fatal("reload allowed grouped read")
			}
			if _, err := c.AccessToken(ctx); KindOf(err) != KindReauth {
				t.Fatal("reload allowed a token read")
			}
			if _, err := c.AccountID(ctx); KindOf(err) != KindReauth {
				t.Fatal("reload allowed account selection")
			}
			if a, err := c.Account(ctx); err != nil || a.SignedIn || KindOf(a.Reauth) != KindReauth {
				t.Fatal("reload cleared reauthentication")
			}
			cfg := c.cfg
			replacement, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer replacement.Close()
			loads := store.loads.Load()
			if _, err := replacement.LoginMarker(ctx); KindOf(err) != KindReauth || store.loads.Load() != loads {
				t.Fatal("replacement client reopened the store")
			}
			// A fresh process loads the unchanged original sign-in. No returned
			// value is used on a request. A second incompatible local input is
			// discarded before use on that client as well.
			cfg.LoginHealth = nil
			restarted, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			orig, err := restarted.ensureLoaded(ctx)
			if err != nil || orig.AccountID != testAccountID {
				t.Fatal("restart did not load the original sign-in")
			}
			restarted.opMu.Lock()
			v, err := restarted.applyRefresh(ctx, orig, &tokenResponse{AccessToken: access, RefreshToken: refresh, IDToken: id}, restarted.now(), "", "")
			restarted.opMu.Unlock()
			if v != "" || KindOf(err) != KindReauth {
				t.Fatal("restart accepted incompatible local input")
			}
			after, err := store.Load(ctx)
			if err != nil || string(before) != string(after) || store.saves.Load() != 0 || store.clears.Load() != 0 {
				t.Fatal("incompatible answer changed the store")
			}
			c.mu.Lock()
			empty := c.cred == nil && c.access == "" && c.pending == nil
			c.mu.Unlock()
			if !empty {
				t.Fatal("rejected answer left live state")
			}
			issuer.set(func(f *fakeAuth) {
				if len(f.reqs) != 0 {
					t.Error("local decision made a request")
				}
			})
			for _, marker := range []string{access, refresh, label, plan, id, tc.account, tc.user} {
				if strings.Contains(logs.String(), marker) {
					t.Fatal("private value in log")
				}
			}
			if !strings.Contains(logs.String(), "refresh identity changed; sign-in required") {
				t.Fatal("missing fixed reauthentication reason")
			}
		})
	}
}
