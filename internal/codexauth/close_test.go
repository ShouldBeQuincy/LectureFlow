// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexauth

// The official track's review R107 M1, held here too: once Close has
// begun, a client sends no request and does not touch its store (a retired
// client must never refresh beside the one that replaced it); and what
// Account and Logout tell after the credential was cleared or could not be
// read.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/oauthkit"
)

// countingCreds counts the store's operations.
type countingCreds struct {
	inner                CredentialStore
	loads, saves, clears atomic.Int32
}

func (c *countingCreds) Load(ctx context.Context) ([]byte, error) {
	c.loads.Add(1)
	return c.inner.Load(ctx)
}

func (c *countingCreds) Save(ctx context.Context, b []byte) error {
	c.saves.Add(1)
	return c.inner.Save(ctx, b)
}

func (c *countingCreds) Clear(ctx context.Context) error {
	c.clears.Add(1)
	return c.inner.Clear(ctx)
}

func (c *countingCreds) ops() int32 { return c.loads.Load() + c.saves.Load() + c.clears.Load() }

func newCountingHarness(t *testing.T) (*harness, *countingCreds) {
	t.Helper()
	var cc *countingCreds
	h := newHarness(t, func(cfg *Config) {
		cc = &countingCreds{inner: cfg.Credentials}
		cfg.Credentials = cc
	})
	return h, cc
}

// A refresh that took off but had not reached the credential lock when
// Close began (the flight runs detached from its caller) ends without a
// request and without touching the store; also with GOMAXPROCS=1.
func TestCloseStopsDetachedRefresh(t *testing.T) {
	for _, procs := range []int{1, 0} {
		for i := 0; i < 5; i++ {
			func() {
				if procs > 0 {
					defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(procs))
				}
				h, cc := newCountingHarness(t)
				h.mustLogin()
				h.clock.Advance(2 * time.Hour) // the access token ended: the next call refreshes
				refreshes := len(h.f.refreshes())
				ops := cc.ops()

				h.c.opMu.Lock() // the flight will wait here
				res := make(chan error, 1)
				go func() {
					_, err := h.c.AccessToken(ctx10(t))
					res <- err
				}()
				waitFor(t, "the refresh took off", h.c.flights.Running)
				closed := make(chan struct{})
				go func() {
					h.c.Close()
					close(closed)
				}()
				waitFor(t, "Close began", h.c.closed.Load)
				h.c.opMu.Unlock()

				select {
				case err := <-res:
					if e := wantKind(t, err, KindCancelled); e.Code != CodeClosed {
						t.Fatalf("code %q", e.Code)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("AccessToken did not return")
				}
				select {
				case <-closed:
				case <-time.After(10 * time.Second):
					t.Fatal("Close did not return")
				}
				if n := len(h.f.refreshes()); n != refreshes {
					t.Fatalf("procs=%d: %d refresh requests after Close began", procs, n-refreshes)
				}
				if cc.ops() != ops {
					t.Fatalf("procs=%d: the store was used after Close began", procs)
				}
			}()
		}
	}
}

// A refresh already waiting for its answer when Close begins: Close waits
// for it, its rotated refresh token is saved before Close returns, and the
// closed client sends nothing afterwards.
func TestCloseWaitsForRefreshOnTheWire(t *testing.T) {
	h, cc := newCountingHarness(t)
	h.mustLogin()
	h.clock.Advance(2 * time.Hour)
	block := make(chan struct{})
	h.f.set(func(f *fakeAuth) { f.refreshBlock = block })
	before := len(h.f.refreshes())
	tokc := make(chan string, 1)
	go func() {
		tok, err := h.c.AccessToken(ctx10(t))
		h.note(err)
		tokc <- tok
	}()
	waitFor(t, "the refresh reached the server", func() bool { return len(h.f.refreshes()) > before })
	closed := make(chan struct{})
	go func() {
		h.c.Close()
		close(closed)
	}()
	waitFor(t, "Close began", h.c.closed.Load)
	select {
	case <-closed:
		t.Fatal("Close returned while the refresh waited for its answer")
	case <-time.After(100 * time.Millisecond):
	}
	h.f.set(func(f *fakeAuth) { f.refreshBlock = nil })
	close(block)
	tok := <-tokc
	<-closed
	if tok == "" {
		t.Fatal("the refresh on the wire was lost")
	}
	stored := h.creds.stored(t)
	h.f.mu.Lock()
	st := h.f.refresh[stored.RefreshToken]
	h.f.mu.Unlock()
	if st == nil || st.used {
		t.Fatal("the rotated refresh token was not saved")
	}
	n, ops := len(h.f.refreshes()), cc.ops()
	if n != before+1 {
		t.Fatalf("%d refreshes", n-before)
	}
	// rejected by the API now: nothing is sent, nothing is cleared
	_, err := h.c.Invalidate(ctx10(t), tok)
	wantKind(t, err, KindCancelled)
	_, err = h.c.AccessToken(ctx10(t))
	wantKind(t, err, KindCancelled)
	_, err = h.c.Logout(ctx10(t))
	wantKind(t, err, KindCancelled)
	_, err = h.c.StartLogin(ctx10(t), LoginOptions{})
	wantKind(t, err, KindCancelled)
	if len(h.f.refreshes()) != n || len(h.f.requests("/oauth/revoke")) != 0 || cc.ops() != ops {
		t.Fatal("the closed client used the network or the store")
	}
	// memory still answers
	if a, err := h.c.Account(ctx10(t)); err != nil || !a.SignedIn {
		t.Fatalf("Account %v %v", a, err)
	}
	if id, err := h.c.AccountID(ctx10(t)); err != nil || id != testAccountID {
		t.Fatalf("AccountID: %v", err)
	}
	h.c.Close() // again: nothing
}

