// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Independent review, round 3, of C02 (per-currency costs and budgets).
// A failing test is a finding; a passing one is a guard. Helpers
// (reviewCurrency, poolSettings, mkProvider, newEnv) come from the earlier
// review files and the package's tests.

package sched

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"

	"lectureflow/internal/model"
	"lectureflow/internal/settings"
	"lectureflow/internal/state"
)

// r3LegacySetup: a priced provider without a currency (the legacy CNY
// convention), a CNY-labelled provider and a confirmed CNY budget of 1;
// the legacy provider has spent 2 today.
func r3LegacySetup(t *testing.T) (context.Context, *Pool, model.Provider, model.Provider, func() Usage) {
	t.Helper()
	st, set := poolSettings(t)
	ctx := context.Background()
	legacy := mkProvider(t, set, "legacy priced", 2, 1000, 1, 0, 0)
	other := mkProvider(t, set, "yuan", 2, 1000, 1, 0, 0)
	reviewCurrency(t, set, other, "CNY")
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"CNY": 1}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
	pool.RecordUsage(ctx, legacy.ID, 2_000_000, 0, 0)
	if !pool.BudgetExceededFor(ctx, other.ID) || !pool.BudgetExceededFor(ctx, legacy.ID) {
		t.Fatal("precondition: the legacy provider's 2 count against the CNY budget of 1")
	}
	today := func() Usage {
		u, err := pool.UsageToday(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	return ctx, pool, legacy, other, today
}

// R3-cny-delete (lead ruling): deleting a priced provider without a
// currency the same day records CNY, so today's CNY total and the CNY
// budget do not change.
func TestReviewC02R3LegacyProviderDeletedStaysCNY(t *testing.T) {
	ctx, pool, legacy, other, today := r3LegacySetup(t)
	if _, err := pool.set.DeleteProvider(ctx, legacy.ID); err != nil {
		t.Fatal(err)
	}
	v, ok, err := pool.st.GetKV(ctx, "provider_currency:"+legacy.ID)
	u := today()
	t.Logf("recorded %q (present %v, err %v); today %v unknown %v", v, ok, err, u.CostByCurrency, u.UnknownCosts)
	if !ok || v != "CNY" {
		t.Errorf("deleting a legacy priced provider recorded currency %q (present %v), want CNY", v, ok)
	}
	if u.CostByCurrency["CNY"] != 2 || len(u.UnknownCosts) != 0 {
		t.Errorf("after the deletion today's CNY is %v (unknown %v), want 2", u.CostByCurrency, u.UnknownCosts)
	}
	if !pool.BudgetExceededFor(ctx, other.ID) {
		t.Error("deleting the legacy provider loosened today's CNY budget")
	}
}

// R3-cny-clear (guard): a CNY-labelled provider keeps its currency when its
// prices are cleared.
func TestReviewC02R3LabelledProviderPricesClearedStaysCNY(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	p := mkProvider(t, set, "yuan", 2, 1000, 1, 0, 0)
	other := mkProvider(t, set, "yuan b", 2, 1000, 1, 0, 0)
	reviewCurrency(t, set, p, "CNY")
	reviewCurrency(t, set, other, "CNY")
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"CNY": 1}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
	pool.RecordUsage(ctx, p.ID, 2_000_000, 0, 0)
	if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{ClearPrices: true}); err != nil {
		t.Fatal(err)
	}
	if u, _ := pool.UsageToday(ctx); u.CostByCurrency["CNY"] != 2 || !pool.BudgetExceededFor(ctx, other.ID) {
		t.Errorf("labelled CNY provider after clearing prices: %v unknown %v", u.CostByCurrency, u.UnknownCosts)
	}
}

