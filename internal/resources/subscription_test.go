// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package resources

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

// oai-step5: a subscription provider's row has the API-equivalent cost (a
// partial sum when some requests had none), the requests without usage and
// the plan usage, and no estimated cost; the API-key providers' rows keep
// exactly their fields.
func TestSubscriptionProviderRow(t *testing.T) {
	st, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	clk := newClock()
	today := clk.Now().Format("2006-01-02")
	yesterday := clk.Now().AddDate(0, 0, -1).Format("2006-01-02")
	su := st.(db.SubscriptionUsageStore)
	c1, c2, old := 0.5, 0.25, 9.0
	for _, u := range []model.UsageDaily{
		{ProviderID: "gpt", Day: yesterday, Requests: 1, PromptTokens: 10, CompletionTokens: 1, EquivCost: &old, EquivCurrency: "USD"},
		{ProviderID: "gpt", Day: today, Requests: 2, PromptTokens: 1000, CacheHitTokens: 100, CompletionTokens: 200, EquivCost: &c1, EquivCurrency: "USD"},
		{ProviderID: "gpt", Day: today, Requests: 1, PromptTokens: 500, CompletionTokens: 50, EquivCost: &c2, EquivCurrency: "USD"},
		{ProviderID: "gpt", Day: today, Requests: 1, UsageMissingRequests: 1},
		{ProviderID: "cx", Day: today, Requests: 1, PromptTokens: 5, CompletionTokens: 5, EquivUnpricedRequests: 1},
	} {
		if _, err := su.AddSubscriptionUsage(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.AddUsageDaily(ctx, model.UsageDaily{ProviderID: "ds", Day: today, Requests: 1, PromptTokens: 10, CompletionTokens: 1}); err != nil {
		t.Fatal(err)
	}
	providers := []model.Provider{
		{ID: "ds", Name: "DeepSeek", Type: model.ProviderOpenAI, BalanceAPI: model.BalanceNone, MaxConcurrency: 4},
		{ID: "gpt", Name: "ChatGPT", Type: model.ProviderChatGPTPlan, BalanceAPI: model.BalanceNone, MaxConcurrency: 4},
		{ID: "cx", Name: "Codex", Type: model.ProviderCodexCompat, BalanceAPI: model.BalanceNone, MaxConcurrency: 4},
	}
	s := New(Deps{Store: st, Now: clk.Now, RunCmd: (&fakeSMI{}).Run, Providers: func() []model.Provider { return providers }})
	snap := s.Snapshot(ctx)
	if len(snap.Providers) != 3 {
		t.Fatalf("providers: %+v", snap.Providers)
	}
	ds, gpt, cx := snap.Providers[0], snap.Providers[1], snap.Providers[2]
	if gpt.Today != (Tokens{4, 1500, 100, 250}) || gpt.CostToday != nil || gpt.Currency != nil || gpt.CostUnpricedRequests != 0 {
		t.Fatalf("gpt: %+v", gpt)
	}
	if gpt.EquivCostToday == nil || *gpt.EquivCostToday != 0.75 || gpt.EquivCurrency != "USD" || gpt.EquivPartial == nil || *gpt.EquivPartial ||
		gpt.UsageMissingRequests == nil || *gpt.UsageMissingRequests != 1 {
		t.Fatalf("gpt equivalent: %+v", gpt)
	}
	if gpt.PlanUsage == nil || gpt.PlanUsage.Available || gpt.PlanUsage.ManageURL != ChatGPTUsageURL || gpt.PlanUsage.FetchedAt != "" {
		t.Fatalf("gpt plan usage: %+v", gpt.PlanUsage)
	}
	if cx.EquivCostToday != nil || cx.EquivPartial == nil || !*cx.EquivPartial || cx.PlanUsage == nil || cx.PlanUsage.ManageURL != ChatGPTUsageURL /* R115 */ {
		t.Fatalf("codex: %+v %+v", cx, cx.PlanUsage)
	}
	b, _ := json.Marshal(ds)
	for _, k := range []string{"equiv_cost_today", "equiv_currency", "equiv_partial", "usage_missing_requests", "plan_usage"} {
		if strings.Contains(string(b), `"`+k+`"`) {
			t.Errorf("the API-key row has %s: %s", k, b)
		}
	}
}

// EquivTotal never adds amounts of two currencies: the second one makes
// the sum partial.
func TestEquivTotalCurrencies(t *testing.T) {
	a, b := 1.0, 2.0
	var tot EquivTotal
	tot.Add(model.UsageDaily{EquivCost: &a, EquivCurrency: "USD"})
	tot.Add(model.UsageDaily{EquivCost: &b, EquivCurrency: "EUR"})
	cost, cur, partial, missing := tot.Fields()
	if cost == nil || *cost != 1 || cur != "USD" || !*partial || *missing != 0 {
		t.Fatalf("%v %q %v %v", cost, cur, *partial, *missing)
	}
}

// PlanUsageView keeps the reported values and leaves fetched_at out while
// nothing was fetched.
func TestPlanUsageView(t *testing.T) {
	pct := 42.0
	at := time.Date(2026, 11, 24, 8, 0, 0, 0, time.FixedZone("x", 3600))
	v := PlanUsageView(model.PlanUsage{Available: true, Plan: "plus", Windows: []model.PlanWindow{{ID: "primary", UsedPercent: &pct}},
		FetchedAt: at, Passive: true, Overage: model.OverageOff})
	if !v.Available || v.FetchedAt != "2026-11-24T07:00:00Z" || len(v.Windows) != 1 || !v.Passive || v.Overage != "off" {
		t.Fatalf("%+v", v)
	}
	if v := PlanUsageView(model.PlanUsage{}); v.FetchedAt != "" {
		t.Fatalf("zero: %+v", v)
	}
	if PlanUsageOf(model.Provider{Type: model.ProviderAnthropic}) != nil {
		t.Fatal("an API-key type has a plan usage")
	}
	// ccli-step4: Claude's usage page; no windows yet
	if u := PlanUsageOf(model.Provider{Type: model.ProviderClaudeCLI}); u == nil || u.Available || u.ManageURL != ClaudeUsageURL || len(u.Windows) != 0 {
		t.Fatalf("claude_cli: %+v", u)
	}
	for ptype, want := range map[string]string{model.ProviderChatGPTPlan: ChatGPTUsageURL, model.ProviderClaudeCLI: ClaudeUsageURL,
		model.ProviderCodexCompat: ChatGPTUsageURL, model.ProviderAnthropic: "", model.ProviderOpenAI: ""} {
		if got := ManageUsageURL(ptype); got != want {
			t.Errorf("ManageUsageURL(%s) = %q, want %q", ptype, got, want)
		}
	}
}
