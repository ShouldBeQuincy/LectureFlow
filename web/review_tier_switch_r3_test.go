// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

// Independent review, round 3 (2026-12-01, task/p4-tier): the "快速回应"
// switch under adversarial use and the key-by-key cancel
// (testdata/review_tier_switch_r3_test.mjs).

import (
	"strings"
	"testing"
)

func TestReviewTierSwitchRound3(t *testing.T) {
	out, err := runNode(t, reviewNode(t), "review_tier_switch_r3_test.mjs", reviewWebURL(t))
	t.Logf("%s", out)
	if err != nil || !strings.Contains(string(out), "review round-3 switch checks: ok") {
		t.Fatalf("review_tier_switch_r3_test.mjs: %v", err)
	}
}
