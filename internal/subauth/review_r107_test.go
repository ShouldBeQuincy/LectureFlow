// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package subauth

// Review R107: the probes turned into regression tests (M1: a retired
// client never refreshes beside its successor; M2: no data key in this
// run), and S3, S4 and the suggestions.

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/chatgptauth"
	"lectureflow/internal/db"
	"lectureflow/internal/oauthkit"
	"lectureflow/internal/secrets"
)

// r107Manager is a Manager over e whose clock calls hook once (armed),
// inside the first AccessToken that reads it.
func r107Manager(t *testing.T, e *env, armed *atomic.Bool, hook func(m *Manager)) (*Manager, *atomic.Int32) {
	t.Helper()
	target, _ := url.Parse(e.fa.srv.URL)
	made := new(atomic.Int32)
	var m *Manager
	m = New(Options{
		Store: e.st, Settings: dbProviders{st: e.raw},
		Logger: slog.New(slog.NewJSONHandler(e.logs, nil)),
		Now: func() time.Time {
			if armed.CompareAndSwap(true, false) {
				hook(m)
			}
			return time.Now()
		},
		ChatGPT: func(id string, cfg *chatgptauth.Config) {
			made.Add(1)
			cfg.Transport = &mapTransport{target: target, base: &http.Transport{Proxy: nil}}
			cfg.Sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
		},
	})
	t.Cleanup(m.Close)
	return m, made
}

// M1, the probe's case: a Token call whose ctx is already dead while its
// provider is forgotten starts no detached refresh, and the client that
// replaces the old one is the only one that refreshes.
func TestR107RetiredClientDeadCaller(t *testing.T) {
	for _, procs := range []int{1, 0} {
		for i := 0; i < 10; i++ {
			func() {
				if procs > 0 {
					defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(procs))
				}
				e := newEnv(t, map[string]string{"p1": plan})
				e.seedCredential("p1", seedRefresh)
				var armed atomic.Bool
				m, made := r107Manager(t, e, &armed, func(m *Manager) {
					m.Forget("p1") // inside the first call (counted in its ops)
					time.Sleep(20 * time.Millisecond)
				})
				dead, cancel := context.WithCancel(context.Background())
				cancel()
				armed.Store(true)
				_, err := m.Token(dead, "p1")
				if KindOf(err) != KindCancelled {
					t.Fatalf("first call: %v", err)
				}
				runtime.Gosched()
				tok, err := m.Token(ctxT(t), "p1")
				e.note(err)
				if err != nil || tok == "" {
					t.Fatalf("procs=%d: second call: %v", procs, err)
				}
				e.fa.mu.Lock()
				refreshes, rejected, most := e.fa.refreshes, e.fa.rejected, e.fa.maxInflight
				e.fa.mu.Unlock()
				if made.Load() != 2 || refreshes != 1 || rejected != 0 || most > 1 {
					t.Fatalf("procs=%d: %d clients, %d refreshes (%d rejected, %d at once)", procs, made.Load(), refreshes, rejected, most)
				}
			}()
		}
	}
}

// M1, a refresh that took off and was left by its caller while the
// provider is forgotten: whichever runs first, the old client's refresh
// never overlaps the new client's, and no rotated-away refresh token is
// ever sent (the new client reads the store only after the old one ended).
func TestR107RetiredClientDetachedFlight(t *testing.T) {
	for _, procs := range []int{1, 0} {
		for i := 0; i < 10; i++ {
			func() {
				if procs > 0 {
					defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(procs))
				}
				e := newEnv(t, map[string]string{"p1": plan})
				e.seedCredential("p1", seedRefresh)
				e.fa.set(func(f *fakeAuth) { f.refreshDelay = 20 * time.Millisecond })
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var armed atomic.Bool
				m, made := r107Manager(t, e, &armed, func(m *Manager) {
					m.Forget("p1")
					go cancel() // the caller gives up while its refresh takes off
				})
				armed.Store(true)
				_, err := m.Token(ctx, "p1")
				e.note(err)
				runtime.Gosched()
				tok, err2 := m.Token(ctxT(t), "p1")
				e.note(err2)
				if err2 != nil || tok == "" {
					t.Fatalf("procs=%d: second call: %v (first: %v)", procs, err2, err)
				}
				e.fa.mu.Lock()
				rejected, most := e.fa.rejected, e.fa.maxInflight
				e.fa.mu.Unlock()
				if rejected != 0 || most > 1 || made.Load() != 2 {
					t.Fatalf("procs=%d: %d clients, %d rejected refresh tokens, %d refreshes at once", procs, made.Load(), rejected, most)
				}
			}()
		}
	}
}

