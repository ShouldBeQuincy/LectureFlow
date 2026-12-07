// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexauth

import (
	"context"
	"errors"
	"testing"
	"time"

	"lectureflow/internal/oauthkit"
)

func TestLogoutRevokes(t *testing.T) {
	changes := &changeCounter{}
	var h *harness
	h = newHarness(t, func(c *Config) {
		c.OnChange = func() {
			changes.on()
			_, _ = h.c.Account(context.Background()) // re-entering must not deadlock
		}
	})
	h.mustLogin()
	changes.waitAbove(t, 0)
	rt := h.creds.stored(t).RefreshToken
	before := changes.get()
	res, err := h.c.Logout(ctx10(t))
	h.note(res)
	if err != nil || !res.HadCredential || !res.Revoked || res.RevokeErr != nil {
		t.Fatalf("Logout = %v, %v", res, err)
	}
	reqs := h.f.requests("/oauth/revoke")
	if len(reqs) != 1 {
		t.Fatalf("%d revocations", len(reqs))
	}
	r := reqs[0]
	if r.json["token"] != rt || r.json["token_type_hint"] != "refresh_token" || r.json["client_id"] != ClientID || len(r.json) != 3 ||
		r.header.Get("Content-Type") != "application/json" || r.header.Get("User-Agent") != "LectureFlow" {
		t.Fatal("revocation request")
	}
	if h.creds.stored(t) != nil {
		t.Fatal("credential kept")
	}
	if _, err := h.c.AccessToken(ctx10(t)); KindOf(err) != KindNotSignedIn {
		t.Fatalf("AccessToken after sign-out: %v", err)
	}
	if acct, _ := h.c.Account(ctx10(t)); acct.SignedIn || acct.Reauth != nil {
		t.Fatal("still signed in")
	}
	changes.waitAbove(t, before)
	// The next sign-in works the same way.
	h.mustLogin()
}

// Any 2xx confirms the revocation.
func TestLogoutAccepts2xx(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.f.revokeReplies = []reply{{status: 204}}
	res, err := h.c.Logout(ctx10(t))
	if err != nil || !res.Revoked {
		t.Fatalf("Logout = %v, %v", res, err)
	}
}

func TestLogoutRetries5xx(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.f.revokeReplies = []reply{{status: 503}, {status: -1}}
	res, err := h.c.Logout(ctx10(t))
	if err != nil || !res.Revoked {
		t.Fatalf("Logout = %v, %v", res, err)
	}
	if n := len(h.f.requests("/oauth/revoke")); n != 3 {
		t.Fatalf("%d revocation requests", n)
	}
	if h.sleepCount() != 2 {
		t.Fatalf("back-off %v", h.sleeps)
	}
}

func TestLogoutUnconfirmedStillClears(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.f.revokeReplies = []reply{{status: 503}, {status: 500}, {status: 502}, {status: 503}}
	res, err := h.c.Logout(ctx10(t))
	if err != nil {
		t.Fatalf("Logout err %v", err)
	}
	if !res.HadCredential || res.Revoked || res.RevokeErr == nil {
		t.Fatalf("result %v", res)
	}
	wantKind(t, res.RevokeErr, KindTemporary)
	if n := len(h.f.requests("/oauth/revoke")); n != revokeAttempts {
		t.Fatalf("%d revocation requests", n)
	}
	if h.creds.stored(t) != nil {
		t.Fatal("credential kept")
	}
}

func TestLogoutRejectedNotRetried(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.f.revokeReplies = []reply{{status: 400, body: `{"error":"unsupported_token_type"}`}}
	res, err := h.c.Logout(ctx10(t))
	if err != nil || res.Revoked {
		t.Fatalf("Logout = %v, %v", res, err)
	}
	e := wantKind(t, res.RevokeErr, KindProtocol)
	if e.Code != "unsupported_token_type" {
		t.Fatalf("code %q", e.Code)
	}
	if n := len(h.f.requests("/oauth/revoke")); n != 1 {
		t.Fatalf("%d revocation requests", n)
	}
	if h.creds.stored(t) != nil {
		t.Fatal("credential kept")
	}
}

func TestLogoutNetworkDownStillClears(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.tr.refuse(100)
	res, err := h.c.Logout(ctx10(t))
	if err != nil || res.Revoked {
		t.Fatalf("Logout = %v, %v", res, err)
	}
	wantKind(t, res.RevokeErr, KindTemporary)
	if h.creds.stored(t) != nil {
		t.Fatal("credential kept")
	}
	h.tr.refuse(0)
}

