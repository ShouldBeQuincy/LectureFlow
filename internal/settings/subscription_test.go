// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package settings

// oai-step5: the settings layer of the subscription providers (capability
// validation, CredentialReady, the risk confirmation of Experimental
// types). The existing providers' tests are unchanged in the other files.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

// Obviously fake credential secrets (never a real token).
const (
	fakeOAuthSecret  = `{"v":1,"refresh_token":"tok_test_refresh_settings_7c1d"}`
	fakeOAuthSecret2 = `{"v":1,"refresh_token":"tok_test_refresh_settings_93ab"}`
)

// createSub creates a provider of a type that signs in (no base_url, no key).
func createSub(t *testing.T, s *Service, name, typ string) model.Provider {
	t.Helper()
	p, err := s.CreateProvider(bg(), ProviderInput{Name: sp(name), Type: sp(typ)})
	if err != nil {
		t.Fatalf("create %s (%s): %v", name, typ, err)
	}
	return p
}

func putCredential(t *testing.T, st db.Store, providerID, track, secret string) {
	t.Helper()
	oc, ok := st.(db.OAuthCredentialStore)
	if !ok {
		t.Fatal("the store keeps no OAuth credentials")
	}
	if err := oc.PutOAuthCredential(bg(), db.OAuthCredential{ProviderID: providerID, Track: track, Secret: []byte(secret)}); err != nil {
		t.Fatal(err)
	}
}

func ack(t *testing.T, s *Service, ptype string) {
	t.Helper()
	if err := s.AckExperimental(bg(), ptype, ExperimentalTextVersion); err != nil {
		t.Fatal(err)
	}
}

// ---------- provider validation by capability ----------

func TestCreateSubscriptionProviders(t *testing.T) {
	s, st := newService(t)
	plan := createSub(t, s, "ChatGPT", model.ProviderChatGPTPlan)
	if plan.Type != model.ProviderChatGPTPlan || plan.BaseURL != "" || plan.APIKey != "" || plan.BalanceAPI != model.BalanceNone ||
		plan.HasPrices() || plan.Currency != nil || plan.Tariff != nil || plan.AllowOverage ||
		plan.MaxConcurrency != DefaultMaxConcurrency || plan.RPM != DefaultRPM {
		t.Fatalf("chatgpt_plan = %+v", plan)
	}
	if got, err := st.GetProvider(bg(), plan.ID); err != nil || got.Type != model.ProviderChatGPTPlan || got.BaseURL != "" {
		t.Fatalf("stored = %+v %v", got, err)
	}
	// an explicit empty base_url is the same; limits are validated as usual
	if _, err := s.CreateProvider(bg(), ProviderInput{Name: sp("CLI"), Type: sp(model.ProviderClaudeCLI), BaseURL: sp(" "),
		MaxConcurrency: ip(2), RPM: ip(0)}); err != nil {
		t.Fatalf("claude_cli: %v", err)
	}
	if _, err := s.CreateProvider(bg(), ProviderInput{Name: sp("X"), Type: sp(model.ProviderChatGPTPlan), MaxConcurrency: ip(0)}); codeOf(err) != CodeConcurrencyInvalid {
		t.Fatalf("concurrency: %v", err)
	}
	if _, err := s.CreateProvider(bg(), ProviderInput{Name: sp("X"), Type: sp(model.ProviderChatGPTPlan), RPM: ip(-1)}); codeOf(err) != CodeRPMInvalid {
		t.Fatalf("rpm: %v", err)
	}

	// every field such a provider does not have, one at a time
	tf := DeepSeekPresetJSON()
	for _, tc := range []struct {
		field string
		in    ProviderInput
	}{
		{"base_url", ProviderInput{BaseURL: sp("https://api.openai.com/v1")}},
		{"api_key", ProviderInput{APIKey: sp(fakeKey)}},
		{"balance_api", ProviderInput{BalanceAPI: sp(model.BalanceDeepSeek)}},
		{"price_input", ProviderInput{PriceInput: fp(1)}},
		{"price_cache_hit", ProviderInput{PriceCacheHit: fp(0.1)}},
		{"price_output", ProviderInput{PriceOutput: fp(2)}},
		{"currency", ProviderInput{Currency: sp("USD")}},
		{"tariff", ProviderInput{Tariff: &tf}},
	} {
		in := tc.in
		in.Name, in.Type = sp("Bad "+tc.field), sp(model.ProviderChatGPTPlan)
		_, err := s.CreateProvider(bg(), in)
		if !errors.Is(err, ErrInvalid) || !hasCode(err, CodeProviderFieldUnsupported, map[string]any{"field": tc.field}) {
			t.Errorf("%s: %v", tc.field, err)
		}
		if err != nil && strings.Contains(err.Error(), fakeKey) {
			t.Errorf("%s: the error holds the key", tc.field)
		}
	}
	// an API-key type still needs its base_url; an unknown type is refused as before
	if _, err := s.CreateProvider(bg(), ProviderInput{Name: sp("Y"), Type: sp(model.ProviderOpenAI)}); codeOf(err) != CodeProviderFieldsMissing {
		t.Fatalf("openai without base_url: %v", err)
	}
	if _, err := s.CreateProvider(bg(), ProviderInput{Name: sp("Y"), Type: sp("gemini")}); codeOf(err) != CodeProviderFieldsMissing {
		t.Fatalf("unknown type without base_url: %v", err)
	}
	if _, err := s.CreateProvider(bg(), ProviderInput{Name: sp("Y"), Type: sp("gemini"), BaseURL: sp("https://a.b")}); codeOf(err) != CodeProviderTypeInvalid {
		t.Fatalf("unknown type: %v", err)
	}
	if len(s.Providers()) != 2 {
		t.Fatalf("providers = %+v", s.Providers())
	}
}

