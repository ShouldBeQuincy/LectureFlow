// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"net/http"
	"slices"
	"testing"

	"lectureflow/internal/api"
	"lectureflow/internal/model"
	"lectureflow/internal/resources"
	"lectureflow/internal/settings"
)

func TestMockCodexFirstAccountRead(t *testing.T) {
	noLatency(t)
	srv := testServer(t)
	const id = "codex-never"
	var snapshot resources.Snapshot
	doJSON(t, http.MethodGet, srv.URL+"/api/resources?mock=oai_codex", nil, http.StatusOK, &snapshot)
	i := slices.IndexFunc(snapshot.Providers, func(p resources.Provider) bool { return p.ID == id })
	if i < 0 || snapshot.Providers[i].PlanUsage == nil || snapshot.Providers[i].PlanUsage.Available {
		t.Fatal("the local resource view should start with no account snapshot")
	}
	account := codexAccount(t, srv.URL, id, "oai_codex")
	if account.Auth.State != api.AuthStateSignedIn {
		t.Fatalf("first read fixture: auth state %q", account.Auth.State)
	}
	if u := account.PlanUsage; u == nil || !u.Available || u.Passive || u.Stale || u.FetchedAt == "" || u.Error != nil {
		t.Fatalf("the first GET should return the active mock snapshot, got %+v", u)
	}
}

func TestMockCodexExplicitAccountRefresh(t *testing.T) {
	noLatency(t)
	srv := testServer(t)
	for _, id := range []string{"codex-never", "codex-passive"} {
		var account api.ProviderAccountView
		doJSON(t, http.MethodPost, srv.URL+"/api/providers/"+id+"/account/refresh?mock=oai_codex", nil, http.StatusOK, &account)
		u := account.PlanUsage
		if u == nil || !u.Available || u.Passive || u.Stale || u.FetchedAt == "" || u.Error != nil {
			t.Errorf("explicit refresh of %s: %+v", id, u)
		}
	}
}

func TestMockCodexConsumeRereadsUsage(t *testing.T) {
	for _, tc := range []struct{ id, credit, wantCode string }{
		{"codex-never", "mock-credit-soon", "reset"},
		{"codex-passive", creditNothing, "nothing_to_reset"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			noLatency(t)
			srv := testServer(t)
			base := srv.URL + "/api/providers/" + tc.id + "/reset-credits"
			var list api.ResetCreditsView
			doJSON(t, http.MethodGet, base+"?mock=oai_codex", nil, http.StatusOK, &list)
			if list.AccountBinding == "" {
				t.Fatal("fixture has no account binding")
			}
			body := map[string]any{"redeem_request_id": "04444444-4444-4444-8444-444444444444", "credit_id": tc.credit, "account_binding": list.AccountBinding}
			var out api.ResetCreditConsumeView
			doJSON(t, http.MethodPost, base+"/consume?mock=oai_codex", body, http.StatusOK, &out)
			u := out.PlanUsage
			if out.Code != tc.wantCode || !out.PlanUsageRefreshed || u == nil || !u.Available || u.Passive || u.Stale || u.FetchedAt == "" || u.Error != nil {
				t.Errorf("want %s and completed active reread, got code=%q refreshed=%t snapshot=%+v", tc.wantCode, out.Code, out.PlanUsageRefreshed, u)
			}
		})
	}
}

