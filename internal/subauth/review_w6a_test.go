// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package subauth

// oai-step5 W6a (follow-up of review R107): a client taken out of service
// while a call ran in it is not the caller's cancellation (the call runs
// once more on the client that replaces it); a closed Manager's in-flight
// call says KindClosed; without a data key in this run the installation's
// client registration is protected as a credential is.

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/chatgptauth"
	"lectureflow/internal/db"
	"lectureflow/internal/oauthkit"
	"lectureflow/internal/secrets"
)

// A Token call whose client is forgotten while it runs (its ctx alive) gets
// a token from the client that replaces it, never "cancelled"; the old
// client sends nothing, the new one refreshes once.
func TestW6aTokenRetriedOnReplacedClient(t *testing.T) {
	for i := 0; i < 10; i++ {
		e := newEnv(t, map[string]string{"p1": plan})
		e.seedCredential("p1", seedRefresh)
		var armed atomic.Bool
		m, made := r107Manager(t, e, &armed, func(m *Manager) {
			m.Forget("p1") // inside the call (counted in its ops)
			time.Sleep(20 * time.Millisecond)
		})
		armed.Store(true)
		tok, err := m.Token(ctxT(t), "p1")
		e.note(err)
		if err != nil || tok == "" {
			t.Fatalf("run %d: Token on a replaced client: %v", i, err)
		}
		e.fa.mu.Lock()
		refreshes, rejected, most := e.fa.refreshes, e.fa.rejected, e.fa.maxInflight
		e.fa.mu.Unlock()
		if made.Load() != 2 || refreshes != 1 || rejected != 0 || most > 1 {
			t.Fatalf("run %d: %d clients, %d refreshes (%d rejected, %d at once)", i, made.Load(), refreshes, rejected, most)
		}
	}
}

// Retried once only: a client replaced again during the second run gives
// the caller its error as it is.
func TestW6aRetriedOnce(t *testing.T) {
	e := newEnv(t, map[string]string{"p1": plan})
	e.seedCredential("p1", seedRefresh)
	var n atomic.Int32
	var armed atomic.Bool
	var m *Manager
	target, _ := url.Parse(e.fa.srv.URL)
	m = New(Options{
		Store: e.st, Settings: dbProviders{st: e.raw}, Logger: slog.New(slog.NewJSONHandler(e.logs, nil)),
		Now: func() time.Time {
			if armed.Load() && n.Add(1) <= 2 {
				m.Forget("p1") // in both runs
				time.Sleep(20 * time.Millisecond)
			}
			return time.Now()
		},
		ChatGPT: func(id string, cfg *chatgptauth.Config) {
			cfg.Transport = &mapTransport{target: target, base: &http.Transport{Proxy: nil}}
			cfg.Sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
		},
	})
	t.Cleanup(m.Close)
	armed.Store(true)
	_, err := m.Token(ctxT(t), "p1")
	if se := e.wantKind(err, KindCancelled); se.Code != codeClientClosed || se.NeedsUser() {
		t.Fatalf("%+v", se)
	}
	if e.fa.refreshCount() != 0 {
		t.Fatal("a closed client refreshed")
	}
	armed.Store(false)
	if tok, err := m.Token(ctxT(t), "p1"); err != nil || tok == "" {
		t.Fatalf("afterwards: %v", err)
	}
}

// A call that meets its client closed because the Manager is closing says
// KindClosed ("LectureFlow is quitting"), not "cancelled", and is not run
// again.
func TestW6aClosedManagerDuringCall(t *testing.T) {
	e := newEnv(t, map[string]string{"p1": plan})
	e.seedCredential("p1", seedRefresh)
	var armed atomic.Bool
	closing := make(chan struct{})
	m, made := r107Manager(t, e, &armed, func(m *Manager) {
		go func() {
			m.Close()
			close(closing)
		}()
		deadline := time.Now().Add(5 * time.Second)
		for !m.isClosed() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond) // the client's Close began
	})
	armed.Store(true)
	_, err := m.Token(ctxT(t), "p1")
	if se := e.wantKind(err, KindClosed); se.NeedsUser() || se.ProviderID != "p1" {
		t.Fatalf("%+v", se)
	}
	<-closing
	if made.Load() != 1 || e.fa.refreshCount() != 0 {
		t.Fatalf("%d clients, %d refreshes", made.Load(), e.fa.refreshCount())
	}
}

// hookStore is the database with a hook in the first credential read
// after it is armed.
type hookStore struct {
	db.Store
	inner db.OAuthCredentialStore
	armed atomic.Bool
	hook  func()
}

func (s *hookStore) GetOAuthCredential(ctx context.Context, id, track string) (db.OAuthCredential, error) {
	if s.armed.CompareAndSwap(true, false) {
		s.hook()
	}
	return s.inner.GetOAuthCredential(ctx, id, track)
}

func (s *hookStore) PutOAuthCredential(ctx context.Context, c db.OAuthCredential) error {
	return s.inner.PutOAuthCredential(ctx, c)
}