// An Experimental type is created only after its risk notice was
// confirmed; providers that exist are not affected by the confirmation.
func TestExperimentalTypeNeedsAck(t *testing.T) {
	s, _ := newService(t)
	_, err := s.CreateProvider(bg(), ProviderInput{Name: sp("Codex"), Type: sp(model.ProviderCodexCompat)})
	if !errors.Is(err, ErrInvalid) || !hasCode(err, CodeExperimentalNotAcked, nil) {
		t.Fatalf("without ack: %v", err)
	}
	if len(s.Providers()) != 0 {
		t.Fatal("created without the confirmation")
	}
	ack(t, s, model.ProviderCodexCompat)
	c := createSub(t, s, "Codex", model.ProviderCodexCompat)
	if c.Type != model.ProviderCodexCompat {
		t.Fatalf("codex = %+v", c)
	}
	// a non-Experimental type never needs one
	createSub(t, s, "Plan", model.ProviderChatGPTPlan)
	createSub(t, s, "CLI", model.ProviderClaudeCLI)
}

// allow_paid_overage: only where the wire reports paid overage; an update
// without the field keeps the stored value (db writes the column on every
// update).
func TestAllowPaidOverage(t *testing.T) {
	s, st := newService(t)
	ack(t, s, model.ProviderCodexCompat)
	for _, typ := range []string{model.ProviderChatGPTPlan, model.ProviderCodexCompat, model.ProviderClaudeCLI} {
		_, err := s.CreateProvider(bg(), ProviderInput{Name: sp("O " + typ), Type: sp(typ), AllowPaidOverage: bp(true)})
		if typ == model.ProviderCodexCompat {
			if !hasCode(err, CodeProviderFieldUnsupported, map[string]any{"field": "allow_paid_overage"}) {
				t.Errorf("%s: %v", typ, err)
			}
			continue
		}
		if typ == model.ProviderClaudeCLI {
			if err != nil {
				t.Errorf("%s: %v", typ, err)
			}
			continue
		}
		if !hasCode(err, CodeProviderFieldUnsupported, map[string]any{"field": "allow_paid_overage"}) {
			t.Errorf("%s: %v", typ, err)
		}
	}
	if _, err := s.CreateProvider(bg(), ProviderInput{Name: sp("DS"), Type: sp(model.ProviderOpenAI), BaseURL: sp("https://api.deepseek.com"),
		AllowPaidOverage: bp(true)}); !hasCode(err, CodeProviderFieldUnsupported, map[string]any{"field": "allow_paid_overage"}) {
		t.Fatalf("openai: %v", err)
	}
	ds := create(t, s, "DS", model.ProviderOpenAI, "https://api.deepseek.com", fakeKey)
	if _, err := s.UpdateProvider(bg(), ds.ID, ProviderInput{AllowPaidOverage: bp(true)}); !hasCode(err, CodeProviderFieldUnsupported, map[string]any{"field": "allow_paid_overage"}) {
		t.Fatalf("openai patch: %v", err)
	}
	if _, err := s.UpdateProvider(bg(), ds.ID, ProviderInput{AllowPaidOverage: bp(false)}); err != nil {
		t.Fatalf("openai patch off: %v", err)
	}

	c, err := s.CreateProvider(bg(), ProviderInput{Name: sp("Claude"), Type: sp(model.ProviderClaudeCLI), AllowPaidOverage: bp(true)})
	if err != nil || !c.AllowOverage {
		t.Fatalf("claude on: %+v %v", c, err)
	}
	stored := func() bool {
		t.Helper()
		p, err := st.GetProvider(bg(), c.ID)
		if err != nil {
			t.Fatal(err)
		}
		return p.AllowOverage
	}
	// a patch without the field keeps it
	if u, err := s.UpdateProvider(bg(), c.ID, ProviderInput{RPM: ip(30), Name: sp("Claude 2")}); err != nil || !u.AllowOverage || !stored() {
		t.Fatalf("kept: %+v %v", u, err)
	}
	if p, _ := s.Provider(c.ID); !p.AllowOverage {
		t.Fatal("the cache lost it")
	}
	if u, err := s.UpdateProvider(bg(), c.ID, ProviderInput{AllowPaidOverage: bp(false)}); err != nil || u.AllowOverage || stored() {
		t.Fatalf("off: %+v %v", u, err)
	}
	if u, err := s.UpdateProvider(bg(), c.ID, ProviderInput{MaxConcurrency: ip(2)}); err != nil || u.AllowOverage || stored() {
		t.Fatalf("kept off: %+v %v", u, err)
	}
	if u, err := s.UpdateProvider(bg(), c.ID, ProviderInput{AllowPaidOverage: bp(true)}); err != nil || !u.AllowOverage || !stored() {
		t.Fatalf("on again: %+v %v", u, err)
	}
}

