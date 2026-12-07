// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package chatgptauth

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRefreshRotates(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	first, _ := h.c.AccessToken(ctx10(t))
	rt1 := h.creds.stored(t).RefreshToken

	// Not yet within 5 minutes of the end: no refresh.
	h.clock.Advance(50 * time.Minute)
	if tok, err := h.c.AccessToken(ctx10(t)); err != nil || tok != first {
		t.Fatalf("AccessToken = %q, %v", tok, err)
	}
	if n := len(h.f.tokenRequests("refresh_token")); n != 0 {
		t.Fatalf("%d refreshes", n)
	}
	// Within 5 minutes: refreshed.
	h.clock.Advance(6 * time.Minute)
	second, err := h.c.AccessToken(ctx10(t))
	if err != nil || second == first {
		t.Fatalf("AccessToken = %q, %v", second, err)
	}
	reqs := h.f.tokenRequests("refresh_token")
	if len(reqs) != 1 {
		t.Fatalf("%d refreshes", len(reqs))
	}
	f := reqs[0].form
	if f.Get("client_id") != testIssuedClientID || f.Get("refresh_token") != rt1 || f.Get("resource") != Resource || f.Has("scope") {
		t.Fatalf("refresh form keys %v", keys(f))
	}
	if len(f) != 4 {
		t.Fatalf("refresh form has extra fields: %v", keys(f))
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
	reqs = h.f.tokenRequests("refresh_token")
	if len(reqs) != 2 || reqs[1].form.Get("refresh_token") != rt2 {
		t.Fatal("second refresh did not use the rotated token")
	}
	h.assertNoLeak()
}

func TestRefreshWithoutRotationKeepsToken(t *testing.T) {
	h := newHarness(t)
	h.f.rotate = false
	h.mustLogin()
	rt := h.creds.stored(t).RefreshToken
	saves := len(h.creds.saves)
	h.clock.Advance(2 * time.Hour)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if h.creds.stored(t).RefreshToken != rt || len(h.creds.saves) != saves {
		t.Fatal("credential rewritten without rotation")
	}
}

func TestRefreshHonoursEarliestRefreshAt(t *testing.T) {
	h := newHarness(t)
	h.f.earliest = h.clock.Now().Add(58 * time.Minute).Unix()
	h.mustLogin()
	first, _ := h.c.AccessToken(ctx10(t))
	h.clock.Advance(56 * time.Minute) // within 5 min of the end, before earliest_refresh_at
	if tok, _ := h.c.AccessToken(ctx10(t)); tok != first {
		t.Fatal("refreshed before earliest_refresh_at")
	}
	h.clock.Advance(3 * time.Minute) // after earliest_refresh_at
	if tok, _ := h.c.AccessToken(ctx10(t)); tok == first {
		t.Fatal("not refreshed after earliest_refresh_at")
	}
}

func TestEarliestRefreshFormats(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, tc := range []struct {
		raw  string
		want time.Time
		ok   bool
	}{
		{`1800000600`, now.Add(10 * time.Minute), true},
		{`1800000600000`, now.Add(10 * time.Minute), true},
		{`"2027-01-15T08:00:00Z"`, time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC), true},
		{`"1800000600"`, now.Add(10 * time.Minute), true},
		{`600`, now.Add(10 * time.Minute), true},
		{`null`, time.Time{}, false},
		{`"soon"`, time.Time{}, false},
		{`-5`, time.Time{}, false},
	} {
		tr := &tokenResponse{EarliestRefreshAt: []byte(tc.raw)}
		got, ok := tr.earliestRefresh(now)
		if ok != tc.ok || ok && !got.Equal(tc.want) {
			t.Errorf("%s: %v %v, want %v %v", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestShortLivedTokenRefreshedAtHalfLife(t *testing.T) {
	h := newHarness(t)
	h.f.expiresIn = 120 // 2 minutes: refreshed after 1
	h.mustLogin()
	first, _ := h.c.AccessToken(ctx10(t))
	h.clock.Advance(30 * time.Second)
	if tok, _ := h.c.AccessToken(ctx10(t)); tok != first {
		t.Fatal("refreshed too early")
	}
	h.clock.Advance(40 * time.Second)
	if tok, _ := h.c.AccessToken(ctx10(t)); tok == first {
		t.Fatal("not refreshed at half-life")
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
	deadline := time.Now().Add(5 * time.Second)
	for len(h.f.tokenRequests("refresh_token")) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	close(block)
	wg.Wait()
	for i := range toks {
		if errs[i] != nil || toks[i] != toks[0] || toks[i] == "" {
			t.Fatalf("caller %d: %q %v (first %q)", i, toks[i], errs[i], toks[0])
		}
	}
	if got := len(h.f.tokenRequests("refresh_token")); got != 1 {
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
				t.Error(err)
			}
			toks[i] = tok
		}(i)
	}
	wg.Wait()
	if n := len(h.f.tokenRequests("refresh_token")); n != 1 {
		t.Fatalf("%d refreshes for one rejected token", n)
	}
	for _, tok := range toks {
		if tok == old || tok != toks[0] {
			t.Fatalf("tokens %v (old %q)", toks, old)
		}
	}
	// A late Invalidate with the old token does not refresh again.
	if tok, err := h.c.Invalidate(ctx10(t), old); err != nil || tok != toks[0] {
		t.Fatalf("late Invalidate = %q, %v", tok, err)
	}
	if n := len(h.f.tokenRequests("refresh_token")); n != 1 {
		t.Fatalf("%d refreshes", n)
	}
	// Rejecting the current one refreshes.
	if tok, err := h.c.Invalidate(ctx10(t), toks[0]); err != nil || tok == toks[0] {
		t.Fatalf("Invalidate(current) = %q, %v", tok, err)
	}
}

func TestRefreshReauthCodesClearCredential(t *testing.T) {
	for _, code := range []string{"invalid_grant", "invalid_refresh_token", "token_expired", "refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused"} {
		for _, shape := range []string{`{"error":"%s","error_description":"x"}`, `{"error":{"code":"%s","message":"x"}}`} {
			t.Run(code, func(t *testing.T) {
				changes := &changeCounter{}
				var h *harness
				reentered := make(chan error, 8)
				h = newHarness(t, func(c *Config) {
					c.OnChange = func() {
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
				h.f.tokenReplies = []reply{{status: 400, body: strings.Replace(shape, "%s", code, 1)}}
				h.clock.Advance(2 * time.Hour)
				_, err := h.c.AccessToken(ctx10(t))
				h.note(err)
				e := wantKind(t, err, KindReauth)
				if e.Code != code || !errors.Is(err, ErrReauth) {
					t.Fatalf("err %v", err)
				}
				if h.creds.stored(t) != nil || h.creds.clears != 1 {
					t.Fatal("credential not cleared")
				}
				if id, _ := h.cid.get(); id != testIssuedClientID || h.host.id == "" {
					t.Fatal("registration or host id lost")
				}
				changes.waitAbove(t, before)
				select {
				case err := <-reentered:
					// It may join the refresh that is still ending (its error)
					// or come after it (signed out).
					if k := KindOf(err); k != KindNotSignedIn && k != KindReauth {
						t.Fatalf("AccessToken from the callback: %v", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the callback's call into the client deadlocked")
				}
				if _, err := h.c.AccessToken(ctx10(t)); KindOf(err) != KindNotSignedIn {
					t.Fatalf("after clearing: %v", err)
				}
				if acct, _ := h.c.Account(ctx10(t)); acct.SignedIn {
					t.Fatal("still signed in")
				}
				if n := len(h.f.tokenRequests("refresh_token")); n != 1 {
					t.Fatalf("%d refresh requests", n)
				}
				h.assertNoLeak()
			})
		}
	}
}

func TestRefreshInvalidClientIsConfig(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.f.tokenReplies = []reply{{status: 401, body: `{"error":"invalid_client"}`}}
	h.clock.Advance(2 * time.Hour)
	_, err := h.c.AccessToken(ctx10(t))
	e := wantKind(t, h.note(err), KindConfig)
	if e.Code != "invalid_client" || e.Status != 401 {
		t.Fatalf("err %v", e)
	}
	if h.creds.stored(t) == nil {
		t.Fatal("credential cleared on a configuration problem")
	}
	// The next try works again (the fake answers normally now).
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	h.assertNoLeak()
}

func TestRefreshRetries5xx(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.f.tokenReplies = []reply{{status: 503}, {status: 502, body: `{"error":"server_error"}`}}
	h.clock.Advance(2 * time.Hour)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if n := len(h.f.tokenRequests("refresh_token")); n != 3 {
		t.Fatalf("%d refresh requests", n)
	}
	if len(h.sleeps) != 2 || h.sleeps[0] != time.Second {
		t.Fatalf("back-off %v", h.sleeps)
	}

	h2 := newHarness(t)
	h2.mustLogin()
	h2.f.tokenReplies = []reply{{status: 503}, {status: 503}, {status: 429}, {status: 503}}
	h2.clock.Advance(2 * time.Hour)
	_, err := h2.c.AccessToken(ctx10(t))
	e := wantKind(t, h2.note(err), KindTemporary)
	if !Retryable(e) || e.Status != 429 {
		t.Fatalf("err %v", e)
	}
	if n := len(h2.f.tokenRequests("refresh_token")); n != refreshAttempts {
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
	h.f.set(func(f *fakeAuth) {
		f.tokenReplies = []reply{{status: -1}}
	})
	_, err := h.c.AccessToken(ctx10(t))
	wantKind(t, h.note(err), KindTemporary)
	if n := len(h.f.tokenRequests("refresh_token")); n != 1 {
		t.Fatalf("%d refresh requests", n)
	}
	h.assertNoLeak()
}

func TestRefreshConnectionRefusedRetried(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.clock.Advance(2 * time.Hour)
	h.tr.refuse(2)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if n := len(h.f.tokenRequests("refresh_token")); n != 1 {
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
		t.Fatalf("AccessToken = %q, %v; want the old token while it is valid", tok, err)
	}
	if n := len(h.f.tokenRequests("refresh_token")); n != 1 {
		t.Fatalf("%d refreshes", n)
	}
	if h.creds.stored(t).RefreshToken != rtDisk {
		t.Fatal("disk changed")
	}
	acct, err := h.c.Account(ctx10(t))
	if err != nil || acct.Warning == nil || KindOf(acct.Warning) != KindStorage || CodeOf(acct.Warning) != CodeRotatedUnsaved {
		t.Fatalf("account %+v, %v", acct, err)
	}
	h.note(acct.Warning)
	changes.waitAbove(t, before)

	// Still within the old token's life: the old one, no new refresh and
	// never the rotated-away refresh token again.
	h.clock.Advance(time.Minute)
	if tok, err := h.c.AccessToken(ctx10(t)); err != nil || tok != old {
		t.Fatalf("AccessToken = %q, %v", tok, err)
	}
	// After it ended: an explicit error, still no request with the old
	// refresh token.
	h.clock.Advance(5 * time.Minute)
	_, err = h.c.AccessToken(ctx10(t))
	e := wantKind(t, h.note(err), KindStorage)
	if e.Code != CodeRotatedUnsaved || !strings.Contains(e.Error(), "disk full") {
		t.Fatalf("err %v", e)
	}
	for _, r := range h.f.tokenRequests("refresh_token")[1:] {
		if r.form.Get("refresh_token") == rtDisk {
			t.Fatal("the rotated-away refresh token was sent again")
		}
	}
	// A 401 with the old token cannot be served either.
	_, err = h.c.Invalidate(ctx10(t), old)
	wantKind(t, h.note(err), KindStorage)

	// The store recovers: the held credential is saved, then the next
	// refresh uses the new refresh token; the server never saw a reuse.
	h.creds.set(func(m *memCreds) { m.failSave = nil })
	h.clock.Advance(time.Minute)
	tok, err = h.c.AccessToken(ctx10(t))
	if err != nil || tok == old {
		t.Fatalf("after recovery: %q, %v", tok, err)
	}
	if h.creds.stored(t).RefreshToken == rtDisk {
		t.Fatal("rotated credential still not saved")
	}
	if acct, _ := h.c.Account(ctx10(t)); acct.Warning != nil {
		t.Fatal("warning kept")
	}
	for i, r := range h.f.tokenRequests("refresh_token") {
		if i > 0 && r.form.Get("refresh_token") == rtDisk {
			t.Fatalf("refresh %d reused the rotated-away refresh token", i)
		}
	}
	h.assertNoLeak()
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
		t.Fatalf("AccessToken = %q, %v", tok, err)
	}
	if n := len(h.f.tokenRequests("refresh_token")); n != 1 {
		t.Fatalf("%d refreshes", n)
	}
}

func TestStoredCredentialLoadedAfterRestart(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	stored := h.creds.stored(t)
	h.cid.id = "oaiapp_test_other_registration" // must not be used with this credential
	c2, err := New(Config{Credentials: h.creds, HostID: h.host, ClientID: h.cid, Transport: h.tr, Now: h.clock.Now,
		Sleep: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	acct, err := c2.Account(ctx10(t))
	if err != nil || !acct.SignedIn || acct.Label != testEmail {
		t.Fatalf("account %+v %v", acct, err)
	}
	if _, err := c2.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	r := h.f.tokenRequests("refresh_token")
	if len(r) != 1 || r[0].form.Get("client_id") != stored.ClientID || r[0].form.Get("refresh_token") != stored.RefreshToken {
		t.Fatal("restart did not refresh with the stored credential's own client id")
	}
}

func TestStoredCredentialProblems(t *testing.T) {
	h := newHarness(t)
	if _, err := h.c.AccessToken(ctx10(t)); KindOf(err) != KindNotSignedIn || !errors.Is(err, ErrNotSignedIn) {
		t.Fatalf("empty store: %v", err)
	}
	if acct, err := h.c.Account(ctx10(t)); err != nil || acct.SignedIn {
		t.Fatalf("empty store account %+v %v", acct, err)
	}

	for _, raw := range []string{`not json`, `{"v":2}`, `{"v":1,"refresh_token":"tok_test_r","client_id":"dynamic_agent_client","sub":"s"}`, `{"v":1,"client_id":"oaiapp_test","sub":"s"}`} {
		h := newHarness(t)
		h.creds.data = []byte(raw)
		_, err := h.c.AccessToken(ctx10(t))
		e := wantKind(t, err, KindReauth)
		if e.Code != "credential_invalid" {
			t.Fatalf("%s: %v", raw, e)
		}
		if _, err := h.c.Account(ctx10(t)); KindOf(err) != KindReauth {
			t.Fatalf("account: %v", err)
		}
	}

	h2 := newHarness(t)
	h2.creds.failLoad = errors.New("key unreadable")
	_, err := h2.c.AccessToken(ctx10(t))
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
	for len(h.f.tokenRequests("refresh_token")) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	// The refresh itself was not abandoned: its rotation is saved.
	rt := h.creds.stored(t).RefreshToken
	close(block)
	deadline := time.Now().Add(5 * time.Second)
	for h.creds.stored(t).RefreshToken == rt && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if h.creds.stored(t).RefreshToken == rt {
		t.Fatal("the rotated token of the abandoned call was lost")
	}
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if n := len(h.f.tokenRequests("refresh_token")); n != 1 {
		t.Fatalf("%d refreshes", n)
	}
}