func (s *hookStore) DeleteOAuthCredential(ctx context.Context, id string) error {
	return s.inner.DeleteOAuthCredential(ctx, id)
}

func (s *hookStore) HasOAuthCredential(ctx context.Context, id string) (bool, error) {
	return s.inner.HasOAuthCredential(ctx, id)
}

func (s *hookStore) SetSecretKV(ctx context.Context, key, value string) error {
	return s.Store.(secretKV).SetSecretKV(ctx, key, value)
}

// A sign-out whose client is forgotten while it runs signs out on the
// client that replaces it: revoked and cleared, never "cancelled".
func TestW6aLogoutRetriedOnReplacedClient(t *testing.T) {
	e := newEnv(t, map[string]string{"p1": plan})
	e.seedCredential("p1", seedRefresh)
	target, _ := url.Parse(e.fa.srv.URL)
	hs := &hookStore{Store: e.raw, inner: e.raw.(db.OAuthCredentialStore)}
	var m *Manager
	made := new(atomic.Int32)
	m = New(Options{
		Store: hs, Settings: dbProviders{st: e.raw}, Logger: slog.New(slog.NewJSONHandler(e.logs, nil)),
		ChatGPT: func(id string, cfg *chatgptauth.Config) {
			made.Add(1)
			cfg.Transport = &mapTransport{target: target, base: &http.Transport{Proxy: nil}}
			cfg.Sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
		},
	})
	t.Cleanup(m.Close)
	hs.hook = func() {
		m.Forget("p1") // while Logout reads the credential (keyUnavailable)
		time.Sleep(20 * time.Millisecond)
	}
	hs.armed.Store(true)
	res, err := m.Logout(ctxT(t), "p1")
	e.note(res)
	e.note(err)
	if err != nil || !res.HadCredential || !res.Revoked {
		t.Fatalf("Logout on a replaced client: %v %v", res, err)
	}
	if e.hasCredential("p1") || made.Load() != 2 {
		t.Fatalf("credential kept %v, %d clients", e.hasCredential("p1"), made.Load())
	}
	if a, err := m.Account(ctxT(t), "p1"); err != nil || a.State != AuthNone {
		t.Fatalf("after the sign-out: %v %v", a, err)
	}
}

// rawManager is a Manager over the database itself (a db.SecretInspector,
// as in the application), on e's fake authorization server.
func rawManager(t *testing.T, e *env) *Manager {
	t.Helper()
	target, _ := url.Parse(e.fa.srv.URL)
	m := New(Options{
		Store: e.raw, Settings: dbProviders{st: e.raw}, Logger: slog.New(slog.NewJSONHandler(e.logs, nil)),
		ChatGPT: func(id string, cfg *chatgptauth.Config) {
			cfg.Transport = &mapTransport{target: target, base: &http.Transport{Proxy: nil}}
			cfg.Sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
			cfg.LoginTimeout = 30 * time.Second
		},
	})
	t.Cleanup(m.Close)
	return m
}

