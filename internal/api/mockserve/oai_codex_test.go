// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/api"
	"lectureflow/internal/model"
	"lectureflow/internal/resources"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
)

// oai-step7: Codex Compatibility in the mock (oai_codex.go).

func codexAccount(t *testing.T, base, id, sc string) api.ProviderAccountView {
	t.Helper()
	var acc api.ProviderAccountView
	doJSON(t, "GET", base+"/api/providers/"+id+"/account?mock="+sc, nil, http.StatusOK, &acc)
	return acc
}

// Every account usage state of scenario oai_codex, as the real server shows
// them; "重新查询" answers (or fails again), the stale one recovers.
func TestOAICodexUsageStates(t *testing.T) {
	noLatency(t)
	srv := testServer(t)
	ps := subProviders(t, srv.URL+"/api/providers?mock=oai_codex")
	if len(ps) != len(codexStates) {
		t.Fatalf("providers: %d", len(ps))
	}
	for _, id := range codexStates {
		p := ps[id]
		if p.Auth == nil || p.Auth.State != api.AuthStateSignedIn || p.Auth.Plan != "plus" || p.Auth.PlanUsage != nil || p.ManageUsageURL != resources.ChatGPTUsageURL {
			t.Errorf("%s: %+v", id, p.Auth)
		}
	}
	// Resource rows preserve the passive/no-read fixtures. Opening the
	// account is different: unless the last active answer is recent, it queries.
	var initial resources.Snapshot
	doJSON(t, "GET", srv.URL+"/api/resources?mock=oai_codex", nil, http.StatusOK, &initial)
	before := make(map[string]*resources.PlanUsage)
	for _, row := range initial.Providers {
		before[row.ID] = row.PlanUsage
	}
	u := codexAccount(t, srv.URL, "codex", "oai_codex").PlanUsage
	if v := before["codex"]; v == nil || v.FetchedAt == "" || u.FetchedAt != v.FetchedAt {
		t.Fatal("the account queried again despite a recent active snapshot")
	}
	if !u.Available || u.Stale || u.Passive || u.Error != nil || len(u.Windows) != 3 || u.Credits == nil || u.Credits.Balance != "12.50" {
		t.Fatalf("codex: %+v", u)
	}
	if w := u.Windows[2]; w.Label == "" || w.ResetsAt != nil || u.Windows[0].Label != "" || u.Windows[0].ResetsAt == nil {
		t.Fatalf("windows: %+v", u.Windows)
	}
	if u := codexAccount(t, srv.URL, "codex-unlimited", "oai_codex").PlanUsage; u.Credits == nil || !u.Credits.Unlimited || u.Windows[0].ResetsAt != nil {
		t.Fatalf("unlimited: %+v", u)
	}
	nb := codexAccount(t, srv.URL, "codex-no-balance", "oai_codex").PlanUsage
	if !nb.Stale || nb.Error == nil || nb.Error.Code != "codexusage.temporary" || nb.Credits == nil || nb.Credits.HasCredits {
		t.Fatalf("no balance: %+v", nb)
	}
	if u := before["codex-passive"]; u == nil || !u.Passive || u.Plan != "" || len(u.Windows) != 2 || u.Windows[1].WindowSeconds != 0 {
		t.Fatalf("passive local snapshot: %+v", u)
	}
	if u := codexAccount(t, srv.URL, "codex-passive", "oai_codex").PlanUsage; u == nil || !u.Available || u.Passive || u.Stale || u.FetchedAt == "" || u.Error != nil {
		t.Fatalf("first active query after passive observation: %+v", u)
	}
	if u := codexAccount(t, srv.URL, "codex-failed", "oai_codex").PlanUsage; u.Available || u.FetchedAt != "" || u.Error == nil || u.Error.Code != "codexusage.blocked" {
		t.Fatalf("failed: %+v", u)
	}
	if u := before["codex-never"]; u == nil || u.Available || u.Error != nil || u.FetchedAt != "" {
		t.Fatalf("never queried local snapshot: %+v", u)
	}
	if u := codexAccount(t, srv.URL, "codex-never", "oai_codex").PlanUsage; u == nil || !u.Available || u.Error != nil || u.FetchedAt == "" {
		t.Fatalf("never queried before opening the account: %+v", u)
	}
	// "重新查询"
	refresh := func(id string) *resources.PlanUsage {
		var acc api.ProviderAccountView
		doJSON(t, "POST", srv.URL+"/api/providers/"+id+"/account/refresh?mock=oai_codex", nil, http.StatusOK, &acc)
		return acc.PlanUsage
	}
	if u := refresh("codex-never"); !u.Available || u.FetchedAt == "" || u.Error != nil {
		t.Fatalf("never, refreshed: %+v", u)
	}
	if u := refresh("codex-failed"); u.Available || u.Error == nil {
		t.Fatalf("failed, refreshed: %+v", u)
	}
	if u := refresh("codex-no-balance"); u.Stale || u.Error != nil || u.FetchedAt == nb.FetchedAt {
		t.Fatalf("stale, refreshed: %+v", u)
	}
	// the dashboard and the resource bar read the snapshots: a row each
	var res resources.Snapshot
	doJSON(t, "GET", srv.URL+"/api/resources?mock=oai_codex", nil, http.StatusOK, &res)
	rows := map[string]resources.Provider{}
	for _, r := range res.Providers {
		rows[r.ID] = r
	}
	for _, id := range codexStates {
		r, ok := rows[id]
		if !ok || r.PlanUsage == nil || r.EquivPartial == nil || r.UsageMissingRequests == nil || r.CostToday != nil {
			t.Errorf("resource row %s: %+v", id, r)
		}
		if ok && r.PlanUsage != nil && r.PlanUsage.Error != nil {
			t.Errorf("resource row %s carries the error", id)
		}
	}
	if !rows["codex-never"].PlanUsage.Available || rows["codex-failed"].PlanUsage.Available {
		t.Errorf("resource rows: %+v %+v", rows["codex-never"].PlanUsage, rows["codex-failed"].PlanUsage)
	}
	var d api.Dashboard
	doJSON(t, "GET", srv.URL+"/api/dashboard?mock=oai_codex", nil, http.StatusOK, &d)
	n := 0
	for _, u := range d.UsageToday {
		if strings.HasPrefix(u.ProviderID, "codex") && u.PlanUsage != nil {
			n++
		}
	}
	if n != len(codexStates) {
		t.Errorf("dashboard rows: %d", n)
	}
}

