// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

// oai-step4, after review R106: reset times that are not in the future,
// requests that waited for a slot, stages that fail on a wait signal, the
// signal noted at once.

// A reset time that is already past, or due within the margin, counts as
// none: one probe per interval, not a request per scan.
func TestSchedulerStaleResetTimeProbes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		until func(now time.Time) time.Time
	}{
		{"past", func(now time.Time) time.Time { return now.Add(-time.Minute) }},
		{"now", func(now time.Time) time.Time { return now }},
		{"in a second", func(now time.Time) time.Time { return now.Add(time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &gpuTestClock{t: time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)}
			se := newSubEnv(t, func(o *Options) { o.Now = clk.Now })
			se.setOutcome(func(string, int32) error {
				return PlanLimit("sub1", tc.until(clk.Now()), "", planErr("llm.test.plan_limit"))
			})
			m := se.material("a.pdf")
			se.start()
			se.waitReason(m, model.WaitPlanLimit) // no time shown: there is none worth showing
			time.Sleep(150 * time.Millisecond)    // dozens of scans
			if n := se.sends.Load(); n != 1 {
				t.Fatalf("%d requests in one probe interval, want 1", n)
			}
			if w := se.s.ProviderWaits()["sub1"]; !w.Until.IsZero() {
				t.Fatalf("a stale reset time is shown: %+v", w)
			}
			clk.Advance(PlanLimitProbeInterval)
			se.waitFor("the probe", 5*time.Second, func() bool { return se.sends.Load() == 2 })
			se.waitReason(m, model.WaitPlanLimit)
			time.Sleep(50 * time.Millisecond)
			if n := se.sends.Load(); n != 2 {
				t.Fatalf("%d requests after one probe", n)
			}
		})
	}
}

// A reset time earlier than the minimum remains visible but cannot end the hold early.
func TestPoolProviderWaitMinimum(t *testing.T) {
	st, set := poolSettings(t)
	sub := insertSubProvider(t, st, set, "sub1", model.ProviderChatGPTPlan)
	clk := newFakeNow(time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC))
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: clk.Now})
	start := clk.Now()
	until := start.Add(20 * time.Second)
	pool.holdProvider(PlanLimit(sub.ID, until, "", planErr("llm.test.plan_limit")).(*ProviderWaitError))
	want := model.WaitPlanLimitUntil(until)
	if w := pool.ProviderWaits()[sub.ID]; !w.Until.Equal(until) || w.WaitingFor() != want {
		t.Fatalf("first reset time hidden: %+v", w)
	}
	clk.Set(until)
	if r, trial := holdGate(pool, sub.ID, clk.Now()); r != want || trial {
		t.Fatalf("at the reset time, before the minimum: %q %v", r, trial)
	}
	clk.Set(start.Add(ProviderWaitMinimum - time.Second))
	if r, _ := holdGate(pool, sub.ID, clk.Now()); r != want {
		t.Fatalf("before the minimum: %q", r)
	}
	clk.Set(start.Add(ProviderWaitMinimum))
	if r, trial := holdGate(pool, sub.ID, clk.Now()); r != model.WaitAPISlot || !trial {
		t.Fatalf("at the minimum: %q %v", r, trial)
	}

	// A reset time with a monotonic reading is stored without it.
	rp := NewPoolWithSettings(st, set, PoolOptions{})
	mono := time.Now().Add(2 * time.Hour)
	rp.holdProvider(PlanLimit(sub.ID, mono, "", planErr("llm.test.plan_limit")).(*ProviderWaitError))
	if got := rp.ProviderWaits()[sub.ID].Until; strings.Contains(got.String(), "m=") || !got.Equal(mono) {
		t.Fatalf("Until %v", got)
	}
}