// A provider keeps its way of signing in: openai and anthropic still change
// into each other, nothing changes into or out of a type that signs in.
func TestProviderTypeLocked(t *testing.T) {
	s, _ := newService(t)
	ack(t, s, model.ProviderCodexCompat)
	api := create(t, s, "API", model.ProviderOpenAI, "https://api.example.test", fakeKey)
	if u, err := s.UpdateProvider(bg(), api.ID, ProviderInput{Type: sp(model.ProviderAnthropic)}); err != nil || u.Type != model.ProviderAnthropic {
		t.Fatalf("openai → anthropic: %+v %v", u, err)
	}
	plan := createSub(t, s, "Plan", model.ProviderChatGPTPlan)
	for _, tc := range []struct{ id, to string }{
		{api.ID, model.ProviderChatGPTPlan},
		{api.ID, model.ProviderClaudeCLI},
		{plan.ID, model.ProviderCodexCompat},
		{plan.ID, model.ProviderOpenAI},
		{plan.ID, model.ProviderClaudeCLI},
	} {
		if _, err := s.UpdateProvider(bg(), tc.id, ProviderInput{Type: sp(tc.to)}); !errors.Is(err, ErrInvalid) || !hasCode(err, CodeProviderTypeLocked, nil) {
			t.Errorf("→ %s: %v", tc.to, err)
		}
	}
	if _, err := s.UpdateProvider(bg(), plan.ID, ProviderInput{Type: sp("gemini")}); codeOf(err) != CodeProviderTypeInvalid {
		t.Fatalf("unknown: %v", err)
	}
	// the same type is no change; other fields are validated by capability
	if _, err := s.UpdateProvider(bg(), plan.ID, ProviderInput{Type: sp(model.ProviderChatGPTPlan), RPM: ip(10)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateProvider(bg(), plan.ID, ProviderInput{BaseURL: sp("https://chatgpt.example.test")}); !hasCode(err, CodeProviderFieldUnsupported, map[string]any{"field": "base_url"}) {
		t.Fatalf("base_url patch: %v", err)
	}
	if _, err := s.UpdateProvider(bg(), plan.ID, ProviderInput{APIKey: sp(fakeKey)}); !hasCode(err, CodeProviderFieldUnsupported, map[string]any{"field": "api_key"}) {
		t.Fatalf("api_key patch: %v", err)
	}
	if _, err := s.UpdateProvider(bg(), plan.ID, ProviderInput{APIKey: sp("")}); err != nil { // "" = unchanged
		t.Fatal(err)
	}
	if p, _ := s.Provider(plan.ID); p.Type != model.ProviderChatGPTPlan || p.RPM != 10 || p.APIKey != "" || p.BaseURL != "" {
		t.Fatalf("plan = %+v", p)
	}
}

// ---------- role validation by capability ----------

func TestRoleParamsByCapability(t *testing.T) {
	s, _ := newService(t)
	ack(t, s, model.ProviderCodexCompat)
	plan := createSub(t, s, "Plan", model.ProviderChatGPTPlan)
	codex := createSub(t, s, "Codex", model.ProviderCodexCompat)
	cli := createSub(t, s, "CLI", model.ProviderClaudeCLI)
	ds := create(t, s, "DS", model.ProviderOpenAI, "https://api.deepseek.com", fakeKey)
	if err := s.SetProbedModels(bg(), codex.ID, model.ProbedModels{Models: []string{"m-a", "m-b"},
		Catalog: []model.CatalogModel{{ID: "m-a", EffortLevels: []string{"low", "medium", "high", "ultra"}}, {ID: "m-b"}}}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []model.Provider{plan, codex, cli} {
		if SupportsThinking(p) {
			t.Errorf("%s supports thinking", p.Type)
		}
	}
	// signed in, so that a manual retry reaches the same param checks
	ready := func(context.Context, model.Provider) bool { return true }
	for _, auth := range []string{model.AuthOAuthSIWC, model.AuthOAuthCodex, model.AuthCLILogin} {
		s.SetCredentialChecker(auth, ready)
	}

	cases := []struct {
		what   string
		role   string
		prov   model.Provider
		model  string
		params model.RoleParams
		code   string
		args   map[string]any
	}{
		// chatgpt_plan: no temperature, no output limit, effort unverified
		{"plan plain", model.RoleTranslate, plan, "gpt-x", model.RoleParams{Window: ip(2), Batch: ip(5)}, "", nil},
		{"plan thinking off", model.RoleSummary, plan, "gpt-x", model.RoleParams{Thinking: sp("off")}, "", nil},
		{"plan temperature", model.RoleSummary, plan, "gpt-x", model.RoleParams{Temperature: fp(0.3)}, CodeRoleParamUnsupported, map[string]any{"provider": "Plan", "field": "temperature"}},
		{"plan max_tokens", model.RoleSummary, plan, "gpt-x", model.RoleParams{MaxTokens: ip(1000)}, CodeRoleParamUnsupported, map[string]any{"provider": "Plan", "field": "max_tokens"}},
		{"plan effort", model.RoleSummary, plan, "gpt-x", model.RoleParams{Effort: "low"}, CodeEffortUnsupported, map[string]any{"provider": "Plan"}},
		{"plan thinking", model.RoleSummary, plan, "gpt-x", model.RoleParams{Thinking: sp("high")}, CodeThinkingUnsupported, map[string]any{"provider": "Plan"}},
		// codex_compat: the levels the catalog declares for the model
		{"codex effort", model.RoleRepair, codex, "m-a", model.RoleParams{Effort: " high "}, "", nil},
		{"codex default", model.RoleRepair, codex, "m-a", model.RoleParams{}, "", nil},
		{"codex not declared", model.RoleRepair, codex, "m-a", model.RoleParams{Effort: "max"}, CodeEffortInvalid, map[string]any{"value": "max", "model": "m-a"}},
		{"codex not on the wire", model.RoleRepair, codex, "m-a", model.RoleParams{Effort: "ultra"}, CodeEffortInvalid, map[string]any{"value": "ultra", "model": "m-a"}},
		{"codex model without levels", model.RoleRepair, codex, "m-b", model.RoleParams{Effort: "low"}, CodeEffortInvalid, map[string]any{"value": "low", "model": "m-b"}},
		{"codex model not in the catalog", model.RoleRepair, codex, "m-z", model.RoleParams{Effort: "low"}, CodeEffortInvalid, map[string]any{"value": "low", "model": "m-z"}},
		{"codex thinking", model.RoleRepair, codex, "m-a", model.RoleParams{Thinking: sp("low")}, CodeThinkingUnsupported, map[string]any{"provider": "Codex"}},
		{"codex temperature", model.RoleRepair, codex, "m-a", model.RoleParams{Temperature: fp(1)}, CodeRoleParamUnsupported, map[string]any{"provider": "Codex", "field": "temperature"}},
		// claude_cli: its built-in list, no catalog needed
		{"cli effort", model.RoleSummary, cli, "opus", model.RoleParams{Effort: "xhigh"}, "", nil},
		{"cli bad effort", model.RoleSummary, cli, "opus", model.RoleParams{Effort: "ultra"}, CodeEffortInvalid, map[string]any{"value": "ultra", "model": "opus"}},
		{"cli max_tokens", model.RoleSummary, cli, "opus", model.RoleParams{MaxTokens: ip(10)}, CodeRoleParamUnsupported, map[string]any{"provider": "CLI", "field": "max_tokens"}},
		// tiers4: effort stays empty, everything else as before
		{"openai effort", model.RoleSummary, ds, "deepseek-chat", model.RoleParams{Effort: "high"}, CodeEffortUnsupported, map[string]any{"provider": "DS"}},
		{"openai blank effort", model.RoleSummary, ds, "deepseek-chat", model.RoleParams{Effort: " ", Temperature: fp(0.5), MaxTokens: ip(100), Thinking: sp("high")}, "", nil},
	}
	for _, tc := range cases {
		err := s.SetRole(bg(), tc.role, tc.prov.ID, tc.model, tc.params)
		if tc.code == "" {
			if err != nil {
				t.Errorf("%s: %v", tc.what, err)
			}
			continue
		}
		if !errors.Is(err, ErrInvalid) || !hasCode(err, tc.code, tc.args) {
			t.Errorf("%s: %v, want %s %v", tc.what, err, tc.code, tc.args)
		}
		// the same rules for one retry with a named model (summary/repair/translate)
		if stage := stageOfRole(tc.role); stage != "" {
			in := ManualTarget{ProviderID: tc.prov.ID, Model: tc.model, Thinking: tc.params.Thinking, MaxTokens: tc.params.MaxTokens,
				Temperature: tc.params.Temperature, Effort: tc.params.Effort}
			if _, err := s.ManualSnapshot(stage, in, ""); !errors.Is(err, ErrInvalid) || !hasCode(err, tc.code, tc.args) {
				t.Errorf("%s (manual): %v", tc.what, err)
			}
		}
	}

	// the stored and the resolved params carry the effort (trimmed); an
	// API-key role's params are what they were before the field existed
	if err := s.SetRole(bg(), model.RoleRepair, codex.ID, "m-a", model.RoleParams{Effort: " high "}); err != nil {
		t.Fatal(err)
	}
	if r := s.Roles()[model.RoleRepair]; r.Params != `{"effort":"high"}` {
		t.Fatalf("stored params %s", r.Params)
	}
	snaps, err := s.SnapshotTarget(model.RoleRepair)
	if err != nil || snaps.Params.Effort != "high" || snaps.Params.Thinking != nil {
		t.Fatalf("snapshot %+v %v", snaps, err)
	}
	if err := s.SetRole(bg(), model.RoleSummary, ds.ID, "deepseek-chat", model.RoleParams{Effort: " ", Temperature: fp(0.5)}); err != nil {
		t.Fatal(err)
	}
	if r := s.Roles()[model.RoleSummary]; r.Params != `{"temperature":0.5}` {
		t.Fatalf("openai params %s", r.Params)
	}
	// the effort is part of the snapshot comparison
	other := ResolveParams(model.RoleRepair, model.RoleParams{Effort: "low"})
	if model.SameSnapshot(model.StageRepair, model.MarshalSnapshot(snaps),
		model.MarshalSnapshot(model.LLMSnapshot{ProviderID: snaps.ProviderID, ProviderName: snaps.ProviderName, Model: snaps.Model, Params: other})) {
		t.Fatal("another effort compares equal")
	}
}

func stageOfRole(role string) string {
	for _, st := range []string{model.StageSummary, model.StageRepair, model.StageTranslate} {
		if model.RoleOfStage(st) == role {
			return st
		}
	}
	return ""
}

// A manual retry target: the snapshot carries the effort; a provider that
// is not signed in cannot be named.
func TestManualSnapshotSubscription(t *testing.T) {
	s, st := newService(t)
	ack(t, s, model.ProviderCodexCompat)
	codex := createSub(t, s, "Codex", model.ProviderCodexCompat)
	if err := s.SetProbedModels(bg(), codex.ID, model.ProbedModels{Models: []string{"m-a"},
		Catalog: []model.CatalogModel{{ID: "m-a", EffortLevels: []string{"low", "high"}}}}); err != nil {
		t.Fatal(err)
	}
	in := ManualTarget{ProviderID: codex.ID, Model: "m-a", Effort: "low"}
	_, err := s.ManualSnapshot(model.StageSummary, in, "")
	if !errors.Is(err, ErrInvalid) || !hasCode(err, CodeSnapshotNotSignedIn, map[string]any{"provider": "Codex"}) || err.Error() == "" {
		t.Fatalf("not signed in: %v", err)
	}
	putCredential(t, st, codex.ID, model.TrackCodex, fakeOAuthSecret)
	got, err := s.ManualSnapshot(model.StageSummary, in, "")
	if err != nil || got.Params.Effort != "low" || got.Source != model.SnapshotSourceManual || got.ProviderID != codex.ID {
		t.Fatalf("manual %+v %v", got, err)
	}
	if _, err := s.ManualSnapshot(model.StageSummary, ManualTarget{ProviderID: codex.ID, Model: "m-a", Effort: "max"}, ""); !hasCode(err, CodeEffortInvalid, map[string]any{"value": "max", "model": "m-a"}) {
		t.Fatalf("bad effort: %v", err)
	}
}

// ---------- CredentialReady ----------

// For the API-key types CredentialReady and the call points that use it
// give, on every sample, the answers of the conditions they replace (and
// the conditions of internal/llm's call points, left to another task, are
// the same rule): codex-integration-points.md §4.4.
func TestCredentialReadyAPIKeyEquivalence(t *testing.T) {
	s, _ := newService(t)
	type sample struct {
		p          model.Provider
		unreadable bool
	}
	var samples []sample
	n := 0
	for _, typ := range []string{model.ProviderOpenAI, model.ProviderAnthropic} {
		for _, key := range []string{"", fakeKey} {
			for _, base := range []string{"https://api.example.test/v1", "http://localhost:11434/v1", "http://127.0.0.1:8080",
				"http://127.9.9.9", "http://[::1]:8080", "http://app.localhost:3000", "https://localhost.example.test", "http://10.0.0.2:8080"} {
				n++
				p := create(t, s, fmt.Sprintf("P%d", n), typ, base, key)
				samples = append(samples, sample{p: p})
				if key == "" {
					samples = append(samples, sample{p: p, unreadable: true})
				}
			}
		}
	}
	oldUsable := func(p model.Provider, unreadable bool) string { // settings.go:458,462 and manual.go:162,166 before oai-step5
		if p.APIKey == "" && unreadable {
			return CodeSnapshotKeyUnreadable
		}
		if p.APIKey == "" && !IsLocal(p.BaseURL) {
			return CodeSnapshotNoAPIKey
		}
		return ""
	}
	setUnreadable := func(id string, on bool) {
		s.mu.Lock()
		s.unreadable = map[string]bool{}
		if on {
			s.unreadable[id] = true
		}
		s.mu.Unlock()
	}
	for _, sm := range samples {
		p := sm.p
		setUnreadable(p.ID, sm.unreadable)
		want := oldUsable(p, sm.unreadable)
		snap := model.MarshalSnapshot(model.LLMSnapshot{ProviderID: p.ID, ProviderName: p.Name, Model: "m"})
		ok, info := s.SnapshotUsableInfo(model.StageTranslate, snap)
		got := ""
		if info != nil {
			got = info.Code
		}
		if ok != (want == "") || got != want {
			t.Errorf("SnapshotUsableInfo %s key=%v %q unreadable=%v: %v %q, want %q", p.Type, p.APIKey != "", p.BaseURL, sm.unreadable, ok, got, want)
		}
		_, err := s.ManualSnapshot(model.StageSummary, ManualTarget{ProviderID: p.ID, Model: "m"}, "")
		if codeOf(err) != want {
			t.Errorf("ManualSnapshot %s %q unreadable=%v: %v, want %q", p.Type, p.BaseURL, sm.unreadable, err, want)
		}
		ready := s.CredentialReady(bg(), p)
		// internal/llm/http.go:542 and probe.go:42 (not replaced here)
		if llmRefuses := p.Caps().Auth == model.AuthAPIKey && p.APIKey == "" && !IsLocal(p.BaseURL); ready == llmRefuses {
			t.Errorf("llm resolve %s %q: ready %v", p.Type, p.BaseURL, ready)
		}
		if probeRefuses := p.APIKey == "" && !IsLocal(p.BaseURL); ready == probeRefuses {
			t.Errorf("llm probe %s %q: ready %v", p.Type, p.BaseURL, ready)
		}
		// internal/state/v2_phase2.go:174 (its own test compares RoleConfigured)
		if ready != (p.APIKey != "" || IsLocal(p.BaseURL)) {
			t.Errorf("state %s %q: ready %v", p.Type, p.BaseURL, ready)
		}
	}
}

// The default OAuth checker: a stored credential of the provider; nothing
// else (a Store without the method, a provider of another sign-in kind).
func TestCredentialReadyOAuth(t *testing.T) {
	s, st := newService(t)
	ack(t, s, model.ProviderCodexCompat)
	plan := createSub(t, s, "Plan", model.ProviderChatGPTPlan)
	codex := createSub(t, s, "Codex", model.ProviderCodexCompat)
	cli := createSub(t, s, "CLI", model.ProviderClaudeCLI)
	for _, p := range []model.Provider{plan, codex, cli} {
		if s.CredentialReady(bg(), p) {
			t.Errorf("%s ready without a credential", p.Type)
		}
	}
	putCredential(t, st, plan.ID, model.TrackSIWC, fakeOAuthSecret)
	putCredential(t, st, codex.ID, model.TrackCodex, fakeOAuthSecret2)
	if !s.CredentialReady(bg(), plan) || !s.CredentialReady(bg(), codex) {
		t.Fatal("not ready with a credential")
	}
	snap := func(p model.Provider) string {
		return model.MarshalSnapshot(model.LLMSnapshot{ProviderID: p.ID, ProviderName: p.Name, Model: "m"})
	}
	if ok, info := s.SnapshotUsableInfo(model.StageRepair, snap(plan)); !ok || info != nil {
		t.Fatalf("signed in: %v %+v", ok, info)
	}
	// cli_login has no checker until its session registers one
	if ok, info := s.SnapshotUsableInfo(model.StageRepair, snap(cli)); ok || info == nil || info.Code != CodeSnapshotNotSignedIn ||
		info.Params["provider"] != "CLI" || info.Detail == "" {
		t.Fatalf("cli: %v %+v", ok, info)
	}
	if err := st.(db.OAuthCredentialStore).DeleteOAuthCredential(bg(), plan.ID); err != nil {
		t.Fatal(err)
	}
	if s.CredentialReady(bg(), plan) {
		t.Fatal("ready after sign-out")
	}
	if ok, info := s.SnapshotUsableInfo(model.StageRepair, snap(plan)); ok || info.Code != CodeSnapshotNotSignedIn || info.Params["provider"] != "Plan" {
		t.Fatalf("signed out: %v %+v", ok, info)
	}
	// A Store without db.OAuthCredentialStore keeps none.
	bare := New(bareStore{st}, nil)
	if err := bare.Load(bg()); err != nil {
		t.Fatal(err)
	}
	if bare.CredentialReady(bg(), codex) {
		t.Fatal("ready through a store without OAuth credentials")
	}
}

// bareStore hides every optional method of the store it wraps.
type bareStore struct{ db.Store }

// Checkers: registered per sign-in kind, replaced, removed; the API-key
// rule cannot be replaced; registration and use are safe concurrently, and
// a checker may read settings.
func TestCredentialCheckers(t *testing.T) {
	s, _ := newService(t)
	cli := createSub(t, s, "CLI", model.ProviderClaudeCLI)
	local := create(t, s, "Local", model.ProviderOpenAI, "http://127.0.0.1:8080", "")
	remote := create(t, s, "Remote", model.ProviderOpenAI, "https://api.example.test", "")
	var seen atomic.Int32
	s.SetCredentialChecker(model.AuthCLILogin, func(ctx context.Context, p model.Provider) bool {
		seen.Add(1)
		cur, ok := s.Provider(p.ID) // a checker may read settings: no lock is held
		return ok && cur.Name == "CLI"
	})
	if !s.CredentialReady(bg(), cli) || seen.Load() != 1 {
		t.Fatalf("registered checker: %d", seen.Load())
	}
	s.SetCredentialChecker(model.AuthCLILogin, func(context.Context, model.Provider) bool { return false })
	if s.CredentialReady(bg(), cli) {
		t.Fatal("not replaced")
	}
	s.SetCredentialChecker(model.AuthCLILogin, nil)
	if s.CredentialReady(bg(), cli) {
		t.Fatal("not removed")
	}
	s.SetCredentialChecker(model.AuthAPIKey, func(context.Context, model.Provider) bool { return false })
	if !s.CredentialReady(bg(), local) || s.CredentialReady(bg(), remote) {
		t.Fatal("the API-key rule was replaced")
	}
	// removing the OAuth default: no checker, not ready
	s.SetCredentialChecker(model.AuthOAuthSIWC, nil)
	plan := createSub(t, s, "Plan", model.ProviderChatGPTPlan)
	if s.CredentialReady(bg(), plan) {
		t.Fatal("ready without a checker")
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 2000; j++ {
				want := (i+j)%2 == 0
				s.SetCredentialChecker(model.AuthCLILogin, func(context.Context, model.Provider) bool { return want })
				_ = s.CredentialReady(bg(), cli)
				if !s.CredentialReady(bg(), local) {
					t.Error("the API-key rule changed under concurrent registration")
					return
				}
			}
		}(i)
	}
	wg.Wait()
	s.SetCredentialChecker(model.AuthCLILogin, func(context.Context, model.Provider) bool { return true })
	if !s.CredentialReady(bg(), cli) {
		t.Fatal("the last registration does not hold")
	}
}

// ---------- deleting a provider that has an OAuth credential ----------

// With a fixed schema, SQLite increments schema_version once per VACUUM.
// Count actual cleanups, including those issued inside the store's Tx method.
type scrubCounter struct {
	db.Store
	db     *sql.DB
	scrubs atomic.Int32
}

func (w *scrubCounter) Tx(ctx context.Context, fn func(db.Store) error) error {
	var before, after int32
	if err := w.db.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&before); err != nil {
		return err
	}
	if err := w.Store.Tx(ctx, fn); err != nil {
		return err
	}
	if err := w.db.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&after); err != nil {
		return err
	}
	w.scrubs.Add(after - before)
	return nil
}

