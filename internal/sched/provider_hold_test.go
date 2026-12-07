// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

// oai-step4: providers that wait (provider_hold.go) — the API pool's side.

// insertSubProvider stores a subscription provider (settings does not create
// these types yet) and reloads the settings cache.
func insertSubProvider(t *testing.T, st db.Store, set *settings.Service, id, ptype string) model.Provider {
	t.Helper()
	p := model.Provider{ID: id, Name: "Plan " + id, Type: ptype, MaxConcurrency: 4, RPM: 0, BalanceAPI: model.BalanceNone}
	if err := st.InsertProvider(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if err := set.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, ok := set.Provider(id)
	if !ok {
		t.Fatalf("provider %s not loaded", id)
	}
	return got
}

func planErr(code string) error {
	return model.Errorf(code, map[string]any{"provider": "Plan"}, errors.New("用量已达上限"))
}

func jobCtx(id string) context.Context { return WithJob(context.Background(), model.Job{ID: id}) }

// expectHeld waits for Acquire's answer and checks it is the provider's hold.
func expectHeld(t *testing.T, what string, rel chan func(), errc chan error, reason string) {
	t.Helper()
	select {
	case r := <-rel:
		r()
		t.Fatalf("%s: granted, want the hold", what)
	case err := <-errc:
		w, ok := AsProviderWait(err)
		if !ok || !fromHold(err) || !IsPermanent(err) {
			t.Fatalf("%s: %v, want the hold", what, err)
		}
		if got := (ProviderWaitState{Reason: w.Reason, Until: w.Until, Detail: w.Detail}).WaitingFor(); got != reason {
			t.Fatalf("%s: waiting_for %q, want %q", what, got, reason)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: no answer", what)
	}
}

func TestProviderWaitStateWaitingFor(t *testing.T) {
	until := time.Date(2026, 11, 24, 14, 20, 0, 0, time.UTC)
	for _, tc := range []struct {
		w    ProviderWaitState
		want string
	}{
		{ProviderWaitState{Reason: model.WaitPlanLimit}, "plan_limit"},
		{ProviderWaitState{Reason: model.WaitPlanLimit, Until: until}, fmt.Sprintf("plan_limit:%d", until.Unix())},
		{ProviderWaitState{Reason: model.WaitPlanLimit, Detail: DetailOverage}, "plan_limit:overage"},
		{ProviderWaitState{Reason: model.WaitPlanLimit, Detail: DetailOverage, Until: until}, "plan_limit:overage"},
		{ProviderWaitState{Reason: model.WaitProviderAuth}, "provider_auth"},
	} {
		if got := tc.w.WaitingFor(); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.w, got, tc.want)
		}
	}
}

// A provider that can send wait signals starts unverified: one job's
// request at a time until it answers; requests without a job and providers
// keyed by an API key are never gated.
func TestPoolUnverifiedProviderOneTrial(t *testing.T) {
	st, set := poolSettings(t)
	sub := insertSubProvider(t, st, set, "sub1", model.ProviderChatGPTPlan)
	other := mkProvider(t, set, "Keyed", 4, 0)
	pool := NewPoolWithSettings(st, set, PoolOptions{})

	rel1 := acquired(t, "trial", pool, jobCtx("J1"), sub.ID)
	rel, errc := acquireAsync(pool, jobCtx("J2"), sub.ID)
	expectBlocked(t, "second job while unverified", rel, errc)
	if r, ok := pool.ProviderBlocked("J2"); !ok || r != model.WaitAPISlot {
		t.Fatalf("ProviderBlocked(J2) = %q %v", r, ok)
	}
	grant(t, "no job", pool, context.Background(), sub.ID)
	grant(t, "keyed provider", pool, jobCtx("J9"), other.ID)
	if w := pool.ProviderWaits(); len(w) != 0 {
		t.Fatalf("an unverified provider is not waiting: %+v", w)
	}

	// The trial job's own next request waits for the first one.
	relSame, errSame := acquireAsync(pool, jobCtx("J1"), sub.ID)
	expectBlocked(t, "trial's second request in flight", relSame, errSame)
	// An answer of the trial proves the provider: everything goes.
	pool.trialEvent("J1", RequestEvent{Phase: RequestEnd, ProviderID: sub.ID, Outcome: model.LLMOutcomeOK})
	expectGranted(t, "second job after the answer", rel, errc)()
	expectGranted(t, "trial's second request", relSame, errSame)()
	rel1()
	if _, ok := pool.ProviderBlocked("J2"); ok {
		t.Fatal("still blocked")
	}
	grant(t, "verified", pool, jobCtx("J3"), sub.ID)
}

// holdGate is providerGate without its held result; it checks that held agrees
// with the reason.
func holdGate(p *Pool, provider string, now time.Time) (string, bool) {
	reason, trial, held := p.providerGate(provider, now)
	if held != (reason != "" && reason != model.WaitAPISlot) {
		panic(fmt.Sprintf("providerGate: held %v with reason %q", held, reason))
	}
	return reason, trial
}

// acquired acquires (async) and fails unless granted; it returns release.
func acquired(t *testing.T, what string, p *Pool, ctx context.Context, provider string) func() {
	t.Helper()
	rel, errc := acquireAsync(p, ctx, provider)
	return expectGranted(t, what, rel, errc)
}