func TestLogoutClearFailure(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.creds.set(func(m *memCreds) { m.failClear = errors.New("read-only database") })
	res, err := h.c.Logout(ctx10(t))
	wantKind(t, err, KindStorage)
	if !res.Revoked {
		t.Fatal("not revoked")
	}
	// Signed out in memory anyway.
	if _, err := h.c.AccessToken(ctx10(t)); KindOf(err) != KindNotSignedIn {
		t.Fatalf("AccessToken: %v", err)
	}
}

func TestLogoutWithoutCredential(t *testing.T) {
	h := newHarness(t)
	res, err := h.c.Logout(ctx10(t))
	if err != nil || res.HadCredential || res.Revoked {
		t.Fatalf("Logout = %v, %v", res, err)
	}
	if n := len(h.f.requests("/oauth/revoke")); n != 0 {
		t.Fatalf("%d revocations", n)
	}
}

// Review R112 S1: a sign-out whose ctx ended before the client read its
// store neither clears nor revokes anything, and says so with an error.
func TestLogoutCancelledBeforeTheStoreIsRead(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	for _, mk := range []func() (context.Context, context.CancelFunc){
		func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		},
		func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		},
	} {
		h.c.DropCache() // not read yet
		ctx, cancel := mk()
		res, err := h.c.Logout(ctx)
		cancel()
		h.note(err)
		if err == nil || res.HadCredential || res.Revoked || ctx.Err() == nil {
			t.Fatalf("Logout = %v, %v", res, err)
		}
		if k := KindOf(err); k != KindCancelled && k != KindTemporary {
			t.Fatalf("kind %s", k)
		}
		if h.creds.stored(t) == nil || h.creds.clearCount() != 0 || len(h.f.requests("/oauth/revoke")) != 0 {
			t.Fatal("cleared or revoked without reading the store")
		}
	}
	// with a live ctx it signs out as usual
	res, err := h.c.Logout(ctx10(t))
	if err != nil || !res.HadCredential || !res.Revoked || h.creds.stored(t) != nil {
		t.Fatalf("Logout = %v, %v", res, err)
	}
}

// The case S1 leaves: the store was never read, a sign-in is in progress,
// and ctx ends while Logout waits for that sign-in to stop. Logout reports
// the error and clears nothing; the sign-in is cancelled all the same and
// never commits.
func TestLogoutDuringSignInBeforeTheStoreIsRead(t *testing.T) {
	hold := &holdExchange{entered: make(chan struct{}), release: make(chan struct{})}
	h := newHarness(t, func(cfg *Config) {
		hold.next = cfg.Transport
		cfg.Transport = hold
	})
	const seeded = "tok_test_refresh_seeded_9"
	now := h.clock.Now()
	b, err := (&secret{Version: secretVersion, RefreshToken: seeded, ClientID: ClientID, AccountID: testAccountID, UserID: testUserID,
		Plan: "plus", AccountLabel: testEmail, SignedInAt: now, IssuedAt: now}).marshal()
	if err != nil {
		t.Fatal(err)
	}
	h.creds.set(func(m *memCreds) { m.data = b }) // stored, not read by the client
	authURL := h.start()
	browserGet(t, h.f.authorize(t, authURL))
	<-hold.entered // the code exchange is under way

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	res, err := h.c.Logout(ctx)
	h.note(err)
	if err == nil || res.HadCredential || res.Revoked || time.Since(start) > 5*time.Second {
		t.Fatalf("Logout = %v, %v after %v", res, err, time.Since(start))
	}
	if k := KindOf(err); k != KindCancelled && k != KindTemporary {
		t.Fatalf("kind %s", k)
	}
	close(hold.release)
	if st := h.finish(); st.State != oauthkit.StateCancelled {
		t.Fatalf("the sign-in was not cancelled: %v", st)
	}
	if s := h.creds.stored(t); s == nil || s.RefreshToken != seeded || h.creds.clearCount() != 0 || h.creds.saveCount() != 0 {
		t.Fatal("the stored credential was cleared or replaced")
	}
	if n := len(h.f.requests("/oauth/revoke")); n != 0 {
		t.Fatalf("%d revocations", n)
	}
}

// After a rotation that could not be saved, the live refresh token is the
// held one: that is the one revoked.
func TestLogoutRevokesHeldRotation(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.creds.set(func(m *memCreds) { m.failSave = errors.New("disk full") })
	h.clock.Advance(57 * time.Minute)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	disk := h.creds.stored(t).RefreshToken
	if _, err := h.c.Logout(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	reqs := h.f.requests("/oauth/revoke")
	if len(reqs) != 1 || reqs[0].json["token"] == disk {
		t.Fatal("revoked the rotated-away token instead of the live one")
	}
}
