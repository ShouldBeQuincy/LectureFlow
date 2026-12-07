// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package planusage

// Independent review probes for the D57 v4 increment (source reselection
// after an in-place adoption; receivers bound to the entry's actual login).
// Memory only, synthetic lifetimes, no I/O. Each test names the property it
// checks; together they kill the mutants of the v4 conditions that the
// existing tests let survive.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/model"
)

// reviewV4Source answers every query with the same available snapshot.
type reviewV4Source struct{ calls atomic.Int32 }

func (s *reviewV4Source) Usage(context.Context) (model.PlanUsage, error) {
	s.calls.Add(1)
	return model.PlanUsage{Available: true, Plan: "fixture"}, nil
}

func reviewV4Attempted(s *Service, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.m[id]
	return e != nil && !e.attempt.IsZero()
}

// Claim 1: the login is recorded before selection, so a refresh of an entry
// whose login is already adopted selects its source once (no reselection).
func TestReviewV4BoundRefreshSelectsOnce(t *testing.T) {
	src := new(reviewV4Source)
	var selections atomic.Int32
	s := New(Options{Now: newClock().Now, Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(model.Provider) (Source, bool) {
			selections.Add(1)
			return src, true
		},
	}})
	defer s.Close()
	s.AdoptLogin(pid, make(chan struct{}))
	if u, err := s.Refresh(t.Context(), codexProvider, true); err != nil || !u.Available {
		t.Fatalf("refresh of the adopted login: available=%t err=%v", u.Available, err)
	}
	if n := selections.Load(); n != 1 || src.calls.Load() != 1 {
		t.Fatalf("factory calls %d (want 1), source calls %d", n, src.calls.Load())
	}
}

// A login that ends while its source is being selected gets no query: the
// source is not called and no retry time is recorded for it.
func TestReviewV4LoginClosedDuringSelectionDoesNotQuery(t *testing.T) {
	src := new(reviewV4Source)
	login := make(chan struct{})
	var end sync.Once
	s := New(Options{Now: newClock().Now, Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(model.Provider) (Source, bool) {
			end.Do(func() { close(login) }) // signed out while the factory ran
			return src, true
		},
	}})
	defer s.Close()
	s.AdoptLogin(pid, login)
	if _, err := s.Refresh(t.Context(), codexProvider, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("refresh across the sign-out returned %v", err)
	}
	if src.calls.Load() != 0 || reviewV4Attempted(s, pid) {
		t.Fatalf("the ended login was queried (source calls %d, attempt %t)", src.calls.Load(), reviewV4Attempted(s, pid))
	}
}

// A selection overtaken by Expire starts no query of the old epoch.
func TestReviewV4ExpireDuringSelectionDoesNotQuery(t *testing.T) {
	src := new(reviewV4Source)
	var s *Service
	var expire sync.Once
	s = New(Options{Now: newClock().Now, Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(model.Provider) (Source, bool) {
			expire.Do(func() { s.Expire(pid) }) // a reset credit was used meanwhile
			return src, true
		},
	}})
	defer s.Close()
	s.AdoptLogin(pid, make(chan struct{}))
	if _, err := s.Refresh(t.Context(), codexProvider, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("refresh overtaken by Expire returned %v", err)
	}
	if src.calls.Load() != 0 || reviewV4Attempted(s, pid) {
		t.Fatalf("the stale selection queried the source (calls %d)", src.calls.Load())
	}
}

// Retry bound: the entry adopts in place during the first selection and is
// replaced by another login during the reselection. The refresh ends with
// Canceled after exactly two factory calls, and neither the answer nor the
// retry time of the first login reaches the replacement.
func TestReviewV4ReplacedDuringReselection(t *testing.T) {
	src := new(reviewV4Source)
	loginX, loginZ := make(chan struct{}), make(chan struct{})
	var s *Service
	var selections atomic.Int32
	s = New(Options{Now: newClock().Now, Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(model.Provider) (Source, bool) {
			switch selections.Add(1) {
			case 1:
				s.AdoptLogin(pid, loginX) // cold store load: adopted in place
			case 2:
				close(loginX)
				s.AdoptLogin(pid, loginZ) // signed in again: a new entry
			}
			return src, true
		},
	}})
	defer s.Close()
	if _, err := s.Refresh(t.Context(), codexProvider, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("refresh across two logins returned %v", err)
	}
	if n := selections.Load(); n != 2 || src.calls.Load() != 0 {
		t.Fatalf("factory calls %d (want 2), source calls %d (want 0)", n, src.calls.Load())
	}
	if _, ok := s.Get(pid); ok || s.LastError(pid) != nil || reviewV4Attempted(s, pid) {
		t.Fatal("state of the first login is visible under the replacement")
	}
	s.mu.Lock()
	current := s.m[pid] != nil && s.m[pid].login == loginZ
	s.mu.Unlock()
	if !current {
		t.Fatal("the replacement login is not the provider's entry")
	}
}

