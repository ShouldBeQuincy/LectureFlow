// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package planusage

import (
	"context"
	"testing"

	"lectureflow/internal/model"
)

// Review of batch a1 (A02): a sign-out's bound forget must not drop a login
// that replaced the entry it bound.
func TestBindForgetKeepsReplacingLogin(t *testing.T) {
	s := New(Options{})
	defer s.Close()
	old := make(chan struct{})
	s.AdoptLogin("p", old)
	forget := s.BindForget("p")
	close(old)
	login := make(chan struct{})
	s.AdoptLogin("p", login)
	forget()
	note, _ := s.BindForLogin("p", login)
	if note == nil {
		t.Fatal("the new login's receiver is sealed by the earlier sign-out's forget")
	}
	note(model.PlanUsage{Available: true, Plan: "new"})
	if u, ok := s.Get("p"); !ok || u.Plan != "new" {
		t.Fatalf("new login usage hidden: %+v %v", u, ok)
	}
}

// Review of batch a1 (A02): no entry when the sign-out binds its forget; an
// empty entry appears afterwards and a new login adopts it in place. The
// forget must leave that login alone.
func TestBindForgetKeepsLoginAdoptedIntoEntryCreatedAfterBind(t *testing.T) {
	s := New(Options{})
	defer s.Close()
	forget := s.BindForget("p")
	_ = s.Pin(context.Background(), "p")
	login := make(chan struct{})
	s.AdoptLogin("p", login)
	forget()
	if note, _ := s.BindForLogin("p", login); note == nil {
		t.Fatal("the new login's receiver is sealed by the earlier sign-out's forget")
	}
}
