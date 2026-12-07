// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package stages

// Review P2-SIWC, phase 3 (round 4 of the fix): the real glossary_review
// stage under the real scheduler, with a fake janitor client that returns
// exactly what the Responses wire returns in two cases the round-4 tests do
// not cover:
//
//   - nobody is signed in after the login change: the wire has told the
//     pool a provider_auth hold and returns that wait marked as already
//     noted (wire_responses.go changedSIWC, no current sign-in). The original
//     rule for this stage stands: the D2 fallback, then the job fails (it
//     is one of failsOnProviderWait); it is not requeued to wait;
//   - an ordinary marked wait (the API pool's refusal of a held provider)
//     whose hold has ended by the time the run ends (A08: a near reset time
//     expires; or the user resumes the provider). The stage does not see a
//     login change there, so it applies D2 — and the scheduler's new requeue
//     condition (scheduler.go finish: marked and no hold now) then puts the
//     job back instead of failing it. D2 followed by a silent requeue is
//     neither the original rule (D2 and a visible failure) nor the login
//     change rule (requeue without D2).

import (
	"context"
	"errors"
	"testing"
	"time"

	"lectureflow/internal/glossary"
	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// p2sJanitor answers the first call with first() and the later ones with
// an empty action list.
type p2sJanitor struct {
	first func() error
	calls int
}

func (j *p2sJanitor) Complete(context.Context, string, string, string, bool) (llm.Result, error) {
	j.calls++
	if j.calls == 1 {
		return llm.Result{}, j.first()
	}
	return llm.Result{Text: `{"actions":[]}`}, nil
}

// p2sReviewRun starts the real scheduler with the real glossary_review
// stage and waits until the review is done or failed (or still waits after
// the deadline).
func p2sReviewRun(t *testing.T, e *env, j *p2sJanitor, bind func(*sched.Scheduler)) (model.Job, *sched.Scheduler) {
	t.Helper()
	d := e.janitorDeps()
	d.LLM = j
	e.term2("public", "公钥", model.SourceMaterial, nil)
	e.enqueueReview()
	review := e.stage(d, model.StageGlossaryReview)
	s, err := sched.New(sched.Options{Store: e.st, Config: e.cfg, Settings: d.Settings,
		Stages: map[string]sched.Stage{review.Name(): review}, ScanInterval: 10 * time.Millisecond})
	e.must(err)
	if bind != nil {
		bind(s)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	t.Cleanup(cancel)
	e.must(s.Start(ctx))
	t.Cleanup(s.Stop)
	s.Kick()
	deadline := time.After(5 * time.Second)
	for {
		job := e.job(model.ScopeCourse, e.course.ID, model.StageGlossaryReview)
		if job.Status == model.StatusDone || job.Status == model.StatusFailed {
			time.Sleep(100 * time.Millisecond) // many scans: a failed job must stay failed
			return e.job(model.ScopeCourse, e.course.ID, model.StageGlossaryReview), s
		}
		select {
		case <-deadline:
			return job, s
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestP2SIWCReviewNobodySignedInKeepsOriginalRule(t *testing.T) {
	e := newEnv(t)
	var pool *sched.Pool
	j := &p2sJanitor{first: func() error {
		w := sched.ProviderAuth("deepseek", errors.New("p2s: sign in again"))
		pool.NoteProviderWait(w) // what changedSIWC does with no current sign-in
		return sched.ProviderWaitAlreadyNoted(w)
	}}
	job, s := p2sReviewRun(t, e, j, func(s *sched.Scheduler) { pool = s.Pool() })
	rep, repErr := glossary.LastRun(e.ctx, e.st, e.course.ID)
	t.Logf("review: %s attempt %d, janitor calls %d, holds %v, fallback report: %t (err %v)",
		job.Status, job.Attempt, j.calls, s.ProviderWaits(), repErr == nil && rep.Fallback, repErr)
	if job.Status != model.StatusFailed || j.calls != 1 {
		t.Errorf("DEFECT P2-SIWC(r4 nobody): with nobody signed in the review must fail as before (failsOnProviderWait), not be requeued or wait: %s, %d calls", job.Status, j.calls)
	}
	if repErr != nil || !rep.Fallback {
		t.Errorf("DEFECT P2-SIWC(r4 nobody): with nobody signed in the review must still apply the D2 fallback before failing")
	}
	if w := s.ProviderWaits()["deepseek"]; w.Reason != model.WaitProviderAuth {
		t.Errorf("the provider no longer waits for a sign-in: %+v", s.ProviderWaits())
	}
}

func TestP2SIWCReviewEndedHoldNoSilentFallbackThenRequeue(t *testing.T) {
	e := newEnv(t)
	j := &p2sJanitor{first: func() error {
		// The API pool's refusal of a provider held for a near reset time:
		// marked as already noted. Its hold has ended by the run's end (no
		// hold is registered here at all).
		return sched.ProviderWaitAlreadyNoted(sched.PlanLimit("deepseek", time.Now().Add(30*time.Second), "", errors.New("p2s: plan used up")))
	}}
	job, s := p2sReviewRun(t, e, j, nil)
	rep, repErr := glossary.LastRun(e.ctx, e.st, e.course.ID)
	fallback := repErr == nil && rep.Fallback
	latest, latestErr := glossary.LatestReport(e.ctx, e.st, e.course.ID)
	t.Logf("review: %s attempt %d, janitor calls %d, holds %v, last run fallback %t (err %v), latest report fallback %t (err %v)",
		job.Status, job.Attempt, j.calls, s.ProviderWaits(), fallback, repErr, latestErr == nil && latest.Fallback, latestErr)
	ranD2 := j.calls >= 1 && (fallback || latestErr == nil && latest.Fallback)
	if ranD2 && job.Status != model.StatusFailed {
		t.Errorf("DEFECT P2-SIWC(r4 A08 race): the review applied the D2 fallback and was then requeued silently (%s, %d janitor calls) instead of failing as the original rule has it", job.Status, j.calls)
	}
}
