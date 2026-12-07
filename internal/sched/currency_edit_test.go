// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"context"
	"maps"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

func TestCurrencyEditKeepsEarlierSpend(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	spent := mkProvider(t, set, "spent", 2, 1000, 1, 0, 0)
	usdPeer := mkProvider(t, set, "usd peer", 2, 1000, 1, 0, 0)
	usd, cny := "USD", "CNY"
	for _, id := range []string{spent.ID, usdPeer.ID} {
		if _, err := set.UpdateProvider(ctx, id, settings.ProviderInput{Currency: &usd}); err != nil {
			t.Fatal(err)
		}
	}
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"USD": 1, "CNY": 10}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
	pool.RecordUsage(ctx, spent.ID, 2_000_000, 0, 0)
	if !pool.BudgetExceededFor(ctx, usdPeer.ID) {
		t.Fatal("precondition: USD budget should be exceeded")
	}
	if _, err := set.UpdateProvider(ctx, spent.ID, settings.ProviderInput{Currency: &cny}); err != nil {
		t.Fatal(err)
	}
	u, err := pool.UsageToday(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if u.CostByCurrency["USD"] != 2 || u.CostByCurrency["CNY"] != 0 || !pool.BudgetExceededFor(ctx, usdPeer.ID) {
		t.Errorf("earlier USD spend moved after currency edit: by_currency=%v USD_budget_exceeded=%v", u.CostByCurrency, pool.BudgetExceededFor(ctx, usdPeer.ID))
	}
}

func TestCurrencyEditRoundTrip(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	p := mkProvider(t, set, "edited", 2, 1000, 1, 0, 0)
	usd, cny, none := "USD", "CNY", ""
	edit := func(in settings.ProviderInput) {
		t.Helper()
		if _, err := set.UpdateProvider(ctx, p.ID, in); err != nil {
			t.Fatal(err)
		}
	}
	edit(settings.ProviderInput{Currency: &usd})
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"USD": 1, "CNY": 20}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	record := func(n int64) { pool.RecordUsage(ctx, p.ID, n*1_000_000, 0, 13) }
	check := func(want map[string]float64, requests, unpriced int64) {
		t.Helper()
		u, err := pool.UsageToday(ctx)
		if err != nil || !maps.Equal(u.CostByCurrency, want) || u.Requests != requests || u.CompletionTokens != requests*13 || u.Unpriced != unpriced || len(u.UnknownCosts) != 0 {
			t.Fatalf("got %+v, %v; want %v, %d requests, %d unpriced", u, err, want, requests, unpriced)
		}
		if len(want) > 1 && u.EstimatedCost != nil {
			t.Fatalf("mixed scalar %v", *u.EstimatedCost)
		}
	}
	record(2)
	edit(settings.ProviderInput{Currency: &cny})
	check(map[string]float64{"USD": 2}, 1, 0)
	if !pool.BudgetExceeded(ctx) || pool.BudgetExceededFor(ctx, p.ID) {
		t.Fatal("USD remains over budget while the provider can spend CNY")
	}
	record(3)
	edit(settings.ProviderInput{Currency: &usd})
	record(4)
	check(map[string]float64{"USD": 6, "CNY": 3}, 3, 0)
	// A priced provider with a blank currency follows the legacy CNY convention.
	edit(settings.ProviderInput{Currency: &none})
	record(5)
	// Without prices or a currency this request contributes only tokens.
	edit(settings.ProviderInput{ClearPrices: true})
	record(9)
	check(map[string]float64{"USD": 6, "CNY": 8}, 5, 1)
	one, zero := 1.0, 0.0
	edit(settings.ProviderInput{Currency: &usd, PriceInput: &one, PriceCacheHit: &zero, PriceOutput: &zero})
	record(1)
	check(map[string]float64{"USD": 7, "CNY": 8}, 6, 1)
	if !pool.BudgetExceededFor(ctx, p.ID) {
		t.Fatal("returning to USD did not restore the USD gate")
	}
}