// A request that waited for a concurrency slot when the hold began is not
// sent: it gets the hold, and the slot goes back.
func TestPoolSlotWaiterGetsTheHold(t *testing.T) {
	st, set := poolSettings(t)
	p := model.Provider{ID: "sub1", Name: "Plan", Type: model.ProviderChatGPTPlan, MaxConcurrency: 1, RPM: 0, BalanceAPI: model.BalanceNone}
	if err := st.InsertProvider(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if err := set.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	rel := acquired(t, "trial", pool, jobCtx("J1"), "sub1")
	pool.trialEvent("J1", RequestEvent{Phase: RequestEnd, ProviderID: "sub1", Outcome: model.LLMOutcomeOK})
	rel()

	rel1 := acquired(t, "J1", pool, jobCtx("J1"), "sub1")
	rel2, errc := acquireAsync(pool, jobCtx("J2"), "sub1")
	expectBlocked(t, "J2 waits for the slot", rel2, errc)
	pool.holdProvider(PlanLimit("sub1", time.Time{}, "", planErr("llm.test.plan_limit")).(*ProviderWaitError))
	rel1()
	expectHeld(t, "J2 after the hold began", rel2, errc, model.WaitPlanLimit)
	if in, _, _ := pool.ProviderStatus("sub1"); in != 0 {
		t.Fatalf("slot kept: inflight %d", in)
	}
	// Interactive calls still go.
	grant(t, "no job", pool, context.Background(), "sub1")
}

// subReviewEnv: subEnv with a pending glossary_review of the course on sub1
// (the janitor role) and a launched lecture whose prep is done, so its asr
// shows whether the review holds it. (state.EnqueueGlossaryReview asks for a
// keyed janitor — W1 replaces that check — so the review is enqueued with
// the keyed provider and the role moved to sub1 afterwards.)
func subReviewEnv(t *testing.T, optMut func(*Options)) (*subEnv, model.Lecture) {
	t.Helper()
	se := newSubEnv(t, optMut, model.StageGlossaryReview)
	return se, se.reviewOnSub()
}

// setRole points role at provider id (straight in the store: settings does
// not take subscription providers yet) and reloads the settings.
func (se *subEnv) setRole(role, id string) {
	se.t.Helper()
	mdl := "plan-model"
	if err := se.st.UpsertRoleSetting(se.ctx, model.RoleSetting{Role: role, ProviderID: &id, Model: &mdl}); err != nil {
		se.t.Fatal(err)
	}
	if err := se.s.set.Load(se.ctx); err != nil {
		se.t.Fatal(err)
	}
}

// reviewOnSub enqueues the course's review with the janitor role on sub1
// and returns a launched lecture whose prep is done.
func (se *subEnv) reviewOnSub() model.Lecture {
	se.t.Helper()
	role := model.RoleOfStage(model.StageGlossaryReview)
	se.setRole(role, "deepseek")
	se.enqueueReview()
	se.setRole(role, "sub1")
	if got := se.s.providerOf(nil, model.Job{Scope: model.ScopeCourse, ScopeID: se.course.ID, Stage: model.StageGlossaryReview}); got != "sub1" {
		se.t.Fatalf("the review's provider is %q", got)
	}
	l := se.lecture()
	se.prepDone(l)
	return l
}

func (se *subEnv) asrNotHeld(l model.Lecture) {
	se.t.Helper()
	se.waitFor("asr past the review", 5*time.Second, func() bool {
		j := se.lj(l.ID, model.StageASR)
		return j.Status == model.StatusQueued && se.s.WaitingFor(j) != model.WaitGlossaryReview
	})
}

// A review that gets the signal fails (its D2 fallback stands), the
// provider is held and the other jobs wait; the course's transcription is
// not held by the review.
func TestSchedulerReviewFailsOnWaitSignal(t *testing.T) {
	se, l := subReviewEnv(t, nil)
	se.setOutcome(func(string, int32) error { return PlanLimit("sub1", time.Time{}, "", planErr("llm.test.plan_limit")) })
	se.start()
	j := se.waitReview("review failed", func(j model.Job) bool { return j.Status == model.StatusFailed })
	if j.Error == nil || !strings.Contains(*j.Error, "llm.test.plan_limit") || j.Attempt != 0 {
		t.Fatalf("review %+v", j)
	}
	if w := se.s.ProviderWaits()["sub1"]; w.Reason != model.WaitPlanLimit {
		t.Fatalf("provider not held: %+v", se.s.ProviderWaits())
	}
	se.asrNotHeld(l)
	m := se.material("a.pdf")
	se.waitReason(m, model.WaitPlanLimit)
	time.Sleep(40 * time.Millisecond)
	if n := se.sends.Load(); n != 1 {
		t.Fatalf("%d requests", n)
	}
	if j := se.review(); j.Status != model.StatusFailed {
		t.Fatalf("the review was put back: %+v", j)
	}
}

// A review queued while its provider is held — even when a probe is due —
// starts, gets the hold without sending anything and fails; it never is
// the provider's probe.
func TestSchedulerQueuedReviewFailsWhileHeld(t *testing.T) {
	clk := &gpuTestClock{t: time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)}
	se, l := subReviewEnv(t, func(o *Options) { o.Now = clk.Now })
	se.s.pool.holdProvider(PlanLimit("sub1", time.Time{}, "", planErr("llm.test.plan_limit")).(*ProviderWaitError))
	clk.Advance(PlanLimitProbeInterval + time.Minute) // a probe is due
	se.start()
	j := se.waitReview("review failed", func(j model.Job) bool { return j.Status == model.StatusFailed })
	if se.runCount(j.ID) != 1 || j.Error == nil || !strings.Contains(*j.Error, "llm.test.plan_limit") {
		t.Fatalf("review %+v runs %d", j, se.runCount(j.ID))
	}
	if n := se.sends.Load(); n != 0 {
		t.Fatalf("%d requests sent", n)
	}
	se.asrNotHeld(l)
	if r, trial := holdGate(se.s.pool, "sub1", clk.Now()); r != model.WaitPlanLimit || !trial {
		t.Fatalf("the probe was used by the review: %q %v", r, trial)
	}
	// The probe goes to a job that waits.
	se.setOutcome(func(string, int32) error { return nil })
	m := se.material("a.pdf")
	se.waitMaterial(m, model.StatusDone)
	if n := se.sends.Load(); n != 1 {
		t.Fatalf("%d requests", n)
	}
}

