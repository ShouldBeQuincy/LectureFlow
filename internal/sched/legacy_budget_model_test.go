// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

// Before per-currency confirmation, each priced model is still subject to the old daily limit.

import (
	"context"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

func TestUnconfirmedLegacyBudgetCoversEveryPricedCurrency(t *testing.T) {
	const seeds, steps = 6, 60
	for seed := int64(1); seed <= seeds && !t.Failed(); seed++ {
		r := rand.New(rand.NewSource(seed))
		st, set := poolSettings(t)
		ctx := context.Background()
		if err := set.UpdateGeneral(ctx, func(g *model.GeneralSettings) error { g.DailyBudget = 4; return nil }); err != nil {
			t.Fatal(err)
		}
		pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
		var live []string
		var trace []string
		create := func() {
			name := fmt.Sprintf("legacy%d-%d", seed, len(trace))
			var p model.Provider
			if r.Intn(2) == 0 {
				p = mkProvider(t, set, name, 4, 0, 1, 0, 0)
			} else {
				p = mkProvider(t, set, name, 4, 0)
			}
			live = append(live, p.ID)
			trace = append(trace, "create "+p.ID[:6])
		}
		create()
		for step := 0; step < steps && !t.Failed(); step++ {
			id := live[r.Intn(len(live))]
			var err error
			switch r.Intn(7) {
			case 0:
				create()
			case 1:
				cur := []string{"CNY", "USD", "EUR", "GBP", "JPY"}[r.Intn(5)]
				_, err = set.UpdateProvider(ctx, id, settings.ProviderInput{Currency: &cur})
				trace = append(trace, fmt.Sprintf("%s currency=%s err=%v", id[:6], cur, err))
			case 2:
				tf := fmt.Sprintf(`{"timezone":"UTC","peak_windows":[],"models":{"m1":{"input":1,"input_cache_hit":0,"output":0,"currency":"%s"},"m2":{"input":1,"input_cache_hit":0,"output":0}}}`,
					[]string{"CNY", "USD", "EUR", "GBP", "HKD"}[r.Intn(5)])
				_, err = set.UpdateProvider(ctx, id, settings.ProviderInput{Tariff: &tf})
				trace = append(trace, fmt.Sprintf("%s tariff=%s err=%v", id[:6], tf, err))
			case 3:
				_, err = set.UpdateProvider(ctx, id, settings.ProviderInput{ClearPrices: true})
				trace = append(trace, fmt.Sprintf("%s prices cleared err=%v", id[:6], err))
			case 4:
				price, zero := 1.0, 0.0
				_, err = set.UpdateProvider(ctx, id, settings.ProviderInput{PriceInput: &price, PriceCacheHit: &zero, PriceOutput: &zero})
				trace = append(trace, fmt.Sprintf("%s priced err=%v", id[:6], err))
			default:
				mdl := []string{"", "m1", "m2"}[r.Intn(3)]
				e := pool.RecordRequestCost(ctx, id, mdl, time.Now(), 1_000_000, 0, 0)
				trace = append(trace, fmt.Sprintf("record %s %q -> %+v", id[:6], mdl, e))
			}
			if set.General().DailyBudgetsConfirmed {
				t.Fatalf("seed %d: the budgets became confirmed without the user", seed)
			}
			u, uerr := pool.UsageToday(ctx)
			if uerr != nil {
				t.Fatal(uerr)
			}
			for _, pid := range live {
				for _, mdl := range []string{"", "m1", "m2"} {
					_, cur, priced := set.RequestCost(pid, mdl, time.Now(), 0, 0, 0)
					if !priced {
						continue
					}
					limit := pool.budgets()[cur]
					gate := pool.BudgetExceededForModel(ctx, pid, mdl)
					if limit <= 0 || gate != (u.CostByCurrency[cur] >= limit) {
						start := max(0, len(trace)-8)
						t.Errorf("seed %d step %d: provider %s model %q records in %s: limit %g, spent %g, gate %v (old budget 4, budgets %v)\n  last steps: %q",
							seed, step, pid[:6], mdl, cur, limit, u.CostByCurrency[cur], gate, pool.budgets(), trace[start:])
					}
				}
			}
		}
	}
}
