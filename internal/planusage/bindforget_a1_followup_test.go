// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package planusage

import (
	"context"
	"testing"

	"lectureflow/internal/model"
)

func TestBindForgetKeepsLoginAdoptedIntoExistingEmptyEntry(t *testing.T) {
	s := New(Options{})
	defer s.Close()
	_ = s.Pin(context.Background(), "p")
	forget := s.BindForget("p")
	login := make(chan struct{})
	s.AdoptLogin("p", login)
	forget()
	if note, _ := s.BindForLogin("p", login); note == nil {
		t.Fatal("the adopted login was sealed by a bound forget")
	}
}

func TestBindForgetDropsProviderOnlyValueCreatedAfterBind(t *testing.T) {
	s := New(Options{})
	defer s.Close()
	forget := s.BindForget("p")
	s.Note("p", model.PlanUsage{Available: true, Plan: "old"})
	forget()
	if u, ok := s.Get("p"); ok {
		t.Fatalf("sign-out kept the provider-only value: %+v", u)
	}
}

func TestBindForgetEpochRejectsResetWithoutEntry(t *testing.T) {
	s := New(Options{})
	defer s.Close()
	forget := s.BindForget("p")
	s.Reset("p")
	s.Note("p", model.PlanUsage{Available: true, Plan: "new"})
	forget()
	if u, ok := s.Get("p"); !ok || u.Plan != "new" {
		t.Fatalf("an old forget removed the reset generation: %+v %v", u, ok)
	}
}
