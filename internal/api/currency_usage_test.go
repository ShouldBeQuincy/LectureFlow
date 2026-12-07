// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/resources"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
	"lectureflow/internal/state"
)

func TestPricedProviderRequiresCurrencyAtAPI(t *testing.T) {
	e := newEnv(t)
	response, body := e.do("POST", "/api/providers", map[string]any{
		"name": "new-priced", "type": model.ProviderOpenAI, "base_url": "https://api.example.com",
		"price_input": 1, "price_cache_hit": 0, "price_output": 0,
	})
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d: %s", response.StatusCode, body)
	}
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Error.Code != settings.CodeCurrencyRequired {
		t.Fatalf("code %q, want %q", envelope.Error.Code, settings.CodeCurrencyRequired)
	}
}

func TestAddUsageKeepsCurrencies(t *testing.T) {
	var sum UsageStats
	cny, usd := 0.26, 0.59
	addUsage(&sum, UsageStats{EstimatedCost: &cny, CostByCurrency: map[string]float64{"CNY": cny}})
	if sum.EstimatedCost == nil || *sum.EstimatedCost != cny {
		t.Fatalf("single currency scalar lost: %+v", sum)
	}
	addUsage(&sum, UsageStats{EstimatedCost: &usd, CostByCurrency: map[string]float64{"USD": usd}})
	if sum.CostByCurrency["CNY"] != cny || sum.CostByCurrency["USD"] != usd {
		t.Fatalf("currency sums lost: %+v", sum)
	}
	if sum.EstimatedCost != nil {
		t.Fatalf("mixed legacy scalar must be null: %+v", sum)
	}
}

func TestRecordedJobCurrencySurvivesProviderEdit(t *testing.T) {
	s := &Server{}
	u := s.usageOf(model.Job{Stats: model.JobStats{EstimatedCost: 0.59, CostCurrency: "USD"}})
	if u.Currency != "USD" || u.CostByCurrency["USD"] != 0.59 {
		t.Fatalf("recorded currency lost: %+v", u)
	}
}

func TestUnknownHistoricalCostsStaySeparate(t *testing.T) {
	s := &Server{}
	first := s.usageOf(model.Job{Stats: model.JobStats{EstimatedCost: 0.26}})
	second := s.usageOf(model.Job{Stats: model.JobStats{EstimatedCost: 0.59}})
	var sum UsageStats
	addUsage(&sum, first)
	addUsage(&sum, second)
	if first.Currency != "" || len(first.CostByCurrency) != 0 || len(first.UnknownCosts) != 1 || first.UnknownCosts[0] != 0.26 {
		t.Fatalf("first unknown amount relabelled: %+v", first)
	}
	if sum.EstimatedCost != nil || len(sum.CostByCurrency) != 0 || len(sum.UnknownCosts) != 2 || sum.UnknownCosts[0] != 0.26 || sum.UnknownCosts[1] != 0.59 {
		t.Fatalf("unknown amounts combined: %+v", sum)
	}
}

