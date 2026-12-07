// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package chatgptauth

// oai-step5 W6a (follow-up of review R107): a refresh whose refresh token
// the server rejected reads the store again and may adopt a newer
// credential; when Close began meanwhile, the adopted credential is not
// refreshed (no request after Close).

import (
	"testing"
	"time"
)

func TestClosedBeforeAdoptedCredentialIsRefreshed(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	b := secondClient(t, h)
	if a, err := b.Account(ctx10(t)); err != nil || !a.SignedIn {
		t.Fatalf("b account %v %v", a, err)
	}
	h.clock.Advance(2 * time.Hour)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil { // A rotates and saves rt2
		t.Fatal(err)
	}
	rt2 := h.creds.stored(t).RefreshToken
	before := len(h.f.tokenRequests("refresh_token"))

	// B still holds rt1: rejected as reused; while B reads the store again
	// (it would adopt rt2), Close begins.
	gate, entered := make(chan struct{}), make(chan struct{})
	h.creds.set(func(m *memCreds) { m.loadGate, m.loadEntered = gate, entered })
	res := make(chan error, 1)
	ctx := ctx10(t)
	go func() {
		_, err := b.AccessToken(ctx)
		res <- err
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the rejected refresh did not read the store again")
	}
	closed := make(chan struct{})
	go func() {
		b.Close()
		close(closed)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !b.closed.Load() {
		if time.Now().After(deadline) {
			t.Fatal("Close did not begin")
		}
		time.Sleep(time.Millisecond)
	}
	close(gate)

	var err error
	select {
	case err = <-res:
	case <-time.After(10 * time.Second):
		t.Fatal("the refresh did not end")
	}
	if e := wantKind(t, err, KindCancelled); e.Code != "closed" {
		t.Fatalf("err %v", e)
	}
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
	reqs := h.f.tokenRequests("refresh_token")
	if len(reqs) != before+1 {
		t.Fatalf("%d refreshes after Close began (want only the rejected one)", len(reqs)-before)
	}
	for _, r := range reqs[before:] {
		if r.form.Get("refresh_token") == rt2 {
			t.Fatal("the adopted refresh token was sent after Close began")
		}
	}
	// the adopted credential stays as stored, for the next client
	if s := h.creds.stored(t); s == nil || s.RefreshToken != rt2 {
		t.Fatal("the newer stored credential changed")
	}
}