// A completed reset changes the simulated service, not the local snapshot:
// a failed reread must still show the previous values, and no_credit must
// not query at all.
func TestMockCodexUnsuccessfulReread(t *testing.T) {
	now := epoch()
	p := newSubProvider("p", "Mock", model.ProviderCodexCompat, now)
	st := &store{}
	setupCodexState(st, p.ID, "codex", now)
	c := st.codexOf(p.ID)
	before := *c.usage.Windows[0].UsedPercent
	c.failing = &model.ErrorInfo{Code: "codexusage.temporary"}
	_, v, err := st.consumeCodex(p, "mock-reset", "mock-credit-soon", now)
	out := v.(api.ResetCreditConsumeView)
	if err != nil || out.Code != "reset" || out.PlanUsageRefreshed || !out.PlanUsage.Stale || out.PlanUsage.Error == nil || *out.PlanUsage.Windows[0].UsedPercent != before {
		t.Fatal("failed reread did not preserve the last observed usage with its error")
	}
	c.failing = nil
	_, v, err = st.consumeCodex(p, "mock-none", "not-in-list", now)
	out = v.(api.ResetCreditConsumeView)
	if err != nil || out.Code != "no_credit" || out.PlanUsageRefreshed || out.PlanUsage.Error == nil {
		t.Fatal("no_credit caused a usage query")
	}
	_, v, err = st.consumeCodex(p, "mock-reset", "mock-credit-soon", now)
	out = v.(api.ResetCreditConsumeView)
	if err != nil || out.Code != "already_redeemed" || !out.PlanUsageRefreshed || out.PlanUsage.Stale || out.PlanUsage.Error != nil || *out.PlanUsage.Windows[0].UsedPercent != 0 {
		t.Fatal("successful reread did not observe the reset that already happened")
	}
}