func TestMockCodexConsumeRefusals(t *testing.T) {
	noLatency(t)
	const q = "?mock=oai_codex"
	const key = "16161616-1616-4616-8616-161616161616"
	const credit = "mock-credit-soon"
	fixture := func(t *testing.T) (string, api.ResetCreditsView) {
		t.Helper()
		base := testServer(t).URL + "/api/providers/codex"
		var list api.ResetCreditsView
		doJSON(t, http.MethodGet, base+"/reset-credits"+q, nil, http.StatusOK, &list)
		if list.AccountBinding == "" || list.Available != 4 {
			t.Fatalf("expected a bound local mock list of four credits, got available=%d, binding present=%t", list.Available, list.AccountBinding != "")
		}
		return base, list
	}
	t.Run("valid bound request", func(t *testing.T) {
		base, list := fixture(t)
		body := api.ResetCreditConsumeRequest{RedeemRequestID: key, CreditID: credit, AccountBinding: list.AccountBinding}
		var out api.ResetCreditConsumeView
		doJSON(t, http.MethodPost, base+"/reset-credits/consume"+q, body, http.StatusOK, &out)
		var after api.ResetCreditsView
		doJSON(t, http.MethodGet, base+"/reset-credits"+q, nil, http.StatusOK, &after)
		if out.Code != "reset" || out.CreditID != credit || after.Available != list.Available-1 {
			t.Errorf("valid mock response: code=%q credit=%q available=%d", out.Code, out.CreditID, after.Available)
		}
	})
	t.Run("unknown field", func(t *testing.T) {
		base, list := fixture(t)
		body := map[string]any{"redeem_request_id": key, "credit_id": credit, "accountBinding": list.AccountBinding}
		// A response failure must not skip the independent postcondition on the same mock store.
		t.Run("response", func(t *testing.T) {
			wantCode(t, http.MethodPost, base+"/reset-credits/consume"+q, body, http.StatusBadRequest, "request.bad_json")
		})
		var after api.ResetCreditsView
		doJSON(t, http.MethodGet, base+"/reset-credits"+q, nil, http.StatusOK, &after)
		if after.Available != list.Available {
			t.Errorf("a rejected request changed the list from %d to %d available", list.Available, after.Available)
		}
	})
	t.Run("binding after sign-out", func(t *testing.T) {
		base, list := fixture(t)
		doJSON(t, http.MethodDelete, base+"/auth"+q, nil, http.StatusOK, nil)
		body := api.ResetCreditConsumeRequest{RedeemRequestID: key, CreditID: credit, AccountBinding: list.AccountBinding}
		wantCode(t, http.MethodPost, base+"/reset-credits/consume"+q, body, http.StatusPreconditionFailed, "codexusage.invalid_request")
	})
}

func TestMockClaudeCLIProviderContract(t *testing.T) {
	noLatency(t)
	srv := testServer(t)
	base := srv.URL + "/api/providers/claude-cli"
	const q = "?mock=oai_cli"
	t.Run("ready account", func(t *testing.T) {
		var account api.ProviderAccountView
		doJSON(t, http.MethodGet, base+"/account"+q, nil, http.StatusOK, &account)
		if account.Auth.State != api.AuthStateSignedIn || account.Auth.Error != nil {
			t.Errorf("ready mock account: state=%q error=%+v", account.Auth.State, account.Auth.Error)
		}
	})
	t.Run("test the ready provider", func(t *testing.T) {
		var out api.ProviderTest
		doJSON(t, http.MethodPost, base+"/test"+q, nil, http.StatusOK, &out)
		if !out.OK || out.ErrorInfo != nil || out.Error != "" {
			t.Errorf("ready CLI preflight: ok=%t error=%q error_info=%+v", out.OK, out.Error, out.ErrorInfo)
		}
	})
	t.Run("probe the built-in aliases", func(t *testing.T) {
		var out api.ProviderModels
		doJSON(t, http.MethodPost, base+"/models"+q, nil, http.StatusOK, &out)
		if out.ErrorInfo != nil || out.Error != "" || !slices.Equal(out.Models, []string{"fable", "opus", "sonnet", "haiku"}) {
			t.Errorf("CLI model probe: models=%v error=%q error_info=%+v", out.Models, out.Error, out.ErrorInfo)
		}
	})
	t.Run("create with default concurrency", func(t *testing.T) {
		var out api.ProviderView
		body := map[string]string{"name": "New CLI for default limits", "type": model.ProviderClaudeCLI}
		doJSON(t, http.MethodPost, srv.URL+"/api/providers"+q, body, http.StatusCreated, &out)
		if out.MaxConcurrency != settings.DefaultClaudeCLIMaxConcurrency {
			t.Errorf("default CLI concurrency = %d, want %d", out.MaxConcurrency, settings.DefaultClaudeCLIMaxConcurrency)
		}
	})
	t.Run("explicit concurrency", func(t *testing.T) {
		var out api.ProviderView
		body := map[string]any{"name": "CLI with a chosen limit", "type": model.ProviderClaudeCLI, "max_concurrency": 3}
		doJSON(t, http.MethodPost, srv.URL+"/api/providers"+q, body, http.StatusCreated, &out)
		if out.MaxConcurrency != 3 {
			t.Errorf("explicit CLI concurrency = %d, want 3", out.MaxConcurrency)
		}
	})
	t.Run("valid empty settings object", func(t *testing.T) {
		url := srv.URL + "/api/settings/claude-cli" + q
		var before, after api.ClaudeCLISettings
		doJSON(t, http.MethodGet, url, nil, http.StatusOK, &before)
		doJSON(t, http.MethodPut, url, struct{}{}, http.StatusOK, &after)
		if before != after {
			t.Errorf("empty JSON object changed settings: %+v -> %+v", before, after)
		}
	})
	t.Run("empty settings request", func(t *testing.T) {
		wantCode(t, http.MethodPut, srv.URL+"/api/settings/claude-cli"+q, nil, http.StatusBadRequest, "request.bad_json")
	})
}
