// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package chatgptauth

// Recovery paths (review R102): rotated refresh tokens are never lost to an
// unusable answer, a stale client never deletes a newer credential, the
// failure cooldown, the revocation rules of a sign-in while signed in, and
// the calls that must not wait or must not race.

import (
	"context"
	"crypto/rsa"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/oauthkit"
)

func resetAnswers(f *fakeAuth) {
	f.expiresIn, f.omitAccess, f.tokenType = 3600, false, nil
}

func TestRotatedRefreshTokenKeptWhenAnswerUnusable(t *testing.T) {
	cases := []struct {
		name    string
		mod     func(f *fakeAuth)
		wantErr Kind   // "" = the call succeeds
		code    string // of the error or of Account.Warning
	}{
		{"no expires_in", func(f *fakeAuth) { f.expiresIn = nil }, "", "no_expires_in"},
		{"expires_in not a number", func(f *fakeAuth) { f.expiresIn = "soon" }, "", "no_expires_in"},
		{"no access token", func(f *fakeAuth) { f.omitAccess = true }, KindProtocol, "no_access_token"},
		{"not a bearer token", func(f *fakeAuth) { f.tokenType = "mac" }, KindProtocol, "token_type"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.mustLogin()
			rt1 := h.creds.stored(t).RefreshToken
			h.f.set(tc.mod)
			h.clock.Advance(2 * time.Hour)
			tok, err := h.c.AccessToken(ctx10(t))
			if rt2 := h.creds.stored(t).RefreshToken; rt2 == rt1 {
				t.Fatal("the rotated refresh token was not saved")
			}
			if tc.wantErr == "" {
				if err != nil || tok == "" {
					t.Fatalf("AccessToken = %q, %v", tok, err)
				}
				acct, _ := h.c.Account(ctx10(t))
				if CodeOf(acct.Warning) != tc.code {
					t.Fatalf("warning %v", acct.Warning)
				}
				h.note(acct.Warning)
			} else if e := wantKind(t, err, tc.wantErr); e.Code != tc.code {
				t.Fatalf("code %q", e.Code)
			}
			// The next refresh sends the rotated token, never the dead one,
			// and the credential survives.
			h.f.set(resetAnswers)
			h.clock.Advance(2 * time.Hour)
			if _, err := h.c.AccessToken(ctx10(t)); err != nil {
				t.Fatalf("next refresh: %v", err)
			}
			reqs := h.f.tokenRequests("refresh_token")
			for i, r := range reqs[1:] {
				if r.form.Get("refresh_token") == rt1 {
					t.Fatalf("refresh %d resent the rotated-away refresh token", i+1)
				}
			}
			if h.creds.stored(t) == nil {
				t.Fatal("credential cleared")
			}
			if acct, _ := h.c.Account(ctx10(t)); acct.Warning != nil {
				t.Fatalf("warning kept after a good answer: %v", acct.Warning)
			}
		})
	}
}

func TestRotatedUnusableAnswerAndSaveFailure(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	rt1 := h.creds.stored(t).RefreshToken
	h.f.set(func(f *fakeAuth) { f.expiresIn = nil })
	h.creds.set(func(m *memCreds) { m.failSave = errors.New("disk full") })
	h.clock.Advance(2 * time.Hour)
	_, err := h.c.AccessToken(ctx10(t))
	wantKind(t, err, KindStorage)
	h.creds.set(func(m *memCreds) { m.failSave = nil })
	h.clock.Advance(saveRetryInterval + time.Second)
	tok, err := h.c.AccessToken(ctx10(t))
	if err != nil || tok == "" {
		t.Fatalf("after recovery: %q, %v", tok, err)
	}
	if s := h.creds.stored(t); s.RefreshToken == rt1 {
		t.Fatal("the held rotation was not saved")
	}
	if n := len(h.f.tokenRequests("refresh_token")); n != 1 {
		t.Fatalf("%d refreshes (the held access token was usable)", n)
	}
}

