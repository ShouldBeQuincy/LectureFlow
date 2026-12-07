// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

// Independent review, round 4 (2026-12-02, task/p4-tier): the manual model
// field's cancel, the retry dialog's box and the switch on a model or
// provider change (testdata/review_tier_r4_test.mjs).

import (
	"strings"
	"testing"
)

func TestReviewTierRound4(t *testing.T) {
	out, err := runNode(t, reviewNode(t), "review_tier_r4_test.mjs", reviewWebURL(t))
	t.Logf("%s", out)
	if err != nil || !strings.Contains(string(out), "review round-4 checks: ok") {
		t.Fatalf("review_tier_r4_test.mjs: %v", err)
	}
}
