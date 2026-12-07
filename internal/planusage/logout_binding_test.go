// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package planusage

import (
	"testing"

	"lectureflow/internal/model"
)

func TestLogoutForgetsOnlyItsUsageEntry(t *testing.T) {
	s := New(Options{})
	defer s.Close()
	const id = "fixture"
	first, second := make(chan struct{}), make(chan struct{})
	s.AdoptLogin(id, first)
	s.Note(id, model.PlanUsage{Available: true, Plan: "team"})
	forgetFirst := s.BindForget(id)
	close(first)
	s.AdoptLogin(id, second)
	s.Note(id, model.PlanUsage{Available: true, Plan: "team"})
	forgetFirst()
	if u, ok := s.Get(id); !ok || u.Plan != "team" {
		t.Fatal("the completed sign-out removed the replacement login's usage")
	}
	forgetSecond := s.BindForget(id)
	close(second)
	forgetSecond()
	if _, ok := s.Get(id); ok || s.BindNote(id) != nil {
		t.Fatal("the matched sign-out did not seal its own entry")
	}
}
