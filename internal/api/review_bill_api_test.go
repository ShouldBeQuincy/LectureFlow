// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// Reviewer's adversarial tests for the p6 billing line (A-01, A-02).

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/model"
)

// reviewPeer is a loopback provider that counts generation POSTs.
type reviewPeer struct {
	srv   *httptest.Server
	posts atomic.Int32
	usage atomic.Value // string: the usage fragment of the next answers
}

func newReviewPeer(t *testing.T) *reviewPeer {
	t.Helper()
	p := &reviewPeer{}
	p.usage.Store(`,"usage":{"prompt_tokens":3,"completion_tokens":1}`)
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/chat/completions":
			p.posts.Add(1)
			fmt.Fprintf(w, `{"choices":[{"message":{"content":"# Title\n\ntext"},"finish_reason":"stop"}]%s}`, p.usage.Load().(string))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/messages":
			p.posts.Add(1)
			fmt.Fprint(w, `{"id":"m","type":"message","content":[{"type":"text","text":"x"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`)
		default:
			fmt.Fprint(w, `{"data":[{"id":"listed"}]}`)
		}
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func reviewRow(t *testing.T, rows []SystemCheck, name string) SystemCheck {
	t.Helper()
	for _, r := range rows {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("no row %s", name)
	return SystemCheck{}
}

// A-01 through the real triggers: "重新检查", the startup run and the run an
// environment change schedules. A provider at its currency's limit gets no
// generation POST on either wire; one whose currency has room is probed; the
// manual test still goes out; raising the limit brings the probe back.
func TestReviewBillDiagnosticsAtBudget(t *testing.T) {
	e := newEnv(t)
	e.srv.diag.waitStartup()
	ctx := context.Background()
	usd, cny, eur := newReviewPeer(t), newReviewPeer(t), newReviewPeer(t)
	add := func(name, typ, cur string, peer *reviewPeer, role, mdl string) model.Provider {
		t.Helper()
		in := settingsPrices(1, 1, 1, cur)
		in.Name, in.Type, in.BaseURL = &name, &typ, &peer.srv.URL
		p, err := e.set.CreateProvider(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.set.SetRole(ctx, role, p.ID, mdl, model.RoleParams{}); err != nil {
			t.Fatal(err)
		}
		return p
	}
	pu := add("RevUSD", model.ProviderOpenAI, "USD", usd, model.RoleSummary, "m-usd")
	pc := add("RevCNY", model.ProviderAnthropic, "CNY", cny, model.RoleRepair, "claude-haiku-4-5")
	pe := add("RevEUR", model.ProviderOpenAI, "EUR", eur, model.RoleTranslate, "m-eur")
	budgets := map[string]float64{"USD": 1, "CNY": 1, "EUR": 100}
	if err := e.set.SetGeneral(ctx, model.GeneralSettings{DailyBudgetsConfirmed: true, DailyBudgets: budgets}); err != nil {
		t.Fatal(err)
	}
	pool := e.sc.Pool()
	pool.RecordUsage(ctx, pu.ID, 2_000_000, 0, 0)
	pool.RecordUsage(ctx, pc.ID, 2_000_000, 0, 0)
	pool.RecordUsage(ctx, pe.ID, 2_000_000, 0, 0) // EUR 2 of 100
	before, err := pool.UsageToday(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := func(what string, rows []SystemCheck, eurPosts int32) {
		t.Helper()
		for _, name := range []string{"api:RevUSD", "api:RevCNY"} {
			r := reviewRow(t, rows, name)
			wantCheck(t, r, "check.api_skipped_budget", "")
			if r.Status != statusWarn {
				t.Errorf("%s: %s status %s", what, name, r.Status)
			}
		}
		wantCheck(t, reviewRow(t, rows, "api:RevEUR"), "check.api_ok", "")
		if usd.posts.Load() != 0 || cny.posts.Load() != 0 || eur.posts.Load() != eurPosts {
			t.Fatalf("%s: generation POSTs usd=%d cny=%d eur=%d, want 0 0 %d", what, usd.posts.Load(), cny.posts.Load(), eur.posts.Load(), eurPosts)
		}
	}
	var sys System
	e.call("POST", "/api/system/recheck", nil, http.StatusOK, &sys)
	want("recheck", sys.Checks, 1)
	e.srv.diag.run(ctx, false) // what start() runs
	want("startup run", e.srv.diag.snapshot(), 2)
	e.srv.diag.rerunAfter(time.Millisecond, false) // what envChanged / componentsChanged schedule
	for i := 0; eur.posts.Load() < 3; i++ {
		if i > 500 {
			t.Fatal("the scheduled run did not probe the EUR provider")
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.srv.diag.running.Lock() // the scheduled run is over
	e.srv.diag.running.Unlock()
	want("scheduled run", e.srv.diag.snapshot(), 3)

	// the user's own click is not held back, on either wire
	for _, tc := range []struct {
		id   string
		peer *reviewPeer
	}{{pu.ID, usd}, {pc.ID, cny}} {
		var manual ProviderTest
		e.call("POST", "/api/providers/"+tc.id+"/test", nil, http.StatusOK, &manual)
		if !manual.OK || tc.peer.posts.Load() != 1 {
			t.Fatalf("manual test of %s: %+v posts=%d", tc.id, manual, tc.peer.posts.Load())
		}
	}
	// no probe wrote to the ledger
	after, err := pool.UsageToday(ctx)
	if err != nil || after.Requests != before.Requests || after.PromptTokens != before.PromptTokens {
		t.Fatalf("ledger changed by probes: before %+v after %+v err=%v", before, after, err)
	}
	// the limit raised: the automatic probe is back
	budgets["USD"] = 10
	if err := e.set.SetGeneral(ctx, model.GeneralSettings{DailyBudgetsConfirmed: true, DailyBudgets: budgets}); err != nil {
		t.Fatal(err)
	}
	var again System // a fresh value: decoding into a used one keeps the old params
	e.call("POST", "/api/system/recheck", nil, http.StatusOK, &again)
	wantCheck(t, reviewRow(t, again.Checks, "api:RevUSD"), "check.api_ok", "")
	wantCheck(t, reviewRow(t, again.Checks, "api:RevCNY"), "check.api_skipped_budget", "")
	if usd.posts.Load() != 2 || cny.posts.Load() != 1 {
		t.Fatalf("after raising USD: usd=%d cny=%d", usd.posts.Load(), cny.posts.Load())
	}
}

// A-02 end to end through the HTTP API: answers without usage from a priced
// provider. What the pages get: no amount and no zero bucket while every
// request is unpriced; a partial amount afterwards; the budget is neither
// reached by the unpriced requests nor kept from being reached by them.
func TestReviewBillMissingUsageViews(t *testing.T) {
	e := newEnv(t)
	e.srv.diag.waitStartup()
	ctx := context.Background()
	peer := newReviewPeer(t)
	peer.usage.Store("")
	name, typ := "RevNoUsage", model.ProviderOpenAI
	in := settingsPrices(1, 1, 1, "USD")
	in.Name, in.Type, in.BaseURL = &name, &typ, &peer.srv.URL
	p, err := e.set.CreateProvider(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.set.SetRole(ctx, model.RoleSyllabusFormat, p.ID, "m", model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	if err := e.set.SetGeneral(ctx, model.GeneralSettings{DailyBudgetsConfirmed: true, DailyBudgets: map[string]float64{"USD": 1}}); err != nil {
		t.Fatal(err)
	}
	var c Course
	e.call("POST", "/api/courses", CourseCreate{Name: "Cryptography", Code: ptr("CSC1003")}, http.StatusCreated, &c)
	base := "/api/courses/" + c.ID
	e.call("POST", base+"/syllabus/raw", SyllabusRawInput{Text: "CSC1003 Cryptography\nWeek 1: block ciphers\n"}, http.StatusOK, nil)

	for i := 1; i <= 3; i++ {
		var fr SyllabusFormatResult
		e.call("POST", base+"/syllabus/format", nil, http.StatusOK, &fr)
		if fr.Markdown == "" || fr.Usage.EstimatedCost != nil || len(fr.Usage.CostByCurrency) != 0 || fr.Usage.UnpricedRequests != 1 {
			t.Fatalf("format %d without usage: %+v", i, fr)
		}
		var sys System
		e.call("GET", "/api/system", nil, http.StatusOK, &sys)
		u := sys.UsageToday
		if !sys.UsageTodayAvailable || u.EstimatedCost != nil || len(u.CostByCurrency) != 0 || len(u.UnknownCosts) != 0 ||
			u.UnpricedRequests != int64(i) || u.BudgetRequests == nil || *u.BudgetRequests != int64(i) || sys.BudgetHit {
			t.Fatalf("after %d unpriced requests: available=%t hit=%t usage=%+v", i, sys.UsageTodayAvailable, sys.BudgetHit, u)
		}
	}
	pool := e.sc.Pool()
	if pool.BudgetExceededForModel(ctx, p.ID, "m") || pool.BudgetUnpriced(ctx) != 3 {
		t.Fatalf("all unpriced: exceeded=%t note=%d", pool.BudgetExceededForModel(ctx, p.ID, "m"), pool.BudgetUnpriced(ctx))
	}
	// the per-provider figures of the dashboard: no amount either
	var dash Dashboard
	e.call("GET", "/api/dashboard", nil, http.StatusOK, &dash)
	found := false
	for _, pu := range dash.UsageToday {
		if pu.ProviderID != p.ID {
			continue
		}
		found = true
		if pu.Cost != nil || len(pu.CostByCurrency) != 0 || pu.CostUnpricedRequests != 3 || pu.Requests != 3 {
			t.Fatalf("dashboard row of an all-unpriced provider: %+v", pu)
		}
	}
	if !found {
		t.Fatalf("no dashboard usage row for the provider: %+v", dash.UsageToday)
	}

	// one answer with usage worth USD 2: a partial sum, and the limit of USD 1 is reached
	peer.usage.Store(`,"usage":{"prompt_tokens":2000000,"completion_tokens":0}`)
	var fr SyllabusFormatResult
	e.call("POST", base+"/syllabus/format", nil, http.StatusOK, &fr)
	if fr.Usage.EstimatedCost == nil || *fr.Usage.EstimatedCost != 2 || fr.Usage.Currency != "USD" || fr.Usage.UnpricedRequests != 0 {
		t.Fatalf("priced format: %+v", fr.Usage)
	}
	var sys System
	e.call("GET", "/api/system", nil, http.StatusOK, &sys)
	u := sys.UsageToday
	if u.CostByCurrency["USD"] != 2 || len(u.CostByCurrency) != 1 || u.UnpricedRequests != 3 || *u.BudgetRequests != 4 || !sys.BudgetHit {
		t.Fatalf("partial coverage: hit=%t usage=%+v", sys.BudgetHit, u)
	}
	if !pool.BudgetExceededForModel(ctx, p.ID, "m") || pool.BudgetUnpriced(ctx) != 3 {
		t.Fatalf("partial: exceeded=%t note=%d", pool.BudgetExceededForModel(ctx, p.ID, "m"), pool.BudgetUnpriced(ctx))
	}
	// and the automatic probe of that provider is now skipped
	posts := peer.posts.Load()
	var again System
	e.call("POST", "/api/system/recheck", nil, http.StatusOK, &again)
	wantCheck(t, reviewRow(t, again.Checks, "api:"+name), "check.api_skipped_budget", "")
	if peer.posts.Load() != posts {
		t.Fatalf("probe sent at the limit: %d → %d", posts, peer.posts.Load())
	}
}