// A client closed before it read its store never reads it.
func TestClosedClientReadsNothing(t *testing.T) {
	h, cc := newCountingHarness(t)
	h.c.Close()
	_, err := h.c.Account(ctx10(t))
	wantKind(t, err, KindCancelled)
	_, err = h.c.AccessToken(ctx10(t))
	wantKind(t, err, KindCancelled)
	_, err = h.c.AccountID(ctx10(t))
	wantKind(t, err, KindCancelled)
	if cc.ops() != 0 {
		t.Fatalf("store used: %d credential ops", cc.ops())
	}
}

// holdExchange delays the answer to the code exchange (already received
// from the server) until release is closed, whatever the request's ctx.
type holdExchange struct {
	next     http.RoundTripper
	entered  chan struct{}
	release  chan struct{}
	enterOne sync.Once
}

func (h *holdExchange) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		req.Body.Close()
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	resp, err := h.next.RoundTrip(req)
	if err != nil || !strings.Contains(string(body), "grant_type=authorization_code") {
		return resp, err
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(b))
	h.enterOne.Do(func() { close(h.entered) })
	<-h.release
	return resp, nil
}

// A sign-in whose code exchange is under way when Close begins: nothing is
// committed or saved and nothing is revoked afterwards.
func TestCloseDuringCodeExchange(t *testing.T) {
	hold := &holdExchange{entered: make(chan struct{}), release: make(chan struct{})}
	var cc *countingCreds
	h := newHarness(t, func(cfg *Config) {
		hold.next = cfg.Transport
		cfg.Transport = hold
		cc = &countingCreds{inner: cfg.Credentials}
		cfg.Credentials = cc
	})
	authURL := h.start()
	browserGet(t, h.f.authorize(t, authURL))
	<-hold.entered
	closed := make(chan struct{})
	go func() {
		h.c.Close()
		close(closed)
	}()
	waitFor(t, "Close began", h.c.closed.Load)
	close(hold.release)
	select {
	case <-closed:
	case <-time.After(20 * time.Second):
		t.Fatal("Close did not return")
	}
	if st := h.c.LoginStatus(); st.State != oauthkit.StateCancelled && st.State != oauthkit.StateFailed {
		t.Fatalf("sign-in %v", st)
	}
	time.Sleep(50 * time.Millisecond)
	if cc.saves.Load() != 0 || h.creds.stored(t) != nil {
		t.Fatal("committed after Close")
	}
	if n := len(h.f.requests("/oauth/revoke")); n != 0 {
		t.Fatalf("%d revocations after Close", n)
	}
}