func TestPoolPlanLimitHoldAndProbe(t *testing.T) {
	st, set := poolSettings(t)
	sub := insertSubProvider(t, st, set, "sub1", model.ProviderChatGPTPlan)
	clk := newFakeNow(time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC))
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: clk.Now})
	var changes atomic.Int32
	pool.onWait = func() { changes.Add(1) }
	coded := planErr("llm.test.plan_limit")

	maxBefore, _, _ := pool.Limit(sub.ID)
	pool.holdProvider(PlanLimit(sub.ID, time.Time{}, "", coded).(*ProviderWaitError))
	if changes.Load() == 0 {
		t.Fatal("the scheduler was not told")
	}
	waits := pool.ProviderWaits()
	if w := waits[sub.ID]; len(waits) != 1 || w.Reason != model.WaitPlanLimit || !w.Since.Equal(clk.Now()) || !w.Until.IsZero() || w.Detail != "" {
		t.Fatalf("ProviderWaits %+v", waits)
	}
	// Not a rate limit: the pool keeps its concurrency.
	if limit, max, _ := pool.Limit(sub.ID); limit != maxBefore || limit != max {
		t.Fatalf("limit %d/%d, was %d", limit, max, maxBefore)
	}
	// Jobs get the hold at once (nothing is sent), with the coded error.
	rel, errc := acquireAsync(pool, jobCtx("J1"), sub.ID)
	expectHeld(t, "held", rel, errc, model.WaitPlanLimit)
	_, err := pool.Acquire(jobCtx("J1"), sub.ID)
	var ce *model.CodedError
	if !errors.As(err, &ce) || ce.Info.Code != "llm.test.plan_limit" {
		t.Fatalf("coded error lost: %v", err)
	}
	if in, _, _ := pool.ProviderStatus(sub.ID); in != 0 {
		t.Fatalf("a held request took a slot: %d", in)
	}
	grant(t, "interactive call", pool, context.Background(), sub.ID)
	if r, trial := holdGate(pool, sub.ID, clk.Now()); r != model.WaitPlanLimit || trial {
		t.Fatalf("gate %q %v", r, trial)
	}

	// 15 minutes later one request tries; the others are still held.
	clk.Set(clk.Now().Add(PlanLimitProbeInterval - time.Second))
	if _, trial := holdGate(pool, sub.ID, clk.Now()); trial {
		t.Fatal("trial before the interval")
	}
	clk.Set(clk.Now().Add(time.Second))
	if r, trial := holdGate(pool, sub.ID, clk.Now()); r != model.WaitPlanLimit || !trial {
		t.Fatalf("gate at the interval %q %v", r, trial)
	}
	probe := acquired(t, "probe", pool, jobCtx("J1"), sub.ID)
	rel, errc = acquireAsync(pool, jobCtx("J2"), sub.ID)
	expectHeld(t, "another job during the probe", rel, errc, model.WaitPlanLimit)
	if r, trial := holdGate(pool, sub.ID, clk.Now()); r != model.WaitPlanLimit || trial {
		t.Fatalf("gate while the probe runs %q %v", r, trial)
	}

	// The probe gets the limit again (its run ends with the signal): the
	// next probe is one interval later, Since stays.
	pool.trialEvent("J1", RequestEvent{Phase: RequestEnd, ProviderID: sub.ID, Outcome: model.LLMOutcomeHTTPError})
	probe()
	since := pool.ProviderWaits()[sub.ID].Since
	clk.Set(clk.Now().Add(time.Minute))
	pool.holdProvider(PlanLimit(sub.ID, time.Time{}, "", coded).(*ProviderWaitError))
	pool.trialEnded("J1", false)
	if w := pool.ProviderWaits()[sub.ID]; !w.Since.Equal(since) {
		t.Fatalf("Since %v, want %v", w.Since, since)
	}
	clk.Set(clk.Now().Add(PlanLimitProbeInterval - time.Second))
	if _, trial := holdGate(pool, sub.ID, clk.Now()); trial {
		t.Fatal("a failed probe did not start a new interval")
	}
	clk.Set(clk.Now().Add(time.Second))

	// A probe whose request failed without an answer and whose run then
	// ended otherwise (no new signal): the interval is used up too.
	if !pool.takeTrial(sub.ID, "J3", clk.Now()) {
		t.Fatal("trial not free")
	}
	acquired(t, "probe 2", pool, jobCtx("J3"), sub.ID)()
	pool.trialEnded("J3", false)
	if _, trial := holdGate(pool, sub.ID, clk.Now()); trial {
		t.Fatal("trial free right after a probe that sent its request")
	}
	// A trial job that sent nothing gives the trial back at once.
	clk.Set(clk.Now().Add(PlanLimitProbeInterval))
	if !pool.takeTrial(sub.ID, "J4", clk.Now()) {
		t.Fatal("trial not free")
	}
	pool.trialEnded("J4", false)
	if _, trial := holdGate(pool, sub.ID, clk.Now()); !trial {
		t.Fatal("trial not given back")
	}

	// The next probe is answered: the hold ends, every job goes.
	probe = acquired(t, "probe 3", pool, jobCtx("J5"), sub.ID)
	pool.trialEvent("J5", RequestEvent{Phase: RequestPhase, ProviderID: sub.ID, StreamPhase: model.LLMPhaseWriting})
	probe()
	if w := pool.ProviderWaits(); len(w) != 0 {
		t.Fatalf("still waiting %+v", w)
	}
	grant(t, "after the answer", pool, jobCtx("J2"), sub.ID)
	grant(t, "after the answer", pool, jobCtx("J6"), sub.ID)
}

