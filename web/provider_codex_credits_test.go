// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

import (
	"os/exec"
	"testing"
)

func TestCodexCreditRedemptionDialog(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for the reset credit dialog checks")
	}
	if out, err := runNode(t, node, "provider_codex_credits_test.mjs"); err != nil {
		t.Fatalf("reset credit dialog: %v\n%s", err, out)
	}
}

func TestCodexCreditAccessibility(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for the reset credit accessibility checks")
	}
	if out, err := runNode(t, node, "provider_credit_accessibility_test.mjs"); err != nil {
		t.Fatalf("reset credit accessibility: %v\n%s", err, out)
	}
}

func TestCodexCreditReadFocus(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for the reset credit focus checks")
	}
	if out, err := runNode(t, node, "provider_credit_focus_test.mjs"); err != nil {
		t.Fatalf("reset credit focus: %v\n%s", err, out)
	}
}
