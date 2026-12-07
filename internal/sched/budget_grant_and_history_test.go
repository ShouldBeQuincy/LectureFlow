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

func TestQueuedGrantRechecksModelBudget(t *testing.T) {
	for _, edit := range []bool{false, true} {
		name := "same currency"
		if edit {
			name = "model changes currency"
		}
		t.Run(name, func(t *testing.T) {
			st, set := poolSettings(t)
			ctx := context.Background()
			p := mkProvider(t, set, "one slot", 1, 0, 1, 0, 0)
			peer := mkProvider(t, set, "peer", 1, 0, 1, 0, 0)
			reviewCurrency(t, set, p, "USD")
			reviewCurrency(t, set, peer, "CNY")
			if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"USD": 1, "CNY": 1}, DailyBudgetsConfirmed: true}); err != nil {
				t.Fatal(err)
			}
			pool := NewPoolWithSettings(st, set, PoolOptions{})
			held, err := pool.Acquire(ctx, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer held()
			req, cancel := context.WithTimeout(jobCtx("queued"), 4*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				grant, err := pool.AcquireModel(req, p.ID, "target")
				if grant != nil {
					grant()
				}
				done <- err
			}()
			pp := pool.provider(p.ID)
			for {
				pp.mu.Lock()
				n := len(pp.waiters)
				pp.mu.Unlock()
				if n == 1 {
					break
				}
				if req.Err() != nil {
					t.Fatal("request did not enter slot queue")
				}
				time.Sleep(time.Millisecond)
			}
			if edit {
				pool.RecordUsage(ctx, peer.ID, 1_000_000, 0, 0)
				tf := `{"timezone":"UTC","peak_windows":[],"models":{"target":{"input":1,"input_cache_hit":0,"output":0,"currency":"CNY"}}}`
				if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{Tariff: &tf}); err != nil {
					t.Fatal(err)
				}
			} else {
				pool.RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
			}
			if !pool.BudgetExceededForModel(ctx, p.ID, "target") {
				t.Fatal("budget was not reached before releasing slot")
			}
			held()
			tick := time.NewTicker(time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case err := <-done:
					if err == nil {
						t.Fatalf("slot granted after committed %s limit; budget already hit before release", pool.BudgetCurrencyFor(p.ID, "target"))
					}
					if err != context.Canceled {
						t.Fatal(err)
					}
					return
				case <-tick.C:
					if pool.BudgetBlocked("queued") {
						active, _ := pp.status()
						if active != 0 {
							t.Fatalf("budget waiter retained %d slot(s)", active)
						}
						cancel()
					}
				}
			}
		})
	}
}

func TestRetryKeepsHistoricalScalarRemainder(t *testing.T) {
	r := &run{stats: model.JobStats{EstimatedCost: 3, CostByCurrency: map[string]float64{"USD": 1}}}
	ReportRequestEstimate(WithStatsSink(context.Background(), r), 100, 0, 0, model.RequestEstimate{Priced: true, Amount: 1, Currency: "USD"})
	if r.stats.RestoreRecordedCost() || r.stats.EstimatedCost != 0 {
		t.Fatalf("reopening normalized stats changed the amount: %+v", r.stats)
	}
	if r.stats.CostByCurrency["USD"] != 2 || len(r.stats.UnknownCosts) != 1 || r.stats.UnknownCosts[0] != 2 {
		t.Fatalf("after retry of scalar=3 USD bucket=1 plus 1 USD: known=%v unknown=%v scalar=%v", r.stats.CostByCurrency, r.stats.UnknownCosts, r.stats.EstimatedCost)
	}
}

func TestLegacyCostRecorderKeepsUnknownAmountAcrossEdit(t *testing.T) {
	var e *env
	var id string
	stage := &fakeStage{name: model.StageSummary, res: ResourceAPI, run: func(ctx context.Context, _ string, _ func(float64)) error {
		amount, priced := e.s.Pool().RecordRequest(ctx, id, "m", time.Now(), 1_000_000, 0, 0)
		cny := "CNY"
		if _, err := e.s.set.UpdateProvider(ctx, id, settings.ProviderInput{Currency: &cny}); err != nil {
			return err
		}
		ReportUsageCost(ctx, 1_000_000, 0, 0, amount, priced)
		return nil
	}}
	e = newEnv(t, nil, allInstant(stage)...)
	p := e.provider("legacy-recorder", 1, 1, 0, 0)
	id = p.ID
	reviewCurrency(t, e.s.set, p, "USD")
	e.assign(id, "m", llmStages...)
	l := e.lecture()
	e.start()
	e.waitStatus(l.ID, model.StageSummary, model.StatusDone)
	j := e.lj(l.ID, model.StageSummary)
	u, err := e.s.Pool().UsageToday(e.ctx)
	if err != nil || u.CostByCurrency["USD"] != 1 {
		t.Fatalf("ledger precondition=%v err=%v", u.CostByCurrency, err)
	}
	if len(j.Stats.CostByCurrency) != 0 || len(j.Stats.UnknownCosts) != 1 || j.Stats.UnknownCosts[0] != 1 || j.Stats.EstimatedCost != 0 {
		t.Fatalf("legacy recorder: committed=%v job=%v", u.CostByCurrency, j.Stats.CostByCurrency)
	}
}

