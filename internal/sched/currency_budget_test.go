// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"context"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

func TestBudgetIsIndependentByCurrency(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	cny := mkProvider(t, set, "CNY priced", 2, 1000, 1, 0, 0)
	usd := mkProvider(t, set, "USD priced", 2, 1000, 1, 0, 0)
	cy, us := "CNY", "USD"
	if _, err := set.UpdateProvider(ctx, cny.ID, settings.ProviderInput{Currency: &cy}); err != nil {
		t.Fatal(err)
	}
	if _, err := set.UpdateProvider(ctx, usd.ID, settings.ProviderInput{Currency: &us}); err != nil {
		t.Fatal(err)
	}
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"CNY": 1, "USD": 2}}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	if pool.BudgetExceededFor(ctx, cny.ID) || pool.BudgetExceededFor(ctx, usd.ID) {
		t.Fatal("empty budget")
	}
	// Spending in CNY cannot hold USD requests.
	pool.RecordUsage(ctx, cny.ID, 1_000_000, 0, 0)
	if !pool.BudgetExceededFor(ctx, cny.ID) || pool.BudgetExceededFor(ctx, usd.ID) {
		t.Fatal("currency budget crossed")
	}
	deadline, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if release, err := pool.Acquire(deadline, usd.ID); err != nil {
		t.Fatalf("USD should pass: %v", err)
	} else {
		release()
	}
	if release, err := pool.Acquire(deadline, cny.ID); err == nil {
		release()
		t.Fatal("CNY should wait")
	}
	pool.RecordUsage(ctx, usd.ID, 2_000_000, 0, 0)
	if !pool.BudgetExceededFor(ctx, usd.ID) {
		t.Fatal("USD budget not enforced")
	}
	if usage, err := pool.UsageToday(ctx); err != nil || usage.EstimatedCost != nil || usage.CostByCurrency["CNY"] != 1 || usage.CostByCurrency["USD"] != 2 {
		t.Fatalf("mixed today must keep both amounts without a scalar: %+v, %v", usage, err)
	}
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"CNY": 1}}); err != nil {
		t.Fatal(err)
	}
	if pool.BudgetExceededFor(ctx, usd.ID) {
		t.Fatal("unset USD budget should not limit")
	}
}

func TestLegacyBudgetUsesKnownCurrency(t *testing.T) {
	_, set := poolSettings(t)
	ctx := context.Background()
	provider := mkProvider(t, set, "dollar", 2, 1000, 1, 0, 0)
	usd := "USD"
	if _, err := set.UpdateProvider(ctx, provider.ID, settings.ProviderInput{Currency: &usd}); err != nil {
		t.Fatal(err)
	}
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudget: 3}); err != nil {
		t.Fatal(err)
	}
	g := set.General()
	if g.DailyBudget != 3 || len(g.DailyBudgets) != 1 || g.DailyBudgets["USD"] != 3 {
		t.Fatalf("legacy budget lost: %+v", g)
	}
	g.DailyBudgets["USD"] = 5
	if err := set.SetGeneral(ctx, g); err != nil {
		t.Fatal(err)
	}
	if updated := set.General(); updated.DailyBudget != 5 || updated.DailyBudgets["USD"] != 5 {
		t.Fatalf("legacy alias stale: %+v", updated)
	}
}

func TestLegacyBudgetCoversCurrencyPricedLater(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	provider := mkProvider(t, set, "future dollar", 2, 1000)
	if err := st.SetKV(ctx, model.KVSettingsGeneral, `{"keep_original_media":true,"notifications":true,"daily_budget":5}`); err != nil {
		t.Fatal(err)
	}
	if err := set.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if set.General().DailyBudgets["CNY"] != 5 {
		t.Fatalf("legacy fallback lost before pricing: %v", set.General().DailyBudgets)
	}
	usd := "USD"
	one, zero := 1.0, 0.0
	if _, err := set.UpdateProvider(ctx, provider.ID, settings.ProviderInput{Currency: &usd, PriceInput: &one, PriceCacheHit: &zero, PriceOutput: &zero}); err != nil {
		t.Fatal(err)
	}
	if got := set.General().DailyBudgets["USD"]; got != 5 {
		t.Fatalf("late USD budget = %v", got)
	}
}

