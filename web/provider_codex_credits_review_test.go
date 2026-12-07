// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Review finding 5 (2026-11-28), testdata/provider_codex_credits_review_test.mjs:
// a definite answer (reset) whose stored request could not be removed from
// the tab's sessionStorage. Closed and opened again on the same page, the
// reset credit dialog shows that result, says that its record is still
// stored and offers only to remove it again; never the request as unknown
// with a retry of the redemption.
func TestReviewDefiniteRedemptionClearFailure(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for the reset credit dialog checks")
	}
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	base := "file:///" + strings.TrimPrefix(filepath.ToSlash(dir), "/") + "/"
	out, err := runNode(t, node, "provider_codex_credits_review_test.mjs", base)
	if err != nil || !strings.Contains(string(out), "review clear-on-known checks: ok") {
		t.Fatalf("provider_codex_credits_review_test.mjs: %v\n%s", err, out)
	}
	t.Logf("%s", out)
}
