// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCurrencyCostNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	for _, scenario := range []string{"free", "unpriced", "partial", "idle"} {
		t.Run(scenario, func(t *testing.T) {
			out, err := runNode(t, node, "dashboard_budget_usage_test.mjs", scenario)
			if err != nil {
				t.Fatalf("%s: %v\n%s", scenario, err, out)
			}
		})
	}
	for _, scenario := range []string{"alias", "unreadable", "legacy-unreadable", "idle", "partial-history"} {
		t.Run(scenario+"-diagnostics-and-settings", func(t *testing.T) {
			if out, err := runNode(t, node, "budget_settings_and_diagnostics_test.mjs", scenario); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
		})
	}
	for _, script := range []string{"currency_cost_test.mjs", "currency_budget_coverage_test.mjs", "currency_budget_workbench_test.mjs", "budget_provider_summary_test.mjs", "c02_settings_test.mjs", "review_c02_test.mjs", "review_c02_r2_i18n_test.mjs", "review_c02_r2_lecture_test.mjs", "review_c02_r3_pages_test.mjs"} {
		t.Run(script, func(t *testing.T) {
			args := []string{}
			if script == "review_c02_r2_lecture_test.mjs" || script == "review_c02_r3_pages_test.mjs" {
				dir, err := filepath.Abs(".")
				if err != nil {
					t.Fatal(err)
				}
				args = append(args, "file:///"+strings.TrimPrefix(filepath.ToSlash(dir), "/")+"/")
			}
			out, err := runNode(t, node, script, args...)
			if err != nil {
				t.Fatalf("%s: %v\n%s", script, err, out)
			}
		})
	}
}

func TestFirstPartyTestScriptHeaders(t *testing.T) {
	const header = "// SPDX-License-Identifier: AGPL-3.0-or-later\n" +
		"// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.\n"
	for _, script := range []string{"testdata/currency_cost_test.mjs", "testdata/fast_response_test.mjs", "testdata/model_risk_test.mjs", "model_risk.js"} {
		if !strings.HasPrefix(readWeb(t, script), header) {
			t.Errorf("%s: missing first-party license header", script)
		}
	}
}