// A probe's request that failed without an answer: the trial job's next
// request waits; an announced retry (a transient failure) may go, anything
// else gets the hold after trialSettle at the latest.
func TestPoolProbeRetryAfterTransientFailure(t *testing.T) {
	st, set := poolSettings(t)
	sub := insertSubProvider(t, st, set, "sub1", model.ProviderChatGPTPlan)
	clk := newFakeNow(time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC))
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: clk.Now})
	pool.holdProvider(PlanLimit(sub.ID, time.Time{}, "", planErr("llm.test.plan_limit")).(*ProviderWaitError))
	clk.Set(clk.Now().Add(PlanLimitProbeInterval))

	first := acquired(t, "probe", pool, jobCtx("J1"), sub.ID)
	pool.trialEvent("J1", RequestEvent{Phase: RequestEnd, ProviderID: sub.ID, Outcome: model.LLMOutcomeNetwork})
	first()
	rel, errc := acquireAsync(pool, jobCtx("J1"), sub.ID)
	expectBlocked(t, "next request after a failure", rel, errc)
	if r, ok := pool.ProviderBlocked("J1"); !ok || r != model.WaitPlanLimit {
		t.Fatalf("ProviderBlocked %q %v", r, ok)
	}
	pool.trialEvent("J1", RequestEvent{Phase: RequestBackoff, ProviderID: sub.ID, RetryIn: time.Second})
	expectGranted(t, "the retry", rel, errc)()

	// Without a retry announced, the next request gets the hold once
	// trialSettle has passed (the settle clock is real time).
	pool.trialEvent("J1", RequestEvent{Phase: RequestEnd, ProviderID: sub.ID, Outcome: model.LLMOutcomeHTTPError})
	pool.hmu.Lock()
	pool.waits[sub.ID].trialFailed = time.Now().Add(-trialSettle)
	pool.hmu.Unlock()
	rel, errc = acquireAsync(pool, jobCtx("J1"), sub.ID)
	expectHeld(t, "settled without a retry", rel, errc, model.WaitPlanLimit)
}

func TestPoolPlanLimitUntilAndOverage(t *testing.T) {
	st, set := poolSettings(t)
	sub := insertSubProvider(t, st, set, "sub1", model.ProviderCodexCompat)
	clk := newFakeNow(time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC))
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: clk.Now})
	coded := planErr("llm.test.plan_limit")

	// A reset time: held until then, no probe in between.
	until := clk.Now().Add(3 * time.Hour)
	pool.holdProvider(PlanLimit(sub.ID, until, "", coded).(*ProviderWaitError))
	want := model.WaitPlanLimitUntil(until)
	if w := pool.ProviderWaits()[sub.ID]; w.WaitingFor() != want || !w.Until.Equal(until) {
		t.Fatalf("wait %+v", w)
	}
	clk.Set(until.Add(-time.Second))
	if r, trial := holdGate(pool, sub.ID, clk.Now()); r != want || trial {
		t.Fatalf("before the reset %q %v", r, trial)
	}
	rel, errc := acquireAsync(pool, jobCtx("J1"), sub.ID)
	expectHeld(t, "before the reset", rel, errc, want)
	// At the reset time the hold ends; the first request is a trial.
	clk.Set(until)
	if r, trial := holdGate(pool, sub.ID, clk.Now()); r != model.WaitAPISlot || !trial {
		t.Fatalf("at the reset %q %v", r, trial)
	}
	if w := pool.ProviderWaits(); len(w) != 0 {
		t.Fatalf("still waiting %+v", w)
	}
	acquired(t, "trial after the reset", pool, jobCtx("J1"), sub.ID)()
	pool.trialEvent("J1", RequestEvent{Phase: RequestEnd, ProviderID: sub.ID, Outcome: model.LLMOutcomeOK})
	grant(t, "verified", pool, jobCtx("J2"), sub.ID)

	// Paid overage: no time, no probe, only the user.
	pool.holdProvider(PlanLimit(sub.ID, until.Add(time.Hour), DetailOverage, coded).(*ProviderWaitError))
	for _, d := range []time.Duration{PlanLimitProbeInterval, 2 * time.Hour, 72 * time.Hour} {
		clk.Set(until.Add(d))
		if r, trial := holdGate(pool, sub.ID, clk.Now()); r != model.WaitPlanLimitOverage || trial {
			t.Fatalf("overage after %v: %q %v", d, r, trial)
		}
		rel, errc := acquireAsync(pool, jobCtx("J3"), sub.ID)
		expectHeld(t, "overage", rel, errc, model.WaitPlanLimitOverage)
	}
	// Since restarts with another kind of wait.
	if w := pool.ProviderWaits()[sub.ID]; !w.Since.Equal(until) || w.Detail != DetailOverage {
		t.Fatalf("overage wait %+v", w)
	}
	if !pool.resumeProvider(sub.ID) {
		t.Fatal("resume of a held provider")
	}
	if pool.resumeProvider(sub.ID) {
		t.Fatal("resume of a provider that does not wait")
	}
	if r, trial := holdGate(pool, sub.ID, clk.Now()); r != model.WaitAPISlot || !trial {
		t.Fatalf("after resume %q %v", r, trial)
	}
}

func TestNearResetUsesGivenTimeFromInitialLimit(t *testing.T) {
	st, set := poolSettings(t)
	sub := insertSubProvider(t, st, set, "near-reset", model.ProviderChatGPTPlan)
	clk := newFakeNow(time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC))
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: clk.Now})
	initial := clk.Now()
	pool.holdProvider(PlanLimit(sub.ID, initial.Add(90*time.Second), "", planErr("llm.test.plan_limit")).(*ProviderWaitError))
	clk.Set(initial.Add(89 * time.Second))
	if _, trial := holdGate(pool, sub.ID, clk.Now()); trial {
		t.Fatal("near reset allowed a probe before the given time")
	}
	clk.Set(initial.Add(90 * time.Second))
	if _, trial := holdGate(pool, sub.ID, clk.Now()); !trial {
		t.Fatal("near reset did not allow a probe at the given time")
	}
}

