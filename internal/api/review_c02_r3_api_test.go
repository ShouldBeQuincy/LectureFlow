// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Independent review, round 3, of C02: the lead's ruling that a priced
// provider without a currency counts as CNY in every outlet, marked where
// its own amount is shown. A failing test is a finding.

package api

import (
	"context"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/resources"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
	"lectureflow/internal/state"
)

func r3LegacyProvider(t *testing.T, e *env) model.Provider {
	t.Helper()
	// a loopback address: these tests never send a request to it
	name, typ, url, key := "Custom", model.ProviderOpenAI, "http://127.0.0.1:9/v1", "sk-review-test"
	in1, in2, in3 := 1.0, 0.0, 0.0
	p, err := e.set.CreateProvider(context.Background(), settings.ProviderInput{Name: &name, Type: &typ, BaseURL: &url, APIKey: &key, PriceInput: &in1, PriceCacheHit: &in2, PriceOutput: &in3})
	if err != nil {
		t.Fatal(err)
	}
	if settings.ProviderCurrency(p) != nil {
		t.Fatal("precondition: no currency")
	}
	return p
}

// r3LegacyDeepSeek turns the env's DeepSeek provider (served by the fake
// LLM server, so no request leaves the machine) into a priced provider
// without a currency.
func r3LegacyDeepSeek(t *testing.T, e *env) model.Provider {
	t.Helper()
	one, zero, none := 1.0, 0.0, ""
	p, err := e.set.UpdateProvider(context.Background(), "deepseek", settings.ProviderInput{PriceInput: &one, PriceCacheHit: &zero, PriceOutput: &zero, Currency: &none})
	if err != nil {
		t.Fatal(err)
	}
	if settings.ProviderCurrency(p) != nil || !settings.HasAnyPrice(p) {
		t.Fatalf("precondition: priced, no currency: %+v", p)
	}
	return p
}

