// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Review (2026-12-01, paid-overage capability gate): see
// testdata/review_overage_switch_test.mjs.
func TestReviewOverageSwitchNotCarried(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is not installed: testdata/review_overage_switch_test.mjs needs it")
	}
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	url := "file:///" + strings.TrimPrefix(filepath.ToSlash(dir), "/") + "/"
	out, err := runNode(t, node, "review_overage_switch_test.mjs", url)
	if err != nil || !strings.Contains(string(out), "review overage switch checks: ok") {
		t.Fatalf("review_overage_switch_test.mjs: %v\n%s", err, out)
	}
}
