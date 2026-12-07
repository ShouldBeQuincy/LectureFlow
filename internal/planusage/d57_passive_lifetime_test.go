// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package planusage

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"lectureflow/internal/model"
)

func d57Window(n float64) model.PlanUsage {
	return model.PlanUsage{Available: true, Windows: []model.PlanWindow{{ID: "primary", UsedPercent: pct(n)}}}
}

func d57Read(t *testing.T, s *Service, want float64) model.PlanUsage {
	t.Helper()
	u, ok := s.Get(pid)
	if !ok || !u.Available || !u.Passive || len(u.Windows) != 1 || u.Windows[0].UsedPercent == nil || *u.Windows[0].UsedPercent != want {
		t.Fatalf("expected a current passive window at %g%%", want)
	}
	return u
}

func TestD57PassiveLifetimeInterleavings(t *testing.T) {
	for _, order := range []string{"close before cache lock", "close after publication check"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clk := newClock()
				atClock, release := make(chan struct{}), make(chan struct{})
				var arm atomic.Bool
				s := New(Options{Now: func() time.Time {
					if arm.Swap(false) {
						// noteLocked stamps the report after checking the lifetime, with mu held.
						close(atClock)
						<-release
					}
					return clk.Now()
				}})
				defer s.Close()
				first, second := make(chan struct{}), make(chan struct{})
				if f, _ := s.BindForLogin(pid, nil); f != nil {
					t.Fatal("a missing lifetime was treated as an unbound receiver")
				}
				old, stale := s.BindForLogin(pid, first) // no native notification is needed
				if old == nil || stale == nil || stale() {
					t.Fatal("no receiver for the original lifetime")
				}
				started, finished := make(chan struct{}), make(chan struct{})
				if order == "close before cache lock" {
					s.mu.Lock()
				} else {
					arm.Store(true)
				}
				go func() { close(started); old(d57Window(17)); close(finished) }()
				<-started
				if order == "close before cache lock" {
					close(first)
					s.mu.Unlock()
				} else {
					<-atClock
					close(first)
					close(release)
				}
				<-finished
				s.mu.Lock()
				written := s.m[pid] != nil && s.m[pid].has
				s.mu.Unlock()
				if written {
					t.Fatal("the observation was written after the lifetime closed at the barrier")
				}
				if _, ok := s.Get(pid); ok || !stale() {
					t.Fatal("the retired observation remained visible or live")
				}
				current, _ := s.BindForLogin(pid, second)
				if current == nil {
					t.Fatal("no receiver for the new lifetime")
				}
				current(d57Window(17))
				d57Read(t, s, 17)
				s.AdoptLogin(pid, second) // a duplicate current notice preserves the receiver
				clk.add(time.Second)
				current(d57Window(73))
				before := d57Read(t, s, 73)
				s.AdoptLogin(pid, first) // late closed notice, followed by a late observation
				old(d57Window(17))
				if !reflect.DeepEqual(before, d57Read(t, s, 73)) {
					t.Fatal("late notice changed the replacement snapshot")
				}
				s.Forget(pid)
				if f, _ := s.BindForLogin(pid, second); f != nil {
					t.Fatal("a request alone reopened a forgotten provider")
				}
			})
		})
	}
}

func TestD57CancelledRefreshSnapshot(t *testing.T) {
	for _, ended := range []bool{false, true} {
		name := "live"
		if ended {
			name = "closed"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				source := make(channelSource)
				s := New(Options{Now: newClock().Now, Sources: map[string]SourceFunc{
					model.AuthOAuthCodex: func(model.Provider) (Source, bool) { return source, true },
				}})
				defer s.Close()
				live := make(chan struct{})
				note, _ := s.BindForLogin(pid, live)
				if note == nil {
					t.Fatal("missing direct receiver")
				}
				note(d57Window(73))
				before := d57Read(t, s, 73)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := asyncRefresh(s, ctx)
				reply := <-source // the active read cannot finish before cancellation
				if ended {
					close(live)
					if _, ok := s.Get(pid); ok {
						t.Fatal("an earlier published window remained readable after close")
					}
				}
				cancel()
				got := <-done
				reply <- result{u: d57Window(17)}
				want := before
				if ended {
					want = model.PlanUsage{}
				}
				if !errors.Is(got.err, context.Canceled) || !reflect.DeepEqual(got.u, want) {
					t.Fatal("cancelled refresh returned the wrong snapshot or lost the cancellation")
				}
			})
		})
	}
}

