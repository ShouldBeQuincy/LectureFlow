// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

// Review probe for D57 v4 claim 3 over the real sign-in manager and
// codexauth client (memory credential store, no network except a local
// revocation answer): after the login retained by a reopened (post-Forget)
// entry ends, Refresh is cancelled without asking the source until the next
// AdoptLogin. The probe checks that the production sequences reach that
// AdoptLogin by themselves (an account read, a sign-in again, a restart),
// so usage does not stay unavailable for a signed-in user.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/subauth"
)

// reviewV4CredStore is one provider's credential row in memory.
type reviewV4CredStore struct {
	db.Store
	db.OAuthCredentialStore
	mu     sync.Mutex
	secret []byte
}

func (s *reviewV4CredStore) GetOAuthCredential(context.Context, string, string) (db.OAuthCredential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.secret) == 0 {
		return db.OAuthCredential{}, db.ErrNotFound
	}
	return db.OAuthCredential{Secret: bytes.Clone(s.secret)}, nil
}
func (s *reviewV4CredStore) PutOAuthCredential(_ context.Context, c db.OAuthCredential) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.secret = bytes.Clone(c.Secret)
	return nil
}
func (s *reviewV4CredStore) DeleteOAuthCredential(context.Context, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.secret = nil
	return nil
}
func (s *reviewV4CredStore) HasOAuthCredential(context.Context, string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.secret) > 0, nil
}
func (s *reviewV4CredStore) signIn(t *testing.T, account string) {
	t.Helper()
	b, err := json.Marshal(map[string]any{"v": 1, "client_id": codexauth.ClientID, "account_id": account, "refresh_token": "local-" + account})
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.secret = b
	s.mu.Unlock()
}

// reviewV4Source answers with the login it was selected for; a login that
// ended answers nothing (as codexusage does with ErrLoginChanged).
type reviewV4Source struct{ login <-chan struct{} }

func (s reviewV4Source) Usage(context.Context) (model.PlanUsage, error) {
	select {
	case <-s.login:
		return model.PlanUsage{}, codexauth.ErrLoginChanged
	default:
		return model.PlanUsage{Available: true, Plan: "fixture"}, nil
	}
}

type reviewV4Harness struct {
	m          *subauth.Manager
	usage      *planusage.Service
	selections atomic.Int32
	mu         sync.Mutex
	logins     []<-chan struct{} // the login each selected source carries
}

func newReviewV4Harness(t *testing.T, p model.Provider, st *reviewV4CredStore) *reviewV4Harness {
	h := &reviewV4Harness{}
	// The production source (codexClients.source) without the settings
	// lookup: the login marker of the sign-in manager, nothing else.
	h.usage = planusage.New(planusage.Options{Sources: map[string]planusage.SourceFunc{
		model.AuthOAuthCodex: func(p model.Provider) (planusage.Source, bool) {
			h.selections.Add(1)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			login, err := h.m.CodexLoginMarker(ctx, p.ID)
			if err != nil || login == nil {
				return nil, false
			}
			h.mu.Lock()
			h.logins = append(h.logins, login)
			h.mu.Unlock()
			return reviewV4Source{login}, true
		},
	}})
	revokes := healthTransport(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "revoke") {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}
		return nil, errors.New("unexpected request")
	})
	h.m = subauth.New(subauth.Options{Settings: healthLookup(p), Store: st, ExperimentalAcked: func(string) bool { return true },
		OnCodexLogin: h.usage.AdoptLogin,
		Codex:        func(_ string, cfg *codexauth.Config) { cfg.Transport = revokes }})
	t.Cleanup(func() {
		h.usage.Close()
		h.m.Close()
	})
	return h
}

func (h *reviewV4Harness) lastLogin() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.logins) == 0 {
		return nil
	}
	return h.logins[len(h.logins)-1]
}

func (h *reviewV4Harness) refresh(t *testing.T, p model.Provider) (model.PlanUsage, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	return h.usage.Refresh(ctx, p, true)
}

func TestReviewD57V4RetainedLoginEndRecoversInProduction(t *testing.T) {
	p := model.Provider{ID: "fixture", Name: "fixture", Type: model.ProviderCodexCompat}
	st := new(reviewV4CredStore)
	st.signIn(t, "account-a")
	h := newReviewV4Harness(t, p, st)

	// A cold start: the first selection loads the stored sign-in, which is
	// adopted in place; the source is selected again for it (claim 1).
	if u, err := h.refresh(t, p); err != nil || !u.Available {
		t.Fatalf("cold refresh: available=%t err=%v", u.Available, err)
	}
	if n := h.selections.Load(); n != 2 {
		t.Fatalf("cold refresh selected the source %d times, want 2 (reselection after adoption)", n)
	}
	first := h.lastLogin()

	// Deleting the provider forgets its usage before the sign-out; a refresh
	// in between reopens the entry under the retained login.
	h.usage.Forget(p.ID)
	if u, err := h.refresh(t, p); err != nil || !u.Available {
		t.Fatalf("reopened refresh: available=%t err=%v", u.Available, err)
	}

	// The sign-in client is retired (Prune after a type change), which
	// ends the retained login while the credential stays stored.
	h.m.Forget(p.ID)
	select {
	case <-first:
	case <-time.After(15 * time.Second):
		t.Fatal("the retired client's login did not end")
	}
	before := h.selections.Load()
	for range 2 { // background refreshes (running jobs) alone do not recover it
		if u, err := h.refresh(t, p); !errors.Is(err, context.Canceled) || u.Available {
			t.Fatalf("refresh after the retained login ended: available=%t err=%v", u.Available, err)
		}
	}
	if h.selections.Load() != before {
		t.Fatal("the source was selected for the ended login")
	}

	// GET .../account reads the sign-in before it refreshes (authView): the
	// stored credential is loaded again and adopted as a new login.
	if a, err := h.m.Account(t.Context(), p.ID); err != nil || a.State != subauth.AuthSignedIn {
		t.Fatalf("account read: state %v err %v", a.State, err)
	}
	if u, err := h.refresh(t, p); err != nil || !u.Available {
		t.Fatalf("refresh after the account read: available=%t err=%v", u.Available, err)
	}
	if second := h.lastLogin(); second == first {
		t.Fatal("usage still reads the ended login")
	}

	// Sign-out (DELETE .../auth: Logout, then Forget), then a sign-in as
	// another account: a new credential is loaded and adopted.
	if _, err := h.m.Logout(t.Context(), p.ID); err != nil {
		t.Fatalf("logout: %v", err)
	}
	h.usage.Forget(p.ID)
	if _, err := h.refresh(t, p); !errors.Is(err, planusage.ErrNoSource) {
		t.Fatalf("refresh while signed out: %v", err)
	}
	st.signIn(t, "account-b")
	h.m.Forget(p.ID) // the manager reads the store again, as after a sign-in commit
	if a, err := h.m.Account(t.Context(), p.ID); err != nil || a.State != subauth.AuthSignedIn {
		t.Fatalf("account read after the new sign-in: state %v err %v", a.State, err)
	}
	if u, err := h.refresh(t, p); err != nil || !u.Available {
		t.Fatalf("refresh after signing in again: available=%t err=%v", u.Available, err)
	}

	// A restart with the stored credential starts clean.
	h2 := newReviewV4Harness(t, p, st)
	if u, err := h2.refresh(t, p); err != nil || !u.Available {
		t.Fatalf("refresh after a restart: available=%t err=%v", u.Available, err)
	}
}