func TestPoolProviderAuthWaitsForTheUser(t *testing.T) {
	st, set := poolSettings(t)
	sub := insertSubProvider(t, st, set, "sub1", model.ProviderChatGPTPlan)
	clk := newFakeNow(time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC))
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: clk.Now})
	pool.holdProvider(ProviderAuth(sub.ID, planErr("llm.test.sign_in_needed")).(*ProviderWaitError))
	clk.Set(clk.Now().Add(30 * 24 * time.Hour))
	if r, trial := holdGate(pool, sub.ID, clk.Now()); r != model.WaitProviderAuth || trial {
		t.Fatalf("gate %q %v", r, trial)
	}
	rel, errc := acquireAsync(pool, jobCtx("J1"), sub.ID)
	expectHeld(t, "signed out", rel, errc, model.WaitProviderAuth)
	// A deleted provider forgets its wait.
	if _, err := set.DeleteProvider(context.Background(), sub.ID); err != nil {
		t.Fatal(err)
	}
	if w := pool.ProviderWaits(); len(w) != 0 {
		t.Fatalf("deleted provider still waits: %+v", w)
	}
	if _, err := pool.Acquire(jobCtx("J1"), sub.ID); err == nil || !IsPermanent(err) || fromHold(err) {
		t.Fatalf("deleted provider: %v", err)
	}
}

// Cancelling a request that waits for another job's trial.
func TestPoolTrialWaitCancel(t *testing.T) {
	st, set := poolSettings(t)
	sub := insertSubProvider(t, st, set, "sub1", model.ProviderChatGPTPlan)
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	trial := acquired(t, "trial", pool, jobCtx("J1"), sub.ID)
	defer trial()
	ctx, cancel := context.WithCancel(jobCtx("J2"))
	rel, errc := acquireAsync(pool, ctx, sub.ID)
	expectBlocked(t, "waiting", rel, errc)
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancel did not end the wait")
	}
	if _, ok := pool.ProviderBlocked("J2"); ok {
		t.Fatal("cancelled job still blocked")
	}
}

// caps.DailyBudget false: a subscription provider's requests are not held
// by the daily budget, not counted as unpriced and do not change today's
// amount; keyed providers are held as before.
func TestPoolSubscriptionOutsideTheBudget(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	ds := mkDeepSeek(t, set, "DeepSeek", 4, 1, 16)
	free := mkDeepSeek(t, set, "DeepSeek without own prices")
	sub := insertSubProvider(t, st, set, "sub1", model.ProviderChatGPTPlan)
	clk := newFakeNow(beijing(t, "2026-10-21 13:00:00"))
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: clk.Now, BudgetCacheTTL: -1, BudgetPoll: 5 * time.Millisecond})
	day := dayKey(clk.Now())

	// Only unpriced keyed requests: today's amount is unknown, whatever the
	// subscription records.
	pool.RecordRequest(ctx, free.ID, "deepseek-chat", clk.Now(), 1000, 0, 1000)
	for i := 0; i < 3; i++ {
		cost := 0.5
		if err := pool.RecordSubscriptionRequest(ctx, SubscriptionUsage{ProviderID: sub.ID, At: clk.Now(), PromptTokens: 100, CompletionTokens: 10,
			EquivCost: &cost, EquivCurrency: "USD"}); err != nil {
			t.Fatal(err)
		}
	}
	u, err := pool.UsageToday(ctx)
	if err != nil || u.EstimatedCost != nil || u.Unpriced != 1 || u.Requests != 4 || u.PromptTokens != 1300 {
		t.Fatalf("usage %+v %v", u, err)
	}
	if n, _ := settings.UnpricedRequests(ctx, st, sub.ID, day); n != 0 {
		t.Fatalf("subscription requests counted unpriced: %d", n)
	}

	// Over the budget with a priced request.
	set.SetGeneral(ctx, model.GeneralSettings{DailyBudget: 0.01})
	pool.RecordRequest(ctx, ds.ID, "deepseek-chat", clk.Now(), 1_000_000, 0, 1_000_000)
	if !pool.BudgetExceeded(ctx) {
		t.Fatal("budget not exceeded")
	}
	spent, _, _ := pool.spentToday(ctx)
	if n := pool.BudgetUnpriced(ctx); n != 1 {
		t.Fatalf("BudgetUnpriced %d", n)
	}
	cost := 9.0
	pool.RecordSubscriptionRequest(ctx, SubscriptionUsage{ProviderID: sub.ID, At: clk.Now(), PromptTokens: 1_000_000, EquivCost: &cost, EquivCurrency: "CNY"})
	if after, _, _ := pool.spentToday(ctx); after != spent || pool.BudgetUnpriced(ctx) != 1 {
		t.Fatalf("a subscription request changed the budget: %v → %v", spent, after)
	}

	// The keyed provider's job waits for tomorrow; the subscription's does
	// not (its first request is the provider's trial).
	rel, errc := acquireAsync(pool, jobCtx("J1"), ds.ID)
	expectBlocked(t, "keyed provider over budget", rel, errc)
	grant(t, "subscription over budget", pool, jobCtx("J2"), sub.ID)
	if !pool.BudgetBlocked("J1") || pool.BudgetBlocked("J2") {
		t.Fatal("BudgetBlocked")
	}
	set.SetGeneral(ctx, model.GeneralSettings{DailyBudget: 0})
	expectGranted(t, "budget off", rel, errc)()
}

