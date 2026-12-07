// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Independent review, round 2, of C02. A failing test is a finding; a
// passing one is a guard. reviewUSDProvider comes from the round-1 file.

package api

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"testing"

	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

// R2-old-retry (API side): the stats the scheduler records when a job of
// the previous version (0.30, no currency) is retried on a USD provider
// (TestReviewC02R2RetryOfOldUnknownAmount*): the stage must still show
// every amount it cost, the old one as "currency unknown".
func TestReviewC02R2OldRetryStatsShowEveryAmount(t *testing.T) {
	s := &Server{}
	u := s.usageOf(model.Job{Stage: model.StageSummary, Stats: model.JobStats{PromptTokens: 4000, Requests: 4,
		EstimatedCost: 0.89, CostCurrency: "USD", CostByCurrency: map[string]float64{"USD": 0.59}}})
	b, _ := json.Marshal(u)
	t.Logf("stage stats: %s", b)
	shown := 0.0
	for _, v := range u.CostByCurrency {
		shown += v
	}
	for _, v := range u.UnknownCosts {
		shown += v
	}
	if math.Abs(shown-0.89) > 1e-9 {
		t.Errorf("the stage shows %v of the 0.89 it cost (cost_by_currency %v, unknown %v); estimated_cost %v is labelled %q", shown, u.CostByCurrency, u.UnknownCosts, *u.EstimatedCost, u.Currency)
	}
}

// R2-cnydefault (API side): a provider with prices but no currency. Every
// display of its money must agree on CNY, and the provider row must mark
// that this is the legacy convention rather than a configured currency.
func TestReviewC02R2CurrencylessProviderDisplays(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	name, typ, url, key := "Custom", model.ProviderOpenAI, "https://api.example.com", "sk-review-test"
	in1, in2, in3 := 1.0, 0.0, 0.0
	p, err := e.set.CreateProvider(ctx, settings.ProviderInput{Name: &name, Type: &typ, BaseURL: &url, APIKey: &key, PriceInput: &in1, PriceCacheHit: &in2, PriceOutput: &in3})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"CNY": 1}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	e.sc.Pool().RecordUsage(ctx, p.ID, 2_000_000, 0, 0) // 2 in the provider's (unknown) currency
	var d Dashboard
	e.call("GET", "/api/dashboard", nil, http.StatusOK, &d)
	var row *ProviderUsage
	for i := range d.UsageToday {
		if d.UsageToday[i].ProviderID == p.ID {
			row = &d.UsageToday[i]
		}
	}
	var sys System
	e.call("GET", "/api/system", nil, http.StatusOK, &sys)
	rowCur := "<nil>"
	if row != nil && row.Currency != nil {
		rowCur = *row.Currency
	}
	t.Logf("dashboard row currency %s; /api/system usage_today cost_by_currency %v unknown %v budget_hit %v", rowCur, sys.UsageToday.CostByCurrency, sys.UsageToday.UnknownCosts, sys.BudgetHit)
	if sys.UsageToday.CostByCurrency["CNY"] != 2 || !sys.BudgetHit {
		t.Errorf("legacy provider cost and budget disagree: %+v, budget_hit=%v", sys.UsageToday.CostByCurrency, sys.BudgetHit)
	}
	if row == nil || rowCur != "CNY" || !row.CurrencyAssumed {
		t.Errorf("dashboard row = %v currency %s, want marked CNY", row, rowCur)
	}
}

// R2-lecture-unknown: the API shape of a lecture whose only amounts are of
// unknown currency (old job, provider deleted). view_lecture.js moneyText
// returns null for it (shown "–"; review_c02_r2_lecture_test.mjs).
func TestReviewC02R2UnknownOnlyLectureShape(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := reviewUSDProvider(t, e)
	c := e.course("Operating Systems")
	l := e.lecture(c.ID, "Deadlocks")
	e.allDone(l.ID)
	j, err := e.st.GetCurrentJob(ctx, model.ScopeLecture, l.ID, model.StageTranslate)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetJobSnapshot(ctx, j.ID, model.MarshalSnapshot(model.LLMSnapshot{ProviderID: p.ID, ProviderName: p.Name, Model: "gpt-x"})); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetJobStats(ctx, j.ID, model.JobStats{PromptTokens: 1000, CompletionTokens: 100, Requests: 1, EstimatedCost: 0.59}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.set.DeleteProvider(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	_, b := e.do("GET", "/api/lectures/"+l.ID+"?usage_total=1", nil)
	var raw struct {
		Usage      map[string]json.RawMessage `json:"usage"`
		UsageTotal map[string]json.RawMessage `json:"usage_total"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	_, hasMap := raw.Usage["cost_by_currency"]
	t.Logf("usage: estimated_cost=%s cost_by_currency present=%v unknown_costs=%s", raw.Usage["estimated_cost"], hasMap, raw.Usage["unknown_costs"])
	if string(raw.Usage["unknown_costs"]) != "[0.59]" || string(raw.Usage["estimated_cost"]) != "null" || hasMap {
		t.Fatalf("unexpected shape: %s", b)
	}
}
