// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package planusage

// Independent review probes for P2-OIB-09-FIX (D57). Memory only, synthetic
// lifetimes, no I/O. Each test names the property it checks.

import (
	"testing"
	"testing/synctest"

	"lectureflow/internal/model"
)

// The guard in bind that refuses a request of one lifetime while another
// lifetime owns a live entry. Without it, the request would drop the owner's
// snapshot and publish its own observations in a fresh entry.
func TestReviewD57ForeignLiveLoginBindIsRefused(t *testing.T) {
	s := New(Options{Now: newClock().Now})
	defer s.Close()
	a, b := make(chan struct{}), make(chan struct{})
	s.AdoptLogin(pid, b)
	noteB, _ := s.BindForLogin(pid, b)
	if noteB == nil {
		t.Fatal("no receiver for the owning lifetime")
	}
	noteB(d57Window(73))
	noteA, _ := s.BindForLogin(pid, a) // another, still open lifetime
	if noteA != nil {
		noteA(d57Window(17))
		t.Fatal("a request of a foreign live lifetime got a receiver")
	}
	d57Read(t, s, 73)
}

// A request that binds only after its lifetime closed must neither get a
// receiver nor disturb the current entry (a pinned cold query here).
func TestReviewD57ClosedLoginBindLeavesPinnedEntry(t *testing.T) {
	s := New(Options{Now: newClock().Now})
	defer s.Close()
	closed := make(chan struct{})
	close(closed)
	pin := s.Pin(t.Context(), pid)
	if note, _ := s.BindForLogin(pid, closed); note != nil {
		t.Fatal("a closed lifetime got a receiver")
	}
	if !s.IfCurrent(pin, pid, nil) {
		t.Fatal("a late request of a closed lifetime invalidated the current pinned entry")
	}
}

// An empty, unbound entry may carry an active query that was started for
// another lifetime (its source captured that lifetime's credentials). When a
// different lifetime is attached to that entry in place, the query's answer
// must not be published under the attached lifetime. Production reaches this
// state only if a source captures a lifetime that was never adopted into the
// entry; the subtests attach through the new request path and through the
// native notification.
func TestReviewD57InPlaceAttachDoesNotRelabelForeignActiveAnswer(t *testing.T) {
	for _, via := range []string{"request bind", "native adoption"} {
		for _, outcome := range []string{"answer", "failure"} {
			t.Run(via+"/"+outcome, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					clk := newClock()
					source := make(channelSource) // the active read of lifetime A
					s := New(Options{Now: clk.Now, Sources: map[string]SourceFunc{
						model.AuthOAuthCodex: func(model.Provider) (Source, bool) { return source, true },
					}})
					defer s.Close()
					loginA, loginB := make(chan struct{}), make(chan struct{})
					pin := s.Pin(t.Context(), pid) // empty, unbound entry
					inFlight := asyncRefresh(s, pin)
					reply := <-source // A's request is on its way
					close(loginA)     // A's lifetime ends; B's begins
					switch via {
					case "request bind":
						if note, _ := s.BindForLogin(pid, loginB); note == nil {
							t.Fatal("no receiver for B")
						}
					case "native adoption":
						s.AdoptLogin(pid, loginB)
					}
					if outcome == "answer" {
						a := d57Window(17)
						a.FetchedAt = clk.Now()
						reply <- result{u: a} // A's answer, read before A's lifetime ended
					} else {
						reply <- result{err: &model.CodedError{Info: model.ErrorInfo{Code: "fixture.account_a_only"}}}
					}
					<-inFlight
					if u, ok := s.Get(pid); ok {
						t.Fatalf("lifetime A's active answer is shown under lifetime B (windows=%d)", len(u.Windows))
					}
					if e := s.LastError(pid); e != nil {
						t.Fatalf("lifetime A's query failure is shown under lifetime B (code %s)", e.Code)
					}
				})
			})
		}
	}
}

// Production order: the cold source's credential load publishes the
// lifetime before the query starts (subauth OnCodexLogin → AdoptLogin). Then
// a replacement lifetime cannot inherit the query. This is the control for
// the test above.
func TestReviewD57AdoptedColdQueryIsNotInherited(t *testing.T) {
	for _, via := range []string{"request bind", "native adoption"} {
		t.Run(via, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clk := newClock()
				source := make(channelSource)
				loginA, loginB := make(chan struct{}), make(chan struct{})
				var s *Service
				s = New(Options{Now: clk.Now, Sources: map[string]SourceFunc{
					model.AuthOAuthCodex: func(p model.Provider) (Source, bool) {
						s.AdoptLogin(p.ID, loginA) // the cold load confirms A first
						return source, true
					},
				}})
				defer s.Close()
				pin := s.Pin(t.Context(), pid)
				inFlight := asyncRefresh(s, pin)
				reply := <-source
				close(loginA)
				switch via {
				case "request bind":
					if note, _ := s.BindForLogin(pid, loginB); note == nil {
						t.Fatal("no receiver for B")
					}
				case "native adoption":
					s.AdoptLogin(pid, loginB)
				}
				a := d57Window(17)
				a.FetchedAt = clk.Now()
				reply <- result{u: a}
				<-inFlight
				if _, ok := s.Get(pid); ok {
					t.Fatal("lifetime A's active answer is shown under lifetime B")
				}
			})
		})
	}
}