// The usage_daily writes of a subscription request: every branch.
func TestRecordSubscriptionRequest(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	sub := insertSubProvider(t, st, set, "sub1", model.ProviderChatGPTPlan)
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.Local)
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: func() time.Time { return now }})
	f := func(v float64) *float64 { return &v }
	row := func(day string) model.UsageDaily {
		t.Helper()
		rows, err := st.ListUsageDaily(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.ProviderID == sub.ID && r.Day == day {
				return r
			}
		}
		t.Fatalf("no row for %s", day)
		return model.UsageDaily{}
	}
	record := func(u SubscriptionUsage) {
		t.Helper()
		u.ProviderID = sub.ID
		if err := pool.RecordSubscriptionRequest(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	day := dayKey(now)

	// The cost unavailable first: the column stays NULL.
	record(SubscriptionUsage{At: now, PromptTokens: 1000, CacheHitTokens: 400, CompletionTokens: 50})
	r := row(day)
	if r.Requests != 1 || r.PromptTokens != 1000 || r.CacheHitTokens != 400 || r.CompletionTokens != 50 || r.EquivCost != nil ||
		r.EquivCurrency != "" || r.UsageMissingRequests != 0 || r.EstimatedCost != 0 {
		t.Fatalf("first %+v", r)
	}
	// A NULL column takes the first cost as it is.
	record(SubscriptionUsage{At: now, PromptTokens: 10, CompletionTokens: 5, EquivCost: f(0.25), EquivCurrency: "USD"})
	if r = row(day); r.Requests != 2 || r.EquivCost == nil || *r.EquivCost != 0.25 || r.EquivCurrency != "USD" {
		t.Fatalf("NULL + cost %+v", r)
	}
	// Then it adds up.
	record(SubscriptionUsage{At: now, PromptTokens: 10, EquivCost: f(0.5), EquivCurrency: "USD"})
	if r = row(day); r.EquivCost == nil || *r.EquivCost != 0.75 || r.PromptTokens != 1020 {
		t.Fatalf("cost + cost %+v", r)
	}
	// No cost: the sum stays.
	record(SubscriptionUsage{At: now, PromptTokens: 10})
	if r = row(day); *r.EquivCost != 0.75 || r.Requests != 4 {
		t.Fatalf("nil cost %+v", r)
	}
	// Usage missing: a request without tokens (nor cost, even if one came).
	record(SubscriptionUsage{At: now, UsageMissing: true, PromptTokens: 999, CompletionTokens: 999, EquivCost: f(7), EquivCurrency: "USD"})
	if r = row(day); r.Requests != 5 || r.UsageMissingRequests != 1 || r.PromptTokens != 1030 || r.CompletionTokens != 55 || *r.EquivCost != 0.75 {
		t.Fatalf("usage missing %+v", r)
	}
	// Another currency on the same day: kept as it was, the cost left out.
	record(SubscriptionUsage{At: now, PromptTokens: 10, EquivCost: f(3), EquivCurrency: "CNY"})
	if r = row(day); r.EquivCurrency != "USD" || *r.EquivCost != 0.75 || r.Requests != 6 || r.PromptTokens != 1040 {
		t.Fatalf("other currency %+v", r)
	}
	// The day is the local date of the request's start.
	yesterday := now.Add(-24 * time.Hour)
	record(SubscriptionUsage{At: yesterday, PromptTokens: 1})
	if r = row(dayKey(yesterday)); r.Requests != 1 || r.PromptTokens != 1 {
		t.Fatalf("yesterday %+v", r)
	}
	record(SubscriptionUsage{PromptTokens: 1}) // no start time: now
	if r = row(day); r.Requests != 7 {
		t.Fatalf("zero At %+v", r)
	}
	// The keyed path writes none of the three columns.
	st.AddUsageDaily(ctx, model.UsageDaily{ProviderID: sub.ID, Day: day, Requests: 1, EstimatedCost: 0.5})
	if r = row(day); *r.EquivCost != 0.75 || r.EquivCurrency != "USD" || r.UsageMissingRequests != 1 || r.EstimatedCost != 0.5 {
		t.Fatalf("after AddUsageDaily %+v", r)
	}

	// A running job gets the tokens, never a cost.
	jr := &run{}
	jr.cfgCost = func(model.JobStats) model.RequestEstimate {
		return model.RequestEstimate{Amount: 100, Currency: "USD", Priced: true}
	}
	jctx := WithStatsSink(ctx, jr)
	if err := pool.RecordSubscriptionRequest(jctx, SubscriptionUsage{ProviderID: sub.ID, At: now, PromptTokens: 30, CacheHitTokens: 10, CompletionTokens: 3}); err != nil {
		t.Fatal(err)
	}
	pool.RecordSubscriptionRequest(jctx, SubscriptionUsage{ProviderID: sub.ID, At: now, UsageMissing: true, PromptTokens: 5})
	if s := jr.stats; s.PromptTokens != 30 || s.CacheHitTokens != 10 || s.CompletionTokens != 3 || s.Requests != 2 || s.EstimatedCost != 0 {
		t.Fatalf("job stats %+v", s)
	}
	rec := &StatsRecorder{}
	pool.RecordSubscriptionRequest(WithStatsSink(ctx, rec), SubscriptionUsage{ProviderID: sub.ID, At: now, PromptTokens: 2})
	if rec.Stats.PromptTokens != 2 || rec.Stats.Requests != 1 {
		t.Fatalf("other sinks %+v", rec.Stats)
	}

	// Without a store: the job's stats only. A store that cannot record it.
	bare := NewPoolWithSettings(nil, set, PoolOptions{})
	if err := bare.RecordSubscriptionRequest(jctx, SubscriptionUsage{ProviderID: sub.ID, PromptTokens: 1}); err != nil || jr.stats.Requests != 3 {
		t.Fatalf("no store: %v %+v", err, jr.stats)
	}
	limited := NewPoolWithSettings(failingUsageStore{st}, set, PoolOptions{})
	if err := limited.RecordSubscriptionRequest(ctx, SubscriptionUsage{ProviderID: sub.ID, PromptTokens: 1}); !errors.Is(err, ErrNoSubscriptionUsage) {
		t.Fatalf("store without the method: %v", err)
	}
}

// ---------- the scheduler ----------

// subEnv: a scheduler whose material_extract jobs are API jobs of the
// subscription provider "sub1": each run sends one request through the
// pool and gets outcome(job, n) (n numbers the requests sent), reporting
// the request events the llm client reports.
type subEnv struct {
	*env
	prov    model.Provider
	sends   atomic.Int32
	runs    sync.Map // job id → *atomic.Int32
	mu      sync.Mutex
	outcome func(jobID string, n int32) error
	before  func(ctx context.Context, jobID string) // before the request (nil = none)
}

func newSubEnv(t *testing.T, optMut func(*Options), extra ...string) *subEnv {
	t.Helper()
	return newSubEnvWith(t, optMut, func(se *subEnv) []Stage {
		stages := []Stage{&fakeStage{name: model.StageMaterialExtract, res: ResourceAPI, provider: "sub1", run: se.run}}
		for _, name := range extra { // more API stages of sub1 that send one request the same way
			stages = append(stages, se.apiStage(name))
		}
		return stages
	})
}

// apiStage is an API stage of sub1 that sends one request (subEnv.run).
func (se *subEnv) apiStage(name string) Stage {
	return &fakeStage{name: name, res: ResourceAPI, provider: "sub1", run: se.run}
}

// newSubEnvWith is newSubEnv with the stages mk returns.
func newSubEnvWith(t *testing.T, optMut func(*Options), mk func(se *subEnv) []Stage) *subEnv {
	t.Helper()
	se := &subEnv{}
	se.env = newEnvOpts(t, nil, optMut, mk(se)...)
	se.prov = insertSubProvider(t, se.st, se.s.set, "sub1", model.ProviderChatGPTPlan)
	se.s.pool.syncProviders()
	se.setOutcome(func(string, int32) error { return nil })
	return se
}

func (se *subEnv) setOutcome(fn func(jobID string, n int32) error) {
	se.mu.Lock()
	se.outcome = fn
	se.mu.Unlock()
}

func (se *subEnv) runCount(jobID string) int32 {
	if v, ok := se.runs.Load(jobID); ok {
		return v.(*atomic.Int32).Load()
	}
	return 0
}

func (se *subEnv) run(ctx context.Context, id string, progress func(float64)) error {
	j, _ := JobFrom(ctx)
	c, _ := se.runs.LoadOrStore(j.ID, &atomic.Int32{})
	c.(*atomic.Int32).Add(1)
	se.mu.Lock()
	before, outcome := se.before, se.outcome
	se.mu.Unlock()
	if before != nil {
		before(ctx, j.ID)
	}
	rel, err := se.s.Pool().Acquire(ctx, "sub1")
	if err != nil {
		return fmt.Errorf("api pool: %w", err) // as the llm client wraps it
	}
	n := se.sends.Add(1)
	ReportRequest(ctx, RequestEvent{Phase: RequestStart, CallID: j.ID, N: 1, ProviderID: "sub1"})
	err = outcome(j.ID, n)
	ev := RequestEvent{Phase: RequestEnd, CallID: j.ID, N: 1, ProviderID: "sub1", Outcome: model.LLMOutcomeOK}
	if err != nil {
		ev.Outcome = model.LLMOutcomeHTTPError
	}
	ReportRequest(ctx, ev)
	rel()
	return err
}

func (se *subEnv) material(name string) model.Material {
	se.t.Helper()
	m := model.Material{ID: db.NewID(), CourseID: se.course.ID, Filename: name, Path: "p"}
	if err := se.st.CreateMaterial(se.ctx, m); err != nil {
		se.t.Fatal(err)
	}
	return m
}

func (se *subEnv) mjob(m model.Material) model.Job {
	return se.job(model.ScopeMaterial, m.ID, model.StageMaterialExtract)
}

func (se *subEnv) waitMaterial(m model.Material, status string) model.Job {
	se.t.Helper()
	var j model.Job
	se.waitFor(m.Filename+" "+status, 5*time.Second, func() bool {
		j = se.mjob(m)
		return j.Status == status
	})
	return j
}

func (se *subEnv) waitReason(m model.Material, reason string) {
	se.t.Helper()
	se.waitFor(m.Filename+" waiting_for "+reason, 5*time.Second, func() bool {
		j := se.mjob(m)
		return j.Status == model.StatusQueued && se.s.WaitingFor(j) == reason
	})
}

// The run that gets plan_limit goes back to the queue (not failed, no
// backoff, attempt unchanged, the coded error kept); the other jobs of the
// provider never send; the API pool keeps its concurrency; 15 minutes
// later one job tries, and once the provider answers every job goes.
func TestSchedulerPlanLimitWaitsAndProbes(t *testing.T) {
	clk := &gpuTestClock{t: time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)}
	se := newSubEnv(t, func(o *Options) { o.Now = clk.Now })
	coded := planErr("llm.test.plan_limit")
	se.setOutcome(func(string, int32) error { return PlanLimit("sub1", time.Time{}, "", coded) })
	ms := []model.Material{se.material("a.pdf"), se.material("b.pdf"), se.material("c.pdf")}
	se.start()

	for _, m := range ms {
		se.waitReason(m, model.WaitPlanLimit)
	}
	if n := se.sends.Load(); n != 1 {
		t.Fatalf("%d requests sent, want 1 (the others must not try for themselves)", n)
	}
	var waited model.Job
	for _, m := range ms {
		j := se.mjob(m)
		if se.runCount(j.ID) == 1 {
			waited = j
		}
	}
	if waited.ID == "" || waited.Attempt != 0 || waited.Error == nil || !strings.Contains(*waited.Error, "llm.test.plan_limit") {
		t.Fatalf("the job that got the signal: %+v", waited)
	}
	se.ev.mu.Lock()
	for _, ej := range se.ev.jobs {
		if ej.Status == model.StatusFailed {
			t.Errorf("failed emitted: %+v", ej)
		}
	}
	se.ev.mu.Unlock()
	if w := se.s.ProviderWaits()["sub1"]; w.Reason != model.WaitPlanLimit || !w.Since.Equal(clk.Now()) {
		t.Fatalf("ProviderWaits %+v", se.s.ProviderWaits())
	}
	if limit, max, _ := se.s.Pool().Limit("sub1"); limit != max {
		t.Fatalf("concurrency lowered: %d/%d", limit, max)
	}
	time.Sleep(50 * time.Millisecond) // many scans, longer than every backoff
	if n := se.sends.Load(); n != 1 {
		t.Fatalf("retried: %d requests", n)
	}

	// 15 minutes later: one probe; it gets the limit again.
	clk.Advance(PlanLimitProbeInterval)
	se.waitFor("probe", 5*time.Second, func() bool { return se.sends.Load() == 2 })
	for _, m := range ms {
		se.waitReason(m, model.WaitPlanLimit)
	}
	time.Sleep(30 * time.Millisecond)
	if n := se.sends.Load(); n != 2 {
		t.Fatalf("%d requests after one probe", n)
	}

	// The next probe is answered: every job goes.
	se.setOutcome(func(string, int32) error { return nil })
	clk.Advance(PlanLimitProbeInterval - time.Second)
	time.Sleep(30 * time.Millisecond)
	if n := se.sends.Load(); n != 2 {
		t.Fatal("probe before the interval")
	}
	clk.Advance(time.Second)
	for _, m := range ms {
		j := se.waitMaterial(m, model.StatusDone)
		if j.Attempt != 0 || j.Error != nil {
			t.Fatalf("done %+v", j)
		}
	}
	if n := se.sends.Load(); n != 5 {
		t.Fatalf("%d requests, want 5", n)
	}
	if w := se.s.ProviderWaits(); len(w) != 0 {
		t.Fatalf("still waiting %+v", w)
	}
}

