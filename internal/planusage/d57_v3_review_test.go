// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package planusage

// Independent review probes for the D57 v3 increment (in-place adoption
// narrowed; the forgotten login bounds the next active read). Memory only,
// synthetic lifetimes, no I/O. Each test names the property it checks.

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"

	"lectureflow/internal/model"
)

// A refresh whose source was selected for lifetime A (the factory captured
// A's credentials) but has not yet been dispatched is a started query too:
// adopting lifetime B in place during that window must not let the query run
// on B's entry, nor publish its answer, failure or retry time under B.
func TestReviewV3PendingSelectionIsNotAdoptedInPlace(t *testing.T) {
	for _, via := range []string{"request bind", "native adoption"} {
		for _, outcome := range []string{"answer", "failure"} {
			t.Run(via+"/"+outcome, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					clk := newClock()
					source := make(channelSource)
					loginA, loginB := make(chan struct{}), make(chan struct{})
					selected, release := make(chan struct{}), make(chan struct{})
					var first sync.Once
					s := New(Options{Now: clk.Now, Sources: map[string]SourceFunc{
						model.AuthOAuthCodex: func(model.Provider) (Source, bool) {
							ok := !loginEnded(loginA) // A's credentials are captured here
							first.Do(func() {
								close(selected)
								<-release // descheduled before the dispatch takes the cache lock
							})
							return source, ok
						},
					}})
					defer s.Close()
					done := asyncRefresh(s, t.Context()) // empty, unbound entry
					<-selected
					close(loginA) // A's lifetime ends; B's begins
					switch via {
					case "request bind":
						if note, _ := s.BindForLogin(pid, loginB); note == nil {
							t.Fatal("no receiver for B")
						}
					case "native adoption":
						s.AdoptLogin(pid, loginB)
					}
					close(release)
					synctest.Wait()
					dispatched := false
					select {
					case reply := <-source: // A's query reached the source
						dispatched = true
						if outcome == "answer" {
							a := d57Window(17)
							a.FetchedAt = clk.Now()
							reply <- result{u: a}
						} else {
							reply <- result{err: &model.CodedError{Info: model.ErrorInfo{Code: "fixture.account_a_only"}}}
						}
					default:
					}
					<-done
					if u, ok := s.Get(pid); ok {
						t.Fatalf("lifetime A's active answer is shown under lifetime B (windows=%d, dispatched=%t)", len(u.Windows), dispatched)
					}
					if e := s.LastError(pid); e != nil {
						t.Fatalf("lifetime A's query failure is shown under lifetime B (code %s)", e.Code)
					}
					s.mu.Lock()
					e := s.m[pid]
					attemptUnderB := e != nil && e.login == loginB && !e.attempt.IsZero()
					s.mu.Unlock()
					if attemptUnderB {
						t.Fatal("lifetime A's query time throttles lifetime B's next refresh")
					}
				})
			})
		}
	}
}

// A provider-only receiver (BindNote, no lifetime) bound while the entry was
// still unbound belongs to whatever request asked for it, not to a lifetime
// adopted later in place: its late report must not appear under B.
func TestReviewV3UnboundReceiverDoesNotPublishIntoAdoptedLogin(t *testing.T) {
	for _, via := range []string{"request bind", "native adoption"} {
		t.Run(via, func(t *testing.T) {
			s := New(Options{Now: newClock().Now})
			defer s.Close()
			noteA := s.BindNote(pid) // bound before any lifetime was known
			if noteA == nil {
				t.Fatal("no provider-only receiver")
			}
			loginB := make(chan struct{})
			switch via {
			case "request bind":
				if note, _ := s.BindForLogin(pid, loginB); note == nil {
					t.Fatal("no receiver for B")
				}
			case "native adoption":
				s.AdoptLogin(pid, loginB)
			}
			noteA(d57Window(17))
			if _, ok := s.Get(pid); ok {
				t.Fatal("a report bound before lifetime B was adopted is shown under B")
			}
		})
	}
}

