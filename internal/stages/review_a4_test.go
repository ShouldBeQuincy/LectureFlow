// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package stages

// Independent review of A17 (two-step warm-up on the single-sentence path):
// a cancel while the second warm-up request is in flight ends the stage at
// once, nothing after the warm-up steps is sent, and what was written stays.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
)

func TestReviewA17CancelDuringSecondWarmupStep(t *testing.T) {
	e := newEnv(t)
	l := e.lecture("L1", "m.mp4")
	e.insertSample(l.ID)
	e.setSummary(l.ID, "S")
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	var mu sync.Mutex
	var cancelledAt time.Time
	fake := &scriptLLM{fn: func(cctx context.Context, n int, c llmCall) (string, error) {
		idx := llmtest.TargetIdx(c.User)
		if n == 1 { // the second warm-up step
			mu.Lock()
			cancelledAt = time.Now()
			mu.Unlock()
			cancel()
			<-cctx.Done()
			return "", cctx.Err()
		}
		return zhJSON(idx, plainZh[idx]), nil
	}}
	d := e.deps(fake)
	d.Concurrency = 8
	r := e.runCtx(ctx, e.stage(d, model.StageTranslate), l.ID)
	mu.Lock()
	took := time.Since(cancelledAt)
	mu.Unlock()
	if !errors.Is(r.err, context.Canceled) || r.job.Status != model.StatusCancelled {
		t.Fatalf("err %v status %s", r.err, r.job.Status)
	}
	if took > 3*time.Second {
		t.Errorf("the stage ended %v after the cancel", took)
	}
	if n := len(fake.Calls()); n != 2 {
		t.Errorf("%d requests sent, want the two warm-up steps only", n)
	}
	done := 0
	for _, s := range e.sentences(l.ID) {
		if s.ZhStatus == model.ZhOK {
			done++
		}
	}
	if done != 1 {
		t.Errorf("%d sentences kept after the cancel, want 1 (the first warm-up step)", done)
	}
}
