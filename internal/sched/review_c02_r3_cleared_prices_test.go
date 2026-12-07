// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Independent review, round 3, of C02: the two RED tests of finding P2-1
// (kept out of the worktree so its suite stays green). Copy this file into
// internal/sched next to review_c02_r3_sched_test.go (r3LegacySetup) and run
//   go test -count=1 -run 'TestReviewC02R3(LegacyProviderPricesCleared|PricesClearedFromTheForm)' ./internal/sched/
// The same scenarios hold the one daily budget on the baseline 2e6b2a9c.

package sched

import (
	"context"
	"testing"

	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

// R3-cny-clear: the same provider's prices are cleared the same day (it
// never had a currency). Its 2 of the day were priced and counted as CNY;
// before C02 they stayed in the one budget after the prices were cleared.
func TestReviewC02R3LegacyProviderPricesClearedStaysCNY(t *testing.T) {
	ctx, pool, legacy, other, today := r3LegacySetup(t)
	if _, err := pool.set.UpdateProvider(ctx, legacy.ID, settings.ProviderInput{ClearPrices: true}); err != nil {
		t.Fatal(err)
	}
	u := today()
	t.Logf("after clearing the prices: today %v unknown %v; CNY held %v", u.CostByCurrency, u.UnknownCosts, pool.BudgetExceededFor(ctx, other.ID))
	if u.CostByCurrency["CNY"] != 2 {
		t.Errorf("today's CNY is %v (unknown %v) after the legacy provider's prices were cleared, want 2", u.CostByCurrency, u.UnknownCosts)
	}
	if !pool.BudgetExceededFor(ctx, other.ID) {
		t.Error("clearing the legacy provider's prices loosened today's CNY budget (2 spent, limit 1)")
	}
}

// R3-form-clear: the settings form empties the three prices of a CNY
// provider; view_settings.js then sends clear_prices with currency "" (as
// before C02). The provider's 2 of the day were CNY; before C02 they stayed
// in the one daily budget after the prices were cleared.
func TestReviewC02R3PricesClearedFromTheFormStayInBudget(t *testing.T) {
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
	if !pool.BudgetExceededFor(ctx, other.ID) {
		t.Fatal("precondition")
	}
	empty := ""
	if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{ClearPrices: true, Currency: &empty}); err != nil {
		t.Fatal(err)
	}
	u, _ := pool.UsageToday(ctx)
	t.Logf("after the form cleared the prices: today %v unknown %v; CNY held %v", u.CostByCurrency, u.UnknownCosts, pool.BudgetExceededFor(ctx, other.ID))
	if u.CostByCurrency["CNY"] != 2 {
		t.Errorf("today's CNY is %v (unknown %v) after the prices were cleared, want 2", u.CostByCurrency, u.UnknownCosts)
	}
	if !pool.BudgetExceededFor(ctx, other.ID) {
		t.Error("clearing a CNY provider's prices from the form released today's CNY budget (2 spent, limit 1)")
	}
}