// The credits and using one: the four results by credit id, the same id
// again, a network failure (unknown, and the retry already_redeemed), the
// refusals.
func TestOAICodexResetCredits(t *testing.T) {
	noLatency(t)
	srv := testServer(t)
	u := func(id, rest string) string { return srv.URL + "/api/providers/" + id + rest + "?mock=oai_codex" }
	var list api.ResetCreditsView
	doJSON(t, "GET", u("codex", "/reset-credits"), nil, http.StatusOK, &list)
	if list.Available != 4 || !list.AvailableExact || list.TotalEarned == nil || len(list.Credits) != 4 ||
		list.Credits[0].ID != "mock-credit-soon" || list.Credits[3].ExpiresAt != "" {
		t.Fatalf("unexpected credit list: %d available, %d entries", list.Available, len(list.Credits))
	}
	_, b := rawCall(t, "GET", u("codex-unlimited", "/reset-credits"), nil)
	if !strings.Contains(string(b), `"credits":[]`) {
		t.Fatal("expected an empty credit array")
	}
	wantCode(t, "GET", u("codex-failed", "/reset-credits"), nil, http.StatusBadGateway, "codexusage.blocked")
	// D51 as the real server: the list's opaque binding; another sign-in's,
	// an explicit "" or null is 412 before anything is used
	if list.AccountBinding == "" {
		t.Fatal("the list carries no account_binding")
	}
	for _, binding := range []any{"mock-list-codex-another-sign-in", "", nil} {
		body := map[string]any{"redeem_request_id": "99999999-2222-4333-8444-555555555555", "credit_id": "mock-credit-soon", "account_binding": binding}
		wantCode(t, "POST", u("codex", "/reset-credits/consume"), body, http.StatusPreconditionFailed, "codexusage.invalid_request")
	}
	var after api.ResetCreditsView
	doJSON(t, "GET", u("codex", "/reset-credits"), nil, http.StatusOK, &after)
	if after.Available != list.Available || after.AccountBinding != list.AccountBinding {
		t.Fatalf("refused confirmation: %d available, same account binding=%t", after.Available, after.AccountBinding == list.AccountBinding)
	}
	wantCode(t, "POST", u("codex", "/reset-credits/consume"), map[string]any{"redeem_request_id": "nope"}, http.StatusBadRequest, "request.bad_param")
	// a credit ID codexusage would not send: refused as by the real server
	wantCode(t, "POST", u("codex", "/reset-credits/consume"), map[string]any{"redeem_request_id": "99999999-2222-4333-8444-555555555556", "credit_id": "not an id!"}, http.StatusBadRequest, "codexusage.invalid_request")
	wantCode(t, "POST", u("codex", "/reset-credits"), nil, http.StatusMethodNotAllowed, "request.method_not_allowed")
	consume := func(id, key, credit string) api.ResetCreditConsumeView {
		t.Helper()
		var out api.ResetCreditConsumeView
		doJSON(t, "POST", u(id, "/reset-credits/consume"), map[string]any{"redeem_request_id": key, "credit_id": credit}, http.StatusOK, &out)
		return out
	}
	// the plan limit wait of "codex" ends with a reset
	if p := subProviders(t, srv.URL+"/api/providers?mock=oai_codex")["codex"]; p.Wait == nil || p.Wait.Until == "" {
		t.Fatalf("no wait: %+v", p.Wait)
	}
	key := "11111111-2222-4333-8444-555555555555"
	out := consume("codex", key, "mock-credit-soon")
	if out.Code != "reset" || !out.PlanUsageRefreshed || out.CreditID != "mock-credit-soon" || out.WindowsReset == nil || !out.WindowsResetKnown ||
		out.PlanUsage == nil || *out.PlanUsage.Windows[0].UsedPercent != 0 {
		t.Fatalf("reset: %+v", out)
	}
	if p := subProviders(t, srv.URL+"/api/providers?mock=oai_codex")["codex"]; p.Wait != nil {
		t.Fatalf("still waiting: %+v", p.Wait)
	}
	if out := consume("codex", key, "mock-credit-soon"); out.Code != "already_redeemed" || out.WindowsResetKnown {
		t.Fatalf("again: %+v", out)
	}
	if out := consume("codex", "22222222-2222-4333-8444-555555555555", creditNothing); out.Code != "nothing_to_reset" {
		t.Fatalf("nothing: %+v", out)
	}
	if out := consume("codex", "33333333-2222-4333-8444-555555555555", "mock-credit-soon"); out.Code != "no_credit" {
		t.Fatalf("redeemed one: %+v", out)
	}
	if out := consume("codex-unlimited", "44444444-2222-4333-8444-555555555555", ""); out.Code != "no_credit" || out.PlanUsageRefreshed {
		t.Fatalf("none: %+v", out)
	}
	netKey := "55555555-2222-4333-8444-555555555555"
	wantCode(t, "POST", u("codex", "/reset-credits/consume"), map[string]any{"redeem_request_id": netKey, "credit_id": creditNetwork}, http.StatusBadGateway, "codexusage.consume_unknown")
	if out := consume("codex", netKey, creditNetwork); out.Code != "already_redeemed" || out.CreditID != creditNetwork {
		t.Fatalf("retry after the unknown outcome: %+v", out)
	}
	doJSON(t, "GET", u("codex", "/reset-credits"), nil, http.StatusOK, &list)
	if list.Available != 2 {
		t.Fatalf("unexpected remaining credits: %d available, %d entries", list.Available, len(list.Credits))
	}
	// the routes of other types
	wantCode(t, "POST", srv.URL+"/api/providers/chatgpt-signed-in/account/refresh?mock=oai", nil, http.StatusConflict, "provider.capability_unavailable")
	wantCode(t, "GET", srv.URL+"/api/providers/chatgpt-signed-in/reset-credits?mock=oai", nil, http.StatusConflict, "provider.capability_unavailable")
	// claude_cli: signed in through its own backend, but nothing can ask
	// its account usage yet (no source registered)
	wantCode(t, "POST", srv.URL+"/api/providers/"+oaiCLI+"/account/refresh?mock=oai", nil, http.StatusConflict, "provider.capability_unavailable")
}

