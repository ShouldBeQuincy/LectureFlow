// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"fmt"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The same real scheduling and fake executable as billingGuardFixture. Each
// test installs its barriers before Start, at a boundary a stage can reach.
type reviewBillingStage struct {
	*billingGuardStage
	run func(context.Context, string) error
}

func (s *reviewBillingStage) Run(ctx context.Context, id string, _ func(float64)) error {
	return s.run(ctx, id)
}

func reviewReceive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(8 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

func reviewComplete(ctx context.Context, e *billingGuardFixture, user string) error {
	_, err := e.stage.client.Complete(ctx, model.RoleGlossary, "extract terms", user, false)
	return err
}

// Formatting a syllabus passes the HTTP request context to Complete, without
// a scheduler job. A cold account has only the one check across that request
// and the automatically dispatched jobs.
func TestG5ColdInteractiveAndScheduledShareTrial(t *testing.T) {
	e := newBillingGuardFixture(t)
	setRole(t, e.stage.client.set, model.RoleSyllabusFormat, e.provider, "sonnet", model.RoleParams{})
	e.fake.script("run", cliSuccessScript("paid", cliRateLimitAt(true, e.clock.Load()+3600), cliUsage))
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	writing, release := make(chan struct{}), make(chan struct{})
	ctx = WithFirstEventHook(ctx, func() {
		close(writing)
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	result := make(chan error, 1)
	go func() {
		_, err := e.stage.client.Complete(ctx, model.RoleSyllabusFormat, "format syllabus", "outline", false)
		result <- err
	}()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	reviewReceive(t, writing, "interactive syllabus stream")
	e.start(t)
	starts := e.runsAfterScan(t)
	unblock()
	if err := reviewReceive(t, result, "interactive answer"); err != nil {
		t.Fatal(err)
	}
	if starts != 1 {
		t.Fatalf("%d fake inferences before the interactive trial's billing result; want 1", starts)
	}
}

// A manual recheck is known to have reached inference: it emitted model
// text, then stalled, without any rate-limit event. A second request could
// charge again. The fake gives the second one an explicit paid answer.
func TestG5PartialRecheckCannotRetryOnIdle(t *testing.T) {
	e := newBillingGuardFixture(t)
	defer func(d time.Duration, n int) { MinIdleTimeout, settings.MinLLMIdleTimeoutS = d, n }(MinIdleTimeout, settings.MinLLMIdleTimeoutS)
	MinIdleTimeout, settings.MinLLMIdleTimeoutS = 0, 0
	one := 1
	general := e.stage.client.set.General()
	general.LLMIdleTimeoutS = &one
	if err := e.stage.client.set.SetGeneral(t.Context(), general); err != nil {
		t.Fatal(err)
	}
	e.stage.client.Backoff = []time.Duration{time.Millisecond}
	records := &fakeSubRecorder{}
	e.stage.client.SetSubscriptionRecorder(records)
	paid := cliRateLimitAt(true, e.clock.Load()+3600)
	e.fake.script("run-1", cliSuccessScript("first", paid, cliUsage))
	partial, _, _ := strings.Cut(cliSuccessScript("already generated", "", ""), `stdout {"type":"result"`)
	e.fake.script("run-2", partial+"sleep 5s\nexit 1\n")
	e.fake.script("run-3", cliSuccessScript("charged retry", paid, cliUsage))
	e.addCourse(t, "course-c")
	e.start(t)
	if err := reviewReceive(t, e.stage.returns, "initial paid answer"); err != nil || !AllowCLIOverageProbe(e.provider) {
		t.Fatalf("initial pause: %v", err)
	}
	e.scheduler.ResumeProvider(e.provider)
	err := reviewReceive(t, e.stage.returns, "result of the one permitted recheck")
	usage := records.all()
	if len(usage) < 2 || !usage[1].UsageMissing {
		t.Fatalf("partially generated recheck was not observed in the usage recorder: %+v", usage)
	}
	if n := e.runsAfterScanUpTo(t, 3); n != 2 {
		t.Fatalf("%d fake inferences for the initial paid answer and one manual recheck; want 2 (recheck error %v, usage records %d)", n, err, len(usage))
	}
	if why := e.scheduler.ProviderWaits()[e.provider].WaitingFor(); why != model.WaitPlanLimitOverage {
		t.Fatalf("after partial output without a billing verdict the queue waits for %q, want %q", why, model.WaitPlanLimitOverage)
	}
}

// The pool can select a queued job as its trial while a still-running stage
// is about to make another request. Force that older stage to reach Acquire
// first and then let the selected trial start its request.
type reviewAtAcquire struct {
	*sched.Pool
	seen func()
}

type reviewOldRequest struct{}

func (p *reviewAtAcquire) Acquire(ctx context.Context, id string) (func(), error) {
	if ctx.Value(reviewOldRequest{}) != nil {
		p.seen()
	}
	return p.Pool.Acquire(ctx, id)
}

func TestG5RecheckCannotWaitOnDifferentTrialOwners(t *testing.T) {
	e := newBillingGuardFixture(t)
	e.fake.script("run-1", cliSuccessScript("initial", cliRateLimitAt(true, e.clock.Load()+3600), cliUsage))
	e.fake.script("run", cliSuccessScript("free", cliRateLimitAt(false, e.clock.Load()+3600), cliUsage))
	oldAtPool := make(chan struct{})
	pool := e.scheduler.Pool()
	e.stage.client.pool = &reviewAtAcquire{pool, sync.OnceFunc(func() { close(oldAtPool) })}
	oldPaid := make(chan string, 1)
	continueOld, continueNew, newSelected := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var entered atomic.Int32
	e.scheduler.Register(&reviewBillingStage{e.stage, func(ctx context.Context, id string) error {
		switch entered.Add(1) {
		case 1:
			if err := reviewComplete(ctx, e, id); err != nil {
				return err
			}
			j, _ := sched.JobFrom(ctx)
			oldPaid <- j.ID
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-continueOld:
			}
			ctx = context.WithValue(ctx, reviewOldRequest{}, true)
		case 2:
			close(newSelected)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-continueNew:
			}
		}
		return reviewComplete(ctx, e, id)
	}})
	e.start(t)
	oldID := reviewReceive(t, oldPaid, "the older job's first answer")
	if !AllowCLIOverageProbe(e.provider) {
		t.Fatal("missing initial pause")
	}
	e.scheduler.ResumeProvider(e.provider)
	reviewReceive(t, newSelected, "scheduler to select the new job as its trial")
	close(continueOld)
	select {
	case <-oldAtPool:
	case <-time.After(350 * time.Millisecond): // also allow a wire that waits for the scheduler before Acquire
	}
	close(continueNew)
	if !e.fake.waitRuns(2, 2*time.Second) {
		in, _, _ := pool.ProviderStatus(e.provider)
		why, _ := pool.ProviderBlocked(oldID)
		t.Fatalf("no fake recheck started: running jobs %d, slots in use %d, old job waits for %q", len(e.scheduler.RunningJobs()), in, why)
	}
}

// The rate report was already parsed when the old job reached RequestEnd.
// Its caller is descheduled there until a newer paid hold was set and a
// subsequent explicit free report cleared it. This keeps one pool slot busy.
type reviewLateEnd struct {
	sched.StatsRecorder
	ctx     context.Context
	arrived chan struct{}
	release chan struct{}
}

func (s *reviewLateEnd) ReportRequest(ev sched.RequestEvent) {
	s.StatsRecorder.ReportRequest(ev)
	if ev.Phase == sched.RequestEnd {
		close(s.arrived)
		select {
		case <-s.release:
		case <-s.ctx.Done():
		}
	}
}

func TestG5OldPaidReplyAfterClearCannotStartAnotherPause(t *testing.T) {
	e := newBillingGuardFixture(t)
	reset := e.clock.Load() + 10
	e.fake.script("run", cliSuccessScript("warm", cliRateLimitAt(false, reset), cliUsage))
	e.fake.script("run-3", cliSuccessScript("old paid", cliRateLimitAt(true, reset+3600), cliUsage))
	e.fake.script("run-4", cliSuccessScript("paid", cliRateLimitAt(true, reset), cliUsage))
	e.fake.script("run-5", cliSuccessScript("free", cliRateLimitAt(false, reset+7200), cliUsage))
	e.start(t)
	for i := 0; i < 2; i++ {
		if err := reviewReceive(t, e.stage.returns, "initial free scheduled answer"); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	end := &reviewLateEnd{ctx: ctx, arrived: make(chan struct{}), release: make(chan struct{})}
	old := make(chan error, 1)
	go func() { old <- reviewComplete(sched.WithStatsSink(ctx, end), e, "old") }()
	unblock := sync.OnceFunc(func() { close(end.release) })
	defer unblock()
	reviewReceive(t, end.arrived, "old paid result to be parsed")
	e.addCourse(t, "course-c")
	e.scheduler.Kick()
	if err := reviewReceive(t, e.stage.returns, "newer paid job"); err != nil || !CLIOveragePaused(e.provider) {
		t.Fatalf("new paid result failed to pause: %v", err)
	}
	e.addCourse(t, "course-d")
	e.clock.Store(reset + 1) // before expiry of the same login's 60-second observation
	e.scheduler.ResumeProvider(e.provider)
	if err := reviewReceive(t, e.stage.returns, "scheduled manual recheck"); err != nil || CLIOveragePaused(e.provider) {
		t.Fatalf("explicit free result failed to lift the pause: %v", err)
	}
	unblock()
	if err := reviewReceive(t, old, "old answer"); err != nil {
		t.Fatal(err)
	}
	if CLIOveragePaused(e.provider) {
		t.Fatalf("old parsed result paused the provider again; scheduler waiting_for=%q", e.scheduler.ProviderWaits()[e.provider].WaitingFor())
	}
}

// The wire registers the paid plan rejection before its stage returns. If
// recheck succeeds while that stage drains its work, its eventual return
// must only requeue the job, without re-registering the obsolete hold.
func TestG5LateStageFinishCannotReinstateClearedHold(t *testing.T) {
	e := newBillingGuardFixture(t)
	reset := e.clock.Load() + 3600
	rejected := fmt.Sprintf(`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","rateLimitType":"five_hour","resetsAt":%d,"isUsingOverage":true}}`, reset)
	e.fake.script("run-1", cliWithRateLimit(t, "plan-session-limit.txt", rejected))
	e.fake.script("run", cliSuccessScript("free", cliRateLimitAt(false, reset), cliUsage))
	paid, free := make(chan error, 1), make(chan error, 1)
	drain := make(chan struct{})
	var n atomic.Int32
	e.scheduler.Register(&reviewBillingStage{e.stage, func(ctx context.Context, id string) error {
		i := n.Add(1)
		err := reviewComplete(ctx, e, id)
		switch i {
		case 1:
			paid <- err
			select {
			case <-drain:
			case <-ctx.Done():
				return ctx.Err()
			}
		case 2:
			free <- err
		}
		return err
	}})
	e.start(t)
	wait, ok := sched.AsProviderWait(reviewReceive(t, paid, "paid rejection"))
	if !ok || wait.Detail != sched.DetailOverage || !AllowCLIOverageProbe(e.provider) {
		t.Fatal("the wire did not register the initial paid rejection")
	}
	e.scheduler.ResumeProvider(e.provider)
	if err := reviewReceive(t, free, "newer recheck"); err != nil || CLIOveragePaused(e.provider) {
		t.Fatalf("recheck did not clear billing: %v", err)
	}
	close(drain)
	if !e.fake.waitRuns(3, 2*time.Second) {
		t.Fatalf("old job cannot retry after the free verdict: fake starts %d, wire paused %v, scheduler waiting_for=%q", len(e.fake.runs()), CLIOveragePaused(e.provider), e.scheduler.ProviderWaits()[e.provider].WaitingFor())
	}
}