// R3-cny-run: a job run with a legacy priced provider records its cost as
// CNY, the bucket the pool and the budget use.
func TestReviewC02R3LegacyProviderRunRecordsCNY(t *testing.T) {
	sum := &fakeStage{name: model.StageSummary, res: ResourceAPI, run: func(ctx context.Context, id string, p func(float64)) error {
		ReportUsage(ctx, 1_000_000, 0, 0)
		return nil
	}}
	e := newEnv(t, nil, allInstant(sum)...)
	legacy := e.provider("legacy", 4, 0.30, 0.30, 0.30)
	e.assign(legacy.ID, "m", llmStages...)
	l := e.lecture()
	e.start()
	st := e.waitStatus(l.ID, model.StageSummary, model.StatusDone).Stats
	// (ReportUsage feeds the job's stats only; usage_daily is written by the
	// LLM client, covered for this provider by the round-2 pool test.)
	t.Logf("job: estimated_cost=%v cost_currency=%q cost_by_currency=%v unknown=%v; pool currency %q", st.EstimatedCost, st.CostCurrency, st.CostByCurrency, st.UnknownCosts, e.s.pool.currencyOf(legacy.ID))
	if st.CostCurrency != "CNY" || math.Abs(st.CostByCurrency["CNY"]-0.30) > 1e-9 || len(st.UnknownCosts) != 0 {
		t.Errorf("the job of a legacy priced provider is not recorded as CNY 0.30: %+v", st)
	}
	if c := e.s.pool.currencyOf(legacy.ID); c != "CNY" {
		t.Errorf("the pool files the same provider's spending under %q", c)
	}
}

// R3-old-legacy-retry: a job recorded before currencies existed, retried
// with the same legacy (CNY) provider. The old amount is kept apart as
// unknown (lead ruling, P1-1) and nothing is lost: old + new = total.
func TestReviewC02R3OldJobRetriedWithLegacyProvider(t *testing.T) {
	var attempt atomic.Int32
	sum := &fakeStage{name: model.StageSummary, res: ResourceAPI, run: func(ctx context.Context, id string, p func(float64)) error {
		if attempt.Add(1) == 1 {
			return Permanent(errors.New("review: the first attempt fails"))
		}
		ReportUsage(ctx, 1_000_000, 0, 0)
		return nil
	}}
	e := newEnv(t, nil, allInstant(sum)...)
	legacy := e.provider("legacy", 4, 0.20, 0.20, 0.20)
	e.assign(legacy.ID, "m", llmStages...)
	l := e.lecture()
	e.start()
	j := e.waitStatus(l.ID, model.StageSummary, model.StatusFailed)
	if err := e.st.SetJobStats(e.ctx, j.ID, model.JobStats{PromptTokens: 3000, Requests: 3, EstimatedCost: 0.30}); err != nil {
		t.Fatal(err)
	}
	if err := state.Retry(e.ctx, e.st, model.ScopeLecture, l.ID, model.StageSummary); err != nil {
		t.Fatal(err)
	}
	st := e.waitStatus(l.ID, model.StageSummary, model.StatusDone).Stats
	t.Logf("after the retry: estimated_cost=%v cost_currency=%q cost_by_currency=%v unknown=%v", st.EstimatedCost, st.CostCurrency, st.CostByCurrency, st.UnknownCosts)
	total := r2Sum(st.CostByCurrency)
	for _, v := range st.UnknownCosts {
		total += v
	}
	if math.Abs(total-0.50) > 1e-9 {
		t.Errorf("old 0.30 + new 0.20 = %v after the retry, want 0.50", total)
	}
	if len(st.UnknownCosts) != 1 || math.Abs(st.UnknownCosts[0]-0.30) > 1e-9 || math.Abs(st.CostByCurrency["CNY"]-0.20) > 1e-9 {
		t.Errorf("want unknown [0.30] and CNY 0.20, got unknown %v map %v", st.UnknownCosts, st.CostByCurrency)
	}
	if st.EstimatedCost != 0 || st.CostCurrency != "" {
		t.Errorf("a scalar with a currency label remains beside the unknown amount: %v %q", st.EstimatedCost, st.CostCurrency)
	}
}
