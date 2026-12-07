// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

// Independent review of C01, round 2 (2026-12-01): the import confirmation
// (testdata/review_c01_r2_dialog_test.mjs) and the pause notice of the
// workbench, a course page and a lecture page
// (testdata/review_c01_r2_pages_test.mjs). A failure is a review finding.

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func r2Node(t *testing.T, script, ok string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is not installed: the JavaScript checks of the review need it")
	}
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	url := "file:///" + strings.TrimPrefix(filepath.ToSlash(dir), "/") + "/"
	out, err := runNode(t, node, script, url)
	if err != nil || !strings.Contains(string(out), ok) {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
}

func TestReviewC01R2ImportConfirmation(t *testing.T) {
	r2Node(t, "review_c01_r2_dialog_test.mjs", "review C01 r2 dialog checks: ok")
}

func TestReviewC01R2PauseNoticeOnEveryPage(t *testing.T) {
	r2Node(t, "review_c01_r2_pages_test.mjs", "review C01 r2 page checks: ok")
}

func TestImportPauseReadOrder(t *testing.T) {
	r2Node(t, "import_pause_order_test.mjs", "import pause order: ok")
}
