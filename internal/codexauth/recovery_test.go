// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexauth

// Recovery paths (the official track's review R102, held to the same
// standard here): rotated refresh tokens are never lost to an unusable
// answer, a stale client never deletes a newer credential, the failure
// cooldown, the revocation rules of a sign-in while signed in, and the
// calls that must not wait or must not race.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/oauthkit"
)

func resetAnswers(f *fakeAuth) {
	f.accessLife, f.opaqueAccess, f.expiresIn, f.omitAccess, f.tokenType = time.Hour, false, nil, false, nil
}

func TestRotatedRefreshTokenKeptWhenAnswerUnusable(t *testing.T) {
	cases := []struct {
		name    string
		mod     func(f *fakeAuth)
		wantErr Kind   // "" = the call succeeds
		code    string // of the error or of Account.Warning
	}{
		{"no lifetime", func(f *fakeAuth) { f.opaqueAccess = true }, "", "no_expires_in"},
		{"expires_in not a number", func(f *fakeAuth) { f.opaqueAccess = true; f.expiresIn = "soon" }, "", "no_expires_in"},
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
					h.note(err)
					t.Fatalf("AccessToken: %v", err)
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
			for i, r := range h.f.refreshes()[1:] {
				if r.json["refresh_token"] == rt1 {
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

// An access token the requests could not carry (a space, too long) is not
// usable; the rotated refresh token is still kept.
func TestUnusableAccessTokenShapes(t *testing.T) {
	for _, tok := range []string{"tok test with spaces", strings.Repeat("a", maxAccessToken+1)} {
		h := newHarness(t)
		h.mustLogin()
		rt1 := h.creds.stored(t).RefreshToken
		h.f.set(func(f *fakeAuth) {
			f.tokenReplies = []reply{{status: 200, body: `{"access_token":"` + tok + `","refresh_token":"tok_test_refresh_shape_9"}`}}
		})
		h.clock.Advance(2 * time.Hour)
		_, err := h.c.AccessToken(ctx10(t))
		if e := wantKind(t, err, KindProtocol); e.Code != "bad_access_token" {
			t.Fatalf("code %q", e.Code)
		}
		if s := h.creds.stored(t); s.RefreshToken == rt1 || s.RefreshToken != "tok_test_refresh_shape_9" {
			t.Fatal("the rotated refresh token was not kept")
		}
	}
}

func TestRotatedUnusableAnswerAndSaveFailure(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	rt1 := h.creds.stored(t).RefreshToken
	h.f.set(func(f *fakeAuth) { f.opaqueAccess = true })
	h.creds.set(func(m *memCreds) { m.failSave = errors.New("disk full") })
	h.clock.Advance(2 * time.Hour)
	_, err := h.c.AccessToken(ctx10(t))
	wantKind(t, err, KindStorage)
	h.creds.set(func(m *memCreds) { m.failSave = nil })
	h.clock.Advance(saveRetryInterval + time.Second)
	tok, err := h.c.AccessToken(ctx10(t))
	if err != nil || tok == "" {
		t.Fatalf("after recovery: %v", err)
	}
	if s := h.creds.stored(t); s.RefreshToken == rt1 {
		t.Fatal("the held rotation was not saved")
	}
	if n := len(h.f.refreshes()); n != 1 {
		t.Fatalf("%d refreshes (the held access token was usable)", n)
	}
}

func TestSignInKeepsCredentialWhenAccessTokenUnusable(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mod      func(f *fakeAuth)
		refreshs int // refreshes the first AccessToken needs
	}{
		{"no lifetime", func(f *fakeAuth) { f.opaqueAccess = true }, 0},
		{"no access token", func(f *fakeAuth) { f.omitAccess = true }, 1},
		{"not a bearer token", func(f *fakeAuth) { f.tokenType = "mac" }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.f.set(tc.mod)
			if st := h.login(); st.State != oauthkit.StateDone {
				t.Fatalf("ended %v", st)
			}
			if h.creds.stored(t) == nil || len(h.f.revokedTokens()) != 0 {
				t.Fatal("credential not kept")
			}
			h.f.set(resetAnswers)
			if tok, err := h.c.AccessToken(ctx10(t)); err != nil || tok == "" {
				t.Fatalf("AccessToken: %v", err)
			}
			if n := len(h.f.refreshes()); n != tc.refreshs {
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
		t.Fatalf("revoked %d", len(r))
	}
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
		h.note(err)
		t.Fatalf("stale client: %v", err)
	}
	s := h.creds.stored(t)
	if s == nil {
		t.Fatal("the stale client deleted the newer credential")
	}
	if s.RefreshToken == rt1 || s.RefreshToken == rt2 {
		t.Fatal("the adopted credential was not refreshed")
	}
	reqs := h.f.refreshes()
	if len(reqs) != 3 || reqs[1].json["refresh_token"] != rt1 || reqs[2].json["refresh_token"] != rt2 {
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
	if h.creds.clearCount() != 0 || h.creds.stored(t) == nil {
		t.Fatal("cleared without reading the store again")
	}
}

// The store holds what this version cannot parse when the server rejects
// the token in memory: left as it is, like ensureLoaded does.
func TestReauthLeavesUnparsableStore(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	future := []byte(`{"v":2,"refresh_token":"tok_test_refresh_future","client_id":"` + ClientID + `","account_id":"acct_test_codex_0001"}`)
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
	if CodeOf(err) != CodeCredentialInvalid || len(h.f.refreshes()) != 1 {
		t.Fatalf("second call: %v", err)
	}
}

// Without a lifetime, one hour is assumed: one refresh per hour of use.
func TestFallbackLifetimeRefreshRate(t *testing.T) {
	h := newHarness(t)
	h.f.set(func(f *fakeAuth) { f.opaqueAccess = true })
	h.mustLogin()
	for i := 0; i < 60; i++ {
		h.clock.Advance(time.Minute)
		if _, err := h.c.AccessToken(ctx10(t)); err != nil {
			t.Fatalf("minute %d: %v", i, err)
		}
	}
	if n := len(h.f.refreshes()); n != 1 {
		t.Fatalf("%d refreshes in one hour", n)
	}
}

// A 200 answer without a usable access token starts the cooldown: calls
// do not rotate one after the other.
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
	if n := len(h.f.refreshes()); n != 1 {
		t.Fatalf("%d refreshes for 10 calls", n)
	}
	h.clock.Advance(failureCooldown + time.Second)
	h.f.set(resetAnswers)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if n := len(h.f.refreshes()); n != 2 {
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
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if n := len(h2.f.refreshes()); n != 1 {
		t.Fatalf("%d refreshes", n)
	}
}

// A 401 arrives while a refresh that will fail is in flight: nobody gets
// the rejected token back.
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
	if n := len(h2.f.refreshes()); n != 0 {
		t.Fatalf("%d refreshes: the new sign-in's token was lost", n)
	}
}

// Logout's wait for a cancelled sign-in honours its ctx, and a sign-in
// that resumes afterwards never commits.
func TestLogoutWaitHonoursContext(t *testing.T) {
	hold := &holdExchange{entered: make(chan struct{}), release: make(chan struct{})}
	h := newHarness(t, func(cfg *Config) {
		hold.next = cfg.Transport
		cfg.Transport = hold
	})
	authURL := h.start()
	browserGet(t, h.f.authorize(t, authURL))
	<-hold.entered // the exchange's answer is held back
	// The store is read first: a sign-out whose ctx ends before the store
	// was read refuses (TestLogoutCancelledBeforeTheStoreIsRead).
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
	close(hold.release)
	st := h.finish()
	if st.State == oauthkit.StateDone || h.creds.stored(t) != nil {
		t.Fatalf("the cancelled sign-in committed after the sign-out: %v", st)
	}
}

func TestRefreshFailureCooldown(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.clock.Advance(2 * time.Hour) // the access token has ended
	h.f.tokenReplies = []reply{{status: 503}, {status: 503}, {status: 503}}
	_, err := h.c.AccessToken(ctx10(t))
	first := wantKind(t, err, KindTemporary)
	n := len(h.f.refreshes())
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
	if got := len(h.f.refreshes()); got != n {
		t.Fatalf("a refresh was sent during the cooldown (%d)", got)
	}
	h.clock.Advance(6 * time.Second)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatalf("after the cooldown: %v", err)
	}
	if got := len(h.f.refreshes()); got != n+1 {
		t.Fatalf("%d refreshes", got)
	}
}

// Review R112 S2: an answer this package does not understand (a 403
// without a code, as a blocking proxy would give) starts the cooldown too,
// and a still valid access token keeps being handed out meanwhile.
func TestRefreshProtocolFailureCooldown(t *testing.T) {
	blocked := reply{status: 403, body: `<html>blocked</html>`}
	h := newHarness(t)
	h.mustLogin()
	h.clock.Advance(2 * time.Hour) // the access token has ended
	h.f.tokenReplies = []reply{blocked}
	_, err := h.c.AccessToken(ctx10(t))
	first := wantKind(t, err, KindProtocol)
	for i := 0; i < 5; i++ {
		h.clock.Advance(2 * time.Second)
		if _, err := h.c.AccessToken(ctx10(t)); err != first {
			h.note(err)
			t.Fatalf("call %d: not the same failure: %v", i, err)
		}
	}
	if n := len(h.f.refreshes()); n != 1 {
		t.Fatalf("%d refreshes during the cooldown", n)
	}
	h.clock.Advance(failureCooldown)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatalf("after the cooldown: %v", err)
	}
	if n := len(h.f.refreshes()); n != 2 {
		t.Fatalf("%d refreshes", n)
	}

	// still valid: the current token, no new request during the cooldown
	h2 := newHarness(t)
	h2.mustLogin()
	old, _ := h2.c.AccessToken(ctx10(t))
	h2.clock.Advance(56 * time.Minute)
	h2.f.tokenReplies = []reply{blocked}
	for i := 0; i < 5; i++ {
		if tok, err := h2.c.AccessToken(ctx10(t)); err != nil || tok != old {
			h2.note(err)
			t.Fatalf("call %d: %v", i, err)
		}
		h2.clock.Advance(time.Second)
	}
	if n := len(h2.f.refreshes()); n != 1 {
		t.Fatalf("%d refreshes", n)
	}
	// the credential is kept
	if h2.creds.stored(t) == nil || h2.creds.clearCount() != 0 {
		t.Fatal("credential cleared")
	}
}

func TestRefreshFailureKeepsValidToken(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	old, _ := h.c.AccessToken(ctx10(t))
	h.clock.Advance(56 * time.Minute) // within 5 min of the end, still valid
	h.f.tokenReplies = []reply{{status: 503}, {status: 503}, {status: 503}}
	if tok, err := h.c.AccessToken(ctx10(t)); err != nil || tok != old {
		t.Fatalf("AccessToken: %v; want the still valid token", err)
	}
	h.clock.Advance(5 * time.Second)
	if tok, err := h.c.AccessToken(ctx10(t)); err != nil || tok != old {
		t.Fatalf("during the cooldown: %v", err)
	}
	if n := len(h.f.refreshes()); n != refreshAttempts {
		t.Fatalf("%d refreshes", n)
	}
	h.clock.Advance(failureCooldown)
	if tok, err := h.c.AccessToken(ctx10(t)); err != nil || tok == old {
		t.Fatalf("after the cooldown: %v", err)
	}
}

func TestSignInWhileSignedInRevocationRules(t *testing.T) {
	another := func(f *fakeAuth) { f.account, f.user, f.email = testAccountID2, testUserID2, testEmail2 }
	t.Run("same account, save fails", func(t *testing.T) {
		h := newHarness(t)
		h.mustLogin()
		rt1 := h.creds.stored(t).RefreshToken
		h.creds.set(func(m *memCreds) { m.failSave = errors.New("disk full") })
		wantKind(t, h.login().Err, KindStorage)
		if r := h.f.revokedTokens(); len(r) != 0 {
			t.Fatalf("revoked %d tokens", len(r))
		}
		h.creds.set(func(m *memCreds) { m.failSave = nil })
		if h.creds.stored(t).RefreshToken != rt1 {
			t.Fatal("the current credential was replaced")
		}
		if _, err := h.c.AccessToken(ctx10(t)); err != nil {
			t.Fatalf("the current credential stopped working: %v", err)
		}
	})
	t.Run("ID token unusable (account unknown)", func(t *testing.T) {
		h := newHarness(t)
		h.mustLogin()
		h.f.set(func(f *fakeAuth) {
			another(f)
			f.mutateID = func(c map[string]any) string { delete(c[claimAuth].(map[string]any), "chatgpt_account_id"); return "" }
		})
		wantKind(t, h.login().Err, KindIDToken)
		if r := h.f.revokedTokens(); len(r) != 0 {
			t.Fatalf("revoked %d tokens", len(r))
		}
	})
	t.Run("another account, FedRAMP", func(t *testing.T) {
		h := newHarness(t)
		h.mustLogin()
		rt1 := h.creds.stored(t).RefreshToken
		h.f.set(func(f *fakeAuth) { another(f); f.fedramp = true })
		wantKind(t, h.login().Err, KindNotEntitled)
		r := h.f.revokedTokens()
		if len(r) != 1 || r[0] == rt1 {
			t.Fatalf("revoked %d (the current one: %v)", len(r), len(r) > 0 && r[0] == rt1)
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
		h.f.set(another)
		h.creds.set(func(m *memCreds) { m.failSave = errors.New("disk full") })
		wantKind(t, h.login().Err, KindStorage)
		if r := h.f.revokedTokens(); len(r) != 1 || r[0] == rt1 {
			t.Fatalf("revoked %d", len(r))
		}
		if tok, err := h.c.AccessToken(ctx10(t)); err != nil || tok != old {
			t.Fatalf("the current account stopped working: %v", err)
		}
	})
	t.Run("another account, sign-in works", func(t *testing.T) {
		h := newHarness(t)
		h.mustLogin()
		rt1 := h.creds.stored(t).RefreshToken
		h.f.set(another)
		h.mustLogin()
		s := h.creds.stored(t)
		if s.AccountID != testAccountID2 {
			t.Fatal("not replaced")
		}
		if r := h.f.revokedTokens(); len(r) != 1 || r[0] != rt1 {
			t.Fatalf("the previous account's refresh token was not revoked: %d", len(r))
		}
		if id, _ := h.c.AccountID(ctx10(t)); id != testAccountID2 {
			t.Fatal("AccountID not the new account's")
		}
	})
	t.Run("same workspace, another user", func(t *testing.T) {
		h := newHarness(t)
		h.mustLogin()
		rt1 := h.creds.stored(t).RefreshToken
		h.f.set(func(f *fakeAuth) { f.user, f.email = testUserID2, testEmail2 })
		h.mustLogin()
		if r := h.f.revokedTokens(); len(r) != 1 || r[0] != rt1 {
			t.Fatalf("revoked %d", len(r))
		}
	})
	t.Run("another account, revoking the old one fails", func(t *testing.T) {
		h := newHarness(t)
		h.mustLogin()
		h.f.set(func(f *fakeAuth) { another(f); f.revokeReplies = []reply{{status: 503}} })
		h.mustLogin()
		if h.creds.stored(t).AccountID != testAccountID2 {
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
	waitFor(t, "the refresh reached the server", func() bool { return len(h.f.refreshes()) > 0 })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	acct, err := h.c.Account(ctx)
	if err != nil || !acct.SignedIn || time.Since(start) > time.Second {
		t.Fatalf("Account = %v, %v after %v", acct, err, time.Since(start))
	}
	if id, err := h.c.AccountID(ctx); err != nil || id != testAccountID || time.Since(start) > time.Second {
		t.Fatalf("AccountID waited or failed: %v", err)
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
	authURL := h.start()
	cb := h.f.authorize(t, authURL)
	res, err := h.c.Logout(ctx10(t))
	if err != nil || !res.Revoked {
		t.Fatalf("Logout = %v, %v", res, err)
	}
	if st := h.c.LoginStatus(); st.State != oauthkit.StateCancelled {
		t.Fatalf("sign-in %v", st)
	}
	// The browser arriving late reaches nothing; still signed out.
	if _, err := (netGetter{}).get(cb); err == nil {
		t.Fatal("the cancelled sign-in's callback was answered")
	}
	if _, err := h.c.AccessToken(ctx10(t)); KindOf(err) != KindNotSignedIn {
		t.Fatalf("AccessToken: %v", err)
	}
	if n := len(h.f.exchanges()); n != 1 {
		t.Fatalf("%d code exchanges", n)
	}
}

func TestNewRequiresHTTPS(t *testing.T) {
	base := Config{Credentials: &memCreds{}}
	plain := base
	plain.Endpoints = Endpoints{
		Issuer: "http://auth.openai.com", Authorize: "http://auth.openai.com/oauth/authorize",
		Token: "http://auth.openai.com/oauth/token", Revoke: "http://auth.openai.com/oauth/revoke",
	}
	if _, err := New(plain); err == nil {
		t.Fatal("http endpoints accepted")
	}
	for _, host := range []string{"127.0.0.1:8080", "[::1]:8080", "localhost:8080"} {
		cfg := base
		cfg.Endpoints = Endpoints{Issuer: "http://" + host, Authorize: "http://" + host + "/a", Token: "http://" + host + "/t", Revoke: "http://" + host + "/r"}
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
		if strings.Contains(e.Error(), "tok_test_refresh_") || strings.Contains(e.Error(), testAccountID) {
			t.Fatalf("raw store text in the chain: %v", e)
		}
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("the store's text was not scrubbed: %v", err)
	}
	// The harness's leak check walks the whole chain as well.
}