// A reset time: the jobs wait until then and go (after one trial).
func TestSchedulerPlanLimitUntil(t *testing.T) {
	clk := &gpuTestClock{t: time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)}
	se := newSubEnv(t, func(o *Options) { o.Now = clk.Now })
	until := clk.Now().Add(2 * time.Hour)
	se.setOutcome(func(_ string, n int32) error {
		if n == 1 {
			return PlanLimit("sub1", until, "", planErr("llm.test.plan_limit"))
		}
		return nil
	})
	ms := []model.Material{se.material("a.pdf"), se.material("b.pdf")}
	se.start()
	for _, m := range ms {
		se.waitReason(m, model.WaitPlanLimitUntil(until))
	}
	clk.Advance(PlanLimitProbeInterval)
	time.Sleep(30 * time.Millisecond)
	if n := se.sends.Load(); n != 1 {
		t.Fatalf("a probe before the reset time: %d", n)
	}
	clk.Advance(2*time.Hour - PlanLimitProbeInterval)
	for _, m := range ms {
		se.waitMaterial(m, model.StatusDone)
	}
	if n := se.sends.Load(); n != 3 {
		t.Fatalf("%d requests", n)
	}
}

// overage and provider_auth wait for the user: ResumeProvider (sign-in,
// "现在重试", allow_paid_overage) lets one trial go, the others follow its
// answer; a provider still not usable holds them again after one request.
func TestSchedulerOverageAndAuthWaitForResume(t *testing.T) {
	for _, tc := range []struct {
		name   string
		signal func() error
		reason string
	}{
		{"overage", func() error {
			return PlanLimit("sub1", time.Time{}, DetailOverage, planErr("llm.test.overage"))
		}, model.WaitPlanLimitOverage},
		{"auth", func() error { return ProviderAuth("sub1", planErr("llm.test.sign_in_needed")) }, model.WaitProviderAuth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &gpuTestClock{t: time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)}
			se := newSubEnv(t, func(o *Options) { o.Now = clk.Now })
			se.setOutcome(func(string, int32) error { return tc.signal() })
			ms := []model.Material{se.material("a.pdf"), se.material("b.pdf"), se.material("c.pdf")}
			se.start()
			for _, m := range ms {
				se.waitReason(m, tc.reason)
			}
			clk.Advance(48 * time.Hour)
			time.Sleep(40 * time.Millisecond)
			if n := se.sends.Load(); n != 1 {
				t.Fatalf("%d requests without the user", n)
			}
			// Resumed too early: one request, and they wait again.
			se.s.ResumeProvider("sub1")
			se.waitFor("trial after resume", 5*time.Second, func() bool { return se.sends.Load() == 2 })
			for _, m := range ms {
				se.waitReason(m, tc.reason)
			}
			time.Sleep(30 * time.Millisecond)
			if n := se.sends.Load(); n != 2 {
				t.Fatalf("%d requests after one resume", n)
			}
			// Resumed when the provider is usable: all done.
			se.setOutcome(func(string, int32) error { return nil })
			se.s.ResumeProvider("sub1")
			for _, m := range ms {
				se.waitMaterial(m, model.StatusDone)
			}
			if n := se.sends.Load(); n != 5 {
				t.Fatalf("%d requests", n)
			}
			// Resuming a provider that does not wait does nothing.
			se.s.ResumeProvider("sub1")
			se.s.ResumeProvider("nope")
		})
	}
}

