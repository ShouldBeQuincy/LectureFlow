// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package planusage

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"lectureflow/internal/model"
)

func TestFirstTypedBindRetiresUnattributedFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		original, retire := context.WithCancel(t.Context())
		defer retire()
		source := make(channelSource)
		s := New(Options{Sources: map[string]SourceFunc{
			model.AuthOAuthCodex: func(model.Provider) (Source, bool) {
				return source, original.Err() == nil
			},
		}})
		defer s.Close()

		done := asyncRefresh(s, t.Context())
		reply := <-source // source selection and dispatch both preceded the first typed bind
		retire()
		note, _ := s.BindForLogin(pid, make(chan struct{}))
		reply <- result{} // a completed read with no account fields
		got := <-done
		if note == nil {
			t.Fatal("missing receiver for the new login")
		}
		if !errors.Is(got.err, context.Canceled) {
			t.Errorf("old refresh returned %v, want cancellation", got.err)
		}
		if _, ok := s.Get(pid); ok {
			t.Error("new login acquired a snapshot from the earlier flight")
		}
	})
}

func TestReopenedActiveSnapshotExpiresWithSourceLogin(t *testing.T) {
	original, retire := context.WithCancel(t.Context())
	defer retire()
	source := new(fakeSource)
	source.push(result{u: model.PlanUsage{Available: true}})
	s := New(Options{Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(model.Provider) (Source, bool) {
			return source, original.Err() == nil
		},
	}})
	defer s.Close()

	s.AdoptLogin(pid, original.Done())
	s.Forget(pid)
	if u, err := s.Refresh(t.Context(), codexProvider, true); err != nil || !u.Available {
		t.Fatalf("active refresh with the original login: available=%t, err=%v", u.Available, err)
	}
	retire()
	if _, ok := s.Get(pid); ok {
		t.Error("reopened snapshot remained visible after its source login ended")
	}
	s.AdoptLogin(pid, make(chan struct{}))
	if _, ok := s.Get(pid); ok {
		t.Error("replacement login inherited the reopened snapshot")
	}
}
