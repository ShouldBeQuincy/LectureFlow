// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

// Independent review of C01, round 2: the import pause fails closed. A
// failing test here is a review finding, not a flaky test.

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

// r2PauseReadFails is the scheduler's store whose read of the import pause
// fails while fail is set.
type r2PauseReadFails struct {
	db.Store
	fail *atomic.Bool
}

func (s r2PauseReadFails) GetKV(ctx context.Context, key string) (string, bool, error) {
	if key == "import.dispatch_paused" && s.fail.Load() {
		return "", false, errors.New("review: the kv read fails")
	}
	return s.Store.GetKV(ctx, key)
}

// R2-P1 (TASK2 P3 item, the author's M02): while the import pause cannot be
// read, nothing is dispatched; once it reads "not paused" again, the job runs
// (control: the wrapper does not hold dispatch by itself).
func TestReviewC01R2PauseReadErrorHoldsDispatch(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	g := newGate()
	e := newEnvOpts(t, nil, func(o *Options) { o.Store = r2PauseReadFails{Store: o.Store, fail: &fail} },
		&fakeStage{name: model.StagePrep, res: ResourceCPU, run: g.run})
	a := e.lecture()
	e.start()
	e.s.Kick()
	time.Sleep(150 * time.Millisecond)
	if _, _, runs := g.stats(); runs != 0 {
		t.Fatalf("dispatched although the import pause could not be read: %d runs", runs)
	}
	fail.Store(false)
	e.s.Kick()
	e.waitStatus(a.ID, model.StagePrep, model.StatusRunning)
	close(g.release)
}
