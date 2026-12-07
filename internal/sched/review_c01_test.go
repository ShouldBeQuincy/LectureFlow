// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

// Independent review of C01 (2026-12-01): the import's dispatch pause.
// A failing test here is a review finding, not a flaky test.

import (
	"context"
	"testing"
	"time"

	"lectureflow/internal/model"
)

// R-A6: the import pause is a separate, persistent UI reason. It must stay
// readable for the lecture and course pages without adding a waiting_for
// value to the §4 state machine. The browser test checks the visible notice.
func TestReviewC01ImportPauseIsAVisibleReason(t *testing.T) {
	g := newGate()
	e := newEnv(t, nil, &fakeStage{name: model.StagePrep, res: ResourceCPU, run: g.run})
	a := e.lecture()
	if err := e.st.SetKV(context.Background(), "import.dispatch_paused", "1"); err != nil {
		t.Fatal(err)
	}
	e.start()
	e.s.Kick()
	time.Sleep(120 * time.Millisecond)
	j := e.lj(a.ID, model.StagePrep)
	if j.Status != model.StatusPending && j.Status != model.StatusQueued {
		t.Fatalf("control: the held job is %s", j.Status)
	}
	if _, _, runs := g.stats(); runs != 0 {
		t.Fatalf("control: dispatched while paused (%d runs)", runs)
	}
	if err := e.st.SetKV(context.Background(), "import.dispatch_paused", "0"); err != nil {
		t.Fatal(err)
	}
	e.s.Kick()
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, _, runs := g.stats()
		if runs > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the held job did not dispatch after the pause was cleared")
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(g.release)
}