// Expire clears the retry time but not the failure: a failed unattributed
// query must still keep the entry from being adopted in place.
func TestReviewV3ExpiredFailureIsNotAdoptedInPlace(t *testing.T) {
	source := new(fakeSource)
	source.push(result{err: codedErr{"fixture.account_a_only"}})
	s := New(Options{Now: newClock().Now, Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(model.Provider) (Source, bool) { return source, true },
	}})
	defer s.Close()
	if _, err := s.Refresh(t.Context(), codexProvider, true); err == nil {
		t.Fatal("the scripted failure did not fail")
	}
	s.Expire(pid) // a reset credit: attempt time goes, the failure stays
	s.AdoptLogin(pid, make(chan struct{}))
	if e := s.LastError(pid); e != nil {
		t.Fatalf("an unattributed failure is shown under the adopted lifetime (code %s)", e.Code)
	}
}

// Expire clears the retry time but not the snapshot: an unattributed active
// answer must keep the entry from being adopted in place.
func TestReviewV3ExpiredSnapshotIsNotAdoptedInPlace(t *testing.T) {
	source := new(fakeSource)
	source.push(result{u: d57Window(17)})
	s := New(Options{Now: newClock().Now, Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(model.Provider) (Source, bool) { return source, true },
	}})
	defer s.Close()
	if _, err := s.Refresh(t.Context(), codexProvider, true); err != nil {
		t.Fatal(err)
	}
	s.Expire(pid)
	s.AdoptLogin(pid, make(chan struct{}))
	if _, ok := s.Get(pid); ok {
		t.Fatal("an unattributed active snapshot is shown under the adopted lifetime")
	}
}

// A passive-only snapshot (Note, no query, no attempt time) of the unbound
// entry is not the adopted lifetime's either.
func TestReviewV3PassiveSnapshotIsNotAdoptedInPlace(t *testing.T) {
	s := New(Options{Now: newClock().Now})
	defer s.Close()
	s.Note(pid, d57Window(17))
	s.AdoptLogin(pid, make(chan struct{}))
	if _, ok := s.Get(pid); ok {
		t.Fatal("an unattributed passive snapshot is shown under the adopted lifetime")
	}
}

// A query cancelled by Expire has no attempt time any more, but it is still
// running: adopting B must retire it so that its original waiter does not
// receive A's answer from B's entry.
func TestReviewV3ExpiredRunningQueryIsNotAdoptedInPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newClock()
		source := make(channelSource)
		s := New(Options{Now: clk.Now, Sources: map[string]SourceFunc{
			model.AuthOAuthCodex: func(model.Provider) (Source, bool) { return source, true },
		}})
		defer s.Close()
		done := asyncRefresh(s, t.Context())
		reply := <-source
		s.Expire(pid)
		s.AdoptLogin(pid, make(chan struct{}))
		a := d57Window(17)
		a.FetchedAt = clk.Now()
		reply <- result{u: a}
		r := <-done
		if !errors.Is(r.err, context.Canceled) || !reflect.DeepEqual(r.u, model.PlanUsage{}) {
			t.Fatalf("the superseded refresh returned windows=%d err=%v after B was adopted", len(r.u.Windows), r.err)
		}
		if _, ok := s.Get(pid); ok {
			t.Fatal("the superseded answer is shown under B")
		}
	})
}

// After Forget, a new login's adoption must discard the retained closure:
// otherwise the old (already closed) login would bound the new login's first
// active answer and hide it ("unavailable" after a normal sign-in).
func TestReviewV3NewLoginAfterForgetIsNotBoundByOldClosure(t *testing.T) {
	source := new(fakeSource)
	source.push(result{u: d57Window(17)})
	s := New(Options{Now: newClock().Now, Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(model.Provider) (Source, bool) { return source, true },
	}})
	defer s.Close()
	loginA, loginB := make(chan struct{}), make(chan struct{})
	s.AdoptLogin(pid, loginA)
	s.Forget(pid) // sign-out
	close(loginA)
	s.AdoptLogin(pid, loginB) // the next sign-in (the same account or another)
	if u, err := s.Refresh(t.Context(), codexProvider, true); err != nil || !u.Available {
		t.Fatalf("the new login's first active refresh failed: available=%t err=%v", u.Available, err)
	}
	if _, ok := s.Get(pid); !ok {
		t.Fatal("the new login's active snapshot is not shown")
	}
	if note, _ := s.BindForLogin(pid, loginB); note == nil {
		t.Fatal("no passive receiver for the new login")
	}
}

