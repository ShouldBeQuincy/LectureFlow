// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

func TestBudgetSettingsRejectConflictingAliases(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := reviewUSDProvider(t, e)
	tf := `{"timezone":"UTC","peak_windows":[],"models":{"alternate":{"input":1,"input_cache_hit":0,"output":0,"currency":"RMB"}}}`
	if _, err := e.set.UpdateProvider(ctx, p.ID, settings.ProviderInput{Tariff: &tf}); err != nil {
		t.Fatal(err)
	}
	if _, cur, ok := e.set.RequestCost(p.ID, "alternate", time.Now(), 1_000_000, 0, 0); !ok || cur != "CNY" {
		t.Fatalf("tariff precondition currency=%q ok=%t", cur, ok)
	}
	e.sc.Pool().RecordRequest(ctx, p.ID, "alternate", time.Now(), 1_000_000, 0, 0)
	put := func(limits map[string]float64, status int) {
		t.Helper()
		res, _ := e.do("PUT", "/api/settings/general", map[string]any{"daily_budgets": limits})
		if res.StatusCode != status {
			t.Fatalf("PUT %v: status %d, want %d", limits, res.StatusCode, status)
		}
	}
	put(map[string]float64{"CNY": 2, "USD": 5}, http.StatusOK)
	put(map[string]float64{" rMb ": 1, "cNy": 1}, http.StatusOK)
	for range 80 {
		put(map[string]float64{"CNY": 1, "RMB": 0}, http.StatusBadRequest)
		limits := e.set.General().DailyBudgets
		if len(limits) != 2 || limits["CNY"] != 1 || limits["USD"] != 5 || !e.sc.Pool().BudgetExceededForModel(ctx, p.ID, "alternate") {
			t.Fatalf("rejected conflict changed saved budgets or released the gate: %v", limits)
		}
	}
	put(map[string]float64{" rMb ": 3}, http.StatusOK)
	if limits := e.set.General().DailyBudgets; len(limits) != 2 || limits["CNY"] != 3 || limits["USD"] != 5 || e.sc.Pool().BudgetExceededForModel(ctx, p.ID, "alternate") {
		t.Fatalf("alias update: %v", limits)
	}
}

func TestSystemMarksFailedDailyUsageUnavailable(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := reviewUSDProvider(t, e)
	if err := e.set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"USD": 1}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	e.sc.Pool().RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
	var before, after System
	e.call("GET", "/api/system", nil, http.StatusOK, &before)
	if !before.UsageTodayAvailable || before.UsageToday.BudgetRequests == nil || *before.UsageToday.BudgetRequests != 1 || !before.BudgetHit {
		t.Fatalf("precondition: %+v, hit=%v", before.UsageToday, before.BudgetHit)
	}
	day := time.Now().Local().Format(time.DateOnly)
	if err := e.st.SetKV(ctx, "usage_frozen_cost:"+day+":"+p.ID, "{"); err != nil {
		t.Fatal(err)
	}
	// A settings reload notifies the existing pool so the budget is read afresh.
	if err := e.set.SetGeneral(ctx, e.set.General()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.sc.Pool().UsageToday(ctx); err == nil {
		t.Fatal("expected a ledger read failure")
	}
	e.call("GET", "/api/system", nil, http.StatusOK, &after)
	if after.UsageTodayAvailable || after.UsageToday.BudgetRequests != nil || after.UsageToday.EstimatedCost != nil || after.BudgetHit {
		t.Fatalf("unreadable ledger advertised as measured: %+v hit=%t", after.UsageToday, after.BudgetHit)
	}
	t.Logf("before: USD=%g hit=%t; read failure (HTTP 200): budget_requests=%v, token count=%d, estimate=%v, hit=%t", before.UsageToday.CostByCurrency["USD"], before.BudgetHit, after.UsageToday.BudgetRequests, after.UsageToday.PromptTokens, after.UsageToday.EstimatedCost, after.BudgetHit)
}

func TestHistoricalScalarKeepsUnknownCurrencyOnEdit(t *testing.T) {
	e := newEnv(t)
	p := reviewUSDProvider(t, e)
	j := model.Job{Stage: model.StageSummary, ConfigSnapshot: model.MarshalSnapshot(model.LLMSnapshot{ProviderID: p.ID, ProviderName: p.Name, Model: "gpt-x"}), Stats: model.JobStats{Requests: 1, PromptTokens: 1000000, EstimatedCost: 2}}
	before := e.srv.usageOf(j)
	cur := "CNY"
	if _, err := e.set.UpdateProvider(context.Background(), p.ID, settings.ProviderInput{Currency: &cur}); err != nil {
		t.Fatal(err)
	}
	after := e.srv.usageOf(j)
	if len(before.UnknownCosts) != 1 || len(after.UnknownCosts) != 1 || before.UnknownCosts[0] != 2 || after.UnknownCosts[0] != 2 || len(after.CostByCurrency) != 0 {
		t.Fatalf("unchanged historical scalar 2: before=%v unknown=%v; after=%v unknown=%v", before.CostByCurrency, before.UnknownCosts, after.CostByCurrency, after.UnknownCosts)
	}
	j.Stats.EstimatedCost = 0
	j.Stats.CostCurrency = " usd "
	free := e.srv.usageOf(j)
	if free.EstimatedCost == nil || *free.EstimatedCost != 0 || free.Currency != "USD" || len(free.CostByCurrency) != 1 {
		t.Fatalf("recorded free USD request repriced after edit: %+v", free)
	}
}

func TestStageAndLectureCarryUnpricedCount(t *testing.T) {
	s := &Server{}
	j := model.Job{Stage: model.StageSummary, Stats: model.JobStats{Requests: 2, UnpricedRequests: 1, EstimatedCost: 1, CostCurrency: "USD", CostByCurrency: map[string]float64{"USD": 1}}}
	stage := s.usageOf(j)
	var lecture UsageStats
	addUsage(&lecture, stage)
	if stage.UnpricedRequests != 1 || lecture.UnpricedRequests != 1 || stage.CostByCurrency["USD"] != 1 || lecture.CostByCurrency["USD"] != 1 {
		t.Fatalf("stored job unpriced=1; stage unpriced=%d lecture unpriced=%d; known=%v", stage.UnpricedRequests, lecture.UnpricedRequests, lecture.CostByCurrency)
	}
	e := newEnv(t)
	ctx := context.Background()
	c := e.course("Algorithms")
	l := e.lecture(c.ID, "Search")
	e.allDone(l.ID)
	job, err := e.st.GetCurrentJob(ctx, model.ScopeLecture, l.ID, model.StageTranslate)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetJobStats(ctx, job.ID, j.Stats); err != nil {
		t.Fatal(err)
	}
	var view Lecture
	e.call("GET", "/api/lectures/"+l.ID+"?usage_total=1", nil, http.StatusOK, &view)
	if view.UsageTotal == nil {
		t.Fatal("history missing")
	}
	for _, u := range []UsageStats{stageOf(view.Stages, model.StageTranslate).Stats, view.Usage, *view.UsageTotal} {
		if u.UnpricedRequests != 1 || u.CostByCurrency["USD"] != 1 {
			t.Fatalf("partial job in lecture response: %+v", u)
		}
	}
}