func TestDeletedSubscriptionStaysOutsideMeteredUsage(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	p := insertSubProvider(t, st, set, "cxplan", model.ProviderChatGPTPlan)
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	r := &run{}
	amount := 0.25
	if err := pool.RecordSubscriptionRequest(WithStatsSink(ctx, r), SubscriptionUsage{ProviderID: p.ID, PromptTokens: 500, EquivCost: &amount, EquivCurrency: "USD"}); err != nil {
		t.Fatal(err)
	}
	u, err := pool.UsageToday(ctx)
	if err != nil || u.BudgetRequests != 0 || u.Requests != 1 {
		t.Fatalf("precondition %+v %v", u, err)
	}
	if r.stats.UnpricedRequests != 0 || r.stats.Requests != 1 || r.stats.PromptTokens != 500 || len(r.stats.UnknownCosts) != 0 || len(r.stats.CostByCurrency) != 0 {
		t.Errorf("live subscription: job unpriced=%d, daily budget requests=%d, daily unpriced=%d", r.stats.UnpricedRequests, u.BudgetRequests, u.Unpriced)
	}
	if _, err := set.DeleteProvider(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	u, err = pool.UsageToday(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if u.BudgetRequests != 0 || u.Unpriced != 0 || u.PromptTokens != 500 || u.Requests != 1 || len(u.CostByCurrency) != 0 {
		t.Errorf("after subscription deletion: requests=%d tokens=%d budget requests=%d budget unpriced=%d local cost=%v", u.Requests, u.PromptTokens, u.BudgetRequests, u.Unpriced, u.CostByCurrency)
	}
}

func TestLegacyBudgetHitSurvivesLastProviderDeletion(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	p := mkProvider(t, set, "only", 2, 0, 1, 0, 0)
	reviewCurrency(t, set, p, "USD")
	if err := st.SetKV(ctx, model.KVSettingsGeneral, `{"daily_budget":1}`); err != nil {
		t.Fatal(err)
	}
	if err := set.Load(ctx); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	pool.RecordUsage(ctx, p.ID, 2_000_000, 0, 0)
	if !pool.BudgetExceeded(ctx) || set.General().DailyBudgetsConfirmed {
		t.Fatal("legacy migration precondition")
	}
	if _, err := set.DeleteProvider(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	u, err := pool.UsageToday(ctx)
	if err != nil || u.EstimatedCost == nil {
		t.Fatalf("missing usage %+v %v", u, err)
	}
	if !pool.BudgetExceeded(ctx) {
		t.Fatalf("after deletion: cost=%v scalar=%g unpriced=%d limits=%v global hit=false", u.CostByCurrency, *u.EstimatedCost, u.Unpriced, set.General().DailyBudgets)
	}
}

func TestUnpricedBudgetWarningUsesRecordedCurrency(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	p := mkProvider(t, set, "partial", 2, 0, 1, 0, 0)
	reviewCurrency(t, set, p, "USD")
	peer := mkProvider(t, set, "ordinary", 2, 0, 1, 0, 0)
	reviewCurrency(t, set, peer, "USD")
	if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{ClearPrices: true}); err != nil {
		t.Fatal(err)
	}
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"USD": 1}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	pool.RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
	before := pool.BudgetUnpriced(ctx)
	if before != 1 {
		t.Fatalf("USD unpriced precondition=%d currency=%s", before, pool.currencyOf(p.ID))
	}
	reviewCurrency(t, set, p, "CNY")
	u, err := pool.UsageToday(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if u.Unpriced != 1 {
		t.Fatalf("day count after edit: %+v", u)
	}
	if after := pool.BudgetUnpriced(ctx); after != before {
		t.Fatalf("same recorded request: USD budget warning %d -> %d after currency edit, daily unpriced=%d", before, after, u.Unpriced)
	}
}

func TestArchivedSubscriptionWithOnlyTokenColumns(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	sub := insertSubProvider(t, st, set, "old-plan", model.ProviderChatGPTPlan)
	day := time.Now().Local().Format(time.DateOnly)
	if err := st.AddUsageDaily(ctx, model.UsageDaily{ProviderID: sub.ID, Day: day, Requests: 2, PromptTokens: 42}); err != nil {
		t.Fatal(err)
	}
	if _, err := set.DeleteProvider(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	u, err := pool.UsageToday(ctx)
	if err != nil || u.Requests != 2 || u.PromptTokens != 42 || u.BudgetRequests != 0 || u.Unpriced != 0 || len(u.CostByCurrency) != 0 {
		t.Fatalf("archived token-only subscription: %+v, %v", u, err)
	}
}

func TestUnpricedBudgetWithNoRecordedCurrency(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	p := mkProvider(t, set, "tariff only", 2, 0)
	tf := `{"timezone":"UTC","models":{"priced":{"input":1,"input_cache_hit":0,"output":0,"currency":"CNY"}}}`
	if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{Tariff: &tf}); err != nil {
		t.Fatal(err)
	}
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"USD": 1}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	pool.RecordRequest(ctx, p.ID, "unlisted", time.Now(), 10, 0, 0)
	if n := pool.BudgetUnpriced(ctx); n != 1 {
		t.Fatalf("unknown denomination under USD limit: %d", n)
	}
}
