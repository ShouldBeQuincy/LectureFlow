// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// oai-step5 (W5c): the subscription providers in the resource bar, on the
// workbench, on a stage card, on the lecture page and in the waiting texts
// (testdata/oai_surfaces_test.mjs on the DOM stand-in, with the examples of
// testdata/api/oai_examples.json): the four figures by their own names, the
// API-equivalent cost never a charge and never in the pay-per-use total,
// "不可用" for a missing value, no account usage or actual charges for the
// official sign-in, window names from their length, a wait that is not a
// failure, no "现在重试" while paid overage would be spent, the usage page
// opened only on a click, no request for the views without a subscription
// provider.
func TestOAISurfaces(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is not installed: the JavaScript checks of testdata/oai_surfaces_test.mjs need it")
	}
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	url := "file:///" + strings.TrimPrefix(filepath.ToSlash(dir), "/") + "/"
	out, err := runNode(t, node, "oai_surfaces_test.mjs", url)
	if err != nil || !strings.Contains(string(out), "oai surfaces checks: ok") {
		t.Fatalf("oai_surfaces_test.mjs: %v\n%s", err, out)
	}
}

// The subscription page checks always use the bounded runner, including its
// assertion preloader. The fixture catalog lives beside the production pages.
func runSubscriptionPage(t *testing.T, script string, args ...string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for the subscription page checks")
	}
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	base := "file:///" + strings.TrimPrefix(filepath.ToSlash(dir), "/") + "/"
	if out, err := runNode(t, node, script, append([]string{base}, args...)...); err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
}

func TestSubscriptionUsageUI(t *testing.T) {
	for _, suite := range []string{"login", "events", "readings"} {
		t.Run(suite, func(t *testing.T) { runSubscriptionPage(t, "subscription_usage_ui_test.mjs", suite) })
	}
}

func TestSubscriptionCLIDisplay(t *testing.T) {
	runSubscriptionPage(t, "subscription_cli_display_test.mjs")
}

func TestUsageGenerationViews(t *testing.T) {
	runSubscriptionPage(t, "usage_generation_views_test.mjs")
}

func TestCodexUsageIdentity(t *testing.T) {
	runSubscriptionPage(t, "codex_usage_identity_test.mjs")
}

// The waiting_for values, waiting error codes and the diagnostics' sign-in
// prefix util.js reads are the back end's (model.WaitPlanLimit…,
// llm.CodeSub…, internal/api checkAuthPrefix "auth:"): the two must change
// together.
func TestOAISurfacesPairs(t *testing.T) {
	if got := model.WaitPlanLimitUntil(time.Unix(1795000000, 0)); got != "plan_limit:1795000000" {
		t.Errorf("model.WaitPlanLimitUntil = %q: util.js planLimitUntil reads plan_limit:<Unix seconds>", got)
	}
	src, err := os.ReadFile("util.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(src)
	for _, lit := range []string{
		"'" + model.WaitPlanLimit + "'",
		"'" + model.WaitPlanLimitPrefix + "'",
		"'" + model.WaitPlanLimitOverage + "'",
		"'" + model.WaitProviderAuth + "'",
		"'" + llm.CodeSubPlanLimit + "'",
		"'" + llm.CodeSubSignInNeeded + "'",
		"'" + llm.CodeCodexUsageLimit + "'",
		"'" + llm.CodeCodexQuotaExhausted + "'",
		"'auth:'",
	} {
		if !strings.Contains(js, lit) {
			t.Errorf("util.js does not have %s", lit)
		}
	}
}

// The texts that say a provider at its usage limit is tried again "every 15
// minutes" (waiting.plan_limit, dashboard.sub.retry_every) say the
// scheduler's sched.PlanLimitProbeInterval: the two must change together
// (R113 13). A key not merged yet is read from its part
// (web/i18n/_parts/oai-ui-surfaces).
func TestOAIProbeIntervalTexts(t *testing.T) {
	minutes := strconv.Itoa(int(sched.PlanLimitProbeInterval / time.Minute))
	if sched.PlanLimitProbeInterval%time.Minute != 0 {
		t.Fatalf("PlanLimitProbeInterval %v is not whole minutes: the texts say minutes", sched.PlanLimitProbeInterval)
	}
	load := func(path string) map[string]any {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return m
	}
	for _, loc := range []string{"zh-CN", "en"} {
		cat := load(filepath.Join("i18n", loc+".json"))
		part := load(filepath.Join("i18n", "_parts", "oai-ui-surfaces."+loc+".json"))
		for _, key := range []string{"waiting.plan_limit", "dashboard.sub.retry_every"} {
			v, ok := cat[key].(string)
			if !ok {
				v, ok = part[key].(string)
			}
			if !ok {
				t.Errorf("%s: %s not found", loc, key)
				continue
			}
			if !strings.Contains(v, minutes) {
				t.Errorf("%s %s = %q: does not say %s minutes (sched.PlanLimitProbeInterval)", loc, key, v, minutes)
			}
		}
	}
}