func TestSignInKeepsCredentialWhenAccessTokenUnusable(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mod      func(f *fakeAuth)
		refreshs int // refreshes the first AccessToken needs
	}{
		{"no expires_in", func(f *fakeAuth) { f.expiresIn = nil }, 0},
		{"no access token", func(f *fakeAuth) { f.omitAccess = true }, 1},
		{"not a bearer token", func(f *fakeAuth) { f.tokenType = "mac" }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.f.set(tc.mod)
			if st := h.login(); st.State != oauthkit.StateDone {
				t.Fatalf("ended %+v", st)
			}
			if h.creds.stored(t) == nil || len(h.f.revokedTokens()) != 0 {
				t.Fatal("credential not kept")
			}
			h.f.set(resetAnswers)
			if tok, err := h.c.AccessToken(ctx10(t)); err != nil || tok == "" {
				t.Fatalf("AccessToken = %q, %v", tok, err)
			}
			if n := len(h.f.tokenRequests("refresh_token")); n != tc.refreshs {
				t.Fatalf("%d refreshes", n)
			}
		})
	}
}

func TestSignInWithoutIDTokenRevokes(t *testing.T) {
	h := newHarness(t)
	h.f.noIDToken = true
	e := wantKind(t, h.login().Err, KindProtocol)
	if e.Code != "incomplete_tokens" {
		t.Fatalf("code %q", e.Code)
	}
	if r := h.f.revokedTokens(); len(r) != 1 {
		t.Fatalf("revoked %v", r)
	}
}