// A second Forget of a reopened entry (login nil, closure from the first
// Forget) must retain that closure again for the read after it.
func TestReviewV3ForgetOfReopenedEntryKeepsClosure(t *testing.T) {
	source := new(fakeSource)
	source.push(result{err: codedErr{"fixture.transient"}}, result{u: d57Window(17)})
	s := New(Options{Now: newClock().Now, Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(model.Provider) (Source, bool) { return source, true },
	}})
	defer s.Close()
	loginA := make(chan struct{})
	s.AdoptLogin(pid, loginA)
	s.Forget(pid)
	if _, err := s.Refresh(t.Context(), codexProvider, true); err == nil {
		t.Fatal("the scripted failure did not fail")
	}
	s.Forget(pid) // the reopened entry has no login, only the retained closure
	if u, err := s.Refresh(t.Context(), codexProvider, true); err != nil || !u.Available {
		t.Fatalf("the active refresh failed: available=%t err=%v", u.Available, err)
	}
	close(loginA)
	if _, ok := s.Get(pid); ok {
		t.Fatal("the reopened snapshot outlived the login retained across two Forgets")
	}
}

// A second Forget of an entry that never got a lifetime (a pin made after the
// first Forget) must keep the closure retained by the first one.
func TestReviewV3SecondForgetKeepsRetainedClosure(t *testing.T) {
	source := new(fakeSource)
	source.push(result{u: d57Window(17)})
	s := New(Options{Now: newClock().Now, Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(model.Provider) (Source, bool) { return source, true },
	}})
	defer s.Close()
	loginA := make(chan struct{})
	s.AdoptLogin(pid, loginA)
	s.Forget(pid)
	_ = s.Pin(t.Context(), pid) // an entry without a lifetime
	s.Forget(pid)
	if u, err := s.Refresh(t.Context(), codexProvider, true); err != nil || !u.Available {
		t.Fatalf("the active refresh failed: available=%t err=%v", u.Available, err)
	}
	close(loginA)
	if _, ok := s.Get(pid); ok {
		t.Fatal("the reopened snapshot outlived the login retained by the first Forget")
	}
}

// After Forget, the first adoption of a new login must lift the seal and drop
// the retained closure even when an empty entry exists (a pin made after the
// sign-out): the new login's passive and active values count at once.
func TestReviewV3AdoptionAfterForgetOnEmptyEntry(t *testing.T) {
	source := new(fakeSource)
	source.push(result{u: d57Window(17)})
	s := New(Options{Now: newClock().Now, Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(model.Provider) (Source, bool) { return source, true },
	}})
	defer s.Close()
	loginA, loginB := make(chan struct{}), make(chan struct{})
	s.AdoptLogin(pid, loginA)
	s.Forget(pid)
	_ = s.Pin(t.Context(), pid) // empty, unbound, sealed
	close(loginA)
	s.AdoptLogin(pid, loginB)
	if note, _ := s.BindForLogin(pid, loginB); note == nil {
		t.Fatal("the new login's passive receiver is still sealed")
	}
	if u, err := s.Refresh(t.Context(), codexProvider, true); err != nil || !u.Available {
		t.Fatalf("the new login's first active refresh failed: available=%t err=%v", u.Available, err)
	}
	if _, ok := s.Get(pid); !ok {
		t.Fatal("the new login's active snapshot is not shown")
	}
}

// An empty entry bound to A is not attached to B in place: a pin taken for A
// (e.g. a reset-credit follow-up) must not stay current under B.
func TestReviewV3EmptyBoundEntryIsNotReboundInPlace(t *testing.T) {
	s := New(Options{Now: newClock().Now})
	defer s.Close()
	loginA, loginB := make(chan struct{}), make(chan struct{})
	s.AdoptLogin(pid, loginA)
	pinA := s.Pin(t.Context(), pid)
	close(loginA)
	s.AdoptLogin(pid, loginB)
	if s.IfCurrent(pinA, pid, nil) {
		t.Fatal("A's pin is current under B")
	}
}