func TestMissingSnapshotDoesNotPriceOldTokensWithCurrentRole(t *testing.T) {
	e := newEnv(t)
	p := reviewUSDProvider(t, e)
	if err := e.set.SetRole(context.Background(), model.RoleSummary, p.ID, "gpt-x", model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	snapshot := model.MarshalSnapshot(model.LLMSnapshot{ProviderID: p.ID, ProviderName: p.Name, Model: "gpt-x"})
	priced := e.srv.usageOf(model.Job{Stage: model.StageSummary, ConfigSnapshot: snapshot, Stats: model.JobStats{PromptTokens: 1_000_000}})
	if priced.EstimatedCost == nil || *priced.EstimatedCost != 2 {
		t.Fatalf("precondition: the currently selected role must have a known price: %+v", priced)
	}
	u := e.srv.usageOf(model.Job{Stage: model.StageSummary, ConfigSnapshot: "{}", Stats: model.JobStats{PromptTokens: 1_000_000}})
	if u.EstimatedCost != nil || len(u.CostByCurrency) != 0 {
		t.Fatalf("old tokens were priced using current role: %+v", u)
	}
}

func TestDeletedProviderCostRemainsVisibleOnDashboard(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := reviewUSDProvider(t, e)
	e.sc.Pool().RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
	if _, err := e.set.DeleteProvider(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	var d Dashboard
	e.call("GET", "/api/dashboard", nil, http.StatusOK, &d)
	for _, row := range d.UsageToday {
		if row.ProviderID != p.ID {
			continue
		}
		if row.Cost == nil || *row.Cost != 2 || row.Currency == nil || *row.Currency != "USD" {
			t.Fatalf("deleted USD cost lost: %+v", row)
		}
		return
	}
	t.Fatal("deleted provider row missing")
}

func TestConfirmedBudgetsLeaveLaterCurrencyUnlimited(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.call("PUT", "/api/settings/general", map[string]any{"daily_budgets": map[string]float64{"USD": 5}}, http.StatusOK, nil)
	if !e.set.General().DailyBudgetsConfirmed {
		t.Fatal("explicit budget save did not persist confirmation")
	}
	eur := "EUR"
	if _, err := e.set.UpdateProvider(ctx, "deepseek", settings.ProviderInput{Currency: &eur}); err != nil {
		t.Fatal(err)
	}
	g := e.set.General()
	if _, ok := g.DailyBudgets["EUR"]; ok {
		t.Fatalf("later currency was silently limited after confirmation: %+v", g)
	}
	if g.DailyBudget != 5 {
		t.Fatalf("legacy downgrade budget = %v, want 5", g.DailyBudget)
	}
}

func TestRunningBudgetNoteNamesItsCurrency(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := reviewUSDProvider(t, e)
	if err := e.set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"USD": 1}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	pool := e.sc.Pool()
	pool.RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
	j := model.Job{ID: "currency-note-job", Scope: model.ScopeLecture, Stage: model.StageSummary, Status: model.StatusRunning,
		ConfigSnapshot: model.MarshalSnapshot(model.LLMSnapshot{ProviderID: p.ID, ProviderName: p.Name, Model: "gpt-x"})}
	deadline, cancel := context.WithTimeout(sched.WithJob(ctx, j), 2*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		release, _ := pool.Acquire(deadline, p.ID)
		if release != nil {
			release()
		}
		close(done)
	}()
	for !pool.BudgetBlocked(j.ID) && ctx.Err() == nil {
		select {
		case <-done:
			t.Fatal("budgeted request was not held")
		case <-time.After(10 * time.Millisecond):
		}
		if deadline.Err() != nil {
			t.Fatal("request did not enter the budget wait")
		}
	}
	v := e.srv.stageViews(model.ScopeLecture, []model.Job{j}, false, "")[0]
	if v.BudgetCurrency != "USD" || v.Note == nil || !strings.HasPrefix(*v.Note, "USD：") || v.NoteInfo == nil || v.NoteInfo.Code != state.CodeNoteBudgetPaused || v.NoteInfo.Params["currency"] != "USD" {
		t.Fatalf("running note did not name USD: %+v", v)
	}
	cancel()
	<-done
}

func TestLegacyGeneralAPIUpdatesTheOnlyCurrency(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	usd := "USD"
	if _, err := e.set.UpdateProvider(ctx, "deepseek", settings.ProviderInput{Currency: &usd}); err != nil {
		t.Fatal(err)
	}
	e.call("PUT", "/api/settings/general", map[string]any{"daily_budgets": map[string]float64{"USD": 2}}, http.StatusOK, nil)
	e.call("PUT", "/api/settings/general", map[string]any{"daily_budget": 4}, http.StatusOK, nil)
	g := e.set.General()
	if g.DailyBudget != 4 || len(g.DailyBudgets) != 1 || g.DailyBudgets["USD"] != 4 {
		t.Fatalf("legacy single-value write moved or lost USD limit: %+v", g)
	}
}

func TestSystemUsageReportsBothCurrencyBuckets(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	usd := reviewUSDProvider(t, e)
	one, zero, cny := 1.0, 0.0, "CNY"
	if _, err := e.set.UpdateProvider(ctx, "deepseek", settings.ProviderInput{PriceInput: &one, PriceCacheHit: &zero, PriceOutput: &zero, Currency: &cny}); err != nil {
		t.Fatal(err)
	}
	if err := e.set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"CNY": 3, "USD": 1}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	e.sc.Pool().RecordUsage(ctx, "deepseek", 1_000_000, 0, 0)
	e.sc.Pool().RecordUsage(ctx, usd.ID, 1_000_000, 0, 0)
	var sys System
	e.call("GET", "/api/system", nil, http.StatusOK, &sys)
	if sys.UsageToday.EstimatedCost != nil || sys.UsageToday.CostByCurrency["USD"] != 2 || sys.UsageToday.CostByCurrency["CNY"] <= 0 || !sys.BudgetHit {
		t.Fatalf("system usage or budget hit lost a currency: %+v", sys)
	}
}