// The reselection runs the factory outside the cache lock: a factory that
// reads the cache (or adopts a login) on every call must not deadlock.
func TestReviewV4ReselectionRunsFactoryOutsideLock(t *testing.T) {
	src := new(reviewV4Source)
	login := make(chan struct{})
	var s *Service
	var selections atomic.Int32
	s = New(Options{Now: newClock().Now, Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(model.Provider) (Source, bool) {
			s.Get(pid) // takes the cache lock
			if selections.Add(1) == 1 {
				s.AdoptLogin(pid, login)
			}
			return src, true
		},
	}})
	done := make(chan error, 1)
	go func() {
		_, err := s.Refresh(context.Background(), codexProvider, true)
		done <- err
	}()
	select {
	case err := <-done:
		s.Close() // not deferred: Close would wait for the lock a deadlocked selection holds
		if err != nil || selections.Load() != 2 || src.calls.Load() != 1 {
			t.Fatalf("err %v, factory calls %d, source calls %d", err, selections.Load(), src.calls.Load())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the reselection holds the cache lock while it calls the factory")
	}
}

// Every way out of a selection gives its slot back: more refreshes than
// there are slots, through each exit (no source, retry interval, login ended
// during selection, reselection after an in-place adoption, a query).
func TestReviewV4SelectionSlotsAreReleased(t *testing.T) {
	src := new(reviewV4Source)
	clk := newClock()
	var s *Service
	closing := map[string]chan struct{}{}
	adopted := map[string]bool{}
	var mu sync.Mutex
	s = New(Options{Now: clk.Now, Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(p model.Provider) (Source, bool) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case len(p.ID) > 5 && p.ID[:5] == "none-":
				return nil, false
			case len(p.ID) > 8 && p.ID[:8] == "closing-":
				if c := closing[p.ID]; c != nil {
					close(c)
					delete(closing, p.ID)
				}
			case len(p.ID) > 5 && p.ID[:5] == "cold-":
				if !adopted[p.ID] { // the first selection loads the stored sign-in
					adopted[p.ID] = true
					s.AdoptLogin(p.ID, make(chan struct{}))
				}
			}
			return src, true
		},
	}})
	defer s.Close()
	refresh := func(id string, force bool) error {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err := s.Refresh(ctx, model.Provider{ID: id, Type: model.ProviderCodexCompat}, force)
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("refresh of %s waited for a selection slot", id)
		}
		return err
	}
	if err := refresh("throttled", true); err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		if err := refresh(fmt.Sprintf("none-%d", i), true); !errors.Is(err, ErrNoSource) {
			t.Fatalf("no source: %v", err)
		}
		if err := refresh("throttled", false); err != nil { // within MinInterval
			t.Fatalf("throttled: %v", err)
		}
		id := fmt.Sprintf("closing-%d", i)
		login := make(chan struct{})
		mu.Lock()
		closing[id] = login
		mu.Unlock()
		s.AdoptLogin(id, login)
		if err := refresh(id, true); !errors.Is(err, context.Canceled) {
			t.Fatalf("login ended during selection: %v", err)
		}
		if err := refresh(fmt.Sprintf("cold-%d", i), true); err != nil {
			t.Fatalf("reselection: %v", err)
		}
	}
	if src.calls.Load() != 11 {
		t.Fatalf("source calls %d, want 11", src.calls.Load())
	}
}

// Claim 2: a provider-only receiver of a provider that never has a login
// (the Claude Code CLI) stays live while other providers sign in, and its
// reports are shown.
func TestReviewV4LoginlessReceiverStaysLive(t *testing.T) {
	const cli = "prov-cli-1"
	s := New(Options{Now: newClock().Now})
	defer s.Close()
	note, stale := s.Bind(cli)
	if note == nil || stale == nil {
		t.Fatal("no provider-only receiver")
	}
	s.AdoptLogin(pid, make(chan struct{})) // another provider signs in
	if stale() {
		t.Fatal("the loginless receiver went stale when another provider signed in")
	}
	note(d57Window(31))
	u, ok := s.Get(cli)
	if !ok || len(u.Windows) != 1 || u.Windows[0].UsedPercent == nil || *u.Windows[0].UsedPercent != 31 {
		t.Fatal("the loginless receiver's report is not shown")
	}
}

// Claim 2: a provider-only receiver bound under login X does not follow the
// provider to login Y (adopted after X ended).
func TestReviewV4ProviderOnlyReceiverDoesNotFollowNextLogin(t *testing.T) {
	s := New(Options{Now: newClock().Now})
	defer s.Close()
	loginX := make(chan struct{})
	s.AdoptLogin(pid, loginX)
	noteX, staleX := s.Bind(pid)
	close(loginX)
	s.AdoptLogin(pid, make(chan struct{}))
	if !staleX() {
		t.Fatal("the receiver bound under X reports current under Y")
	}
	noteX(d57Window(42))
	if _, ok := s.Get(pid); ok {
		t.Fatal("a report bound under X is shown under Y")
	}
}