func TestD57ColdLoginPreservesPinnedRefresh(t *testing.T) {
	for _, order := range []string{"pin before cold source adoption", "adopt before pin"} {
		t.Run(order, func(t *testing.T) {
			clk := newClock()
			live := make(chan struct{})
			active := d57Window(17)
			active.FetchedAt = clk.Now()
			source := new(fakeSource)
			source.push(result{u: active})
			var s *Service
			s = New(Options{Now: clk.Now, Sources: map[string]SourceFunc{
				model.AuthOAuthCodex: func(p model.Provider) (Source, bool) {
					if order == "pin before cold source adoption" {
						s.AdoptLogin(p.ID, live) // the cold source confirms the pin's lifetime
					}
					return source, true
				},
			}})
			defer s.Close()
			var pinnedLogin <-chan struct{}
			if order == "adopt before pin" {
				s.AdoptLogin(pid, live) // the scheduler initiated the cold load first
				pinnedLogin = live
			}
			pin := s.Pin(t.Context(), pid)
			s.mu.Lock()
			e := s.m[pid]
			emptyWithExpectedLogin := e != nil && !e.has && e.login == pinnedLogin
			s.mu.Unlock()
			if !emptyWithExpectedLogin {
				t.Fatal("initial pin did not match the configured cold-load order")
			}
			got, err := s.Refresh(pin, codexProvider, true)
			if err != nil || !reflect.DeepEqual(got, active) || source.calls.Load() != 1 || !s.IfCurrent(pin, pid, nil) {
				t.Fatal("cold refresh did not return the active sample on the original pin")
			}
			if u, ok := s.Get(pid); !ok || !reflect.DeepEqual(u, active) {
				t.Fatal("cold refresh did not publish its sample")
			}
			note, stale := s.BindForLogin(pid, live)
			if note == nil || stale == nil || stale() || !s.IfCurrent(pin, pid, nil) {
				t.Fatal("the first request did not reuse the pinned lifetime")
			}
			if u, ok := s.Get(pid); !ok || !reflect.DeepEqual(u, active) {
				t.Fatal("the first request discarded the cold active snapshot")
			}
			clk.add(time.Second)
			note(d57Window(73))
			updated := d57Window(73)
			updated.FetchedAt = active.FetchedAt // the active fetch time is unchanged
			if u, ok := s.Get(pid); !ok || !reflect.DeepEqual(u, updated) || stale() {
				t.Fatal("the current receiver did not update the active snapshot")
			}
		})
	}
}

func TestD57BindAfterUnattributedActiveRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := newClock()
		source := make(channelSource)
		s := New(Options{Now: clk.Now, Sources: map[string]SourceFunc{
			model.AuthOAuthCodex: func(model.Provider) (Source, bool) { return source, true },
		}})
		defer s.Close()
		live := make(chan struct{}) // stays open throughout: the cache forgot, the login did not end
		s.AdoptLogin(pid, live)
		s.Forget(pid)
		if s.BindNote(pid) != nil {
			t.Fatal("Forget did not seal passive writes")
		}
		pin := s.Pin(t.Context(), pid)
		first := asyncRefresh(s, pin)
		active := d57Window(17)
		active.FetchedAt = clk.Now()
		(<-source) <- result{u: active}
		if r := <-first; r.err != nil || !reflect.DeepEqual(r.u, active) {
			t.Fatal("active refresh did not reopen the forgotten provider")
		}
		s.mu.Lock()
		e := s.m[pid]
		reopenedWithoutLogin := !s.gone[pid] && e != nil && e.has && e.login == nil
		s.mu.Unlock()
		if u, ok := s.Get(pid); !ok || !reflect.DeepEqual(u, active) || !reopenedWithoutLogin || !s.IfCurrent(pin, pid, nil) {
			t.Fatal("missing the unbound active sample on the original pin before the first typed bind")
		}
		clk.add(ForceMinInterval + time.Second)
		inFlight := asyncRefresh(s, pin)
		reply := <-source // the next active read belongs to the populated, unbound entry
		note, stale := s.BindForLogin(pid, live)
		if note == nil || stale == nil || stale() || s.IfCurrent(pin, pid, nil) {
			t.Fatal("first typed bind did not replace the unproven entry")
		}
		if _, ok := s.Get(pid); ok {
			t.Fatal("a sample with unknown ownership was relabeled")
		}
		reply <- result{u: active}
		if r := <-inFlight; !errors.Is(r.err, context.Canceled) || !reflect.DeepEqual(r.u, model.PlanUsage{}) {
			t.Fatal("the superseded refresh did not return cancellation without a snapshot")
		}
		if _, ok := s.Get(pid); ok {
			t.Fatal("the old in-flight refresh restored its unproven sample")
		}
		note(d57Window(73))
		d57Read(t, s, 73)
	})
}