// secondClient is another client on the harness's stores (another process,
// or a stale cache).
func secondClient(t *testing.T, h *harness) *Client {
	t.Helper()
	b, err := New(Config{Credentials: h.creds, HostID: h.host, ClientID: h.cid, Transport: h.tr,
		Logger: slog.New(slog.NewJSONHandler(h.logs, nil)), Now: h.clock.Now,
		Sleep: func(ctx context.Context, d time.Duration) error { return ctx.Err() }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return b
}

func TestStaleClientAdoptsNewerCredential(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	b := secondClient(t, h)
	if a, err := b.Account(ctx10(t)); err != nil || !a.SignedIn {
		t.Fatalf("b account %v %v", a, err)
	}
	rt1 := h.creds.stored(t).RefreshToken
	h.clock.Advance(2 * time.Hour)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil { // A rotates and saves rt2
		t.Fatal(err)
	}
	rt2 := h.creds.stored(t).RefreshToken
	// B still holds rt1: rejected as reused, the store has rt2, B adopts it.
	tok, err := b.AccessToken(ctx10(t))
	if err != nil || tok == "" {
		t.Fatalf("stale client: %q, %v", tok, err)
	}
	s := h.creds.stored(t)
	if s == nil {
		t.Fatal("the stale client deleted the newer credential")
	}
	if s.RefreshToken == rt1 || s.RefreshToken == rt2 {
		t.Fatal("the adopted credential was not refreshed")
	}
	reqs := h.f.tokenRequests("refresh_token")
	if len(reqs) != 3 || reqs[1].form.Get("refresh_token") != rt1 || reqs[2].form.Get("refresh_token") != rt2 {
		t.Fatalf("%d refreshes", len(reqs))
	}
	// And A, now stale itself, recovers the same way.
	h.clock.Advance(2 * time.Hour)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatalf("A after B rotated: %v", err)
	}
	if h.creds.stored(t) == nil {
		t.Fatal("credential cleared")
	}
}

// When the server ends the whole family on a reuse, the adopted credential
// is rejected too: then it is cleared (the store still holds that one).
func TestStaleClientWhenServerEndsFamily(t *testing.T) {
	h := newHarness(t)
	h.f.reuseKillsFamily = true
	h.mustLogin()
	b := secondClient(t, h)
	if _, err := b.Account(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(2 * time.Hour)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	_, err := b.AccessToken(ctx10(t))
	wantKind(t, err, KindReauth)
	if h.creds.stored(t) != nil {
		t.Fatal("a credential the server ended was kept")
	}
	if id, _ := h.cid.get(); id == "" {
		t.Fatal("registration lost")
	}
}

func TestReauthKeepsStoreThatCannotBeRead(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.f.tokenReplies = []reply{{status: 400, body: `{"error":"invalid_grant"}`}}
	h.creds.set(func(m *memCreds) { m.failLoad = errors.New("database is locked") })
	h.clock.Advance(2 * time.Hour)
	_, err := h.c.AccessToken(ctx10(t))
	// Not "sign in again": nothing was cleared, the caller must not show
	// the account as signed out.
	if e := wantKind(t, err, KindStorage); e.Code != CodeStoreUnreadable {
		t.Fatalf("code %q", e.Code)
	}
	h.creds.set(func(m *memCreds) { m.failLoad = nil })
	if h.creds.clears != 0 || h.creds.stored(t) == nil {
		t.Fatal("cleared without reading the store again")
	}
}

// The store holds what this version cannot parse when the server rejects
// the token in memory: left as it is, like ensureLoaded does (R102b-11).
func TestReauthLeavesUnparsableStore(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	future := []byte(`{"v":2,"refresh_token":"tok_test_refresh_future","client_id":"oaiapp_test_client_1","sub":"sub_test_user_1"}`)
	h.creds.set(func(m *memCreds) { m.data = future })
	h.f.tokenReplies = []reply{{status: 400, body: `{"error":"invalid_grant"}`}}
	h.clock.Advance(2 * time.Hour)
	_, err := h.c.AccessToken(ctx10(t))
	if e := wantKind(t, err, KindReauth); e.Code != CodeCredentialInvalid {
		t.Fatalf("code %q", e.Code)
	}
	h.creds.mu.Lock()
	kept := string(h.creds.data) == string(future) && h.creds.clears == 0
	h.creds.mu.Unlock()
	if !kept {
		t.Fatal("content this version cannot parse was deleted")
	}
	// Read again next time, without asking the server.
	_, err = h.c.AccessToken(ctx10(t))
	if CodeOf(err) != CodeCredentialInvalid || len(h.f.tokenRequests("refresh_token")) != 1 {
		t.Fatalf("second call: %v", err)
	}
}

// Without expires_in the documented hour is assumed: one refresh per hour
// of use, also with earliest_refresh_at (R102b-6).
func TestFallbackLifetimeRefreshRate(t *testing.T) {
	for _, earliest := range []any{nil, 3300} {
		h := newHarness(t)
		h.f.set(func(f *fakeAuth) { f.expiresIn = nil; f.earliest = earliest })
		h.mustLogin()
		for i := 0; i < 60; i++ {
			h.clock.Advance(time.Minute)
			if _, err := h.c.AccessToken(ctx10(t)); err != nil {
				t.Fatalf("minute %d: %v", i, err)
			}
		}
		if n := len(h.f.tokenRequests("refresh_token")); n != 1 {
			t.Fatalf("earliest_refresh_at=%v: %d refreshes in one hour", earliest, n)
		}
	}
}

// earliest_refresh_at holds back proactive refreshes even past the token's
// end; a 401 (Invalidate) still refreshes.
func TestEarliestRefreshAtBeyondExpiry(t *testing.T) {
	h := newHarness(t)
	h.f.set(func(f *fakeAuth) { f.expiresIn = 600; f.earliest = h.clock.Now().Add(30 * time.Minute).Unix() })
	h.mustLogin()
	tok1, _ := h.c.AccessToken(ctx10(t))
	h.clock.Advance(20 * time.Minute) // past expires_in, before earliest_refresh_at
	if tok, err := h.c.AccessToken(ctx10(t)); err != nil || tok != tok1 {
		t.Fatalf("AccessToken = %q, %v", tok, err)
	}
	if n := len(h.f.tokenRequests("refresh_token")); n != 0 {
		t.Fatalf("%d proactive refreshes before earliest_refresh_at", n)
	}
	tok2, err := h.c.Invalidate(ctx10(t), tok1)
	if err != nil || tok2 == tok1 {
		t.Fatalf("Invalidate = %q, %v", tok2, err)
	}
	if n := len(h.f.tokenRequests("refresh_token")); n != 1 {
		t.Fatalf("%d refreshes", n)
	}
}

// A 200 answer without a usable access token starts the cooldown: calls
// do not rotate one after the other (R102b-7).
func TestNoAccessTokenAnswerCooldown(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.f.set(func(f *fakeAuth) { f.omitAccess = true })
	h.clock.Advance(2 * time.Hour)
	var first *Error
	for i := 0; i < 10; i++ {
		_, err := h.c.AccessToken(ctx10(t))
		e := wantKind(t, err, KindProtocol)
		if first == nil {
			first = e
		} else if e != first {
			t.Fatalf("call %d: not the same failure: %v", i, e)
		}
	}
	if n := len(h.f.tokenRequests("refresh_token")); n != 1 {
		t.Fatalf("%d refreshes for 10 calls", n)
	}
	h.clock.Advance(failureCooldown + time.Second)
	h.f.set(resetAnswers)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if n := len(h.f.tokenRequests("refresh_token")); n != 2 {
		t.Fatalf("%d refreshes", n)
	}

	// With a still valid token: that token, also during the cooldown.
	h2 := newHarness(t)
	h2.mustLogin()
	old, _ := h2.c.AccessToken(ctx10(t))
	h2.f.set(func(f *fakeAuth) { f.omitAccess = true })
	h2.clock.Advance(56 * time.Minute)
	for i := 0; i < 3; i++ {
		if tok, err := h2.c.AccessToken(ctx10(t)); err != nil || tok != old {
			t.Fatalf("call %d: %q, %v", i, tok, err)
		}
	}
	if n := len(h2.f.tokenRequests("refresh_token")); n != 1 {
		t.Fatalf("%d refreshes", n)
	}
}

// A 401 arrives while a refresh that will fail is in flight: nobody gets
// the rejected token back (R102b-8).
func TestRejectedTokenDuringFailingRefresh(t *testing.T) {
	sleeping := make(chan struct{}, 8)
	release := make(chan struct{})
	h := newHarness(t, func(c *Config) {
		c.Sleep = func(ctx context.Context, d time.Duration) error {
			sleeping <- struct{}{}
			<-release
			return ctx.Err()
		}
	})
	h.mustLogin()
	old, _ := h.c.AccessToken(ctx10(t))
	h.clock.Advance(57 * time.Minute)
	h.tr.refuse(3)
	type result struct {
		tok string
		err error
	}
	a := make(chan result, 1)
	go func() { tok, err := h.c.AccessToken(ctx10(t)); a <- result{tok, err} }()
	<-sleeping
	inv := make(chan result, 1)
	go func() { tok, err := h.c.Invalidate(ctx10(t), old); inv <- result{tok, err} }()
	time.Sleep(50 * time.Millisecond) // let it join the run
	close(release)
	ra, ri := <-a, <-inv
	if ra.tok == old || ri.tok == old {
		t.Fatalf("the rejected token was handed out (AccessToken %v, Invalidate %v)", ra.tok == old, ri.tok == old)
	}
	wantKind(t, ra.err, KindTemporary)
	wantKind(t, ri.err, KindTemporary)
	if tok, _ := h.c.AccessToken(ctx10(t)); tok == old {
		t.Fatal("the next AccessToken handed out the rejected token")
	}
}

// Account's first read races DropCache or a sign-in: a read that started
// before the change is not installed over it.
func TestAccountRacingDropCacheAndSignIn(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.c.DropCache()
	gate, entered := make(chan struct{}), make(chan struct{})
	h.creds.set(func(m *memCreds) { m.loadGate, m.loadEntered = gate, entered })
	done := make(chan Account, 1)
	go func() { a, _ := h.c.Account(ctx10(t)); done <- a }()
	<-entered
	h.c.DropCache()
	h.creds.set(func(m *memCreds) { m.data = nil }) // removed meanwhile
	close(gate)
	<-done
	if _, err := h.c.AccessToken(ctx10(t)); KindOf(err) != KindNotSignedIn {
		t.Fatalf("the stale read was installed: %v", err)
	}

	// A sign-in commits while the first read waits: the sign-in wins.
	h2 := newHarness(t)
	h2.mustLogin()
	h2.c.DropCache()
	gate2, entered2 := make(chan struct{}), make(chan struct{})
	h2.creds.set(func(m *memCreds) { m.loadGate, m.loadEntered = gate2, entered2 })
	done2 := make(chan Account, 1)
	go func() { a, _ := h2.c.Account(ctx10(t)); done2 <- a }()
	<-entered2
	h2.clock.Advance(time.Minute)
	h2.mustLogin()
	close(gate2)
	acct := <-done2
	if !acct.Since.Equal(h2.clock.Now()) {
		t.Fatalf("Account returned the older credential (since %v, now %v)", acct.Since, h2.clock.Now())
	}
	if _, err := h2.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if n := len(h2.f.tokenRequests("refresh_token")); n != 0 {
		t.Fatalf("%d refreshes: the new sign-in's token was lost", n)
	}
}

// Logout's wait for a cancelled sign-in honours its ctx, and a sign-in
// that resumes afterwards never commits.
func TestLogoutWaitHonoursContext(t *testing.T) {
	sleeping := make(chan struct{}, 4)
	release := make(chan struct{})
	h := newHarness(t, func(c *Config) {
		c.Sleep = func(ctx context.Context, d time.Duration) error { // ignores ctx on purpose
			sleeping <- struct{}{}
			<-release
			return nil
		}
	})
	h.f.jwksReplies = []reply{{status: 503}}
	authURL := h.start(LoginOptions{})
	browserGet(t, h.f.authorize(t, authURL))
	<-sleeping // the exchange waits between two JWKS attempts
	// The store is read first: a sign-out whose ctx ends before the store
	// was read refuses (review R112 S1, TestLogoutCancelledBeforeTheStoreIsRead).
	if _, err := h.c.Account(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := h.c.Logout(ctx); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Logout waited %v", d)
	}
	close(release)
	st := h.finish()
	if st.State == oauthkit.StateDone || h.creds.stored(t) != nil {
		t.Fatalf("the cancelled sign-in committed after the sign-out: %+v", st)
	}
}

func TestRefreshFailureCooldown(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.clock.Advance(2 * time.Hour) // the access token has ended
	h.f.tokenReplies = []reply{{status: 503}, {status: 503}, {status: 503}}
	_, err := h.c.AccessToken(ctx10(t))
	first := wantKind(t, err, KindTemporary)
	n := len(h.f.tokenRequests("refresh_token"))
	if n != refreshAttempts {
		t.Fatalf("%d refreshes", n)
	}
	h.clock.Advance(10 * time.Second)
	_, err = h.c.AccessToken(ctx10(t))
	if e := wantKind(t, err, KindTemporary); e != first {
		t.Fatalf("not the same failure: %v", e)
	}
	_, err = h.c.Invalidate(ctx10(t), "tok_test_whatever")
	wantKind(t, err, KindTemporary)
	if got := len(h.f.tokenRequests("refresh_token")); got != n {
		t.Fatalf("a refresh was sent during the cooldown (%d)", got)
	}
	h.clock.Advance(6 * time.Second)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatalf("after the cooldown: %v", err)
	}
	if got := len(h.f.tokenRequests("refresh_token")); got != n+1 {
		t.Fatalf("%d refreshes", got)
	}
}

func TestRefreshFailureKeepsValidToken(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	old, _ := h.c.AccessToken(ctx10(t))
	h.clock.Advance(56 * time.Minute) // within 5 min of the end, still valid
	h.f.tokenReplies = []reply{{status: 503}, {status: 503}, {status: 503}}
	if tok, err := h.c.AccessToken(ctx10(t)); err != nil || tok != old {
		t.Fatalf("AccessToken = %q, %v; want the still valid token", tok, err)
	}
	h.clock.Advance(5 * time.Second)
	if tok, err := h.c.AccessToken(ctx10(t)); err != nil || tok != old {
		t.Fatalf("during the cooldown: %q, %v", tok, err)
	}
	if n := len(h.f.tokenRequests("refresh_token")); n != refreshAttempts {
		t.Fatalf("%d refreshes", n)
	}
	h.clock.Advance(failureCooldown)
	if tok, err := h.c.AccessToken(ctx10(t)); err != nil || tok == old {
		t.Fatalf("after the cooldown: %q, %v", tok, err)
	}
}

func narrowScope(f *fakeAuth) {
	s := "openid profile email offline_access resource.invoke"
	f.scope = &s
}

func TestSignInWhileSignedInRevocationRules(t *testing.T) {
	t.Run("same account, plan scope missing", func(t *testing.T) {
		h := newHarness(t)
		h.mustLogin()
		rt1 := h.creds.stored(t).RefreshToken
		h.f.set(narrowScope)
		wantKind(t, h.login().Err, KindMissingPlanScope)
		if r := h.f.revokedTokens(); len(r) != 0 {
			t.Fatalf("revoked %d tokens", len(r))
		}
		if h.creds.stored(t).RefreshToken != rt1 {
			t.Fatal("the current credential was replaced")
		}
		if _, err := h.c.AccessToken(ctx10(t)); err != nil {
			t.Fatalf("the current credential stopped working: %v", err)
		}
	})
	t.Run("ID token refused (account unknown)", func(t *testing.T) {
		h := newHarness(t)
		h.mustLogin()
		h.f.set(func(f *fakeAuth) {
			f.sub = testSub2
			f.mutateID = func(hdr, c map[string]any) (*rsa.PrivateKey, string) { c["nonce"] = "nonce_test_other"; return nil, "" }
		})
		wantKind(t, h.login().Err, KindIDToken)
		if r := h.f.revokedTokens(); len(r) != 0 {
			t.Fatalf("revoked %d tokens", len(r))
		}
	})
	t.Run("same account, save fails", func(t *testing.T) {
		h := newHarness(t)
		h.mustLogin()
		h.creds.set(func(m *memCreds) { m.failSave = errors.New("disk full") })
		wantKind(t, h.login().Err, KindStorage)
		if r := h.f.revokedTokens(); len(r) != 0 {
			t.Fatalf("revoked %d tokens", len(r))
		}
	})
	t.Run("another account, plan scope missing", func(t *testing.T) {
		h := newHarness(t)
		h.mustLogin()
		rt1 := h.creds.stored(t).RefreshToken
		h.f.set(func(f *fakeAuth) { f.sub = testSub2; narrowScope(f) })
		wantKind(t, h.login().Err, KindMissingPlanScope)
		r := h.f.revokedTokens()
		if len(r) != 1 || r[0] == rt1 {
			t.Fatalf("revoked %v", r)
		}
		if h.creds.stored(t).RefreshToken != rt1 {
			t.Fatal("the current credential was replaced")
		}
	})
	t.Run("another account, save fails", func(t *testing.T) {
		h := newHarness(t)
		h.mustLogin()
		old, _ := h.c.AccessToken(ctx10(t))
		rt1 := h.creds.stored(t).RefreshToken
		h.f.set(func(f *fakeAuth) { f.sub = testSub2 })
		h.creds.set(func(m *memCreds) { m.failSave = errors.New("disk full") })
		wantKind(t, h.login().Err, KindStorage)
		if r := h.f.revokedTokens(); len(r) != 1 || r[0] == rt1 {
			t.Fatalf("revoked %v", r)
		}
		if tok, err := h.c.AccessToken(ctx10(t)); err != nil || tok != old {
			t.Fatalf("the current account stopped working: %q %v", tok, err)
		}
	})
	t.Run("another account, sign-in works", func(t *testing.T) {
		h := newHarness(t)
		h.mustLogin()
		rt1 := h.creds.stored(t).RefreshToken
		h.f.set(func(f *fakeAuth) { f.sub = testSub2 })
		h.mustLogin()
		s := h.creds.stored(t)
		if s.Subject != testSub2 {
			t.Fatal("not replaced")
		}
		if r := h.f.revokedTokens(); len(r) != 1 || r[0] != rt1 {
			t.Fatalf("the previous account's refresh token was not revoked: %d", len(r))
		}
	})
	t.Run("another account, revoking the old one fails", func(t *testing.T) {
		h := newHarness(t)
		h.mustLogin()
		h.f.set(func(f *fakeAuth) { f.sub = testSub2; f.revokeReplies = []reply{{status: 503}} })
		h.mustLogin()
		if h.creds.stored(t).Subject != testSub2 {
			t.Fatal("not replaced")
		}
		if !strings.Contains(h.logs.String(), "revoking the previous account's refresh token failed") {
			t.Fatal("no warning")
		}
	})
}

func TestAccountDoesNotWaitForRefresh(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.clock.Advance(2 * time.Hour)
	block := make(chan struct{})
	h.f.set(func(f *fakeAuth) { f.refreshBlock = block })
	done := make(chan error, 1)
	go func() { _, err := h.c.AccessToken(ctx10(t)); done <- err }()
	for len(h.f.tokenRequests("refresh_token")) == 0 {
		time.Sleep(2 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	acct, err := h.c.Account(ctx)
	if err != nil || !acct.SignedIn || time.Since(start) > time.Second {
		t.Fatalf("Account = %+v, %v after %v", acct, err, time.Since(start))
	}
	close(block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// A first read honours ctx.
	b := secondClient(t, h)
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	_, err = b.Account(cctx)
	wantKind(t, err, KindCancelled)
}

func TestLogoutCancelsSignInInProgress(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	authURL := h.start(LoginOptions{})
	cb := h.f.authorize(t, authURL)
	res, err := h.c.Logout(ctx10(t))
	if err != nil || !res.Revoked {
		t.Fatalf("Logout = %+v, %v", res, err)
	}
	if st := h.c.LoginStatus(); st.State != oauthkit.StateCancelled {
		t.Fatalf("sign-in %+v", st)
	}
	// The browser arriving late reaches nothing; still signed out.
	if _, err := (netGetter{}).get(cb); err == nil {
		t.Fatal("the cancelled sign-in's callback was answered")
	}
	if _, err := h.c.AccessToken(ctx10(t)); KindOf(err) != KindNotSignedIn {
		t.Fatalf("AccessToken: %v", err)
	}
	if n := len(h.f.tokenRequests("authorization_code")); n != 1 {
		t.Fatalf("%d code exchanges", n)
	}
}

// The stored registration no longer works: the browser shows an error at
// auth.openai.com and the app only sees its timeout. ResetRegistration
// makes the next sign-in register again.
func TestResetRegistrationAfterTimeout(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.LoginTimeout = 50 * time.Millisecond })
	h.cid.id = "oaiapp_test_dead_registration"
	authURL := h.start(LoginOptions{})
	if !strings.Contains(authURL, "client_id=oaiapp_test_dead_registration") {
		t.Fatal("stored registration not used")
	}
	wantKind(t, h.finish().Err, KindTimeout)
	if err := h.c.ResetRegistration(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	authURL = h.start(LoginOptions{})
	if !strings.Contains(authURL, "client_id="+DynamicClientID) || !strings.Contains(authURL, "agent_name_hint=LectureFlow") {
		t.Fatal("did not register again")
	}
	h.c.CancelLogin(5 * time.Second)
	if h.host.id == "" {
		t.Fatal("host id lost")
	}
}

func TestJWKSFetchRetried(t *testing.T) {
	h := newHarness(t)
	h.f.jwksReplies = []reply{{status: 503}, {status: -1}}
	h.mustLogin()
	if n := len(h.f.requests("/.well-known/jwks.json")); n != 3 {
		t.Fatalf("%d JWKS requests", n)
	}

	h2 := newHarness(t)
	h2.f.jwksReplies = []reply{{status: 503}, {status: 503}, {status: 502}}
	wantKind(t, h2.login().Err, KindTemporary)
	if n := len(h2.f.requests("/.well-known/jwks.json")); n != jwksAttempts {
		t.Fatalf("%d JWKS requests", n)
	}
}

func TestNewRequiresHTTPS(t *testing.T) {
	base := Config{Credentials: &memCreds{}, HostID: &memHost{}, ClientID: &memClientID{}}
	plain := base
	plain.Endpoints = Endpoints{
		Issuer: "http://auth.openai.com", Authorize: "http://auth.openai.com/api/accounts/authorize",
		Token: "http://auth.openai.com/api/accounts/oauth/token", Discovery: "http://auth.openai.com/.well-known/openid-configuration",
	}
	if _, err := New(plain); err == nil {
		t.Fatal("http endpoints accepted")
	}
	for _, host := range []string{"127.0.0.1:8080", "[::1]:8080", "localhost:8080"} {
		cfg := base
		cfg.Endpoints = Endpoints{Issuer: "http://" + host, Authorize: "http://" + host + "/a", Token: "http://" + host + "/t", Discovery: "http://" + host + "/d"}
		c, err := New(cfg)
		if err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		c.Close()
	}
}

func TestStoreErrorsScrubbedButMatchable(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.creds.set(func(m *memCreds) { m.echoSave = true })
	h.clock.Advance(2 * time.Hour)
	_, err := h.c.AccessToken(ctx10(t))
	wantKind(t, err, KindStorage)
	if !errors.Is(err, errTestStore) {
		t.Fatal("the store's sentinel is not reachable with errors.Is")
	}
	for e := err; e != nil; e = errors.Unwrap(e) {
		if strings.Contains(e.Error(), "tok_test_refresh_") || strings.Contains(e.Error(), testSub) {
			t.Fatalf("raw store text in the chain: %v", e)
		}
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("the store's text was not scrubbed: %v", err)
	}
	// The harness's leak check walks the whole chain as well.
}
