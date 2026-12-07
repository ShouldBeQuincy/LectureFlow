// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package settings

// Independent review (2026-12-01, task/p4-tier): the "快速回应" switch is
// refused for every type without the capability (API key, Claude Code CLI),
// for a catalog cache written before the field existed, and is dropped from
// a snapshot of such a provider even when the database holds it; the risk
// models stay allowed.

import (
	"context"
	"testing"

	"lectureflow/internal/model"
)

func TestReviewFastTierRefusedWithoutCapability(t *testing.T) {
	s, st := newService(t)
	ack(t, s, model.ProviderCodexCompat)
	oa := create(t, s, "DeepSeek", model.ProviderOpenAI, "https://api.deepseek.com", fakeKey)
	an := create(t, s, "Anthropic", model.ProviderAnthropic, "https://api.anthropic.com", fakeKey)
	cli := createSub(t, s, "CLI", model.ProviderClaudeCLI)
	s.SetCredentialChecker(model.AuthCLILogin, func(context.Context, model.Provider) bool { return true })
	for _, p := range []model.Provider{oa, an, cli} {
		if model.CapsFor(p.Type).FastResponse {
			t.Fatalf("%s must not have the capability", p.Type)
		}
		// a catalog that even declares the tier does not open it for these types
		if err := s.SetProbedModels(bg(), p.ID, model.ProbedModels{Models: []string{"m"}, Catalog: []model.CatalogModel{{ID: "m", ServiceTiers: &[]model.ServiceTier{{ID: "priority"}}}}}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetRole(bg(), model.RoleRepair, p.ID, "m", model.RoleParams{FastResponse: true}); !hasCode(err, CodeFastResponseUnsupported, map[string]any{"model": "m"}) {
			t.Errorf("%s SetRole: %v", p.Type, err)
		}
		if _, err := s.ManualSnapshot(model.StageRepair, ManualTarget{ProviderID: p.ID, Model: "m", FastResponse: true}, ""); !hasCode(err, CodeFastResponseUnsupported, map[string]any{"model": "m"}) {
			t.Errorf("%s ManualSnapshot: %v", p.Type, err)
		}
	}
	// stored by hand (an edited or imported database): the snapshot drops it
	pid, m := oa.ID, "deepseek-chat"
	if err := st.UpsertRoleSetting(bg(), model.RoleSetting{Role: model.RoleRepair, ProviderID: &pid, Model: &m, Params: `{"fast_response":true}`}); err != nil {
		t.Fatal(err)
	}
	if err := s.Load(bg()); err != nil {
		t.Fatal(err)
	}
	for _, f := range []func(string) (model.LLMSnapshot, error){s.SnapshotTarget, s.RoleTarget} {
		snap, err := f(model.RoleRepair)
		if err != nil || snap.Params.FastResponse {
			t.Errorf("a stored switch reached the snapshot of an API-key provider: %+v %v", snap.Params, err)
		}
	}
}

// A catalog cache written before the field existed (no service_tiers) is
// "unknown": the switch cannot be turned on until the list is refreshed.
func TestReviewFastTierOldCatalogCache(t *testing.T) {
	s, st := newService(t)
	ack(t, s, model.ProviderCodexCompat)
	codex := createSub(t, s, "Codex", model.ProviderCodexCompat)
	plan := createSub(t, s, "Plan", model.ProviderChatGPTPlan)
	for _, p := range []model.Provider{codex, plan} {
		// the JSON an older build wrote
		old := `{"models":["gpt-6.2-sol"],"probed_at":"2026-11-30T10:00:00Z","catalog":[{"id":"gpt-6.2-sol","display_name":"GPT-6.2 Sol","effort_levels":["low","medium"],"default_effort":"medium","context_window":272000}]}`
		if err := st.SetKV(bg(), model.KVProviderModelsPref+p.ID, old); err != nil {
			t.Fatal(err)
		}
		if err := s.SetRole(bg(), model.RoleRepair, p.ID, "gpt-6.2-sol", model.RoleParams{FastResponse: true}); !hasCode(err, CodeFastResponseUnsupported, map[string]any{"model": "gpt-6.2-sol"}) {
			t.Errorf("%s with an old cache: %v", p.Type, err)
		}
		if err := s.SetRole(bg(), model.RoleRepair, p.ID, "gpt-6.2-sol", model.RoleParams{}); err != nil {
			t.Errorf("%s off with an old cache: %v", p.Type, err)
		}
		snap, err := s.SnapshotTarget(model.RoleRepair)
		if err != nil || snap.Params.FastResponse {
			t.Errorf("%s snapshot: %+v %v", p.Type, snap.Params, err)
		}
		b := model.MarshalSnapshot(snap)
		if containsField(b, "fast_response") {
			t.Errorf("%s: a switch that is off is written into the snapshot: %s", p.Type, b)
		}
	}
}

func containsField(s, name string) bool {
	for i := 0; i+len(name)+2 <= len(s); i++ {
		if s[i:i+len(name)+2] == `"`+name+`"` {
			return true
		}
	}
	return false
}

// The risk models are a notice only: saving and naming them for a retry is
// allowed for every type, API-key and Claude Code CLI included.
func TestReviewRiskModelsAllowedForEveryType(t *testing.T) {
	s, _ := newService(t)
	oa := create(t, s, "DeepSeek", model.ProviderOpenAI, "https://api.deepseek.com", fakeKey)
	an := create(t, s, "Anthropic", model.ProviderAnthropic, "https://api.anthropic.com", fakeKey)
	cli := createSub(t, s, "CLI", model.ProviderClaudeCLI)
	s.SetCredentialChecker(model.AuthCLILogin, func(context.Context, model.Provider) bool { return true })
	for _, p := range []model.Provider{oa, an, cli} {
		for _, m := range []string{"gpt-daybreak-blue-latest", "claude-mythos-5-2", "anthropic/claude-mythos-5-2", "mythos", "MYTHOS"} {
			if err := s.SetRole(bg(), model.RoleRepair, p.ID, m, model.RoleParams{}); err != nil {
				t.Errorf("%s %s: %v", p.Type, m, err)
			}
			if _, err := s.ManualSnapshot(model.StageRepair, ManualTarget{ProviderID: p.ID, Model: m}, ""); err != nil {
				t.Errorf("%s manual %s: %v", p.Type, m, err)
			}
		}
	}
}

// SPEC-v2 appendix D1 (ApplyRoleDefaults, run at every start by
// cmd/lectureflow applyV2Defaults) fills chapters and organizer from the
// summary role when they are not configured: an automatic choice of a
// model, which must not pick a Daybreak / Mythos model (TASK2 B.4).
func TestReviewRoleDefaultsDoNotPickRiskModels(t *testing.T) {
	for _, risky := range []string{"claude-mythos-5-2", "gpt-daybreak-blue-latest"} {
		s, _ := newService(t)
		p := create(t, s, "Gateway", model.ProviderOpenAI, "https://api.example.invalid/v1", fakeKey)
		if err := s.SetRole(bg(), model.RoleSummary, p.ID, risky, model.RoleParams{}); err != nil {
			t.Fatal(err)
		}
		for _, role := range []string{model.RoleChapters, model.RoleOrganizer} {
			if _, err := s.RoleTarget(role); err == nil {
				t.Fatalf("%s configured before the defaults", role)
			}
		}
		filled, err := s.ApplyRoleDefaults(bg())
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("summary %s: appendix D1 filled %v", risky, filled)
		for _, role := range []string{model.RoleChapters, model.RoleOrganizer} {
			if tg, err := s.RoleTarget(role); err == nil && model.ModelRisk(tg.Model, "") != "" {
				t.Errorf("summary %s: the start-up default chose %q for %s without asking", risky, tg.Model, role)
			}
		}
	}
}

func TestRoleDefaultsSkipCyberSpecialty(t *testing.T) {
	s, _ := newService(t)
	p := create(t, s, "Gateway", model.ProviderOpenAI, "https://api.example.invalid/v1", fakeKey)
	if err := s.SetProbedModels(bg(), p.ID, model.ProbedModels{Models: []string{"special"}, Catalog: []model.CatalogModel{{ID: "special", ModelSpecialty: "cyber"}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRole(bg(), model.RoleSummary, p.ID, "special", model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	filled, err := s.ApplyRoleDefaults(bg())
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{model.RoleChapters, model.RoleOrganizer} {
		if tg, err := s.RoleTarget(role); err == nil {
			t.Errorf("%s automatically inherited cyber-specialty model %q (filled %v)", role, tg.Model, filled)
		}
	}
}

func TestConnectionDefaultSkipsRiskCatalog(t *testing.T) {
	s, _ := newService(t)
	p := create(t, s, "Gateway", model.ProviderOpenAI, "https://api.example.invalid/v1", fakeKey)
	pm := model.ProbedModels{
		Models:  []string{"cyber-special", "claude-mythos-5-2", "ordinary"},
		Catalog: []model.CatalogModel{{ID: "cyber-special", ModelSpecialty: "cyber"}},
	}
	if err := s.SetProbedModels(bg(), p.ID, pm); err != nil {
		t.Fatal(err)
	}
	if got := s.TestModel(bg(), p.ID); got != "ordinary" {
		t.Fatalf("connection default %q, want ordinary", got)
	}
	pm.Models = []string{"cyber-special", "claude-mythos-5-2"}
	if err := s.SetProbedModels(bg(), p.ID, pm); err != nil {
		t.Fatal(err)
	}
	if got := s.TestModel(bg(), p.ID); got != "" {
		t.Fatalf("only risk models should leave the connection default empty, got %q", got)
	}
}
