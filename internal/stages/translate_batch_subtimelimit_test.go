// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package stages

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"lectureflow/internal/config"
	"lectureflow/internal/llm"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// oai-step3 W6b: the subscription wire's time limit (llm.CodeSubTimeLimit,
// its own code because llm.time_limit's text suggests a lower thinking
// level) splits a translate batch exactly as llm.CodeTimeLimit does.

func subTimeLimitErr() error {
	return sched.Permanent(model.Errorf(llm.CodeSubTimeLimit, map[string]any{"provider": "My Plan", "role": config.RoleTranslate,
		"retries": 0, "seconds": 240.0, "model": "gpt-6.1-terra"}, errors.New("the attempt timeout of 4m0s ran out while the answer was still streaming")))
}

// batchTimedOut: the timeout and both time limits split; the idle timeout,
// a connect timeout and other codes do not.
func TestBatchTimedOutCodes(t *testing.T) {
	coded := func(code string) error {
		return model.Errorf(code, map[string]any{"role": config.RoleTranslate, "retries": 0}, errors.New("x"))
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"timeout", coded(llm.CodeTimeout), true},
		{"time limit", sched.Permanent(coded(llm.CodeTimeLimit)), true},
		{"subscription time limit", subTimeLimitErr(), true},
		{"subscription time limit, wrapped", fmt.Errorf("translate: %w", subTimeLimitErr()), true},
		{"idle timeout", coded(llm.CodeIdleTimeout), false},
		{"connect timeout", model.Errorf(llm.CodeTimeout, nil, fmt.Errorf("dial: %w", llm.ErrConnectTimeout)), false},
		{"plan limit", coded(llm.CodeSubPlanLimit), false},
		{"uncoded", errors.New("x"), false},
	} {
		if got := batchTimedOut(tc.err); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A batch of the subscription wire still streaming at its time limit is
// split like any other's; the halves are answered.
func TestTranslateBatchSubTimeLimitSplits(t *testing.T) {
	e := newEnv(t)
	l := e.sampleLecture()
	e.setTranslateBatch(l.ID, 4)
	log := captureLog(t)
	timeLimit := subTimeLimitErr()
	fake := batchScript(plainAnswer, func(_ context.Context, n int, c llmCall) (bool, string, error) {
		if n == 0 { // chunk 0–3
			return true, "", timeLimit
		}
		return false, "", nil
	})
	d := e.deps(fake)
	d.Concurrency = 1
	r := e.run(e.stage(d, model.StageTranslate), l.ID)
	if r.err != nil || r.job.Status != model.StatusDone || r.stats.PendingSentences != 0 {
		t.Fatalf("err %v status %s stats %+v", r.err, r.job.Status, r.stats)
	}
	batch, single := splitCalls(fake)
	var got [][]int
	for _, c := range batch {
		got = append(got, llmtest.TargetIdxs(c.User))
	}
	if want := [][]int{idxRange(0, 3), {0, 1}, {2, 3}, idxRange(4, 7), idxRange(8, 10), idxRange(11, 13)}; !slices.EqualFunc(got, want, slices.Equal) || len(single) != 0 {
		t.Errorf("batches %v and %d single requests, want %v and none", got, len(single), want)
	}
	e.allOK(l.ID)
	if out := log.String(); !strings.Contains(out, "batch timed out, split") || !strings.Contains(out, "batches_split=1") {
		t.Errorf("log:\n%s", out)
	}
}

// Down to one sentence: when the single sentence runs into the time limit
// too, the stage fails with the subscription wire's code, nothing written,
// nothing left pending.
func TestTranslateBatchSubTimeLimitDownToOneSentence(t *testing.T) {
	timeLimit := subTimeLimitErr()
	e := newEnv(t)
	l := e.sampleLecture()
	e.setTranslateBatch(l.ID, 4)
	fake := &scriptLLM{fn: func(context.Context, int, llmCall) (string, error) { return "", timeLimit }}
	d := e.deps(fake)
	d.Concurrency = 1
	r := e.run(e.stage(d, model.StageTranslate), l.ID)
	if jobErrorCode(r.job) != llm.CodeSubTimeLimit || r.job.Status != model.StatusFailed {
		t.Fatalf("err %v job %s %v", r.err, r.job.Status, r.job.Error)
	}
	batch, single := splitCalls(fake)
	var got [][]int
	for _, c := range batch {
		got = append(got, llmtest.TargetIdxs(c.User))
	}
	if want := [][]int{idxRange(0, 3), {0, 1}}; !slices.EqualFunc(got, want, slices.Equal) || len(single) != 1 || llmtest.TargetIdx(single[0].User) != 0 {
		t.Errorf("batches %v and %d single requests, want %v and sentence 0 once", got, len(single), want)
	}
	if r.stats.PendingSentences != 0 {
		t.Errorf("pending %d", r.stats.PendingSentences)
	}
	for _, s := range e.sentences(l.ID) {
		if s.ZhStatus != model.ZhNone {
			t.Errorf("sentence %d is %s", s.Idx, s.ZhStatus)
		}
	}
}
