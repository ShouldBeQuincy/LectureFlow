// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"context"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

// Reviewer's concurrency test for the p6 billing line (A-02): priced and
// unpriced (usage missing) responses recorded at the same moment as a
// currency edit and ledger reads. One priced request costs exactly 1 USD or
// 7 CNY, so every snapshot can be checked whatever the interleaving: no
// request is lost, no unpriced one gets an amount, no priced one loses it.
func TestReviewBillConcurrentMeteredRecords(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	p := mkProvider(t, set, "concurrent", 2, 1000, 1, 0, 0)
	usd, cny := "USD", "CNY"
	if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{Currency: &usd}); err != nil {
		t.Fatal(err)
	}
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"USD": 1e9, "CNY": 1e9}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
	const rounds = 30
	var wg sync.WaitGroup
	for i := range rounds {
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
		for k := range 4 {
			wg.Go(func() {
				<-start
				e := pool.RecordMeteredRequest(ctx, p.ID, "", time.Now(), 1_000_000, 0, 0, k%2 == 0)
				if e.Priced != (k%2 == 0) || (!e.Priced && e.Amount != 0) {
					t.Errorf("estimate of record %d: %+v", k, e)
				}
			})
		}
		wg.Go(func() {
			<-start
			u, err := pool.UsageToday(ctx)
			if err != nil || u.CostByCurrency["USD"]+u.CostByCurrency["CNY"]/7 != float64(u.Requests-u.Unpriced) || u.Unpriced > u.Requests {
				t.Errorf("inconsistent snapshot: %+v, %v", u, err)
			}
		})
		wg.Go(func() {
			<-start
			if n := pool.BudgetUnpriced(ctx); n < 0 || n > 2*rounds {
				t.Errorf("budget note %d", n)
			}
			if pool.BudgetExceededForModel(ctx, p.ID, "") {
				t.Error("a limit of 1e9 reached")
			}
		})
		close(start)
		wg.Wait()
	}
	u, err := pool.UsageToday(ctx)
	if err != nil || u.Requests != 4*rounds || u.PromptTokens != 4*rounds*1_000_000 || u.Unpriced != 2*rounds ||
		u.CostByCurrency["USD"]+u.CostByCurrency["CNY"]/7 != 2*rounds {
		t.Fatalf("lost or mislabelled concurrent records: %+v, %v", u, err)
	}
	var attributed int64
	for c, n := range u.unpricedByCurrency {
		if c != "USD" && c != "CNY" {
			t.Errorf("unpriced requests attributed to %q: %d", c, n)
		}
		attributed += n
	}
	if attributed != 2*rounds || pool.BudgetUnpriced(ctx) != 2*rounds {
		t.Fatalf("unpriced by currency %v, note %d", u.unpricedByCurrency, pool.BudgetUnpriced(ctx))
	}
}

// A subscription answer without usage and a metered answer without usage in
// the same ledger: the subscription's is counted as usage_missing on its own
// row and never as an unpriced request of the daily budget; the metered one is.
func TestReviewBillSubscriptionMissingUsageStaysOutside(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	metered := mkProvider(t, set, "metered", 2, 1000, 1, 0, 0)
	usd := "USD"
	if _, err := set.UpdateProvider(ctx, metered.ID, settings.ProviderInput{Currency: &usd}); err != nil {
		t.Fatal(err)
	}
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"USD": 1}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	subs := []string{model.ProviderChatGPTPlan, model.ProviderCodexCompat, model.ProviderClaudeCLI}
	for _, typ := range subs {
		insertSubProvider(t, st, set, "sub-"+typ, typ)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
	now := time.Now()
	for _, typ := range subs {
		if err := pool.RecordSubscriptionRequest(ctx, SubscriptionUsage{ProviderID: "sub-" + typ, At: now, UsageMissing: true}); err != nil {
			t.Fatal(err)
		}
	}
	u, err := pool.UsageToday(ctx)
	if err != nil || u.Requests != 3 || u.Unpriced != 0 || u.BudgetRequests != 0 || len(u.unpricedByCurrency) != 0 || pool.BudgetUnpriced(ctx) != 0 {
		t.Fatalf("subscription answers without usage in the metered ledger: %+v note=%d err=%v", u, pool.BudgetUnpriced(ctx), err)
	}
	pool.RecordMeteredRequest(ctx, metered.ID, "", now, 0, 0, 0, false)
	u, err = pool.UsageToday(ctx)
	if err != nil || u.Requests != 4 || u.Unpriced != 1 || u.BudgetRequests != 1 || u.unpricedByCurrency["USD"] != 1 || len(u.CostByCurrency) != 0 || pool.BudgetUnpriced(ctx) != 1 {
		t.Fatalf("metered answer without usage: %+v note=%d err=%v", u, pool.BudgetUnpriced(ctx), err)
	}
	rows, err := st.ListUsageDaily(ctx, dayKey(now))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		n, err := settings.UnpricedRequests(ctx, st, r.ProviderID, r.Day)
		if err != nil {
			t.Fatal(err)
		}
		sub := r.ProviderID != metered.ID
		if sub && (r.UsageMissingRequests != 1 || n != 0 || r.EstimatedCost != 0) || !sub && (r.UsageMissingRequests != 0 || n != 1) {
			t.Errorf("row %+v unpriced counter %d", r, n)
		}
	}
}
