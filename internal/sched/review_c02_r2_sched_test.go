// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Independent review, round 2, of C02 (per-currency costs and budgets).
// A failing test is a finding; a passing one is a guard. Helpers
// (reviewCurrency, poolSettings, mkProvider) come from the round-1 review
// file and the package's tests.

package sched

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/settings"
	"lectureflow/internal/state"
)

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }

func jsonMarshal(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func r2Sum(m map[string]float64) float64 {
	s := 0.0
	for _, v := range m {
		s += v
	}
	return s
}

// R2-old-retry: a job recorded before cost_currency existed (an amount of
// unknown currency) is retried with a USD provider after the upgrade. The
// old amount must not be relabelled USD nor drop out of the per-currency
// view: either it is kept apart as unknown, or the scalar is not a USD sum.
func TestReviewC02R2RetryOfOldUnknownAmount(t *testing.T) {
	r := &run{}
	r.stats = model.JobStats{PromptTokens: 3000, Requests: 3, EstimatedCost: 0.30} // written by the previous version

	r.addEstimate(1000, 100, 0, model.RequestEstimate{Amount: 0.59, Currency: "USD", Priced: true})
	st := r.stats
	t.Logf("after the retry: estimated_cost=%v cost_currency=%q cost_by_currency=%v", st.EstimatedCost, st.CostCurrency, st.CostByCurrency)
	if st.CostCurrency == "USD" && st.EstimatedCost > 0.59+1e-9 {
		t.Errorf("the old ¥?0.30 of unknown currency and US$0.59 are one amount labelled USD (estimated_cost %v)", st.EstimatedCost)
	}
	if math.Abs(r2Sum(st.CostByCurrency)-st.EstimatedCost) > 1e-9 && st.CostCurrency != "" {
		t.Errorf("the per-currency amounts (%v) no longer add up to the job's amount %v: the old 0.30 drops out of every display that reads cost_by_currency", st.CostByCurrency, st.EstimatedCost)
	}
}

// R2-old-retry end to end: the same through the scheduler and RetryWith.
func TestReviewC02R2RetryOfOldUnknownAmountEndToEnd(t *testing.T) {
	var attempt atomic.Int32
	sum := &fakeStage{name: model.StageSummary, res: ResourceAPI, run: func(ctx context.Context, id string, p func(float64)) error {
		if attempt.Add(1) == 1 {
			return Permanent(errors.New("review: the first attempt fails"))
		}
		ReportUsage(ctx, 1_000_000, 0, 0)
		return nil
	}}
	e := newEnv(t, nil, allInstant(sum)...)
	usd := e.provider("oaiusd", 4, 0.59, 0.59, 0.59)
	c := "USD"
	if _, err := e.s.set.UpdateProvider(e.ctx, usd.ID, settings.ProviderInput{Currency: &c}); err != nil {
		t.Fatal(err)
	}
	e.assign(usd.ID, "model-b", llmStages...)
	l := e.lecture()
	e.start()
	j := e.waitStatus(l.ID, model.StageSummary, model.StatusFailed)
	// what the previous version had recorded for this failed job: no currency
	if err := e.st.SetJobStats(e.ctx, j.ID, model.JobStats{PromptTokens: 3000, Requests: 3, EstimatedCost: 0.30}); err != nil {
		t.Fatal(err)
	}
	if err := state.Retry(e.ctx, e.st, model.ScopeLecture, l.ID, model.StageSummary); err != nil {
		t.Fatal(err)
	}
	j = e.waitStatus(l.ID, model.StageSummary, model.StatusDone)
	st := j.Stats
	t.Logf("after the retry: estimated_cost=%v cost_currency=%q cost_by_currency=%v", st.EstimatedCost, st.CostCurrency, st.CostByCurrency)
	if st.CostCurrency == "USD" && st.EstimatedCost > 0.59+1e-9 {
		t.Errorf("old unknown 0.30 + US$0.59 recorded as one USD amount %v; cost_by_currency %v", st.EstimatedCost, st.CostByCurrency)
	}
}

// R2-cycle (guard): retries across three currencies and two providers of
// one currency keep every amount in its currency, and the total is kept.
func TestReviewC02R2RetriesAcrossThreeCurrencies(t *testing.T) {
	var attempt atomic.Int32
	sum := &fakeStage{name: model.StageSummary, res: ResourceAPI, run: func(ctx context.Context, id string, p func(float64)) error {
		ReportUsage(ctx, 1_000_000, 0, 0) // the run's provider's input price
		if attempt.Add(1) < 5 {
			return Permanent(errors.New("review: fails, retried with the next provider"))
		}
		return nil
	}}
	e := newEnv(t, nil, allInstant(sum)...)
	type pv struct {
		p   model.Provider
		cur string
		amt float64
	}
	mk := func(name, cur string, price float64) pv {
		p := e.provider(name, 4, price, price, price)
		c := cur
		if _, err := e.s.set.UpdateProvider(e.ctx, p.ID, settings.ProviderInput{Currency: &c}); err != nil {
			t.Fatal(err)
		}
		return pv{p, cur, price}
	}
	seq := []pv{mk("cny-a", "CNY", 0.30), mk("usd", "USD", 0.59), mk("eur", "EUR", 0.11), mk("cny-b", "CNY", 0.07), mk("usd-b", "USD", 0.05)}
	e.assign(seq[0].p.ID, "m", llmStages...)
	l := e.lecture()
	e.start()
	want := map[string]float64{}
	for i, x := range seq {
		if i > 0 {
			snap := model.MarshalSnapshot(model.LLMSnapshot{ProviderID: x.p.ID, ProviderName: x.p.Name, Model: "m"})
			if err := state.RetryWith(e.ctx, e.st, e.dataDir, model.ScopeLecture, l.ID, model.StageSummary, map[string]string{model.StageSummary: snap}); err != nil {
				t.Fatalf("retry %d: %v", i, err)
			}
		}
		want[x.cur] += x.amt
		status := model.StatusFailed
		if i == len(seq)-1 {
			status = model.StatusDone
		}
		e.waitStatus(l.ID, model.StageSummary, status)
	}
	st := e.lj(l.ID, model.StageSummary).Stats
	t.Logf("cost_by_currency=%v estimated_cost=%v cost_currency=%q (want %v)", st.CostByCurrency, st.EstimatedCost, st.CostCurrency, want)
	for c, v := range want {
		if math.Abs(st.CostByCurrency[c]-v) > 1e-9 {
			t.Errorf("%s: %v, want %v", c, st.CostByCurrency[c], v)
		}
	}
	if len(st.CostByCurrency) != len(want) {
		t.Errorf("currencies %v, want %v", st.CostByCurrency, want)
	}
	if st.EstimatedCost != 0 || st.CostCurrency != "" {
		t.Errorf("mixed job keeps a scalar: %v %q", st.EstimatedCost, st.CostCurrency)
	}
}

// R2-cnydefault: a provider with prices but no currency set. The lead's
// rule after lead adjudication: an existing priced provider without a
// currency uses CNY in every outlet, unlike an orphan historical amount.
func TestReviewC02R2CurrencylessProviderIsNotCNY(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	p := mkProvider(t, set, "priced, no currency", 2, 1000, 1, 0, 0)
	pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
	pool.RecordUsage(ctx, p.ID, 2_000_000, 0, 0)
	u, err := pool.UsageToday(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("currencyOf=%q today: cost_by_currency=%v unknown=%v", pool.currencyOf(p.ID), u.CostByCurrency, u.UnknownCosts)
	if u.CostByCurrency["CNY"] != 2 {
		t.Errorf("legacy priced provider is not counted in CNY: %v", u.CostByCurrency)
	}
	if c := pool.currencyOf(p.ID); c != "CNY" {
		t.Errorf("currencyOf(provider without currency) = %q, want CNY", c)
	}
}

// R2-migrate: the round-2 rules on an old database (daily_budget 5 only).
// Nothing may go from limited to unlimited or the reverse without the user,
// and the result must not move with later provider changes.
func TestReviewC02R2MigrationTable(t *testing.T) {
	ctx := context.Background()
	old := `{"keep_original_media":true,"notifications":true,"daily_budget":5}`
	type pdef struct{ name, cur string }
	limited := func(t *testing.T, st db.Store, set *settings.Service, id string) bool {
		t.Helper()
		pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
		return pool.BudgetExceededFor(ctx, id)
	}
	start := func(t *testing.T, provs []pdef) (db.Store, *settings.Service, map[string]model.Provider) {
		t.Helper()
		st, set := poolSettings(t)
		out := map[string]model.Provider{}
		for _, d := range provs {
			p := mkProvider(t, set, d.name, 2, 1000, 1, 0, 0)
			if d.cur != "" {
				reviewCurrency(t, set, p, d.cur)
			}
			out[d.name] = p
		}
		if err := st.SetKV(ctx, model.KVSettingsGeneral, old); err != nil {
			t.Fatal(err)
		}
		if err := set.Load(ctx); err != nil {
			t.Fatal(err)
		}
		return st, set, out
	}
	stored := func(t *testing.T, st db.Store) string {
		v, _, _ := st.GetKV(ctx, model.KVSettingsGeneral)
		return v
	}
	spend := func(t *testing.T, st db.Store, set *settings.Service, id string, amount float64) {
		NewPoolWithSettings(st, set, PoolOptions{}).RecordUsage(ctx, id, int64(amount*1_000_000), 0, 0)
	}

	t.Run("only USD", func(t *testing.T) {
		st, set, p := start(t, []pdef{{"openai", "USD"}})
		spend(t, st, set, p["openai"].ID, 6)
		t.Logf("%v | %s", set.General().DailyBudgets, stored(t, st))
		if !limited(t, st, set, p["openai"].ID) {
			t.Error("USD 6 not limited by 5")
		}
	})
	t.Run("mixed, then delete CNY, then add EUR", func(t *testing.T) {
		st, set, p := start(t, []pdef{{"deepseek", "CNY"}, {"openai", "USD"}})
		a := set.General().DailyBudgets
		if _, err := set.DeleteProvider(ctx, p["deepseek"].ID); err != nil {
			t.Fatal(err)
		}
		b := set.General().DailyBudgets
		eur := mkProvider(t, set, "mistral", 2, 1000, 1, 0, 0)
		reviewCurrency(t, set, eur, "EUR")
		c := set.General().DailyBudgets
		spend(t, st, set, eur.ID, 6)
		t.Logf("upgrade %v → delete CNY %v → add EUR %v (confirmed=%v)", a, b, c, set.General().DailyBudgetsConfirmed)
		if a["CNY"] != 5 || a["USD"] != 5 || b["CNY"] != 5 || b["USD"] != 5 {
			t.Errorf("moved: %v → %v", a, b)
		}
		if !limited(t, st, set, eur.ID) {
			t.Error("a currency that appears before the user confirmed is not limited by the old value")
		}
	})
	t.Run("only USD, then add CNY", func(t *testing.T) {
		st, set, p := start(t, []pdef{{"openai", "USD"}})
		cny := mkProvider(t, set, "deepseek", 2, 1000, 1, 0, 0)
		reviewCurrency(t, set, cny, "CNY")
		spend(t, st, set, cny.ID, 6)
		spend(t, st, set, p["openai"].ID, 6)
		t.Logf("%v", set.General().DailyBudgets)
		if !limited(t, st, set, cny.ID) || !limited(t, st, set, p["openai"].ID) {
			t.Error("not both limited")
		}
	})
	t.Run("confirmed, then a new currency", func(t *testing.T) {
		st, set, p := start(t, []pdef{{"openai", "USD"}})
		g := set.General()
		g.DailyBudgetsConfirmed = true
		if err := set.SetGeneral(ctx, g); err != nil {
			t.Fatal(err)
		}
		eur := mkProvider(t, set, "mistral", 2, 1000, 1, 0, 0)
		reviewCurrency(t, set, eur, "EUR")
		spend(t, st, set, eur.ID, 6)
		t.Logf("%v confirmed=%v daily_budget=%v", set.General().DailyBudgets, set.General().DailyBudgetsConfirmed, set.General().DailyBudget)
		if limited(t, st, set, eur.ID) {
			t.Error("after the user confirmed, a later currency is limited without the user")
		}
		_ = p
	})
	t.Run("upgrade, downgrade (old version saves), upgrade again", func(t *testing.T) {
		st, set, p := start(t, []pdef{{"deepseek", "CNY"}, {"openai", "USD"}})
		g := set.General()
		g.DailyBudgets = map[string]float64{"CNY": 10, "USD": 3}
		g.DailyBudgetsConfirmed = true
		if err := set.SetGeneral(ctx, g); err != nil {
			t.Fatal(err)
		}
		mid := stored(t, st)
		// the older LectureFlow reads it and saves its own struct (no new fields)
		var legacy struct {
			KeepOriginalMedia bool    `json:"keep_original_media"`
			Notifications     bool    `json:"notifications"`
			DailyBudget       float64 `json:"daily_budget"`
		}
		if err := jsonUnmarshal(mid, &legacy); err != nil {
			t.Fatal(err)
		}
		legacy.Notifications = !legacy.Notifications
		if err := st.SetKV(ctx, model.KVSettingsGeneral, jsonMarshal(legacy)); err != nil {
			t.Fatal(err)
		}
		if err := set.Load(ctx); err != nil {
			t.Fatal(err)
		}
		after := set.General()
		t.Logf("confirmed %v → old version read daily_budget %v → re-upgrade %v confirmed=%v", mid, legacy.DailyBudget, after.DailyBudgets, after.DailyBudgetsConfirmed)
		_ = p
	})
}

// R2-midnight (guard): a held request is let through at local midnight.
func TestReviewC02R2HeldRequestResumesAtMidnight(t *testing.T) {
	TestReviewC02HeldRequestResumesAtMidnight(t)
}

// R2-names: every currency code goes through one normalisation (RMB = CNY,
// case, spaces) in the budget keys and in the provider currency.
func TestReviewC02R2RMBIsCNY(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	rmb := mkProvider(t, set, "qwen", 2, 1000, 1, 0, 0)
	reviewCurrency(t, set, rmb, " rmb ")
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"cny": 1}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
	pool.RecordUsage(ctx, rmb.ID, 2_000_000, 0, 0)
	keys := []string{}
	for k := range set.General().DailyBudgets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	t.Logf("budget keys %v, currencyOf %q", keys, pool.currencyOf(rmb.ID))
	if !pool.BudgetExceededFor(ctx, rmb.ID) || strings.Join(keys, ",") != "CNY" {
		t.Error("RMB / cny not one bucket")
	}
}
