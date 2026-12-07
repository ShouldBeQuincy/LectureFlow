// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"fmt"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/state"
)

// The billing disposition of completeCLI (ccli-step4): the scheduler's
// protected trial of a CLI provider lets a second request run only after
// the wire's sched.RequestBillingClear for the trial's own attempt; a
// plan-limit rejection that also reported paid overage is the overage wait;
// a confirmed pause is never ended or renewed by the answer of a request
// that was sent before it began.

// addCourse adds one more ready glossary_seed job (one more course) before
// the scheduler starts.
func (e *billingGuardFixture) addCourse(t *testing.T, id string) {
	t.Helper()
	ctx := context.Background()
	if err := e.st.CreateCourse(ctx, model.Course{ID: id, Name: id}); err != nil {
		t.Fatal(err)
	}
	if err := state.ResetGlossarySeed(ctx, e.st, id); err != nil {
		t.Fatal(err)
	}
}

// runsInFlight waits for a whole scheduler pass after the checkpoint and for
// up to want fake inference starts, and returns how many there were.
func (e *billingGuardFixture) runsAfterScanUpTo(t *testing.T, want int) int {
	t.Helper()
	start := e.scans.Load()
	e.scheduler.Kick()
	billingGuardWait(t, "a complete scheduler pass", func() bool { return e.scans.Load() >= start+2 })
	e.fake.waitRuns(want, 2*time.Second)
	return len(e.fake.runs())
}

// The first request's ordinary success reported no rate limit event at all
// (nothing about paid overage, and no pause existed): its billing is
// settled, and the provider's two slots are both used from then on — the
// remaining jobs do not go one at a time for ever.
func TestCLIBillingGuardSuccessWithoutBillingEventClears(t *testing.T) {
	e := newBillingGuardFixture(t)
	e.addCourse(t, "course-c")
	e.fake.script("run-1", cliSuccessScript("first", "", cliUsage))
	e.start(t)
	select {
	case err := <-e.stage.returns:
		if err != nil {
			t.Fatalf("first request: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("first fake inference did not return")
	}
	if runs := e.runsAfterScanUpTo(t, 3); runs != 3 {
		t.Fatalf("after an ordinary first success: fake inference starts = %d, want 3 (both slots in use)", runs)
	}
}

// After the first answer reported paid overage, the hold stays without the
// user, however many scheduler passes run and past its reset time.
func TestCLIBillingGuardConfirmedPauseStaysPastReset(t *testing.T) {
	e := newBillingGuardFixture(t)
	reset := e.clock.Load() + 3600
	e.fake.script("run-1", cliSuccessScript("paid", cliRateLimitAt(true, reset), cliUsage))
	e.start(t)
	select {
	case err := <-e.stage.returns:
		if err != nil {
			t.Fatalf("the answer that reported overage is returned: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("first fake inference did not return")
	}
	if runs := e.runsAfterScan(t); runs != 1 {
		t.Fatalf("paused: fake inference starts = %d, want 1", runs)
	}
	e.clock.Store(reset + 1)
	if runs := e.runsAfterScan(t); runs != 1 {
		t.Fatalf("past the reset, without user action: fake inference starts = %d, want 1", runs)
	}
	if !CLIOveragePaused(e.provider) {
		t.Fatal("the pause for paid overage ended by itself")
	}
}

// A plan-limit rejection whose rate limit event also says paid overage is in
// use is, for completeCLI itself, the overage wait with its reset time
// (reason overage), and the provider is paused.
func TestCLIPlanLimitRejectionWithOverageInUse(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	reset := time.Now().Add(time.Hour).Truncate(time.Second)
	rate := fmt.Sprintf(`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","rateLimitType":"five_hour","resetsAt":%d,"overageStatus":"allowed","isUsingOverage":true}}`, reset.Unix())
	f.script("run-1", cliWithRateLimit(t, "plan-session-limit.txt", rate))
	_, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
	mustCode(t, err, CodeCLIPlanLimit, true, "reason", cliReasonOverage)
	mustWait(t, err, tc.p.ID, model.WaitPlanLimit, reset, sched.DetailOverage)
	if !CLIOveragePaused(tc.p.ID) {
		t.Fatal("not paused")
	}
	n := len(f.runs())
	_, err = tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
	mustWait(t, err, tc.p.ID, model.WaitPlanLimit, reset, sched.DetailOverage)
	if len(f.runs()) != n {
		t.Fatalf("the CLI was run while paused: %v", f.kinds()[n:])
	}
}

// Two requests were in flight when a third one's answer reported paid
// overage: their late answers — one still drawing on overage with a later
// reset, one without overage — neither renew nor end the confirmed pause.
func TestCLIOverageLateAnswersKeepThePause(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	tc.c.Backoff = nil
	now := time.Now()
	r1 := now.Add(time.Hour).Truncate(time.Second)
	r2 := now.Add(5 * time.Hour).Truncate(time.Second)
	f.script("run-1", "sleep 1500ms\n"+cliSuccessScript("late paid", cliRateLimitAt(true, r2.Unix()), cliUsage))
	f.script("run-2", "sleep 2500ms\n"+cliSuccessScript("late free", cliRateLimitAt(false, r2.Unix()), cliUsage))
	f.script("run-3", cliSuccessScript("paid", cliRateLimitAt(true, r1.Unix()), cliUsage))
	ctx, cancel := context.WithTimeout(tc.ctx("sonnet", "high"), 20*time.Second)
	defer cancel()
	complete := func() error {
		_, err := tc.c.Complete(ctx, model.RoleTranslate, "s", "u", false)
		return err
	}
	late := make(chan error, 2)
	for i := 1; i <= 2; i++ {
		go func() { late <- complete() }()
		if !f.waitRuns(i, 10*time.Second) {
			t.Fatalf("request %d did not start", i)
		}
	}
	if err := complete(); err != nil {
		t.Fatal(err)
	}
	if !CLIOveragePaused(tc.p.ID) {
		t.Fatal("not paused")
	}
	for i := 0; i < 2; i++ {
		select {
		case err := <-late:
			if err != nil {
				t.Fatalf("a request sent before the pause: %v", err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if !CLIOveragePaused(tc.p.ID) {
		t.Fatal("the answer of a request sent before the pause ended it")
	}
	n := len(f.runs())
	err := complete()
	mustWait(t, err, tc.p.ID, model.WaitPlanLimit, r1, sched.DetailOverage)
	if len(f.runs()) != n {
		t.Fatalf("the CLI was run while paused: %v", f.kinds()[n:])
	}
}