// M2: no data key in this run (the system's credential store is
// unavailable): a sealed credential is "cannot be read now", not "sign in
// again", and neither a sign-in nor a sign-out replaces or deletes it.
func TestR107NoDataKeyThisRun(t *testing.T) {
	withKey(t, 21)
	e := newEnv(t, map[string]string{"p1": plan, "p2": plan, "p3": plan})
	ctx := ctxT(t)
	e.seedCredential("p1", seedRefresh)
	e.seedCredential("p2", seedRefresh2)
	secrets.ResetForTest() // a start where the system credential store is unavailable
	secrets.SetStatusForTest(secrets.Status{Protection: secrets.ProtectionNone, Unavailable: true})
	t.Cleanup(func() { secrets.SetStatusForTest(secrets.Status{}) })

	a, err := e.m.Account(ctx, "p1")
	e.note(a)
	if err != nil || a.State != AuthError || a.Err == nil || a.Err.Kind != KindStorage || a.Err.Code != CodeDataKeyUnavailable ||
		!a.Err.NeedsUser() || a.Err.Info().Code != CodeErrDataKeyUnavailable {
		t.Fatalf("account %v %v", a, err)
	}
	_, err = e.m.Token(ctx, "p1")
	if se := e.wantKind(err, KindStorage); se.Code != CodeDataKeyUnavailable || !se.NeedsUser() {
		t.Fatalf("Token %+v", se)
	}
	st, err := e.m.StartLogin(ctx, "p1", oauthkit.PageText{})
	if se := e.wantKind(err, KindStorage); se.Code != CodeDataKeyUnavailable || st.State != LoginIdle || st.AuthURL != "" {
		t.Fatalf("StartLogin %v %+v", st, se)
	}
	res, err := e.m.Logout(ctx, "p2")
	if se := e.wantKind(err, KindStorage); se.Code != CodeDataKeyUnavailable || res.HadCredential {
		t.Fatalf("Logout %v %+v", res, se)
	}
	if !e.hasCredential("p1") || !e.hasCredential("p2") || len(e.fa.revoked) != 0 {
		t.Fatal("a credential was deleted or revoked")
	}
	if ids, err := e.raw.(db.OAuthSecretPlainInspector).UnsealedOAuthCredentials(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("written in the clear: %v %v", ids, err)
	}
	// the store refuses to overwrite or delete it too
	s := &credStore{st: e.raw.(db.OAuthCredentialStore), id: "p1", track: db.OAuthTrackSIWC}
	if err := s.Save(ctx, stored(seedRefresh2)); err == nil {
		t.Fatal("Save replaced a credential that may open after a restart")
	}
	if err := s.Clear(ctx); err == nil || !e.hasCredential("p1") {
		t.Fatalf("Clear deleted it (%v)", err)
	}
	// a provider with nothing stored may still sign in (stored in the clear,
	// as an API key entered now is; the diagnostics show it)
	if st, err := e.m.StartLogin(ctx, "p3", oauthkit.PageText{}); err != nil || st.State != LoginWaiting {
		t.Fatalf("p3: %v %v", st, err)
	}
	e.m.CancelLogin("p3")

	// the next start has the key again: the credential opens
	withKey(t, 21)
	e.m.ForgetAll()
	if a, err := e.m.Account(ctx, "p1"); err != nil || a.State != AuthSignedIn {
		t.Fatalf("with the key back: %v %v", a, err)
	}
	if _, err := e.m.Token(ctx, "p2"); err != nil {
		t.Fatal(err)
	}
}