func TestCurrencyEditConcurrentRecordUsage(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	p := mkProvider(t, set, "concurrent", 2, 1000, 1, 0, 0)
	usd, cny := "USD", "CNY"
	if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{Currency: &usd}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
	const rounds = 30
	var wg sync.WaitGroup
	for i := range rounds {
		// At each barrier all writers, the edit and the snapshot contend. One
		// request costs exactly 1 USD or 7 CNY, so every snapshot is checkable
		// without assuming which goroutine acquired the DB connection first.
		currency, price := &cny, 7.0
		if i%2 == 1 {
			currency, price = &usd, 1
		}
		start := make(chan struct{})
		wg.Go(func() {
			<-start
			if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{Currency: currency, PriceInput: &price}); err != nil {
				t.Error(err)
			}
		})
		for range 3 {
			wg.Go(func() {
				<-start
				pool.RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
			})
		}
		wg.Go(func() {
			<-start
			u, err := pool.UsageToday(ctx)
			if err != nil || u.CostByCurrency["USD"]+u.CostByCurrency["CNY"]/7 != float64(u.Requests) {
				t.Errorf("inconsistent snapshot: %+v, %v", u, err)
			}
		})
		close(start)
		wg.Wait()
	}
	u, err := pool.UsageToday(ctx)
	if err != nil || u.Requests != 3*rounds || u.PromptTokens != 3*rounds*1_000_000 || u.CostByCurrency["USD"]+u.CostByCurrency["CNY"]/7 != 3*rounds {
		t.Fatalf("lost or mislabelled concurrent spend: %+v, %v", u, err)
	}
}

func TestCurrencyEditLocalDayRollover(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	p := mkProvider(t, set, "overnight", 2, 1000, 1, 0, 0)
	usd, cny := "USD", "CNY"
	if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{Currency: &usd}); err != nil {
		t.Fatal(err)
	}
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"USD": 1, "CNY": 2}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	today := time.Now()
	clock := newFakeNow(nextMidnight(today).Add(-time.Second))
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: clock.Now, BudgetCacheTTL: time.Hour})
	pool.RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
	if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{Currency: &cny}); err != nil {
		t.Fatal(err)
	}
	pool.RecordUsage(ctx, p.ID, 2_000_000, 0, 0)
	if !pool.BudgetExceededFor(ctx, p.ID) {
		t.Fatal("expected CNY budget hit before midnight")
	}
	clock.Set(nextMidnight(today))
	if pool.BudgetExceeded(ctx) {
		t.Fatal("yesterday's spend or budget cache carried over at midnight")
	}
	pool.RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
	u, err := pool.UsageToday(ctx)
	if err != nil || !maps.Equal(u.CostByCurrency, map[string]float64{"CNY": 1}) || u.Requests != 1 || pool.BudgetExceeded(ctx) {
		t.Fatalf("new day includes old estimates: %+v, %v", u, err)
	}
}

func TestCurrencyEditRollbackAndReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "usage.db")
	sqlDB, err := db.OpenDB(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	st := db.New(sqlDB)
	set, err := settings.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := mkProvider(t, set, "rollback", 2, 1000, 1, 0, 0)
	usd, cny := "USD", "CNY"
	if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{Currency: &usd}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	pool.RecordUsage(ctx, p.ID, 2_000_000, 0, 0)
	if _, err := sqlDB.Exec(`CREATE TEMP TRIGGER fail_reset BEFORE UPDATE OF estimated_cost ON usage_daily
		BEGIN SELECT RAISE(ABORT, 'cannot reset cost'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{Currency: &cny}); err == nil {
		t.Fatal("expected reset to fail")
	}
	stored, err := st.GetProvider(ctx, p.ID)
	if err != nil || stored.Currency == nil || *stored.Currency != usd {
		t.Fatalf("provider update survived rollback: currency %v, %v", stored.Currency, err)
	}
	u, err := pool.UsageToday(ctx)
	if err != nil || !maps.Equal(u.CostByCurrency, map[string]float64{"USD": 2}) {
		t.Fatalf("partial freeze: %+v, %v", u, err)
	}
	if _, err := sqlDB.Exec("DROP TRIGGER fail_reset"); err != nil {
		t.Fatal(err)
	}
	if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{Currency: &cny}); err != nil {
		t.Fatal(err)
	}
	pool.RecordUsage(ctx, p.ID, 3_000_000, 0, 0)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	set, err = settings.Open(ctx, reopened, nil)
	if err != nil {
		t.Fatal(err)
	}
	u, err = NewPoolWithSettings(reopened, set, PoolOptions{}).UsageToday(ctx)
	if err != nil || !maps.Equal(u.CostByCurrency, map[string]float64{"USD": 2, "CNY": 3}) || u.Requests != 2 {
		t.Fatalf("persisted split after retry: %+v, %v", u, err)
	}
}
