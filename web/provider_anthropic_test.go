// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

import (
	"os/exec"
	"testing"
)

func TestClaudeCLIProviderSettingsUI(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for the Claude CLI provider settings checks")
	}
	if out, err := runNode(t, node, "provider_anthropic_test.mjs"); err != nil {
		t.Fatalf("Claude CLI provider settings: %v\n%s", err, out)
	}
}

func TestClaudeCLISettingsAccessibility(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for the settings accessibility checks")
	}
	for _, script := range []string{"g14r_b_cli_dom_test.mjs", "g14r_b_contrast_test.mjs"} {
		t.Run(script, func(t *testing.T) {
			if out, err := runNode(t, node, script); err != nil {
				t.Fatalf("%s: %v\n%s", script, err, out)
			}
		})
	}
}

func TestClaudeCLINoticeAndPathFocus(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for the notice and path focus checks")
	}
	if out, err := runNode(t, node, "provider_anthropic_interactions_test.mjs"); err != nil {
		t.Fatalf("notice and path focus: %v\n%s", err, out)
	}
}
