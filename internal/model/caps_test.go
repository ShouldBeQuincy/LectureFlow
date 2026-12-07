// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package model

import (
	"encoding/json"
	"reflect"
	"testing"
)

// The two providers that existed before the capability table keep what they
// could do: every optional request parameter, the daily budget, the start-up
// ping, and nothing of the subscription providers.
func TestCapsOfExistingProvidersUnchanged(t *testing.T) {
	for _, pt := range []string{ProviderOpenAI, ProviderAnthropic} {
		c := CapsFor(pt)
		if c.Auth != AuthAPIKey || c.ModelCatalog != CatalogProbe || c.Effort != EffortTiers4 {
			t.Errorf("%s: auth %q catalog %q effort %q", pt, c.Auth, c.ModelCatalog, c.Effort)
		}
		if !c.MaxOutputTokens || !c.Temperature || !c.Batch || !c.DailyBudget || !c.StartupPing {
			t.Errorf("%s lost a capability: %+v", pt, c)
		}
		if c.EquivCost || c.ResetCredits || c.Experimental || c.LimitResetKnown || c.AccountUsage == UsagePlanWindows {
			t.Errorf("%s gained a subscription capability: %+v", pt, c)
		}
	}
	if CapsFor(ProviderOpenAI).Wire != WireChatCompletions || CapsFor(ProviderAnthropic).Wire != WireAnthropicMessages {
		t.Error("wire of an existing provider changed")
	}
}

func TestDetectsPaidOverage(t *testing.T) {
	for _, typ := range append([]string{"unknown"}, ProviderTypes...) {
		if got, want := CapsFor(typ).DetectsPaidOverage, typ == ProviderClaudeCLI; got != want {
			t.Errorf("CapsFor(%q).DetectsPaidOverage = %t, want %t", typ, got, want)
		}
	}
}

func TestCapsOfSubscriptionProviders(t *testing.T) {
	for _, pt := range []string{ProviderChatGPTPlan, ProviderCodexCompat, ProviderClaudeCLI} {
		c := CapsFor(pt)
		if c.Auth == AuthAPIKey {
			t.Errorf("%s authenticates with an API key", pt)
		}
		// A subscription is not billed per token: it stays out of the daily
		// budget, shows the API-equivalent cost instead, and is not pinged
		// at start-up (that would spend the plan with no user action).
		if c.DailyBudget || c.StartupPing || !c.EquivCost {
			t.Errorf("%s: budget %v ping %v equiv %v", pt, c.DailyBudget, c.StartupPing, c.EquivCost)
		}
		// Neither documented nor verified for any of them.
		if c.MaxOutputTokens || c.Temperature {
			t.Errorf("%s sends max tokens or temperature: %+v", pt, c)
		}
	}
	official, codex := CapsFor(ProviderChatGPTPlan), CapsFor(ProviderCodexCompat)
	// The official integration reads no account usage and knows no reset
	// time; only the experimental one does, and only it is experimental.
	if official.AccountUsage != UsageNone || official.ResetCredits || official.LimitResetKnown || official.Experimental {
		t.Errorf("official: %+v", official)
	}
	if official.Effort != EffortUnverified {
		t.Errorf("official effort %q: nothing documents it yet", official.Effort)
	}
	if codex.AccountUsage != UsagePlanWindows || !codex.ResetCredits || !codex.LimitResetKnown || !codex.Experimental {
		t.Errorf("codex: %+v", codex)
	}
	if official.Family != FamilyOpenAI || codex.Family != FamilyOpenAI || CapsFor(ProviderClaudeCLI).Family != FamilyAnthropic {
		t.Error("family")
	}
	// The Claude Code CLI (decisions D19, its real trial): the plan's
	// windows and reset times come with every answer; nothing else of it is
	// optional, and it is not experimental.
	cli := CapsFor(ProviderClaudeCLI)
	if cli.AccountUsage != UsagePlanWindows || !cli.LimitResetKnown {
		t.Errorf("claude_cli: usage %q, reset known %v", cli.AccountUsage, cli.LimitResetKnown)
	}
	if cli.Auth != AuthCLILogin || cli.Wire != WireCLIStream || cli.ModelCatalog != CatalogStatic || cli.Effort != EffortPerModel ||
		!cli.Batch || cli.ResetCredits || cli.Experimental {
		t.Errorf("claude_cli: %+v", cli)
	}
}

// The two OAuth providers never share a credential track.
func TestTrackOf(t *testing.T) {
	want := map[string]string{
		ProviderOpenAI: "", ProviderAnthropic: "", ProviderClaudeCLI: "",
		ProviderChatGPTPlan: TrackSIWC, ProviderCodexCompat: TrackCodex,
	}
	for pt, w := range want {
		if got := TrackOf(pt); got != w {
			t.Errorf("TrackOf(%s) = %q, want %q", pt, got, w)
		}
	}
	if TrackSIWC == TrackCodex {
		t.Fatal("tracks must differ")
	}
}

func TestValidProviderType(t *testing.T) {
	for _, pt := range ProviderTypes {
		if !ValidProviderType(pt) {
			t.Errorf("%s not valid", pt)
		}
	}
	for _, pt := range []string{"", "OpenAI", "codex", "chatgpt", "deepseek"} {
		if ValidProviderType(pt) {
			t.Errorf("%q valid", pt)
		}
	}
	if len(ProviderTypes) != 5 {
		t.Errorf("%d provider types: migration 016's CHECK names 5", len(ProviderTypes))
	}
}