// NoteProviderWait: the wire registers the signal at once.
func TestPoolNoteProviderWait(t *testing.T) {
	st, set := poolSettings(t)
	sub := insertSubProvider(t, st, set, "sub1", model.ProviderChatGPTPlan)
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	trial := acquired(t, "trial", pool, jobCtx("J1"), sub.ID)
	if pool.NoteProviderWait(errors.New("x")) || pool.NoteProviderWait(PlanLimit("", time.Time{}, "", planErr("c"))) {
		t.Fatal("not a signal")
	}
	sig := PlanLimit(sub.ID, time.Time{}, "", planErr("llm.test.plan_limit"))
	if !pool.NoteProviderWait(sig) {
		t.Fatal("a signal was not noted")
	}
	// Another job's request, before J1's stage has returned: held.
	rel, errc := acquireAsync(pool, jobCtx("J2"), sub.ID)
	expectHeld(t, "after the signal", rel, errc, model.WaitPlanLimit)
	// The hold handed back is not noted again.
	_, err := pool.Acquire(jobCtx("J3"), sub.ID)
	if pool.NoteProviderWait(err) {
		t.Fatal("the pool's own hold was noted")
	}
	trial()
}

// The subscription columns with the unpriced count (migration 017).
func TestRecordSubscriptionRequestUnpriced(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	sub := insertSubProvider(t, st, set, "sub1", model.ProviderChatGPTPlan)
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.Local)
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: func() time.Time { return now }})
	f := func(v float64) *float64 { return &v }
	row := func() model.UsageDaily {
		t.Helper()
		rows, _ := st.ListUsageDaily(ctx, dayKey(now))
		for _, r := range rows {
			if r.ProviderID == sub.ID {
				return r
			}
		}
		return model.UsageDaily{}
	}
	rec := func(u SubscriptionUsage) error {
		u.ProviderID, u.At = sub.ID, now
		return pool.RecordSubscriptionRequest(ctx, u)
	}
	rec(SubscriptionUsage{PromptTokens: 10})                                          // not in the price list
	rec(SubscriptionUsage{PromptTokens: 10, EquivCost: f(0.5), EquivCurrency: "USD"}) // priced
	rec(SubscriptionUsage{UsageMissing: true})                                        // no usage: not "unpriced"
	rec(SubscriptionUsage{PromptTokens: 10, EquivCost: f(1), EquivCurrency: "CNY"})   // another currency: left out
	r := row()
	if r.Requests != 4 || r.EquivUnpricedRequests != 2 || r.UsageMissingRequests != 1 || r.EquivCost == nil || *r.EquivCost != 0.5 || r.EquivCurrency != "USD" {
		t.Fatalf("%+v", r)
	}
	// A cost without its currency: refused, nothing recorded (nor the job's stats).
	jr := &run{}
	err := pool.RecordSubscriptionRequest(WithStatsSink(ctx, jr), SubscriptionUsage{ProviderID: sub.ID, At: now, PromptTokens: 5, EquivCost: f(1)})
	if !errors.Is(err, db.ErrSubscriptionUsageCurrency) {
		t.Fatalf("cost without a currency: %v", err)
	}
	if r2 := row(); r2.Requests != 4 || jr.stats.Requests != 0 {
		t.Fatalf("recorded anyway: %+v %+v", r2, jr.stats)
	}
}
