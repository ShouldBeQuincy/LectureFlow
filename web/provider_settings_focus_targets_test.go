// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

import (
	"os/exec"
	"testing"
)

func TestProviderSettingsFocusTargets(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for the settings focus targets")
	}
	if out, err := runNode(t, node, "provider_settings_focus_targets_test.mjs"); err != nil {
		t.Fatalf("settings focus targets: %v\n%s", err, out)
	}
}