func TestLegacyBudgetSurvivesProviderDeletion(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	cny := mkProvider(t, set, "yuan", 2, 1000, 1, 0, 0)
	usd := mkProvider(t, set, "dollar", 2, 1000, 1, 0, 0)
	reviewCurrency(t, set, cny, "CNY")
	reviewCurrency(t, set, usd, "USD")
	if err := st.SetKV(ctx, model.KVSettingsGeneral, `{"keep_original_media":true,"notifications":true,"daily_budget":5}`); err != nil {
		t.Fatal(err)
	}
	if err := set.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := set.DeleteProvider(ctx, cny.ID); err != nil {
		t.Fatal(err)
	}
	g := set.General()
	if g.DailyBudgets["CNY"] != 5 || g.DailyBudgets["USD"] != 5 {
		t.Fatalf("budgets moved after deletion: %v", g.DailyBudgets)
	}
}

func TestUnpricedNoticeOnlyCountsBudgetedCurrencies(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	cny := mkProvider(t, set, "priced yuan", 2, 1000, 1, 0, 0)
	usd := mkProvider(t, set, "unpriced dollar", 2, 1000)
	reviewCurrency(t, set, cny, "CNY")
	reviewCurrency(t, set, usd, "USD")
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"CNY": 1}}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
	pool.RecordUsage(ctx, usd.ID, 1000, 0, 100)
	if got := pool.BudgetUnpriced(ctx); got != 0 {
		t.Fatalf("unbudgeted USD requests raised the warning: %d", got)
	}
}

func TestUsageTodayKeepsUnattributedHistoricalAmount(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	if err := st.AddUsageDaily(ctx, model.UsageDaily{
		ProviderID: "removed-before-currency-archive", Day: dayKey(time.Now()), Requests: 1, EstimatedCost: 0.7,
	}); err != nil {
		t.Fatal(err)
	}
	u, err := NewPoolWithSettings(st, set, PoolOptions{}).UsageToday(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if u.EstimatedCost != nil || len(u.CostByCurrency) != 0 || len(u.UnknownCosts) != 1 || u.UnknownCosts[0] != 0.7 {
		t.Fatalf("historical amount must stay unknown: %+v", u)
	}
}

func TestHeldCurrencyResumesAfterItsBudgetIsRaised(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	cny := mkProvider(t, set, "yuan", 2, 1000, 1, 0, 0)
	usd := mkProvider(t, set, "dollar", 2, 1000, 1, 0, 0)
	reviewCurrency(t, set, cny, "CNY")
	reviewCurrency(t, set, usd, "USD")
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"CNY": 1, "USD": 1}}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1, BudgetPoll: 20 * time.Millisecond})
	pool.RecordUsage(ctx, cny.ID, 2_000_000, 0, 0)
	pool.RecordUsage(ctx, usd.ID, 2_000_000, 0, 0)
	if !pool.BudgetExceededFor(ctx, cny.ID) || !pool.BudgetExceededFor(ctx, usd.ID) {
		t.Fatal("precondition: both currencies should be held")
	}
	deadline, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		release, err := pool.Acquire(deadline, cny.ID)
		if release != nil {
			release()
		}
		result <- err
	}()
	select {
	case err := <-result:
		t.Fatalf("CNY request passed its old limit early: %v", err)
	case <-time.After(60 * time.Millisecond):
	}
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"CNY": 3, "USD": 1}}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("CNY request did not resume: %v", err)
		}
	case <-deadline.Done():
		t.Fatal("CNY request stayed held after its budget was raised")
	}
	if pool.BudgetExceededFor(ctx, cny.ID) || !pool.BudgetExceededFor(ctx, usd.ID) {
		t.Fatal("raising CNY limit also changed the USD gate")
	}
}
