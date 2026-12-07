// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

type resumeOrderStage struct {
	*billingGuardStage
	run func(context.Context, string) error
}

func (s *resumeOrderStage) Run(ctx context.Context, id string, _ func(float64)) error {
	return s.run(ctx, id)
}

func resumeOrderReceive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(8 * time.Second):
		t.Fatal("stage did not reach its checkpoint")
		var zero T
		return zero
	}
}

func resumeOrderWait(ctx context.Context, gate <-chan struct{}) error {
	select {
	case <-gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// One job is still processing its first answer when a second job pauses the
// provider. After recheck the scheduler nominates a third job as the trial.
// The first job comes back for a second inference before the nominee sends.
func TestCLIRecheckDoesNotSplitTrialAcrossJobs(t *testing.T) {
	e := newBillingGuardFixture(t)
	reset := e.clock.Load() + 3600
	e.fake.script("run-1", cliSuccessScript("free", cliRateLimitAt(false, reset), cliUsage))
	e.fake.script("run-2", cliSuccessScript("paid", cliRateLimitAt(true, reset), cliUsage))
	e.fake.script("run", cliSuccessScript("free again", cliRateLimitAt(false, reset), cliUsage))
	worker := make(chan string, 1)
	paid := make(chan error, 1)
	nominated := make(chan struct{}, 1)
	continueWorker, continueNominee := make(chan struct{}), make(chan struct{})
	nomineeResult := make(chan error, 1)
	complete := func(ctx context.Context, id string) error {
		_, err := e.stage.client.Complete(ctx, model.RoleGlossary, "terms", id, false)
		return err
	}
	var arrivals atomic.Int32
	e.scheduler.Register(&resumeOrderStage{e.stage, func(ctx context.Context, id string) error {
		switch arrivals.Add(1) {
		case 1:
			if err := complete(ctx, id); err != nil {
				return err
			}
			job, _ := sched.JobFrom(ctx)
			worker <- job.ID
			if err := resumeOrderWait(ctx, continueWorker); err != nil {
				return err
			}
			return complete(ctx, id)
		case 2:
			err := complete(ctx, id)
			paid <- err
			return err
		case 3:
			nominated <- struct{}{}
			if err := resumeOrderWait(ctx, continueNominee); err != nil {
				return err
			}
			bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			err := complete(bounded, id)
			nomineeResult <- err
			return err
		default:
			return complete(ctx, id)
		}
	}})
	e.start(t)
	workerID := resumeOrderReceive(t, worker)
	if err := resumeOrderReceive(t, paid); err != nil {
		t.Fatal(err)
	}
	billingGuardWait(t, "paid job to finish", func() bool { return len(e.scheduler.RunningJobs()) == 1 })
	e.addCourse(t, "course-c")
	if !AllowCLIOverageProbe(e.provider) {
		t.Fatal("missing paid-overage pause before recheck")
	}
	e.scheduler.ResumeProvider(e.provider)
	resumeOrderReceive(t, nominated)
	close(continueWorker)
	billingGuardWait(t, "existing job's next request", func() bool {
		_, blocked := e.scheduler.Pool().ProviderBlocked(workerID)
		return blocked || len(e.fake.runs()) > 2
	})
	close(continueNominee)
	if err := resumeOrderReceive(t, nomineeResult); err != nil {
		t.Fatalf("nominated job could not run after recheck: %v; fake inference starts = %d", err, len(e.fake.runs()))
	}
}

// The first stage holds its already-classified rejection while it finishes
// its own work. The user can see and recheck the pool hold in that interval.
// The next job's explicit no-overage answer should settle that hold once.
func TestCLIFinishingOldRejectionDoesNotReinstateClearedPause(t *testing.T) {
	e := newBillingGuardFixture(t)
	reset := e.clock.Load() + 3600
	rate := fmt.Sprintf(`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","rateLimitType":"five_hour","resetsAt":%d,"isUsingOverage":true}}`, reset)
	e.fake.script("run-1", cliWithRateLimit(t, "plan-session-limit.txt", rate))
	e.fake.script("run", cliSuccessScript("free again", cliRateLimitAt(false, reset), cliUsage))
	first, second := make(chan error, 1), make(chan error, 1)
	finishFirst := make(chan struct{})
	var arrivals atomic.Int32
	e.scheduler.Register(&resumeOrderStage{e.stage, func(ctx context.Context, id string) error {
		n := arrivals.Add(1)
		_, err := e.stage.client.Complete(ctx, model.RoleGlossary, "terms", id, false)
		switch n {
		case 1:
			first <- err
			if waitErr := resumeOrderWait(ctx, finishFirst); waitErr != nil {
				return waitErr
			}
		case 2:
			second <- err
		}
		return err
	}})
	e.start(t)
	if err := resumeOrderReceive(t, first); !isCode(err, CodeCLIPlanLimit) {
		t.Fatalf("first job did not report a plan limit: %v", err)
	}
	if e.scheduler.ProviderWaits()[e.provider].Detail != sched.DetailOverage || !AllowCLIOverageProbe(e.provider) {
		t.Fatal("missing paid-overage pause before recheck")
	}
	e.scheduler.ResumeProvider(e.provider)
	if err := resumeOrderReceive(t, second); err != nil {
		t.Fatal(err)
	}
	if _, held := e.scheduler.ProviderWaits()[e.provider]; held || CLIOveragePaused(e.provider) {
		t.Fatal("the new no-overage answer did not clear the pause")
	}
	close(finishFirst)
	billingGuardWait(t, "old job to requeue", func() bool {
		_, held := e.scheduler.ProviderWaits()[e.provider]
		return held || len(e.fake.runs()) >= 3
	})
	if w, held := e.scheduler.ProviderWaits()[e.provider]; held {
		t.Fatalf("old job reinstated %q after the new trial cleared it; CLI wire paused = %v, fake inference starts = %d", w.WaitingFor(), CLIOveragePaused(e.provider), len(e.fake.runs()))
	}
}