func loginWith(t *testing.T, e *env, m *Manager, id string) LoginStatus {
	t.Helper()
	st, err := m.StartLogin(ctxT(t), id, oauthkit.PageText{})
	if err != nil || st.State != LoginWaiting {
		t.Fatalf("StartLogin %v %v", st, err)
	}
	e.note(st)
	browserGet(t, e.fa.authorize(t, st.AuthURL))
	deadline := time.Now().Add(20 * time.Second)
	for {
		st := m.LoginStatus(id)
		if !st.Active() {
			e.note(st)
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sign-in of %s did not end", id)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// No data key in this run: the installation's client registration, sealed
// by an earlier run, is neither registered again (StartLogin refuses, as
// for a sealed credential), nor overwritten, nor deleted (ResetRegistration
// refuses). With the key back, the next sign-in uses it.
func TestW6aRegistrationWithoutDataKey(t *testing.T) {
	withKey(t, 41)
	e := newEnv(t, map[string]string{"p1": plan, "p2": plan})
	ctx := ctxT(t)
	m := rawManager(t, e)
	if st := loginWith(t, e, m, "p1"); st.State != LoginDone {
		t.Fatalf("first sign-in %v", st)
	}
	if id, ok, err := e.raw.GetKV(ctx, KVSIWCClientID); err != nil || !ok || id != testIssued {
		t.Fatalf("registration not stored: %v %v", ok, err)
	}
	m.Close()

	secrets.ResetForTest() // a start where the system credential store is unavailable
	secrets.SetStatusForTest(secrets.Status{Protection: secrets.ProtectionNone, Unavailable: true})
	t.Cleanup(func() { secrets.SetStatusForTest(secrets.Status{}) })
	m2 := rawManager(t, e)
	authBefore := len(e.fa.authParams)

	st, err := m2.StartLogin(ctx, "p2", oauthkit.PageText{})
	if se := e.wantKind(err, KindStorage); se.Code != CodeDataKeyUnavailable || !se.NeedsUser() ||
		se.Info().Code != CodeErrDataKeyUnavailable || st.State != LoginIdle || st.AuthURL != "" {
		t.Fatalf("StartLogin %v %+v", st, se)
	}
	if err := m2.ResetRegistration(ctx, "p2"); err == nil {
		t.Fatal("ResetRegistration deleted a registration that may open after a restart")
	} else if se := e.wantKind(err, KindStorage); se.Code != CodeDataKeyUnavailable {
		t.Fatalf("ResetRegistration %+v", se)
	}
	// the store itself refuses too, and never reads the row as absent
	s := clientIDStore{kv: e.raw}
	if _, err := s.Load(ctx); !errors.Is(err, secrets.ErrUndecryptable) {
		t.Fatalf("Load: %v", err)
	}
	if err := s.Save(ctx, "oaiapp_test_client_other_2"); err == nil {
		t.Fatal("Save replaced the registration")
	}
	if err := s.Clear(ctx); err == nil {
		t.Fatal("Clear deleted the registration")
	}
	if _, kv, err := e.raw.(db.SecretPlainInspector).UnsealedSecrets(ctx); err != nil || len(kv) != 0 {
		t.Fatalf("written in the clear: %v %v", kv, err)
	}
	if _, kv, err := e.raw.(db.SecretInspector).UnreadableSecrets(ctx); err != nil || len(kv) != 1 || kv[0] != KVSIWCClientID {
		t.Fatalf("the registration row changed: %v %v", kv, err)
	}
	if len(e.fa.authParams) != authBefore {
		t.Fatal("an authorization was started")
	}
	m2.Close()

	// the next start has the key again: the registration opens and is used
	withKey(t, 41)
	m3 := rawManager(t, e)
	st, err = m3.StartLogin(ctx, "p2", oauthkit.PageText{})
	if err != nil || st.State != LoginWaiting {
		t.Fatalf("with the key back: %v %v", st, err)
	}
	e.note(st)
	u, _ := url.Parse(st.AuthURL)
	if got := u.Query().Get("client_id"); got != testIssued {
		t.Fatalf("registered again (client_id %q)", got)
	}
	m3.CancelLogin("p2")
}

// With a data key that does not open the registration (the data directory
// came from another computer), it reads as absent: the sign-in registers
// again and replaces it, as a credential sealed elsewhere is replaced.
func TestW6aRegistrationSealedElsewhere(t *testing.T) {
	withKey(t, 42)
	e := newEnv(t, map[string]string{"p1": plan})
	ctx := ctxT(t)
	if err := e.raw.SetKV(ctx, KVSIWCClientID, "oaiapp_test_client_elsewhere_1"); err != nil {
		t.Fatal(err)
	}
	withKey(t, 43)
	m := rawManager(t, e)
	st, err := m.StartLogin(ctx, "p1", oauthkit.PageText{})
	if err != nil || st.State != LoginWaiting {
		t.Fatalf("StartLogin %v %v", st, err)
	}
	e.note(st)
	u, _ := url.Parse(st.AuthURL)
	if got := u.Query().Get("client_id"); got != chatgptauth.DynamicClientID {
		t.Fatalf("client_id %q, want a new registration", got)
	}
	m.CancelLogin("p1")
	if err := m.ResetRegistration(ctx, "p1"); err != nil {
		t.Fatalf("ResetRegistration: %v", err)
	}
}

// withClient's retry is safe for concurrent callers: many Token and
// Rejected calls while the provider is forgotten again and again end with
// tokens (or, rarely, with the closed client's error when it was replaced
// twice), never with "cancelled" otherwise, never with two clients
// refreshing at once or a rotated-away refresh token sent. (Rejected has no
// deterministic probe of its own: a fresh client's Invalidate reads no
// clock before its closed checks; it shares withClient with Token.)
func TestW6aConcurrentForgetAndTokens(t *testing.T) {
	e := newEnv(t, map[string]string{"p1": plan})
	e.seedCredential("p1", seedRefresh)
	ctx := ctxT(t)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			select {
			case <-stop:
				return
			case <-time.After(3 * time.Millisecond):
			}
			e.m.Forget("p1")
		}
	}()
	var errs []error
	var mu sync.Mutex
	var callers sync.WaitGroup
	for i := 0; i < 8; i++ {
		callers.Add(1)
		go func() {
			defer callers.Done()
			for j := 0; j < 5; j++ {
				var err error
				if (i+j)%3 == 0 {
					_, err = e.m.Rejected(ctx, "p1", "tok_test_access_rejected_by_api")
				} else {
					_, err = e.m.Token(ctx, "p1")
				}
				if err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
				}
			}
		}()
	}
	callers.Wait()
	close(stop)
	wg.Wait()
	for _, err := range errs {
		e.note(err)
		if !clientClosed(err) {
			t.Fatalf("unexpected error: %v", err)
		}
		if strings.Contains(err.Error(), seedRefresh) {
			t.Fatal("leak")
		}
	}
	e.fa.mu.Lock()
	rejected, most := e.fa.rejected, e.fa.maxInflight
	e.fa.mu.Unlock()
	if rejected != 0 || most > 1 {
		t.Fatalf("%d rejected refresh tokens, %d refreshes at once", rejected, most)
	}
}