func TestCurrencyEditDashboardAndResources(t *testing.T) {
	e := newEnvWith(t, envConfig{resources: true})
	ctx := context.Background()
	p := reviewUSDProvider(t, e)
	e.sc.Pool().RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
	e.call("PATCH", "/api/providers/"+p.ID, map[string]any{"currency": "CNY", "price_input": 7}, http.StatusOK, nil)
	e.sc.Pool().RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
	want := map[string]float64{"USD": 2, "CNY": 7}
	var d Dashboard
	e.call("GET", "/api/dashboard", nil, http.StatusOK, &d)
	var dashboardRow ProviderUsage
	for _, row := range d.UsageToday {
		if row.ProviderID == p.ID {
			dashboardRow = row
		}
	}
	if !maps.Equal(dashboardRow.CostByCurrency, want) || dashboardRow.Cost != nil || dashboardRow.Currency != nil || dashboardRow.Requests != 2 || dashboardRow.EquivCostToday != nil {
		t.Fatalf("dashboard after currency edit: %+v", dashboardRow)
	}
	var res resources.Snapshot
	e.call("GET", "/api/resources", nil, http.StatusOK, &res)
	for _, row := range res.Providers {
		if row.ID == p.ID {
			if !maps.Equal(row.CostByCurrency, want) || row.CostToday != nil || row.Currency != nil || row.Today.Requests != 2 || row.EquivCostToday != nil {
				t.Fatalf("resources after currency edit: %+v", row)
			}
			return
		}
	}
	t.Fatal("provider missing from resources")
}

func TestChangingYuanBudgetPreservesDollarGate(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := reviewUSDProvider(t, e)
	pool := e.sc.Pool()
	pool.RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
	for _, tc := range []struct {
		limits map[string]int
		hit    bool
	}{
		{map[string]int{"USD": 1, "CNY": 100}, true},
		{map[string]int{"CNY": 90}, true},
		{map[string]int{"USD": 100, "CNY": 90}, false},
	} {
		e.call("PUT", "/api/settings/general", map[string]any{"daily_budgets": tc.limits}, http.StatusOK, nil)
		if hit := pool.BudgetExceededFor(ctx, p.ID); hit != tc.hit {
			t.Fatalf("limits %v: USD gate %v, want %v", tc.limits, hit, tc.hit)
		}
	}
}

func TestUnpricedCurrencyInUsageViews(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	usd, name, kind, url := "USD", "No model price", model.ProviderOpenAI, "https://fixture.invalid"
	p, err := e.set.CreateProvider(ctx, settings.ProviderInput{Name: &name, Type: &kind, BaseURL: &url, Currency: &usd})
	if err != nil {
		t.Fatal(err)
	}
	e.sc.Pool().RecordUsage(ctx, p.ID, 10, 0, 0)
	var sys System
	e.call("GET", "/api/system", nil, http.StatusOK, &sys)
	if !sys.UsageTodayAvailable || sys.UsageToday.UnpricedByCurrency["USD"] != 1 {
		t.Fatalf("system usage: %+v", sys.UsageToday)
	}
	var d Dashboard
	e.call("GET", "/api/dashboard", nil, http.StatusOK, &d)
	for _, row := range d.UsageToday {
		if row.ProviderID == p.ID && row.UnpricedByCurrency["USD"] == 1 {
			return
		}
	}
	t.Fatalf("missing unpriced USD request: %+v", d.UsageToday)
}

// Review: the system view attributes the unpriced requests with a second
// ledger read. A ledger that moved on after the first read gives no
// attribution (the page then takes the requests as unassigned).
func TestSystemAttributionNeedsTheSameLedger(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	kind, url := model.ProviderOpenAI, "https://fixture.invalid"
	var ids []string
	for _, currency := range []string{"USD", "CNY"} {
		name := "No model price " + currency
		p, err := e.set.CreateProvider(ctx, settings.ProviderInput{Name: &name, Type: &kind, BaseURL: &url, Currency: &currency})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, p.ID)
	}
	e.sc.Pool().RecordUsage(ctx, ids[0], 10, 0, 0)
	first, err := e.sc.UsageToday(ctx)
	if err != nil || first.Unpriced != 1 {
		t.Fatalf("usage: %+v, %v", first, err)
	}
	if got := e.srv.unpricedByCurrency(ctx, first); len(got) != 1 || got["USD"] != 1 {
		t.Fatalf("unchanged ledger: %v", got)
	}
	e.sc.Pool().RecordUsage(ctx, ids[1], 10, 0, 0)
	if got := e.srv.unpricedByCurrency(ctx, first); got != nil {
		t.Fatalf("attribution from a ledger that changed between the reads: %v", got)
	}
}