// Before the notice is confirmed again: every route of the type refuses,
// the account says so, signing out works; confirming again ends the wait.
// Not signed in: refused with why; the sign-in runs like the official one.
func TestOAICodexReackAndSignIn(t *testing.T) {
	noLatency(t)
	oldWait, oldEx := oaiLoginWait.Load(), oaiLoginExchange.Load()
	oaiLoginWait.Store(time.Hour)
	oaiLoginExchange.Store(20 * time.Millisecond)
	t.Cleanup(func() { oaiLoginWait.Store(oldWait); oaiLoginExchange.Store(oldEx) })
	srv := testServer(t)
	u := func(rest, sc string) string { return srv.URL + "/api/providers/" + oaiCodex + rest + "?mock=" + sc }
	p := subProviders(t, srv.URL+"/api/providers?mock=oai_codex_reack")[oaiCodex]
	if p.Auth.State != api.AuthStateError || p.Auth.Error == nil || p.Auth.Error.Code != subauth.CodeErrExperimentalNotAcked ||
		p.Wait == nil || p.Wait.Reason != model.WaitProviderAuth || p.ExperimentalAcked == nil || *p.ExperimentalAcked {
		t.Fatalf("reack: %+v %+v", p.Auth, p.Wait)
	}
	for _, r := range []struct{ method, rest string }{
		{"GET", "/account"}, {"POST", "/account/refresh"}, {"GET", "/reset-credits"}, {"POST", "/reset-credits/consume"},
		{"POST", "/auth/login"}, {"GET", "/auth/login"}, {"POST", "/auth/reset-registration"}, {"POST", "/test"}, {"POST", "/models"}, {"POST", "/resume"},
	} {
		wantCode(t, r.method, u(r.rest, "oai_codex_reack"), map[string]any{"redeem_request_id": "11111111-2222-4333-8444-555555555555"},
			http.StatusConflict, settings.CodeExperimentalNotAcked)
	}
	wantCode(t, "POST", u("/resume", "oai_unacked"), nil, http.StatusConflict, settings.CodeExperimentalNotAcked)
	var sys api.System
	doJSON(t, "GET", srv.URL+"/api/system?mock=oai_codex_reack", nil, http.StatusOK, &sys)
	found := false
	for _, c := range sys.Checks {
		if c.Name == "auth:Codex" {
			found = c.DetailInfo != nil && c.DetailInfo.Code == "check.auth_not_acked"
		}
	}
	if !found {
		t.Fatalf("auth row: %+v", sys.Checks)
	}
	doJSON(t, "POST", srv.URL+"/api/experimental/codex_compat/ack?mock=oai_codex_reack", map[string]any{"text_version": settings.ExperimentalTextVersion}, http.StatusNoContent, nil)
	if p := subProviders(t, srv.URL+"/api/providers?mock=oai_codex_reack")[oaiCodex]; p.Wait != nil || p.Auth.State != api.AuthStateSignedIn {
		t.Fatalf("after the ack: %+v %+v", p.Wait, p.Auth)
	}
	// not signed in
	sc := "oai_codex_signin"
	wantCode(t, "POST", u("/account/refresh", sc), nil, http.StatusConflict, "provider.sign_in_required")
	wantCode(t, "GET", u("/reset-credits", sc), nil, http.StatusConflict, "provider.sign_in_required")
	wantCode(t, "POST", u("/auth/reset-registration", sc), nil, http.StatusConflict, subauth.CodeErrNotSupported)
	var l api.ProviderLoginView
	doJSON(t, "POST", u("/auth/login", sc), nil, http.StatusAccepted, &l)
	res, err := http.Get(l.AuthURL)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	res.Body.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		p = subProviders(t, srv.URL+"/api/providers?mock="+sc)[oaiCodex]
		if p.Auth.State == api.AuthStateSignedIn || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if p.Auth.State != api.AuthStateSignedIn || p.Auth.Plan != "plus" || p.Auth.PlanUsage != nil {
		t.Fatalf("signed in: %+v", p.Auth)
	}
	var acc api.ProviderAccountView
	doJSON(t, "POST", u("/account/refresh", sc), nil, http.StatusOK, &acc)
	if !acc.PlanUsage.Available {
		t.Fatalf("refresh after the sign-in: %+v", acc.PlanUsage)
	}
	var pm api.ProviderModels
	doJSON(t, "POST", u("/models", sc), nil, http.StatusOK, &pm)
	if len(pm.Models) != len(codexCatalog) || pm.Error != "" {
		t.Fatalf("probe: %+v", pm)
	}
	var out api.ProviderLogoutResult
	doJSON(t, "DELETE", u("/auth", sc), nil, http.StatusOK, &out)
	if !out.HadCredential || !out.Revoked {
		t.Fatalf("logout: %+v", out)
	}
	if acc := codexAccount(t, srv.URL, oaiCodex, sc); acc.PlanUsage.Available || acc.Auth.State != api.AuthStateNone {
		t.Fatalf("after the sign-out: %+v", acc)
	}
}

