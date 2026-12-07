// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"slices"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/model"
)

// oai-step4, second round of review R106: course-wide term extraction on a
// waiting provider, near reset times again and again, one signal registered
// twice, ResumeProvider within the minimum wait.

// subTermsEnv: material_extract is the CPU stage it is, material_terms
// (the glossary role) and glossary_review (the janitor role) are API stages
// of sub1; the course's review is pending and a lecture's prep is done.
func subTermsEnv(t *testing.T, optMut func(*Options)) (*subEnv, model.Lecture) {
	t.Helper()
	se := newSubEnvWith(t, optMut, func(se *subEnv) []Stage {
		return []Stage{instant(model.StageMaterialExtract, ResourceCPU), se.apiStage(model.StageMaterialTerms), se.apiStage(model.StageGlossaryReview)}
	})
	se.setRole(model.RoleOfStage(model.StageMaterialTerms), "sub1")
	if got := se.s.providerOf(nil, model.Job{Scope: model.ScopeMaterial, Stage: model.StageMaterialTerms}); got != "sub1" {
		t.Fatalf("material_terms' provider is %q", got)
	}
	return se, se.reviewOnSub()
}

func (se *subEnv) tjob(m model.Material) model.Job {
	return se.job(model.ScopeMaterial, m.ID, model.StageMaterialTerms)
}

// A course-wide material's term extraction that gets the signal fails: the
// provider is held, the review does not stay pending behind it, and the
// course's transcription goes on.
func TestSchedulerCourseWideTermsFailOnWaitSignal(t *testing.T) {
	se, l := subTermsEnv(t, nil)
	se.setOutcome(func(string, int32) error { return PlanLimit("sub1", time.Time{}, "", planErr("llm.test.plan_limit")) })
	m := se.material("coursewide.pdf")
	se.start()
	var tj model.Job
	se.waitFor("material_terms failed", 5*time.Second, func() bool {
		tj = se.tjob(m)
		return tj.Status == model.StatusFailed
	})
	if tj.Attempt != 0 || tj.Error == nil || !strings.Contains(*tj.Error, "llm.test.plan_limit") {
		t.Fatalf("material_terms %+v", tj)
	}
	if w := se.s.ProviderWaits()["sub1"]; w.Reason != model.WaitPlanLimit {
		t.Fatalf("provider not held: %+v", se.s.ProviderWaits())
	}
	// The review runs (and fails on the hold without sending) instead of
	// staying pending; asr is not held.
	se.waitReview("review not pending", func(j model.Job) bool { return j.Status == model.StatusFailed })
	se.asrNotHeld(l)
	time.Sleep(40 * time.Millisecond)
	if n := se.sends.Load(); n != 1 {
		t.Fatalf("%d requests", n)
	}
	if j := se.tjob(m); j.Status != model.StatusFailed {
		t.Fatalf("material_terms was put back: %+v", j)
	}
}

// One queued while the provider is held — even with a probe due — starts,
// gets the hold without sending anything and fails; it never is the probe.
func TestSchedulerQueuedTermsFailWhileHeld(t *testing.T) {
	clk := &gpuTestClock{t: time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)}
	se, l := subTermsEnv(t, func(o *Options) { o.Now = clk.Now })
	se.s.pool.holdProvider(PlanLimit("sub1", time.Time{}, "", planErr("llm.test.plan_limit")).(*ProviderWaitError))
	clk.Advance(PlanLimitProbeInterval + time.Minute)
	m := se.material("coursewide.pdf")
	se.start()
	se.waitFor("material_terms failed", 5*time.Second, func() bool { return se.tjob(m).Status == model.StatusFailed })
	se.waitReview("review failed", func(j model.Job) bool { return j.Status == model.StatusFailed })
	se.asrNotHeld(l)
	if n := se.sends.Load(); n != 0 {
		t.Fatalf("%d requests sent", n)
	}
	if r, trial := holdGate(se.s.pool, "sub1", clk.Now()); r != model.WaitPlanLimit || !trial {
		t.Fatalf("the probe was used: %q %v", r, trial)
	}
}

// A service that keeps answering "resets in 10 seconds" gets one trial per
// probe interval; a reset time that is really later is waited for again.
func TestPoolNearResetTimeAgainAndAgain(t *testing.T) {
	st, set := poolSettings(t)
	sub := insertSubProvider(t, st, set, "sub1", model.ProviderCodexCompat)
	clk := newFakeNow(time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC))
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: clk.Now})
	near := func() *ProviderWaitError {
		return PlanLimit(sub.ID, clk.Now().Add(10*time.Second), "", planErr("llm.test.plan_limit")).(*ProviderWaitError)
	}
	pool.holdProvider(near())
	if r, _ := holdGate(pool, sub.ID, clk.Now()); r != model.WaitPlanLimitUntil(clk.Now().Add(10*time.Second)) {
		t.Fatalf("first near reset time: %q", r)
	}
	var trials []time.Duration
	start := clk.Now()
	for s := 0; s <= 31*60; s++ {
		clk.Set(clk.Now().Add(time.Second))
		if _, trial := holdGate(pool, sub.ID, clk.Now()); trial && pool.takeTrial(sub.ID, "J", clk.Now()) {
			trials = append(trials, clk.Now().Sub(start))
			acquired(t, "trial", pool, jobCtx("J"), sub.ID)()
			pool.holdProvider(near())
			pool.trialEnded("J", false)
		}
	}
	if want := []time.Duration{time.Minute, 16 * time.Minute, 31 * time.Minute}; !slices.Equal(trials, want) {
		t.Fatalf("trial times %v, want %v", trials, want)
	}

	// After a passed reset time, a reset time that is really later is shown
	// and waited for.
	pool.resumeProvider(sub.ID)
	pool.holdProvider(near())
	clk.Set(clk.Now().Add(PlanLimitProbeInterval))
	if _, trial := holdGate(pool, sub.ID, clk.Now()); !trial || !pool.takeTrial(sub.ID, "K", clk.Now()) {
		t.Fatal("no trial after the reset time")
	}
	acquired(t, "trial", pool, jobCtx("K"), sub.ID)()
	later := clk.Now().Add(3 * time.Hour)
	pool.holdProvider(PlanLimit(sub.ID, later, "", planErr("llm.test.plan_limit")).(*ProviderWaitError))
	if r, _ := holdGate(pool, sub.ID, clk.Now()); r != model.WaitPlanLimitUntil(later) {
		t.Fatalf("a later reset time after the trial: %q", r)
	}
}