// After a (re)start the provider is unverified: one job starts and sends
// one request; when it gets the signal the other jobs wait at once without
// sending; a running job's next request gets the hold back instead of
// being sent.
func TestSchedulerFirstRequestDecidesAfterStart(t *testing.T) {
	se := newSubEnv(t, nil)
	release := make(chan struct{})
	var first atomic.Bool
	se.before = func(ctx context.Context, jobID string) {
		if first.CompareAndSwap(false, true) {
			<-release // the trial job's request waits until the test has looked
		}
	}
	se.setOutcome(func(string, int32) error { return ProviderAuth("sub1", planErr("llm.test.sign_in_needed")) })
	ms := []model.Material{se.material("a.pdf"), se.material("b.pdf"), se.material("c.pdf")}
	se.start()
	se.waitFor("one job running, two waiting", 5*time.Second, func() bool {
		running, slot := 0, 0
		for _, m := range ms {
			j := se.mjob(m)
			switch {
			case j.Status == model.StatusRunning:
				running++
			case j.Status == model.StatusQueued && se.s.WaitingFor(j) == model.WaitAPISlot:
				slot++
			}
		}
		return running == 1 && slot == 2
	})
	close(release)
	for _, m := range ms {
		se.waitReason(m, model.WaitProviderAuth)
	}
	if n := se.sends.Load(); n != 1 {
		t.Fatalf("%d requests, want 1", n)
	}
	for _, m := range ms {
		if j := se.mjob(m); j.Attempt != 0 {
			t.Fatalf("attempt used up: %+v", j)
		}
	}
}