// R3-cny-outlets: the course wizard's usage, the resource snapshot, an old
// job of the provider and the budget wait of a running stage (currency
// and note) all say CNY for the same priced provider without a currency.
func TestReviewC02R3LegacyProviderOutletsAgree(t *testing.T) {
	e := newEnvWith(t, envConfig{resources: true})
	ctx := context.Background()
	p := r3LegacyDeepSeek(t, e)

	// the course wizard's usage (before any budget is reached)
	if err := e.set.SetRole(ctx, model.RoleSyllabusFormat, p.ID, "deepseek-chat", model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	cc := e.course("Cryptography")
	var doc SyllabusDoc
	e.call("POST", "/api/courses/"+cc.ID+"/syllabus/raw", SyllabusRawInput{Text: "CSC1003 Cryptography\nWeek 1: block ciphers\n"}, http.StatusOK, &doc)
	e.llm.SetResponse(llmtest.RoleSyllabusFormat, "# CSC1003 Cryptography\n\n## Key Terms\n\nblock cipher")
	var fr SyllabusFormatResult
	e.call("POST", "/api/courses/"+cc.ID+"/syllabus/format", nil, http.StatusOK, &fr)
	if fr.Usage.EstimatedCost == nil || fr.Usage.Currency != "CNY" || fr.Usage.CostByCurrency["CNY"] <= 0 {
		t.Errorf("wizard usage of the legacy provider: currency %q map %v", fr.Usage.Currency, fr.Usage.CostByCurrency)
	}

	if err := e.set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"CNY": 1}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	pool := e.sc.Pool()
	pool.RecordUsage(ctx, p.ID, 2_000_000, 0, 0)

	var snap resources.Snapshot
	e.call("GET", "/api/resources", nil, http.StatusOK, &snap)
	resCur := "<missing>"
	for _, row := range snap.Providers {
		if row.ID == p.ID {
			resCur = "<nil>"
			if row.Currency != nil {
				resCur = *row.Currency
			}
		}
	}
	if resCur != "CNY" {
		t.Errorf("resource snapshot currency %s, want CNY", resCur)
	}

	// an old job of this provider (no recorded currency)
	c := e.course("Operating Systems")
	l := e.lecture(c.ID, "Deadlocks")
	e.allDone(l.ID)
	j, err := e.st.GetCurrentJob(ctx, model.ScopeLecture, l.ID, model.StageTranslate)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetJobSnapshot(ctx, j.ID, model.MarshalSnapshot(model.LLMSnapshot{ProviderID: p.ID, ProviderName: p.Name, Model: "deepseek-chat"})); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetJobStats(ctx, j.ID, model.JobStats{PromptTokens: 1000, CompletionTokens: 100, Requests: 1, EstimatedCost: 0.5}); err != nil {
		t.Fatal(err)
	}
	var lv Lecture
	e.call("GET", "/api/lectures/"+l.ID, nil, http.StatusOK, &lv)
	for _, usage := range []UsageStats{stageOf(lv.Stages, model.StageTranslate).Stats, lv.Usage} {
		if usage.EstimatedCost != nil || len(usage.UnknownCosts) != 1 || usage.UnknownCosts[0] != 0.5 {
			t.Fatalf("unlabelled old amount: %+v", usage)
		}
	}
	if err := e.st.SetJobStats(ctx, j.ID, model.JobStats{PromptTokens: 1000, CompletionTokens: 100, Requests: 1, EstimatedCost: 0.5, CostCurrency: "CNY"}); err != nil {
		t.Fatal(err)
	}
	lv = Lecture{}
	e.call("GET", "/api/lectures/"+l.ID, nil, http.StatusOK, &lv)
	if sv := stageOf(lv.Stages, model.StageTranslate); sv.Stats.Currency != "CNY" || lv.Usage.CostByCurrency["CNY"] != 0.5 {
		t.Errorf("old job of the legacy provider: stage currency %q, lecture %v unknown %v; want CNY 0.5", sv.Stats.Currency, lv.Usage.CostByCurrency, lv.Usage.UnknownCosts)
	}

	// a running stage held by the CNY budget (Acquire only: no request is sent)
	rj := model.Job{ID: "r3-legacy-note", Scope: model.ScopeLecture, Stage: model.StageSummary, Status: model.StatusRunning,
		ConfigSnapshot: model.MarshalSnapshot(model.LLMSnapshot{ProviderID: p.ID, ProviderName: p.Name, Model: "deepseek-chat"})}
	if err := e.set.SetRole(ctx, model.RoleSummary, p.ID, "deepseek-chat", model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	deadline, cancel := context.WithTimeout(sched.WithJob(ctx, rj), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		release, _ := pool.Acquire(deadline, p.ID)
		if release != nil {
			release()
		}
		close(done)
	}()
	for !pool.BudgetBlocked(rj.ID) {
		select {
		case <-done:
			t.Fatal("the legacy provider's request was not held by the CNY budget")
		case <-time.After(10 * time.Millisecond):
		}
		if deadline.Err() != nil {
			t.Fatal("no budget wait")
		}
	}
	v := e.srv.stageViews(model.ScopeLecture, []model.Job{rj}, false, "")[0]
	note := "<nil>"
	if v.Note != nil {
		note = *v.Note
	}
	if v.BudgetCurrency != "CNY" || !strings.HasPrefix(note, "CNY：") || v.NoteInfo == nil || v.NoteInfo.Code != state.CodeNoteBudgetPaused || v.NoteInfo.Params["currency"] != "CNY" {
		t.Errorf("running stage of the legacy provider: budget_currency %q note %q info %+v", v.BudgetCurrency, note, v.NoteInfo)
	}
	cancel()
	<-done
}

// R3-cny-dashboard-delete: the dashboard row of a deleted legacy provider
// keeps CNY (recorded at deletion) and the CNY total is unchanged.
func TestReviewC02R3DeletedLegacyProviderOnDashboard(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := r3LegacyProvider(t, e)
	e.sc.Pool().RecordUsage(ctx, p.ID, 2_000_000, 0, 0)
	if _, err := e.set.DeleteProvider(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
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
	if row == nil || row.Cost == nil || math.Abs(*row.Cost-2) > 1e-9 || row.Currency == nil || *row.Currency != "CNY" {
		t.Errorf("deleted legacy provider row %+v", row)
	}
	if sys.UsageToday.CostByCurrency["CNY"] != 2 || len(sys.UsageToday.UnknownCosts) != 0 {
		t.Errorf("today after deleting the legacy provider: %v unknown %v", sys.UsageToday.CostByCurrency, sys.UsageToday.UnknownCosts)
	}
}

// R3-require: a PATCH that only renames a legacy priced provider passes;
// changing its price without a currency is refused; with one it passes.
func TestReviewC02R3PatchLegacyProvider(t *testing.T) {
	e := newEnv(t)
	p := r3LegacyProvider(t, e)
	e.call("PATCH", "/api/providers/"+p.ID, map[string]any{"name": "Renamed"}, http.StatusOK, nil)
	if info := e.callErrInfo("PATCH", "/api/providers/"+p.ID, map[string]any{"price_input": 2}, http.StatusBadRequest); info.Code != settings.CodeCurrencyRequired {
		t.Errorf("price change without currency: %+v", info)
	}
	e.call("PATCH", "/api/providers/"+p.ID, map[string]any{"price_input": 2, "currency": "cny"}, http.StatusOK, nil)
	got, _ := e.set.Provider(p.ID)
	if c := settings.ProviderCurrency(got); c == nil || *c != "CNY" {
		t.Errorf("currency after the PATCH: %v", c)
	}
}

// R3-form: what the settings form sends when a legacy provider (priced, no
// currency) is saved with an unrelated change: every field, the same prices
// and currency "" (view_settings.js onSubmit). The old provider is not
// forced to choose a currency; a changed price is refused without one.
func TestReviewC02R3FormPayloadForLegacyProvider(t *testing.T) {
	e := newEnv(t)
	p := r3LegacyProvider(t, e)
	body := map[string]any{"name": "Renamed", "type": model.ProviderOpenAI, "base_url": p.BaseURL, "max_concurrency": p.MaxConcurrency, "rpm": p.RPM,
		"balance_api": "none", "price_input": 1, "price_cache_hit": 0, "price_output": 0, "currency": ""}
	e.call("PATCH", "/api/providers/"+p.ID, body, http.StatusOK, nil)
	body["price_output"] = 2
	if info := e.callErrInfo("PATCH", "/api/providers/"+p.ID, body, http.StatusBadRequest); info.Code != settings.CodeCurrencyRequired {
		t.Errorf("changed price without currency: %+v", info)
	}
	got, _ := e.set.Provider(p.ID)
	if got.Name != "Renamed" || *got.PriceOutput != 0 || settings.ProviderCurrency(got) != nil {
		t.Errorf("after the refused PATCH: %+v", got)
	}
}

// R3-unknown-field: the stats the scheduler writes when a job recorded
// before currencies existed is retried (round-3 P1-1: the old amount in
// unknown_costs, the new one in its currency, no scalar). The stage and the
// lecture must show both amounts; dropping unknown_costs from usageOf
// leaves only the new currency (the round-2 symptom).
func TestReviewC02R3RetriedOldJobShowsBothAmounts(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	c := e.course("Operating Systems")
	l := e.lecture(c.ID, "Deadlocks")
	e.allDone(l.ID)
	j, err := e.st.GetCurrentJob(ctx, model.ScopeLecture, l.ID, model.StageSummary)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetJobStats(ctx, j.ID, model.JobStats{PromptTokens: 4000, Requests: 4, CostByCurrency: map[string]float64{"USD": 0.59}, UnknownCosts: []float64{0.30}}); err != nil {
		t.Fatal(err)
	}
	var lv Lecture
	e.call("GET", "/api/lectures/"+l.ID, nil, http.StatusOK, &lv)
	sv := stageOf(lv.Stages, model.StageSummary).Stats
	t.Logf("stage: map %v unknown %v scalar %v; lecture: map %v unknown %v", sv.CostByCurrency, sv.UnknownCosts, sv.EstimatedCost, lv.Usage.CostByCurrency, lv.Usage.UnknownCosts)
	for what, u := range map[string]UsageStats{"stage": sv, "lecture": lv.Usage} {
		if u.CostByCurrency["USD"] != 0.59 || len(u.UnknownCosts) != 1 || u.UnknownCosts[0] != 0.30 || u.EstimatedCost != nil {
			t.Errorf("%s: map %v unknown %v scalar %v; want USD 0.59 and unknown [0.30], no scalar", what, u.CostByCurrency, u.UnknownCosts, u.EstimatedCost)
		}
	}
}
