// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// Compare the system and dashboard views with the metered ledger after each provider edit or request.

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
)

func sameCurrencyAmounts(a, b map[string]float64) bool {
	keys := map[string]bool{}
	for c := range a {
		keys[c] = true
	}
	for c := range b {
		keys[c] = true
	}
	for c := range keys {
		if math.Abs(a[c]-b[c]) > 1e-6 {
			return false
		}
	}
	return true
}

func TestViewsShowRecordedAmountsAndKeepSubscriptionsOut(t *testing.T) {
	const seeds, steps = 4, 90
	for seed := int64(1); seed <= seeds && !t.Failed(); seed++ {
		r := rand.New(rand.NewSource(seed))
		e := newEnv(t)
		ctx := context.Background()
		budgets := map[string]float64{"CNY": 30, "USD": 30, "EUR": 30}
		if err := e.set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: budgets, DailyBudgetsConfirmed: true}); err != nil {
			t.Fatal(err)
		}
		pool := e.sc.Pool()
		recorded := map[string]float64{}
		var metered, unpriced, subRequests int64
		subscription := map[string]bool{}
		var trace []string
		logf := func(format string, a ...any) { trace = append(trace, fmt.Sprintf(format, a...)) }
		n := 0
		create := func(sub bool) string {
			n++
			name := fmt.Sprintf("fixture%d-%d", seed, n)
			typ, url, key := model.ProviderOpenAI, "http://127.0.0.1:1", "synthetic-test-key"
			in := settings.ProviderInput{Name: &name, Type: &typ, BaseURL: &url, APIKey: &key}
			if sub {
				typ = model.ProviderClaudeCLI
				in = settings.ProviderInput{Name: &name, Type: &typ}
			} else if r.Intn(3) > 0 {
				price, zero, cur := float64(1+r.Intn(3)), 0.0, []string{"CNY", "USD", "EUR"}[r.Intn(3)]
				in.PriceInput, in.PriceCacheHit, in.PriceOutput, in.Currency = &price, &zero, &zero, &cur
			}
			p, err := e.set.CreateProvider(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			subscription[p.ID] = sub
			logf("create %s sub=%v", p.ID[:6], sub)
			return p.ID
		}
		live := []string{create(false), create(false), create(true)}
		for step := 0; step < steps && !t.Failed(); step++ {
			i := r.Intn(len(live))
			id := live[i]
			var err error
			switch op := r.Intn(10); {
			case op < 5:
				if subscription[id] {
					su := sched.SubscriptionUsage{ProviderID: id, PromptTokens: 1000, CompletionTokens: 10}
					switch r.Intn(3) {
					case 0:
						c := 7.5
						su.EquivCost, su.EquivCurrency = &c, "USD"
					case 1:
						su.UsageMissing = true
					}
					err = pool.RecordSubscriptionRequest(ctx, su)
					subRequests++
					logf("subscription request %s missing=%v equiv=%v err=%v", id[:6], su.UsageMissing, su.EquivCost != nil, err)
					break
				}
				mdl := []string{"", "m1", "other"}[r.Intn(3)]
				est := pool.RecordRequestCost(ctx, id, mdl, time.Now(), 1_000_000, 0, 0)
				metered++
				if est.Priced {
					recorded[est.Currency] += est.Amount
				} else {
					unpriced++
				}
				logf("record %s model=%q -> %+v", id[:6], mdl, est)
			case op == 5 && !subscription[id]:
				cur := []string{"CNY", "USD", "EUR"}[r.Intn(3)]
				_, err = e.set.UpdateProvider(ctx, id, settings.ProviderInput{Currency: &cur})
				logf("%s currency=%s err=%v", id[:6], cur, err)
			case op == 6 && !subscription[id]:
				_, err = e.set.UpdateProvider(ctx, id, settings.ProviderInput{ClearPrices: true})
				logf("%s prices cleared err=%v", id[:6], err)
			case op == 7 && !subscription[id]:
				price, zero := float64(1+r.Intn(3)), 0.0
				_, err = e.set.UpdateProvider(ctx, id, settings.ProviderInput{PriceInput: &price, PriceCacheHit: &zero, PriceOutput: &zero})
				logf("%s price=%g err=%v", id[:6], price, err)
			case op == 8 && !subscription[id]:
				tf := fmt.Sprintf(`{"timezone":"UTC","peak_windows":[],"models":{"m1":{"input":%d,"input_cache_hit":0,"output":0,"currency":"%s"}}}`,
					1+r.Intn(3), []string{"CNY", "USD", "EUR"}[r.Intn(3)])
				_, err = e.set.UpdateProvider(ctx, id, settings.ProviderInput{Tariff: &tf})
				logf("%s tariff err=%v", id[:6], err)
			case op == 9:
				sub := subscription[id]
				if _, err = e.set.DeleteProvider(ctx, id); err == nil {
					live[i] = create(sub)
				}
				logf("%s deleted err=%v", id[:6], err)
			}

			var sys System
			e.call("GET", "/api/system", nil, http.StatusOK, &sys)
			var d Dashboard
			e.call("GET", "/api/dashboard", nil, http.StatusOK, &d)
			u := sys.UsageToday
			problems := []string{}
			if !sameCurrencyAmounts(u.CostByCurrency, recorded) || len(u.UnknownCosts) != 0 {
				problems = append(problems, fmt.Sprintf("system usage_today costs %v unknown %v, recorded %v", u.CostByCurrency, u.UnknownCosts, recorded))
			}
			if u.BudgetRequests == nil || *u.BudgetRequests != metered {
				problems = append(problems, fmt.Sprintf("system budget_requests %v, metered requests %d (subscription requests %d)", u.BudgetRequests, metered, subRequests))
			}
			if u.UnpricedRequests != unpriced {
				problems = append(problems, fmt.Sprintf("system cost_unpriced_requests %d, unpriced metered requests %d", u.UnpricedRequests, unpriced))
			}
			hit := false
			for c, limit := range budgets {
				hit = hit || recorded[c] >= limit
			}
			if sys.BudgetHit != hit {
				problems = append(problems, fmt.Sprintf("system budget_hit %v, recorded %v of %v", sys.BudgetHit, recorded, budgets))
			}
			rows := map[string]float64{}
			var rowRequests, rowUnpriced int64
			for _, row := range d.UsageToday {
				rowRequests += row.Requests
				sub, known := subscription[row.ProviderID]
				if known && sub {
					if row.Cost != nil || len(row.CostByCurrency) != 0 || len(row.UnknownCosts) != 0 || row.CostUnpricedRequests != 0 || row.Currency != nil {
						problems = append(problems, fmt.Sprintf("subscription row %s carries a metered cost: %+v", row.ProviderID[:6], row))
					}
					continue
				}
				if row.EquivCostToday != nil {
					problems = append(problems, fmt.Sprintf("metered row %s carries an equivalent cost", row.ProviderID[:6]))
				}
				for c, v := range row.CostByCurrency {
					rows[c] += v
				}
				for _, v := range row.UnknownCosts {
					rows["?"] += v
				}
				rowUnpriced += row.CostUnpricedRequests
			}
			if !sameCurrencyAmounts(rows, recorded) {
				problems = append(problems, fmt.Sprintf("dashboard rows sum to %v, recorded %v", rows, recorded))
			}
			if rowRequests != metered+subRequests {
				problems = append(problems, fmt.Sprintf("dashboard rows have %d requests, recorded %d", rowRequests, metered+subRequests))
			}
			if rowUnpriced != unpriced {
				problems = append(problems, fmt.Sprintf("dashboard rows have %d unpriced requests, recorded %d", rowUnpriced, unpriced))
			}
			if len(problems) > 0 {
				start := max(0, len(trace)-12)
				t.Errorf("seed %d step %d:\n  %s\n  last steps:\n    %s", seed, step, strings.Join(problems, "\n  "), strings.Join(trace[start:], "\n    "))
			}
		}
	}
}