func (w *scrubCounter) ScrubFreedSecrets(ctx context.Context) error {
	w.scrubs.Add(1)
	return w.Store.(db.SecretScrubber).ScrubFreedSecrets(ctx)
}

func TestDeleteProviderWithOAuthCredentialScrubs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lectureflow.db")
	d, err := db.OpenDB(path)
	if err != nil {
		t.Fatal(err)
	}
	raw := db.New(d)
	t.Cleanup(func() { raw.Close() })
	raw.SetKV(bg(), model.KVSettingsImported, "1")
	st := &scrubCounter{Store: raw, db: d}
	s, err := Open(bg(), st, nil) // no data key: the credential is stored plain, so the scan can see it
	if err != nil {
		t.Fatal(err)
	}
	none := createSub(t, s, "Signed out", model.ProviderChatGPTPlan)
	if _, err := s.DeleteProvider(bg(), none.ID); err != nil {
		t.Fatal(err)
	}
	if st.scrubs.Load() != 0 {
		t.Fatalf("scrubbed without a credential: %d", st.scrubs.Load())
	}
	plan := createSub(t, s, "Plan", model.ProviderChatGPTPlan)
	putCredential(t, raw, plan.ID, model.TrackSIWC, fakeOAuthSecret)
	if _, err := s.DeleteProvider(bg(), plan.ID); err != nil {
		t.Fatal(err)
	}
	if st.scrubs.Load() != 1 {
		t.Fatalf("scrubs = %d, want 1", st.scrubs.Load())
	}
	if has, err := raw.(db.OAuthCredentialStore).HasOAuthCredential(bg(), plan.ID); err != nil || has {
		t.Fatalf("credential left: %v %v", has, err)
	}
	for _, sfx := range []string{"", "-wal"} {
		if b, err := os.ReadFile(path + sfx); err == nil && bytes.Contains(b, []byte("tok_test_refresh_settings_7c1d")) {
			t.Errorf("the deleted credential is still in lectureflow.db%s", sfx)
		}
	}
}