// A near time after a distant reset is a first near signal, so it remains
// visible. The probe interval applies only after a previous near reset.
func TestPoolNearResetAfterDistantResetKeepsTime(t *testing.T) {
	st, set := poolSettings(t)
	sub := insertSubProvider(t, st, set, "sub1", model.ProviderCodexCompat)
	clk := newFakeNow(time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC))
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: clk.Now})
	distant := clk.Now().Add(3 * time.Hour)
	pool.holdProvider(PlanLimit(sub.ID, distant, "", planErr("llm.test.plan_limit")).(*ProviderWaitError))
	clk.Set(distant)
	if _, trial := holdGate(pool, sub.ID, clk.Now()); !trial {
		t.Fatal("distant reset did not release one trial")
	}
	near := clk.Now().Add(5 * time.Minute)
	pool.holdProvider(PlanLimit(sub.ID, near, "", planErr("llm.test.plan_limit")).(*ProviderWaitError))
	if w := pool.ProviderWaits()[sub.ID]; !w.Until.Equal(near) || w.WaitingFor() != model.WaitPlanLimitUntil(near) {
		t.Fatalf("first near time after a distant reset was hidden: %+v", w)
	}
}

// The wire notes a signal and the run's end registers it again seconds
// later: nothing changes (the near reset keeps its initial probe interval).
func TestPoolSameSignalRegisteredTwice(t *testing.T) {
	st, set := poolSettings(t)
	sub := insertSubProvider(t, st, set, "sub1", model.ProviderCodexCompat)
	clk := newFakeNow(time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC))
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: clk.Now})
	start := clk.Now()
	until := start.Add(8 * time.Second)
	sig := PlanLimit(sub.ID, until, "", planErr("llm.test.plan_limit"))
	if !pool.NoteProviderWait(sig) {
		t.Fatal("not noted")
	}
	first := pool.ProviderWaits()[sub.ID]
	clk.Set(start.Add(4 * time.Second)) // the stage returns
	pool.holdProvider(sig.(*ProviderWaitError))
	if w := pool.ProviderWaits()[sub.ID]; w != first || w.WaitingFor() != model.WaitPlanLimitUntil(until) {
		t.Fatalf("changed: %+v, was %+v", w, first)
	}
	// The interval counts from the first registration.
	clk.Set(start.Add(PlanLimitProbeInterval))
	if r, trial := holdGate(pool, sub.ID, clk.Now()); r != model.WaitAPISlot || !trial {
		t.Fatalf("one interval after the signal: %q %v", r, trial)
	}

	// The same reason without a time, twice: the probe interval keeps its
	// start; after a probe went out the same answer is news and renews it.
	pool.holdProvider(PlanLimit(sub.ID, time.Time{}, "", planErr("llm.test.plan_limit")).(*ProviderWaitError))
	t0 := clk.Now()
	clk.Set(t0.Add(time.Minute))
	pool.holdProvider(PlanLimit(sub.ID, time.Time{}, "", planErr("llm.test.plan_limit")).(*ProviderWaitError))
	clk.Set(t0.Add(PlanLimitProbeInterval))
	if _, trial := holdGate(pool, sub.ID, clk.Now()); !trial {
		t.Fatal("the duplicate pushed the probe")
	}
	acquired(t, "probe", pool, jobCtx("P"), sub.ID)()
	pool.holdProvider(PlanLimit(sub.ID, time.Time{}, "", planErr("llm.test.plan_limit")).(*ProviderWaitError))
	pool.trialEnded("P", false)
	if _, trial := holdGate(pool, sub.ID, clk.Now()); trial {
		t.Fatal("the probe's answer did not start a new interval")
	}
}

// ResumeProvider within the minimum wait ends the wait at once, whatever
// its kind.
func TestResumeProviderWithinTheMinimum(t *testing.T) {
	clk := &gpuTestClock{t: time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)}
	se := newSubEnv(t, func(o *Options) { o.Now = clk.Now })
	for _, sig := range []error{
		PlanLimit("sub1", clk.Now().Add(20*time.Second), "", planErr("llm.test.plan_limit")),
		PlanLimit("sub1", time.Time{}, "", planErr("llm.test.plan_limit")),
		PlanLimit("sub1", time.Time{}, DetailOverage, planErr("llm.test.overage")),
		ProviderAuth("sub1", planErr("llm.test.sign_in_needed")),
	} {
		se.s.pool.holdProvider(sig.(*ProviderWaitError))
		clk.Advance(time.Second)
		se.s.ResumeProvider("sub1")
		if r, trial := holdGate(se.s.pool, "sub1", clk.Now()); r != model.WaitAPISlot || !trial {
			t.Fatalf("%v: after resume %q %v", sig, r, trial)
		}
		if w := se.s.ProviderWaits(); len(w) != 0 {
			t.Fatalf("still waiting %+v", w)
		}
	}
}
