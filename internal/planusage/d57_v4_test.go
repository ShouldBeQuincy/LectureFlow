// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package planusage

import (
	"context"
	"errors"
	"testing"

	"lectureflow/internal/model"
)

func TestD57RefreshDispatchesReselectedSource(t *testing.T) {
	a, b := new(fakeSource), new(fakeSource)
	a.push(result{u: model.PlanUsage{Available: true, Plan: "A"}})
	b.push(result{u: model.PlanUsage{Available: true, Plan: "B"}})
	loginB := make(chan struct{})
	var s *Service
	selections := 0
	s = New(Options{Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(p model.Provider) (Source, bool) {
			selections++
			if selections == 1 {
				s.AdoptLogin(p.ID, loginB) // B is confirmed after A was selected
				return a, true
			}
			return b, true
		},
	}})
	defer s.Close()

	pin := s.Pin(t.Context(), pid)
	u, err := s.Refresh(pin, codexProvider, true)
	if current := s.IfCurrent(pin, pid, nil); err != nil || u.Plan != "B" || !current {
		t.Fatalf("refresh on the cold pin returned plan %q, err %v, current %t", u.Plan, err, current)
	}
	if selections != 2 || a.calls.Load() != 0 || b.calls.Load() != 1 {
		t.Fatalf("factory calls %d, Usage calls A=%d B=%d", selections, a.calls.Load(), b.calls.Load())
	}
}

func TestD57ProviderOnlyBindTracksCurrentLogin(t *testing.T) {
	s := New(Options{Now: newClock().Now})
	defer s.Close()
	_, staleBefore := s.Bind(pid)
	s.AdoptLogin(pid, make(chan struct{}))
	if !staleBefore() {
		t.Fatal("the receiver bound before adoption still reports current")
	}
	note, stale := s.Bind(pid)
	if note == nil || stale == nil || stale() {
		t.Fatal("a provider-only receiver bound after adoption must be current")
	}
	note(d57Window(73))
	d57Read(t, s, 73)
}

func TestD57RefreshAfterRetainedLoginCloses(t *testing.T) {
	a, b := new(fakeSource), new(fakeSource)
	answerA := result{u: model.PlanUsage{Available: true, Plan: "A"}}
	a.push(answerA, answerA) // the factory can still return a source with A's credentials
	b.push(result{u: model.PlanUsage{Available: true, Plan: "B"}})
	current := a
	selections := 0
	s := New(Options{Now: newClock().Now, Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(model.Provider) (Source, bool) {
			selections++
			return current, true
		},
	}})
	defer s.Close()

	loginA := make(chan struct{})
	s.AdoptLogin(pid, loginA)
	s.Forget(pid)
	if u, err := s.Refresh(t.Context(), codexProvider, true); err != nil || u.Plan != "A" {
		t.Fatalf("reopen with A: plan %q, err %v", u.Plan, err)
	}
	close(loginA)
	u, err := s.Refresh(t.Context(), codexProvider, true)
	if !errors.Is(err, context.Canceled) || u.Available || selections != 1 || a.calls.Load() != 1 {
		t.Fatalf("after A closed: plan %q, err %v, factory calls %d, A calls %d", u.Plan, err, selections, a.calls.Load())
	}
	if _, ok := s.Get(pid); ok || s.LastError(pid) != nil {
		t.Fatal("usage or error is visible after A closed")
	}

	current = b
	s.AdoptLogin(pid, make(chan struct{}))
	if u, err := s.Refresh(t.Context(), codexProvider, false); err != nil || u.Plan != "B" || b.calls.Load() != 1 {
		t.Fatalf("first refresh for B: plan %q, err %v, B calls %d", u.Plan, err, b.calls.Load())
	}
}
