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

func TestModelTariffUsesItsOwnCurrencyAndBudget(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	p := mkProvider(t, set, "tariff", 4, 0, 2, 0, 0)
	peer := mkProvider(t, set, "yuan", 4, 0, 1, 0, 0)
	reviewCurrency(t, set, peer, "CNY")
	usd := "USD"
	tariff := `{"timezone":"UTC","peak_windows":[],"models":{"yuan-model":{"input":7,"input_cache_hit":0,"output":0,"currency":"CNY"}}}`
	if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{Currency: &usd, Tariff: &tariff, RequireCurrency: true}); err != nil {
		t.Fatal(err)
	}
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"USD": 5, "CNY": 5}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	now := time.Now()
	for modelName, want := range map[string]string{"fallback": "USD", "yuan-model": "CNY"} {
		cost, cur, ok := set.RequestCost(p.ID, modelName, now, 1_000_000, 0, 0)
		if !ok || cur != want {
			t.Fatalf("pricing precondition: %s %g %s", modelName, cost, cur)
		}
		pool.RecordRequest(ctx, p.ID, modelName, now, 1_000_000, 0, 0)
	}
	u, err := pool.UsageToday(ctx)
	if err != nil {
		t.Fatal(err)
	}
	usdHit, cnyHit := pool.BudgetExceededFor(ctx, p.ID), pool.BudgetExceededFor(ctx, peer.ID)
	if !maps.Equal(u.CostByCurrency, map[string]float64{"USD": 2, "CNY": 7}) || usdHit || !cnyHit || !pool.BudgetExceededForModel(ctx, p.ID, "yuan-model") {
		t.Fatalf("pricing=2 USD + 7 CNY, ledger=%v USD gate=%v CNY gate=%v", u.CostByCurrency, usdHit, cnyHit)
	}
	for _, tc := range []struct {
		model   string
		blocked bool
	}{{"yuan-model", true}, {"fallback", false}} {
		req, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		release, err := pool.AcquireModel(req, p.ID, tc.model)
		cancel()
		if release != nil {
			release()
		}
		if tc.blocked && err != context.DeadlineExceeded || !tc.blocked && err != nil {
			t.Fatalf("AcquireModel(%s): %v", tc.model, err)
		}
	}
}

func TestFreeRequestSurvivesPriceRemoval(t *testing.T) {
	for _, action := range []string{"remove prices", "delete provider"} {
		t.Run(action, func(t *testing.T) {
			st, set := poolSettings(t)
			ctx := context.Background()
			p := mkProvider(t, set, "free", 4, 0, 0, 0, 0)
			reviewCurrency(t, set, p, "USD")
			pool := NewPoolWithSettings(st, set, PoolOptions{})
			pool.RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
			want := map[string]float64{"USD": 0}
			before, err := pool.UsageToday(ctx)
			if err != nil || !maps.Equal(before.CostByCurrency, want) || before.Unpriced != 0 {
				t.Fatalf("precondition: %+v %v", before, err)
			}
			if action == "remove prices" {
				_, err = set.UpdateProvider(ctx, p.ID, settings.ProviderInput{ClearPrices: true})
			} else {
				_, err = set.DeleteProvider(ctx, p.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			after, err := pool.UsageToday(ctx)
			if err != nil || !maps.Equal(after.CostByCurrency, want) || after.Unpriced != 0 {
				t.Fatalf("before=%v after=%v requests=%d unpriced=%d err=%v", before.CostByCurrency, after.CostByCurrency, after.Requests, after.Unpriced, err)
			}
		})
	}
}

func TestRunningJobRecordsCurrencyOfEachResponse(t *testing.T) {
	var e *env
	var providerID string
	stage := &fakeStage{name: model.StageSummary, res: ResourceAPI, run: func(ctx context.Context, id string, progress func(float64)) error {
		for _, currency := range []string{"USD", "CNY"} {
			price := 1.0
			if currency == "CNY" {
				price = 7
			}
			if _, err := e.s.set.UpdateProvider(ctx, providerID, settings.ProviderInput{Currency: &currency, PriceInput: &price}); err != nil {
				return err
			}
			estimate := e.s.Pool().RecordRequestCost(ctx, providerID, "model-a", time.Now(), 1_000_000, 0, 0)
			ReportRequestEstimate(ctx, 1_000_000, 0, 0, estimate)
		}
		return nil
	}}
	e = newEnv(t, nil, allInstant(stage)...)
	p := e.provider("billing", 4, 1, 0, 0)
	providerID = p.ID
	reviewCurrency(t, e.s.set, p, "USD")
	e.assign(providerID, "model-a", llmStages...)
	l := e.lecture()
	e.start()
	e.waitStatus(l.ID, model.StageSummary, model.StatusDone)
	j := e.lj(l.ID, model.StageSummary)
	u, err := e.s.Pool().UsageToday(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]float64{"USD": 1, "CNY": 7}
	if !maps.Equal(u.CostByCurrency, want) || !maps.Equal(j.Stats.CostByCurrency, want) {
		t.Fatalf("daily=%v job=%v job_requests=%d", u.CostByCurrency, j.Stats.CostByCurrency, j.Stats.Requests)
	}
}

// Stop once after a real SQLite read has committed, before its caller can publish the cache.
type afterUsageReadBarrier struct {
	db.Store
	arm            atomic.Bool
	ready, release chan struct{}
}

func (s *afterUsageReadBarrier) Tx(ctx context.Context, fn func(db.Store) error) error {
	err := s.Store.Tx(ctx, fn)
	if s.arm.CompareAndSwap(true, false) {
		close(s.ready)
		<-s.release
	}
	return err
}
func TestRecordingInvalidatesInFlightBudgetSnapshot(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	p := mkProvider(t, set, "writer", 4, 0, 1, 0, 0)
	reviewCurrency(t, set, p, "USD")
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"USD": 2}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	s := &afterUsageReadBarrier{Store: st, ready: make(chan struct{}), release: make(chan struct{})}
	pool := NewPoolWithSettings(s, set, PoolOptions{BudgetCacheTTL: time.Hour})
	pool.RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
	s.arm.Store(true)
	first := make(chan bool, 1)
	go func() { first <- pool.BudgetExceededFor(ctx, p.ID) }()
	select {
	case <-s.ready:
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot did not return")
	}
	pool.RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
	close(s.release)
	old := <-first
	if !pool.BudgetExceededFor(ctx, p.ID) {
		t.Fatalf("in-flight result %v poisoned next check", old)
	}
	t.Logf("overlap returned %v; next call blocked using the 2 USD ledger", old)
}

func TestPriceEditAndDeletionPreserveCurrencyBuckets(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	p := mkProvider(t, set, "paid", 4, 0, 1, 0, 0)
	peer := mkProvider(t, set, "peer", 4, 0, 1, 0, 0)
	reviewCurrency(t, set, p, "USD")
	reviewCurrency(t, set, peer, "USD")
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"USD": 3, "CNY": 10}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	pool.RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
	three := 3.0
	if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{PriceInput: &three}); err != nil {
		t.Fatal(err)
	}
	pool.RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
	reviewCurrency(t, set, p, "CNY")
	pool.RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
	if _, err := set.DeleteProvider(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	u, err := pool.UsageToday(ctx)
	if err != nil || !maps.Equal(u.CostByCurrency, map[string]float64{"USD": 4, "CNY": 3}) || !pool.BudgetExceededFor(ctx, peer.ID) || u.Requests != 3 {
		t.Fatalf("%+v err=%v", u, err)
	}
}
