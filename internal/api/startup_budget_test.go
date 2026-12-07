// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

func TestStartupPingAtBudget(t *testing.T) {
	e := newEnv(t)
	e.srv.diag.waitStartup()
	ctx := context.Background()
	var posts atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/models" {
			fmt.Fprint(w, `{"data":[{"id":"catalog-model"}]}`)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/chat/completions" {
			posts.Add(1)
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"x"}}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
	}))
	defer peer.Close()
	name, typ := "Proxy", model.ProviderOpenAI
	input := settingsPrices(1, 1, 1, "USD")
	input.Name, input.Type, input.BaseURL = &name, &typ, &peer.URL
	p, err := e.set.CreateProvider(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.set.SetRole(ctx, model.RoleSummary, p.ID, "sample-model", model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	if err := e.set.SetGeneral(ctx, model.GeneralSettings{DailyBudgetsConfirmed: true, DailyBudgets: map[string]float64{"USD": 1}}); err != nil {
		t.Fatal(err)
	}
	pool := e.sc.Pool()
	pool.RecordUsage(ctx, p.ID, 2_000_000, 0, 0)
	if !pool.BudgetExceededForModel(ctx, p.ID, "sample-model") {
		t.Fatal("budget control: USD limit was not reached")
	}
	check := func() SystemCheck {
		t.Helper()
		for _, spec := range e.srv.diag.specs(diagEnv{}, false) {
			if spec.name == "api:"+p.Name {
				return spec.fn(ctx)
			}
		}
		t.Fatalf("missing startup check for %s", p.Name)
		return SystemCheck{}
	}
	row := check()
	wantCheck(t, row, "check.api_skipped_budget", "")
	if calls := posts.Load(); calls != 0 || row.Status != statusWarn {
		t.Fatalf("USD 2 recorded against USD 1 limit; startup diagnostic sent %d completion POST, status=%s", calls, row.Status)
	}

	var manual ProviderTest
	e.call("POST", "/api/providers/"+p.ID+"/test", nil, http.StatusOK, &manual)
	if !manual.OK || posts.Load() != 1 {
		t.Fatalf("manual probe %+v, posts=%d", manual, posts.Load())
	}

	// No configured model: admission uses the model ultimately selected from GET /models.
	tf := `{"timezone":"UTC","models":{"catalog-model":{"input":1,"input_cache_hit":1,"output":1,"currency":"CNY"}}}`
	input = settings.ProviderInput{Tariff: &tf}
	if _, err := e.set.UpdateProvider(ctx, p.ID, input); err != nil {
		t.Fatal(err)
	}
	if err := e.set.SetRole(ctx, model.RoleSummary, "deepseek", "control", model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	wantCheck(t, check(), "check.api_ok", "")
	if posts.Load() != 2 {
		t.Fatalf("catalog model with available CNY budget: posts=%d", posts.Load())
	}
	if err := e.set.SetGeneral(ctx, model.GeneralSettings{DailyBudgetsConfirmed: true, DailyBudgets: map[string]float64{"CNY": 1}}); err != nil {
		t.Fatal(err)
	}
	pool.RecordRequest(ctx, p.ID, "catalog-model", time.Now(), 1_000_000, 0, 0)
	wantCheck(t, check(), "check.api_skipped_budget", "")
	if posts.Load() != 2 {
		t.Fatalf("catalog model at its CNY limit: posts=%d", posts.Load())
	}
	u, err := pool.UsageToday(ctx)
	if err != nil || u.Requests != 2 {
		t.Fatalf("probes changed the ledger: requests=%d err=%v", u.Requests, err)
	}
}