// A verified provider: several jobs run; the first request gets the limit
// and the other jobs' requests, made after it, get the hold from the pool:
// nothing more is sent, every job is queued with the wait.
func TestSchedulerOtherRunningJobsDoNotTry(t *testing.T) {
	se := newSubEnv(t, nil)
	warm := se.material("warm.pdf")
	se.start()
	se.waitMaterial(warm, model.StatusDone) // the trial answered: verified
	var turn atomic.Int32
	se.mu.Lock()
	se.before = func(ctx context.Context, jobID string) {
		deadline := time.Now().Add(3 * time.Second)
		if turn.Add(1) == 1 {
			// The first one asks once all three are running.
			for turn.Load() < 3 && time.Now().Before(deadline) && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
			return
		}
		// The others ask only once the first one's signal holds the provider.
		for len(se.s.ProviderWaits()) == 0 && time.Now().Before(deadline) && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
	}
	se.mu.Unlock()
	coded := planErr("llm.test.plan_limit")
	se.setOutcome(func(string, int32) error { return PlanLimit("sub1", time.Time{}, "", coded) })
	ms := []model.Material{se.material("a.pdf"), se.material("b.pdf"), se.material("c.pdf")}
	for _, m := range ms {
		se.waitReason(m, model.WaitPlanLimit)
	}
	if n := se.sends.Load(); n != 2 { // the warm-up and the one that got the limit
		t.Fatalf("%d requests, want 2", n)
	}
	for _, m := range ms {
		j := se.mjob(m)
		if j.Attempt != 0 || j.Error == nil || !strings.Contains(*j.Error, "llm.test.plan_limit") {
			t.Fatalf("%+v", j)
		}
	}
	if turn.Load() < 3 {
		t.Fatalf("only %d runs started", turn.Load())
	}
}

// The daily budget does not hold a subscription provider's job; a keyed
// provider's job waits as before.
func TestSchedulerSubscriptionIgnoresTheBudget(t *testing.T) {
	se := newSubEnv(t, nil)
	in, hit, out, cur := 1.0, 0.1, 2.0, "CNY"
	if _, err := se.s.set.UpdateProvider(se.ctx, "deepseek", settings.ProviderInput{PriceInput: &in, PriceCacheHit: &hit, PriceOutput: &out, Currency: &cur}); err != nil {
		t.Fatal(err)
	}
	se.s.set.SetGeneral(se.ctx, model.GeneralSettings{DailyBudget: 0.5})
	se.s.Pool().RecordUsage(se.ctx, "deepseek", 4_000_000, 0, 0)
	if !se.s.Pool().BudgetExceeded(se.ctx) {
		t.Fatal("budget not exceeded")
	}
	m := se.material("a.pdf")
	se.start()
	se.waitMaterial(m, model.StatusDone)
	if !se.s.Pool().BudgetExceeded(se.ctx) {
		t.Fatal("budget changed")
	}
}

// A run that is cancelled during the wait signal is cancelled, not queued.
func TestSchedulerProviderWaitCancelled(t *testing.T) {
	se := newSubEnv(t, nil)
	block := make(chan struct{})
	se.before = func(ctx context.Context, jobID string) {
		select {
		case <-block:
		case <-ctx.Done():
		}
	}
	se.setOutcome(func(string, int32) error { return ProviderAuth("sub1", planErr("llm.test.sign_in_needed")) })
	m := se.material("a.pdf")
	se.start()
	j := se.waitMaterial(m, model.StatusRunning)
	if err := se.s.Cancel(j.ID); err != nil {
		t.Fatal(err)
	}
	if j = se.mjob(m); j.Status != model.StatusCancelled {
		t.Fatalf("%+v", j)
	}
	close(block)
	// The trial is free again: a retry starts at once.
	if err := se.s.DoAction(se.ctx, model.ScopeMaterial, m.ID, model.StageMaterialExtract, model.ActionRetry); err != nil {
		t.Fatal(err)
	}
	se.waitReason(m, model.WaitProviderAuth)
}
