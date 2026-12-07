// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Independent review evidence for C02 (per-currency costs and daily
// budgets, no conversion). Each test states the behaviour the change should
// have; a failing test is a review finding, a passing one a guard.

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

func reviewUSDProvider(t *testing.T, e *env) model.Provider {
	t.Helper()
	name, typ, url, key := "OpenAI", model.ProviderOpenAI, "https://api.example.com", "sk-review-test"
	in := settingsPrices(2, 0.5, 8, "USD")
	in.Name, in.Type, in.BaseURL, in.APIKey = &name, &typ, &url, &key
	p, err := e.set.CreateProvider(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// R-wizard: "本次整理用量" of the course wizard (POST /syllabus/format) is
// priced with the syllabus_format role's provider; its currency must reach
// the page (util.js fmtCurrencyCosts falls back to CNY without it).
func TestReviewC02SyllabusFormatCarriesCurrency(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.set.UpdateProvider(ctx, "deepseek", settingsPrices(2, 0.5, 8, "USD")); err != nil {
		t.Fatal(err)
	}
	var c Course
	e.call("POST", "/api/courses", CourseCreate{Name: "Cryptography", Code: ptr("CSC1003")}, http.StatusCreated, &c)
	base := "/api/courses/" + c.ID
	var doc SyllabusDoc
	e.call("POST", base+"/syllabus/raw", SyllabusRawInput{Text: "CSC1003 Cryptography\nWeek 1: block ciphers\n"}, http.StatusOK, &doc)
	e.llm.SetResponse(llmtest.RoleSyllabusFormat, "# CSC1003 Cryptography\n\n## Key Terms\n\nblock cipher")
	var fr SyllabusFormatResult
	e.call("POST", base+"/syllabus/format", nil, http.StatusOK, &fr)
	if fr.Usage.EstimatedCost == nil {
		t.Fatalf("precondition: a priced provider gives an estimate: %+v", fr.Usage)
	}
	if fr.Usage.Currency != "USD" || fr.Usage.CostByCurrency["USD"] <= 0 {
		t.Errorf("syllabus format usage of a USD provider: currency=%q cost_by_currency=%v estimated_cost=%v (the wizard shows it as CNY)",
			fr.Usage.Currency, fr.Usage.CostByCurrency, *fr.Usage.EstimatedCost)
	}
}

// R-zero: today's usage on the diagnostics page. With no price at all, or
// with every request of the day unpriced (D3), the amount is unknown and
// the page must show "未配置价格"/no amount, not "¥0.00" (view_system.js
// shows an amount whenever cost_by_currency has a key).
func TestReviewC02SystemUsageUnknownCostHasNoZeroAmount(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	today := time.Now().In(time.Local).Format("2006-01-02")
	if err := e.st.AddUsageDaily(ctx, model.UsageDaily{ProviderID: "deepseek", Day: today, Requests: 2, PromptTokens: 2000, CompletionTokens: 100}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := settings.AddUnpricedRequest(ctx, e.st, "deepseek", today); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what string) {
		t.Helper()
		var sys System
		e.call("GET", "/api/system", nil, http.StatusOK, &sys)
		u := sys.UsageToday
		if u.EstimatedCost != nil {
			t.Fatalf("%s: precondition: estimated_cost %v, want null", what, *u.EstimatedCost)
		}
		if len(u.CostByCurrency) != 0 {
			t.Errorf("%s: estimated_cost is null but cost_by_currency=%v (the diagnostics page shows an amount of 0 instead of \"no prices\")", what, u.CostByCurrency)
		}
	}
	check("no price configured")
	if _, err := e.set.UpdateProvider(ctx, "deepseek", settingsPrices(2, 0.5, 8, "CNY")); err != nil {
		t.Fatal(err)
	}
	check("priced provider, every request of the day unpriced (D3)")
}

// R-history-deleted: a job recorded before cost_currency existed has no
// currency of its own. Deleting its provider must not turn its US$ amount
// into ¥ (the brief: rather "currency unknown" than a wrong currency).
func TestReviewC02OldJobKeepsCurrencyAfterProviderDeletion(t *testing.T) {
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
	// a run recorded by the previous version: estimated_cost, no cost_currency
	if err := e.st.SetJobStats(ctx, j.ID, model.JobStats{PromptTokens: 1000, CompletionTokens: 100, Requests: 1, EstimatedCost: 0.59}); err != nil {
		t.Fatal(err)
	}
	label := func() (string, map[string]float64) {
		var lv Lecture
		e.call("GET", "/api/lectures/"+l.ID, nil, http.StatusOK, &lv)
		return stageOf(lv.Stages, model.StageTranslate).Stats.Currency, lv.Usage.CostByCurrency
	}
	checkUnknown := func() {
		t.Helper()
		var lv Lecture
		e.call("GET", "/api/lectures/"+l.ID, nil, http.StatusOK, &lv)
		stage := stageOf(lv.Stages, model.StageTranslate).Stats
		for _, usage := range []UsageStats{stage, lv.Usage} {
			if usage.EstimatedCost != nil || len(usage.UnknownCosts) != 1 || usage.UnknownCosts[0] != 0.59 {
				t.Fatalf("historical amount without currency: %+v", usage)
			}
		}
	}
	checkUnknown()
	known := model.JobStats{PromptTokens: 1000, CompletionTokens: 100, Requests: 1, EstimatedCost: 0.59, CostCurrency: "USD"}
	if err := e.st.SetJobStats(ctx, j.ID, known); err != nil {
		t.Fatal(err)
	}
	if cur, _ := label(); cur != "USD" {
		t.Fatalf("precondition: the provider's currency while it exists: %q", cur)
	}
	if _, err := e.set.DeleteProvider(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if cur, sum := label(); cur == "CNY" || sum["CNY"] > 0 {
		t.Errorf("after deleting its provider the old US$0.59 is shown as ¥: stage currency %q, lecture cost_by_currency %v", cur, sum)
	}
	if cur, sum := label(); cur != "USD" || sum["USD"] != 0.59 {
		t.Fatalf("recorded USD after deletion: %q %v", cur, sum)
	}
	known.CostCurrency = ""
	if err := e.st.SetJobStats(ctx, j.ID, known); err != nil {
		t.Fatal(err)
	}
	checkUnknown()
}

// R-history-role: a course job without a snapshot (glossary_seed) has no
// recorded currency before this change; its amount follows the role's
// CURRENT provider, so switching the role relabels old money.
func TestReviewC02OldCourseJobIsNotRelabelledByARoleChange(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var c Course
	e.call("POST", "/api/courses", CourseCreate{Name: "Cryptography", Code: ptr("CSC1003")}, http.StatusCreated, &c)
	base := "/api/courses/" + c.ID
	var doc SyllabusDoc
	e.call("POST", base+"/syllabus/raw", SyllabusRawInput{Text: "CSC1003 Cryptography\nWeek 1: block ciphers\n"}, http.StatusOK, &doc)
	e.call("PUT", base+"/syllabus", SyllabusSaveInput{Markdown: "# CSC1003 Cryptography\n\n## Key Terms\n\nblock cipher"}, http.StatusOK, &c)
	j, err := e.st.GetCurrentJob(ctx, model.ScopeCourse, c.ID, model.StageGlossarySeed)
	if err != nil {
		t.Fatal(err)
	}
	// run by the previous version with the glossary role on DeepSeek
	if err := e.st.SetJobStats(ctx, j.ID, model.JobStats{PromptTokens: 1000, CompletionTokens: 100, Requests: 1, EstimatedCost: 0.26}); err != nil {
		t.Fatal(err)
	}
	label := func() string {
		var cv Course
		e.call("GET", base, nil, http.StatusOK, &cv)
		return stageOf(cv.Stages, model.StageGlossarySeed).Stats.Currency
	}
	first := label()
	p := reviewUSDProvider(t, e)
	if err := e.set.SetRole(ctx, model.RoleGlossary, p.ID, "gpt-x", model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	if second := label(); second != first {
		t.Errorf("an old glossary_seed amount changed currency when the glossary role moved to another provider: %q → %q", first, second)
	}
}

// R-downgrade: a budget set on the new settings page (daily_budgets only,
// as view_settings.js sends it) leaves daily_budget at 0; an older
// LectureFlow reading the same database then runs without any budget.
func TestReviewC02NewBudgetReachesTheLegacyField(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.call("PUT", "/api/settings/general", map[string]any{"daily_budgets": map[string]float64{"CNY": 5}}, http.StatusOK, nil)
	raw, _, err := e.st.GetKV(ctx, model.KVSettingsGeneral)
	if err != nil {
		t.Fatal(err)
	}
	var old struct {
		DailyBudget float64 `json:"daily_budget"`
	}
	if err := json.Unmarshal([]byte(raw), &old); err != nil {
		t.Fatal(err)
	}
	if old.DailyBudget == 0 {
		t.Errorf("stored %s: an older version reads daily_budget 0 (no limit at all)", raw)
	}
}
