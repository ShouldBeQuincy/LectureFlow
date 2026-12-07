// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"fmt"
	"testing"
	"time"

	"lectureflow/internal/model"
)

// Review of batch a1 (A08): whatever reset time the service gave, the hold
// neither ends nor lets a trial start before it.
func TestNearResetNeverTriesBeforeTheGivenTime(t *testing.T) {
	offsets := []time.Duration{6 * time.Second, 20 * time.Second, 59 * time.Second, 61 * time.Second, 90 * time.Second,
		5 * time.Minute, 14*time.Minute + 59*time.Second, 15 * time.Minute, 15*time.Minute + time.Second, 3 * time.Hour}
	for _, typ := range []string{model.ProviderChatGPTPlan, model.ProviderCodexCompat, model.ProviderClaudeCLI} {
		for _, d := range offsets {
			t.Run(fmt.Sprintf("%s/%s", typ, d), func(t *testing.T) {
				st, set := poolSettings(t)
				sub := insertSubProvider(t, st, set, "p1", typ)
				clk := newFakeNow(time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC))
				pool := NewPoolWithSettings(st, set, PoolOptions{Now: clk.Now})
				start := clk.Now()
				reset := start.Add(d)
				pool.holdProvider(PlanLimit(sub.ID, reset, "", planErr("llm.test.plan_limit")).(*ProviderWaitError))
				tried := false
				for s := time.Duration(0); s <= d+20*time.Minute; s += time.Second {
					now := start.Add(s)
					clk.Set(now)
					r, trial := holdGate(pool, sub.ID, now)
					if trial || r == "" {
						if now.Before(reset) {
							t.Fatalf("released or tried at +%s, before the given reset +%s (reason %q)", s, d, r)
						}
						tried = true
					}
				}
				if !tried {
					t.Fatal("no trial within 20 minutes after the reset time")
				}
			})
		}
	}
}

// Review of batch a1 (A08): a service that answers "resets in 10 seconds"
// every time gets at most one trial request per PlanLimitProbeInterval, and
// none before the reset time of its latest answer.
func TestNearResetEveryTimeOneTrialPerInterval(t *testing.T) {
	st, set := poolSettings(t)
	sub := insertSubProvider(t, st, set, "p1", model.ProviderCodexCompat)
	clk := newFakeNow(time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC))
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: clk.Now})
	start := clk.Now()
	latest := start.Add(10 * time.Second)
	pool.holdProvider(PlanLimit(sub.ID, latest, "", planErr("llm.test.plan_limit")).(*ProviderWaitError))
	var trials []time.Duration
	for s := 1; s <= 2*3600; s++ {
		now := start.Add(time.Duration(s) * time.Second)
		clk.Set(now)
		if _, trial := holdGate(pool, sub.ID, now); trial && pool.takeTrial(sub.ID, "J", now) {
			if now.Before(latest) {
				t.Fatalf("trial at +%ds, before the latest reset time +%s", s, latest.Sub(start))
			}
			trials = append(trials, now.Sub(start))
			acquired(t, "trial", pool, jobCtx("J"), sub.ID)()
			latest = now.Add(10 * time.Second)
			pool.holdProvider(PlanLimit(sub.ID, latest, "", planErr("llm.test.plan_limit")).(*ProviderWaitError))
			pool.trialEnded("J", false)
		}
	}
	if len(trials) == 0 {
		t.Fatal("no trial in two hours")
	}
	for i := 1; i < len(trials); i++ {
		if trials[i]-trials[i-1] < PlanLimitProbeInterval {
			t.Fatalf("two trials %s apart: %v", trials[i]-trials[i-1], trials)
		}
	}
}

// Review of batch a1 (A08): a paid-overage pause keeps the reset time the
// service gave, even one nearer than PlanLimitProbeInterval (the Claude Code
// card shows it).
func TestOveragePauseKeepsNearResetTime(t *testing.T) {
	st, set := poolSettings(t)
	sub := insertSubProvider(t, st, set, "cli1", model.ProviderClaudeCLI)
	clk := newFakeNow(time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC))
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: clk.Now})
	reset := clk.Now().Add(10 * time.Minute)
	pool.holdProvider(PlanLimit(sub.ID, reset, DetailOverage, planErr("llm.cli.plan_limit")).(*ProviderWaitError))
	if w := pool.ProviderWaits()[sub.ID]; !w.Until.Equal(reset) || w.WaitingFor() != model.WaitPlanLimitOverage {
		t.Fatalf("overage pause: until=%v waiting_for=%q", w.Until, w.WaitingFor())
	}
}

// Review of batch a1 (A08): a reset time exactly PlanLimitProbeInterval
// away is kept as a reset time.
func TestResetTimeOneIntervalAwayIsKept(t *testing.T) {
	st, set := poolSettings(t)
	sub := insertSubProvider(t, st, set, "p1", model.ProviderCodexCompat)
	clk := newFakeNow(time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC))
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: clk.Now})
	reset := clk.Now().Add(PlanLimitProbeInterval)
	pool.holdProvider(PlanLimit(sub.ID, reset, "", planErr("llm.test.plan_limit")).(*ProviderWaitError))
	if w := pool.ProviderWaits()[sub.ID]; !w.Until.Equal(reset) || w.WaitingFor() != model.WaitPlanLimitUntil(reset) {
		t.Fatalf("until=%v waiting_for=%q", w.Until, w.WaitingFor())
	}
}
