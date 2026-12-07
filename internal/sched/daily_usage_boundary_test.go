// SPDX-License-Identifier: AGPL-3.0-or-later
package sched

import (
	"context"
	"maps"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

// Pause before the database transaction acquires its snapshot.
type beforeUsageReadBarrier struct {
	db.Store
	arm            atomic.Bool
	ready, release chan struct{}
}

func (s *beforeUsageReadBarrier) Tx(ctx context.Context, fn func(db.Store) error) error {
	if s.arm.CompareAndSwap(true, false) {
		close(s.ready)
		<-s.release
	}
	return s.Store.Tx(ctx, fn)
}
func TestUsageSnapshotAcrossMidnight(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	p := mkProvider(t, set, "overnight", 4, 0, 1, 0, 0)
	reviewCurrency(t, set, p, "USD")
	// The edit uses the real local date directly. Put the old side of the
	// simulated midnight immediately before that date so both clocks agree after the flip.
	wall := time.Now()
	today := time.Date(wall.Year(), wall.Month(), wall.Day(), 0, 0, 0, 0, time.Local)
	clock := newFakeNow(today.Add(-time.Millisecond))
	b := &beforeUsageReadBarrier{Store: st, ready: make(chan struct{}), release: make(chan struct{})}
	pool := NewPoolWithSettings(b, set, PoolOptions{Now: clock.Now})
	pool.RecordUsage(ctx, p.ID, 2_000_000, 0, 0)
	b.arm.Store(true)
	type result struct {
		u   Usage
		err error
	}
	resultCh := make(chan result, 1)
	go func() { u, err := pool.UsageToday(ctx); resultCh <- result{u, err} }()
	select {
	case <-b.ready:
	case <-time.After(5 * time.Second):
		t.Fatal("reader did not reach date barrier")
	}
	clock.Set(today)
	cny := "CNY"
	_, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{Currency: &cny})
	close(b.release)
	if err != nil {
		t.Fatal(err)
	}
	res := <-resultCh
	if res.err != nil {
		t.Fatal(res.err)
	}
	if res.u.Requests == 0 && len(res.u.CostByCurrency) == 0 {
		return
	} // a new-day snapshot would also be valid
	if res.u.Requests != 1 || !maps.Equal(res.u.CostByCurrency, map[string]float64{"USD": 2}) {
		t.Fatalf("before midnight: 2 USD; new day: empty; overlapping reader: requests=%d costs=%v", res.u.Requests, res.u.CostByCurrency)
	}
}

func TestLegacyUnpricedRowSurvivesPriceAddition(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	p := mkProvider(t, set, "old", 4, 0)
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	// Pre-counter rows are in the supported database format: the old
	// provider had no price and was known to have an unpriced request.
	if err := st.AddUsageDaily(ctx, model.UsageDaily{Day: dayKey(time.Now()), ProviderID: p.ID, Requests: 1, PromptTokens: 1_000_000}); err != nil {
		t.Fatal(err)
	}
	u, err := pool.UsageToday(ctx)
	if err != nil || u.Unpriced != 1 || len(u.CostByCurrency) > 0 {
		t.Fatalf("fixture %+v %v", u, err)
	}
	usd := "USD"
	one, zero := 1.0, 0.0
	if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{Currency: &usd, PriceInput: &one, PriceOutput: &zero, PriceCacheHit: &zero}); err != nil {
		t.Fatal(err)
	}
	pool.RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
	u, err = pool.UsageToday(ctx)
	if err != nil || !maps.Equal(u.CostByCurrency, map[string]float64{"USD": 1}) || u.Unpriced != 1 || u.Requests != 2 {
		t.Fatalf("one historical unpriced + one priced: requests=%d costs=%v unpriced=%d err=%v", u.Requests, u.CostByCurrency, u.Unpriced, err)
	}
}

func TestBudgetAfterLastPricedProviderDeleted(t *testing.T) {
	ctx := context.Background()
	st, set := poolSettings(t)
	p := mkProvider(t, set, "only", 4, 0, 1, 0, 0)
	reviewCurrency(t, set, p, "USD")
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"USD": 1}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	pool.RecordUsage(ctx, p.ID, 2_000_000, 0, 0)
	if !pool.BudgetExceeded(ctx) {
		t.Fatal("expected initial USD limit hit")
	}
	if _, err := set.DeleteProvider(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	u, err := pool.UsageToday(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hit := pool.BudgetExceeded(ctx)
	if !maps.Equal(u.CostByCurrency, map[string]float64{"USD": 2}) || !hit || u.EstimatedCost == nil || *u.EstimatedCost != 2 {
		t.Fatalf("after deletion: totals=%v limit=%v hit=%v scalar=%v", u.CostByCurrency, set.General().DailyBudgets, hit, u.EstimatedCost)
	}
}

func TestSettingsEditInvalidatesUsageCache(t *testing.T) {
	ctx := context.Background()
	st, set := poolSettings(t)
	p := mkProvider(t, set, "free", 4, 0, 0, 0, 0)
	reviewCurrency(t, set, p, "USD")
	pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: time.Hour})
	pool.RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
	if _, err := pool.cachedUsage(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{ClearPrices: true}); err != nil {
		t.Fatal(err)
	}
	pool.mu.Lock()
	valid := pool.spentOK
	pool.mu.Unlock()
	if valid {
		t.Fatal("settings edit left old usage cache valid")
	}
	cached, err := pool.cachedUsage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := pool.UsageToday(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(cached.CostByCurrency, fresh.CostByCurrency) || cached.Unpriced != fresh.Unpriced {
		t.Fatalf("after completed settings edit: cached=%v unpriced=%d fresh=%v unpriced=%d", cached.CostByCurrency, cached.Unpriced, fresh.CostByCurrency, fresh.Unpriced)
	}
}
