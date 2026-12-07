// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

// Independent review of C01, round 3 (2026-12-01): the import confirmation's
// groups and credential lines (testdata/review_c01_r3_dialog_test.mjs) and
// "开始" during a restart and on two pages at once
// (testdata/review_c01_r3_pages_test.mjs). A failure is a review finding.

import "testing"

func TestReviewC01R3ImportConfirmationGroups(t *testing.T) {
	r2Node(t, "review_c01_r3_dialog_test.mjs", "review C01 r3 dialog checks: ok")
}

func TestReviewC01R3StartDuringRestartAndOnTwoPages(t *testing.T) {
	r2Node(t, "review_c01_r3_pages_test.mjs", "review C01 r3 page checks: ok")
}