func TestEffortLevels(t *testing.T) {
	cat := []CatalogModel{
		{ID: "m-a", EffortLevels: []string{"low", "medium", "high", "xhigh", "max", "ultra"}, DefaultEffort: "low"},
		{ID: "m-b", EffortLevels: []string{"low", "medium", "high", "xhigh"}},
		{ID: "m-none"},
	}
	if got, want := EffortLevels(ProviderCodexCompat, "m-a", cat), []string{"low", "medium", "high", "xhigh", "max"}; !reflect.DeepEqual(got, want) {
		t.Errorf("m-a: %v (ultra is not sent on the wire)", got)
	}
	if got, want := EffortLevels(ProviderCodexCompat, "m-b", cat), []string{"low", "medium", "high", "xhigh"}; !reflect.DeepEqual(got, want) {
		t.Errorf("m-b: %v", got)
	}
	for _, id := range []string{"m-none", "not-listed"} {
		if got := EffortLevels(ProviderCodexCompat, id, cat); got != nil {
			t.Errorf("%s: %v, want none", id, got)
		}
	}
	// The CLI's own list, whatever the catalog says.
	if got, want := EffortLevels(ProviderClaudeCLI, "opus", nil), []string{"low", "medium", "high", "xhigh", "max"}; !reflect.DeepEqual(got, want) {
		t.Errorf("claude_cli: %v", got)
	}
	// The result is the caller's to change.
	l := EffortLevels(ProviderClaudeCLI, "opus", nil)
	l[0] = "changed"
	if EffortLevels(ProviderClaudeCLI, "opus", nil)[0] != "low" {
		t.Error("EffortLevels returned its own slice")
	}
	// Types without a per-model effort have none, even with a catalog: the
	// official integration stays at the model's default until verified.
	for _, pt := range []string{ProviderOpenAI, ProviderAnthropic, ProviderChatGPTPlan} {
		if got := EffortLevels(pt, "m-a", cat); got != nil {
			t.Errorf("%s: %v", pt, got)
		}
	}
}

func TestValidEffortAndLower(t *testing.T) {
	cat := []CatalogModel{{ID: "m", EffortLevels: []string{"low", "medium", "high"}}}
	for _, tc := range []struct {
		pt, id, effort string
		ok             bool
	}{
		{ProviderCodexCompat, "m", "", true}, // the model's default
		{ProviderCodexCompat, "m", "medium", true},
		{ProviderCodexCompat, "m", "max", false},
		{ProviderCodexCompat, "other", "low", false},
		{ProviderChatGPTPlan, "m", "", true},
		{ProviderChatGPTPlan, "m", "low", false},
		{ProviderOpenAI, "m", "low", false},
		{ProviderClaudeCLI, "sonnet", "xhigh", true},
		{ProviderClaudeCLI, "sonnet", "ultra", false},
	} {
		if got := ValidEffort(tc.pt, tc.id, cat, tc.effort); got != tc.ok {
			t.Errorf("ValidEffort(%s, %s, %q) = %v", tc.pt, tc.id, tc.effort, got)
		}
	}
	levels := []string{"low", "medium", "high"}
	if l, ok := LowerEffort(levels, "high"); !ok || l != "medium" {
		t.Errorf("below high: %q %v", l, ok)
	}
	for _, e := range []string{"low", "", "max"} {
		if l, ok := LowerEffort(levels, e); ok {
			t.Errorf("below %q: %q", e, l)
		}
	}
}

// A role without an effort is stored and compared exactly as before the
// field existed.
func TestRoleParamsEffort(t *testing.T) {
	b, err := json.Marshal(RoleParams{})
	if err != nil || string(b) != "{}" {
		t.Fatalf("empty params marshal to %s (%v)", b, err)
	}
	b, _ = json.Marshal(RoleParams{Effort: "xhigh"})
	if string(b) != `{"effort":"xhigh"}` {
		t.Errorf("params with an effort: %s", b)
	}
	if !sameParams(RoleParams{}, RoleParams{}) || sameParams(RoleParams{Effort: "low"}, RoleParams{}) ||
		sameParams(RoleParams{Effort: "low"}, RoleParams{Effort: "high"}) || !sameParams(RoleParams{Effort: "low"}, RoleParams{Effort: "low"}) {
		t.Error("sameParams does not compare Effort as a string")
	}
}

// What the page needs to say "不可用" instead of a zero: a usage the service
// does not offer marshals without windows or numbers.
func TestPlanUsageUnavailable(t *testing.T) {
	b, err := json.Marshal(PlanUsage{ManageURL: "https://example.invalid/usage"})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["available"] != false {
		t.Errorf("available = %v", m["available"])
	}
	for _, k := range []string{"windows", "credits", "plan", "overage", "passive", "stale"} {
		if _, ok := m[k]; ok {
			t.Errorf("unavailable usage has %q", k)
		}
	}
	// A window whose percentage is unknown has none, not 0.
	b, _ = json.Marshal(PlanWindow{ID: "primary"})
	if string(b) != `{"id":"primary"}` {
		t.Errorf("window without values: %s", b)
	}
}