// The "sign in again" survives the caller that met it: Account tells it
// (also when that caller had given up), the change is reported after it
// is set, and a sign-in or a sign-out ends it.
func TestAccountTellsReauth(t *testing.T) {
	h := newHarness(t)
	var changes changeCounter
	h2 := newHarness(t, func(cfg *Config) { cfg.OnChange = changes.on })
	for _, x := range []*harness{h, h2} {
		x.mustLogin()
		x.clock.Advance(2 * time.Hour)
	}
	h.f.set(func(f *fakeAuth) { f.tokenReplies = []reply{{status: 400, body: `{"error":"invalid_grant"}`}} })
	// h2: the server no longer knows the refresh token, so it answers
	// invalid_grant only after refreshBlock
	rt := h2.creds.stored(t).RefreshToken
	h2.f.set(func(f *fakeAuth) { delete(f.refresh, rt) })

	// the caller sees it
	_, err := h.c.AccessToken(ctx10(t))
	wantKind(t, err, KindReauth)
	a, err := h.c.Account(ctx10(t))
	if err != nil || a.SignedIn || KindOf(a.Reauth) != KindReauth || CodeOf(a.Reauth) != "invalid_grant" {
		t.Fatalf("Account %v %v", a, err)
	}
	h.note(a.Reauth)
	h.mustLogin()
	if a, _ := h.c.Account(ctx10(t)); !a.SignedIn || a.Reauth != nil {
		t.Fatalf("after a sign-in: %v", a)
	}

	// the caller gave up before the answer came
	block := make(chan struct{})
	h2.f.set(func(f *fakeAuth) { f.refreshBlock = block })
	ctx, cancel := context.WithCancel(context.Background())
	before := len(h2.f.refreshes())
	res := make(chan error, 1)
	go func() {
		_, err := h2.c.AccessToken(ctx)
		res <- err
	}()
	waitFor(t, "the refresh reached the server", func() bool { return len(h2.f.refreshes()) > before })
	cancel()
	if err := <-res; KindOf(err) != KindCancelled {
		t.Fatalf("caller: %v", err)
	}
	n := changes.get()
	h2.f.set(func(f *fakeAuth) { f.refreshBlock = nil })
	close(block)
	changes.waitAbove(t, n)
	waitFor(t, "the credential cleared", func() bool { return h2.creds.stored(t) == nil })
	a, err = h2.c.Account(ctx10(t))
	if err != nil || a.SignedIn || KindOf(a.Reauth) != KindReauth {
		t.Fatalf("Account after the caller gave up: %v %v", a, err)
	}
	h2.note(a.Reauth)
	if _, err := h2.c.Logout(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if a, _ := h2.c.Account(ctx10(t)); a.Reauth != nil {
		t.Fatalf("after a sign-out: %v", a)
	}
}

// A sign-out of a credential that cannot be read or used clears it and
// says that nothing was revoked.
func TestLogoutUnreadableCredential(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.c.DropCache()
	h.creds.set(func(m *memCreds) { m.failLoad = errors.New("key unreadable") })
	res, err := h.c.Logout(ctx10(t))
	if err != nil || !res.HadCredential || res.Revoked || KindOf(res.RevokeErr) != KindStorage {
		t.Fatalf("store unreadable: %v %v", res, err)
	}
	h.note(res.RevokeErr)
	if h.creds.clearCount() != 1 || len(h.f.requests("/oauth/revoke")) != 0 {
		t.Fatalf("%d clears, %d revocations", h.creds.clearCount(), len(h.f.requests("/oauth/revoke")))
	}

	h2 := newHarness(t)
	h2.creds.set(func(m *memCreds) { m.data = []byte(`{"v":99}`) })
	res, err = h2.c.Logout(ctx10(t))
	if err != nil || !res.HadCredential || res.Revoked || CodeOf(res.RevokeErr) != CodeCredentialInvalid {
		t.Fatalf("unusable: %v %v", res, err)
	}
	h2.note(res.RevokeErr)
	if h2.creds.stored(t) != nil {
		t.Fatal("not cleared")
	}
}

// A refresh whose refresh token the server rejected reads the store again
// and may adopt a newer credential; when Close began meanwhile, the
// adopted credential is not refreshed (no request after Close).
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
	before := len(h.f.refreshes())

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
	waitFor(t, "Close began", b.closed.Load)
	close(gate)

	var err error
	select {
	case err = <-res:
	case <-time.After(10 * time.Second):
		t.Fatal("the refresh did not end")
	}
	if e := wantKind(t, err, KindCancelled); e.Code != CodeClosed {
		t.Fatalf("err %v", e)
	}
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
	reqs := h.f.refreshes()
	if len(reqs) != before+1 {
		t.Fatalf("%d refreshes after Close began (want only the rejected one)", len(reqs)-before)
	}
	for _, r := range reqs[before:] {
		if r.json["refresh_token"] == rt2 {
			t.Fatal("the adopted refresh token was sent after Close began")
		}
	}
	// the adopted credential stays as stored, for the next client
	if s := h.creds.stored(t); s == nil || s.RefreshToken != rt2 {
		t.Fatal("the newer stored credential changed")
	}
}