// ---------- the risk confirmation ----------

func TestExperimentalAckRoundTrip(t *testing.T) {
	s, st := newService(t)
	if ok, err := s.ExperimentalAcked(model.ProviderCodexCompat); err != nil || ok {
		t.Fatalf("initially: %v %v", ok, err)
	}
	for _, typ := range []string{model.ProviderOpenAI, model.ProviderAnthropic, model.ProviderChatGPTPlan, model.ProviderClaudeCLI} {
		if ok, err := s.ExperimentalAcked(typ); err != nil || !ok {
			t.Errorf("%s needs no confirmation: %v %v", typ, ok, err)
		}
	}
	if _, err := s.ExperimentalAcked("gemini"); codeOf(err) != CodeProviderTypeInvalid {
		t.Fatalf("unknown: %v", err)
	}
	// only the current notice text can be confirmed (R104 S3)
	for _, v := range []int{0, ExperimentalTextVersion - 1, ExperimentalTextVersion + 1, 999} {
		if err := s.AckExperimental(bg(), model.ProviderCodexCompat, v); !errors.Is(err, ErrInvalid) ||
			!hasCode(err, CodeAckVersionInvalid, map[string]any{"version": ExperimentalTextVersion}) {
			t.Fatalf("version %d: %v", v, err)
		}
	}
	if ok, _ := s.ExperimentalAcked(model.ProviderCodexCompat); ok {
		t.Fatal("a refused confirmation counts")
	}
	if err := s.AckExperimental(bg(), model.ProviderChatGPTPlan, ExperimentalTextVersion); !hasCode(err, CodeExperimentalTypeInvalid, nil) {
		t.Fatalf("not experimental: %v", err)
	}
	if err := s.AckExperimental(bg(), "gemini", ExperimentalTextVersion); codeOf(err) != CodeProviderTypeInvalid {
		t.Fatalf("unknown: %v", err)
	}
	var hooks atomic.Int32
	s.OnChange(func() { hooks.Add(1) })
	before := time.Now().UTC().Add(-time.Second)
	if err := s.AckExperimental(bg(), model.ProviderCodexCompat, ExperimentalTextVersion); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ExperimentalAcked(model.ProviderCodexCompat); err != nil || !ok || hooks.Load() != 1 {
		t.Fatalf("after ack: %v %v hooks %d", ok, err, hooks.Load())
	}
	a, ok := s.ExperimentalAckOf(model.ProviderCodexCompat)
	if !ok || a.TextVersion != ExperimentalTextVersion || a.At.Before(before) || a.At.After(time.Now().UTC().Add(time.Second)) {
		t.Fatalf("record %+v %v", a, ok)
	}
	// the stored form: kv experimental.<type>.ack = {"at": RFC3339, "text_version": n}
	v, found, err := st.GetKV(bg(), "experimental.codex_compat.ack")
	if err != nil || !found {
		t.Fatalf("kv: %v %v", found, err)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(v), &rec); err != nil || len(rec) != 2 || rec["text_version"] != float64(ExperimentalTextVersion) {
		t.Fatalf("kv value %s", v)
	}
	at, _ := rec["at"].(string)
	if parsed, err := time.Parse(time.RFC3339, at); err != nil || !parsed.Equal(a.At) {
		t.Fatalf("at %q (%v), record %v", at, err, a.At)
	}
	// another start reads it; a record of a later text (a newer LectureFlow
	// on the same data) counts as well
	s2, err := Open(bg(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := s2.ExperimentalAcked(model.ProviderCodexCompat); !ok {
		t.Fatal("reopened: not confirmed")
	}
	later := fmt.Sprintf(`{"at":"2026-11-23T10:00:00Z","text_version":%d}`, ExperimentalTextVersion+1)
	if err := st.SetKV(bg(), "experimental.codex_compat.ack", later); err != nil {
		t.Fatal(err)
	}
	if err := s2.Load(bg()); err != nil {
		t.Fatal(err)
	}
	if a, ok := s2.ExperimentalAckOf(model.ProviderCodexCompat); !ok || a.TextVersion != ExperimentalTextVersion+1 {
		t.Fatalf("later record %+v %v", a, ok)
	}
	if ok, _ := s2.ExperimentalAcked(model.ProviderCodexCompat); !ok {
		t.Fatal("a later text's confirmation does not count")
	}
	// a stored value that is not a record counts as none
	for _, bad := range []string{`not json`, `{"at":"2026-11-23T10:00:00Z","text_version":0}`, `{"at":"yesterday","text_version":2}`} {
		if err := st.SetKV(bg(), "experimental.codex_compat.ack", bad); err != nil {
			t.Fatal(err)
		}
		if err := s2.Load(bg()); err != nil {
			t.Fatal(err)
		}
		if ok, _ := s2.ExperimentalAcked(model.ProviderCodexCompat); ok {
			t.Errorf("%s counts as a confirmation", bad)
		}
	}
}

// Revoking withdraws the confirmation and deletes every provider of the
// type with its credential (scrubbed); a role still using one stops it.
func TestRevokeExperimental(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lectureflow.db")
	d, err := db.OpenDB(path)
	if err != nil {
		t.Fatal(err)
	}
	raw := db.New(d)
	t.Cleanup(func() { raw.Close() })
	raw.SetKV(bg(), model.KVSettingsImported, "1")
	st := &scrubCounter{Store: raw, db: d}
	s, err := Open(bg(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeExperimental(bg(), model.ProviderChatGPTPlan); !hasCode(err, CodeExperimentalTypeInvalid, nil) {
		t.Fatalf("not experimental: %v", err)
	}
	ack(t, s, model.ProviderCodexCompat)
	c1 := createSub(t, s, "Codex 1", model.ProviderCodexCompat)
	c2 := createSub(t, s, "Codex 2", model.ProviderCodexCompat)
	plan := createSub(t, s, "Plan", model.ProviderChatGPTPlan)
	putCredential(t, raw, c1.ID, model.TrackCodex, fakeOAuthSecret2)
	putCredential(t, raw, plan.ID, model.TrackSIWC, fakeOAuthSecret)
	if err := s.SetProbedModels(bg(), c2.ID, model.ProbedModels{Models: []string{"m"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRole(bg(), model.RoleTranslate, c2.ID, "m", model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRole(bg(), model.RoleSummary, c1.ID, "m", model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	err = s.RevokeExperimental(bg(), model.ProviderCodexCompat)
	if !errors.Is(err, ErrProviderInUse) || !hasCode(err, CodeProviderInUse, map[string]any{"roles": []string{model.RoleSummary, model.RoleTranslate}}) {
		t.Fatalf("in use: %v", err)
	}
	if ok, _ := s.ExperimentalAcked(model.ProviderCodexCompat); !ok || len(s.Providers()) != 3 || st.scrubs.Load() != 0 {
		t.Fatalf("a refused revoke changed something: ack %v providers %d", ok, len(s.Providers()))
	}
	if err := s.SetRole(bg(), model.RoleTranslate, plan.ID, "gpt-x", model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRole(bg(), model.RoleSummary, plan.ID, "gpt-x", model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	var hooks atomic.Int32
	s.OnChange(func() { hooks.Add(1) })
	if err := s.RevokeExperimental(bg(), model.ProviderCodexCompat); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.ExperimentalAcked(model.ProviderCodexCompat); ok {
		t.Fatal("still confirmed")
	}
	if ps := s.Providers(); len(ps) != 1 || ps[0].ID != plan.ID || hooks.Load() != 1 {
		t.Fatalf("providers after revoke %+v hooks %d", ps, hooks.Load())
	}
	for _, id := range []string{c1.ID, c2.ID} {
		if _, err := raw.GetProvider(bg(), id); !errors.Is(err, db.ErrNotFound) {
			t.Errorf("%s: %v", id, err)
		}
		if _, ok, _ := s.ProbedModels(bg(), id); ok {
			t.Errorf("%s: probe cache left", id)
		}
	}
	oc := raw.(db.OAuthCredentialStore)
	if has, _ := oc.HasOAuthCredential(bg(), c1.ID); has {
		t.Fatal("credential left")
	}
	if has, _ := oc.HasOAuthCredential(bg(), plan.ID); !has {
		t.Fatal("another type's credential deleted")
	}
	if st.scrubs.Load() != 1 {
		t.Fatalf("scrubs = %d", st.scrubs.Load())
	}
	for _, sfx := range []string{"", "-wal"} {
		if b, err := os.ReadFile(path + sfx); err == nil && bytes.Contains(b, []byte("tok_test_refresh_settings_93ab")) {
			t.Errorf("the deleted credential is still in lectureflow.db%s", sfx)
		}
	}
	if _, err := s.CreateProvider(bg(), ProviderInput{Name: sp("Codex 3"), Type: sp(model.ProviderCodexCompat)}); !hasCode(err, CodeExperimentalNotAcked, nil) {
		t.Fatalf("created after revoke: %v", err)
	}
	// nothing left to delete: still fine
	if err := s.RevokeExperimental(bg(), model.ProviderCodexCompat); err != nil {
		t.Fatal(err)
	}
}