// S3: "expired" is not lost when the caller that met the rejected refresh
// token had given up, and the change is reported after it is set.
func TestR107ExpiredAfterCallerGaveUp(t *testing.T) {
	e := newEnv(t, map[string]string{"p1": plan})
	e.seedCredential("p1", unknownRefres)
	gate, entered := make(chan struct{}), make(chan struct{})
	e.fa.set(func(f *fakeAuth) { f.gate, f.entered = gate, entered })
	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan error, 1)
	go func() {
		_, err := e.m.Token(ctx, "p1")
		res <- err
	}()
	<-entered
	cancel()
	if err := <-res; KindOf(err) != KindCancelled {
		t.Fatalf("caller: %v", err)
	}
	before := e.changesOf("p1")
	e.fa.set(func(f *fakeAuth) { f.gate = nil })
	close(gate)
	eventually(t, "the rejected credential cleared", func() bool { return !e.hasCredential("p1") })
	eventually(t, "the change reported", func() bool { return e.changesOf("p1") > before })
	a, err := e.m.Account(ctxT(t), "p1")
	e.note(a)
	if err != nil || a.State != AuthExpired || a.Err == nil || a.Err.Kind != KindReauth || a.Err.Code != "invalid_grant" {
		t.Fatalf("account %v %v", a, err)
	}
	_, err = e.m.Token(ctxT(t), "p1")
	if se := e.wantKind(err, KindReauth); !se.NeedsUser() {
		t.Fatal(se)
	}
}

// S4: signing out of a credential sealed for another installation deletes
// it and says nothing could be revoked.
func TestR107LogoutUndecryptable(t *testing.T) {
	withKey(t, 22)
	e := newEnv(t, map[string]string{"p1": plan})
	ctx := ctxT(t)
	e.seedCredential("p1", seedRefresh)
	withKey(t, 23) // this run's key is another one
	res, err := e.m.Logout(ctx, "p1")
	e.note(res)
	if err != nil || !res.HadCredential || res.Revoked || res.RevokeErr == nil || res.RevokeErr.Kind != KindReauth ||
		res.RevokeErr.Code != CodeUndecryptable {
		t.Fatalf("Logout %v %v", res, err)
	}
	e.note(res.RevokeErr)
	if e.hasCredential("p1") || len(e.fa.revoked) != 0 {
		t.Fatal("not deleted, or a revocation was sent")
	}
	if a, _ := e.m.Account(ctx, "p1"); a.State != AuthNone {
		t.Fatalf("after the sign-out: %v", a)
	}
}

// A StartLogin waiting for another one honours its ctx.
func TestR107StartLoginWaitHonoursCtx(t *testing.T) {
	e := newEnv(t, map[string]string{"p1": plan})
	e.m.loginSem <- struct{}{} // another StartLogin is inside
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	st, err := e.m.StartLogin(ctx, "p1", oauthkit.PageText{})
	if se := e.wantKind(err, KindCancelled); se.NeedsUser() || st.State != LoginIdle || time.Since(start) > 5*time.Second {
		t.Fatalf("%v %+v after %v", st, se, time.Since(start))
	}
	<-e.m.loginSem
	if st, err := e.m.StartLogin(ctxT(t), "p1", oauthkit.PageText{}); err != nil || st.State != LoginWaiting {
		t.Fatalf("free again: %v %v", st, err)
	}
	e.m.CancelLogin("p1")
}

// ForgetAll forgets every client; the next calls build new ones.
func TestR107ForgetAll(t *testing.T) {
	e := newEnv(t, map[string]string{"p1": plan, "p2": plan})
	ctx := ctxT(t)
	e.seedCredential("p1", seedRefresh)
	e.seedCredential("p2", seedRefresh2)
	for _, id := range []string{"p1", "p2"} {
		if _, err := e.m.Token(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	e.m.ForgetAll()
	eventually(t, "every client stopped", func() bool {
		e.m.mu.Lock()
		defer e.m.mu.Unlock()
		return len(e.m.entries) == 0 && len(e.m.retiring) == 0
	})
	for _, id := range []string{"p1", "p2"} {
		if _, err := e.m.Token(ctx, id); err != nil {
			t.Fatal(err)
		}
		if e.clients(id) != 2 {
			t.Fatalf("%s: %d clients", id, e.clients(id))
		}
	}
	e.m.ForgetAll() // with nothing live: fine after Close too
	e.m.Close()
	e.m.ForgetAll()
}