// The gaps the front end found: the resource bar has a row for every
// subscription provider, /api/system has their auth rows, a waiting stage
// keeps its error text.
func TestOAIMockGaps(t *testing.T) {
	srv := testServer(t)
	for _, sc := range []string{"oai_auth_wait", "oai_expired", "oai_none", "oai_unacked", "oai_cli", "oai_codex"} {
		var res resources.Snapshot
		doJSON(t, "GET", srv.URL+"/api/resources?mock="+sc, nil, http.StatusOK, &res)
		rows := map[string]bool{}
		for _, r := range res.Providers {
			rows[r.ID] = r.PlanUsage != nil && r.EquivPartial != nil
		}
		var sys api.System
		doJSON(t, "GET", srv.URL+"/api/system?mock="+sc, nil, http.StatusOK, &sys)
		checks := map[string]string{}
		for _, c := range sys.Checks {
			if c.DetailInfo != nil {
				checks[c.Name] = c.DetailInfo.Code
			}
		}
		for _, p := range subProviders(t, srv.URL+"/api/providers?mock="+sc) {
			if !rows[p.ID] {
				t.Errorf("%s: no resource row for %s", sc, p.ID)
			}
			if _, ok := checks["auth:"+p.Name]; !ok {
				t.Errorf("%s: no auth row for %s", sc, p.Name)
			}
		}
	}
	var sys api.System
	doJSON(t, "GET", srv.URL+"/api/system?mock=oai_expired", nil, http.StatusOK, &sys)
	for _, c := range sys.Checks {
		if c.Name == "auth:ChatGPT" && (c.Status != "error" || c.DetailInfo.Code != "check.auth_expired" || c.HintInfo == nil) {
			t.Errorf("expired row: %+v", c)
		}
	}
	var ls []api.Lecture
	doJSON(t, "GET", srv.URL+"/api/courses/"+courseID(c3121)+"/lectures?mock=oai_auth_wait", nil, http.StatusOK, &ls)
	found := false
	for _, l := range ls {
		for _, st := range l.Stages {
			if st.WaitingFor != nil && *st.WaitingFor == model.WaitProviderAuth {
				found = st.Error != nil && *st.Error != "" && st.ErrorInfo != nil && st.ErrorInfo.Detail == *st.Error
			}
		}
	}
	if !found {
		t.Error("the waiting stage has no error text")
	}
	b, _ := json.Marshal(sys)
	if strings.Contains(string(b), oaiLabel) {
		t.Error("the diagnostics show the account's e-mail")
	}
}
