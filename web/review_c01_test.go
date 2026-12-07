// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

// Independent review of C01 (2026-12-01): the import confirmation's list
// cannot be forged by the imported library's own values
// (testdata/review_c01_dialog_test.mjs; a failure is a review finding).

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReviewC01ImportListCannotBeForged(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is not installed: the JavaScript checks of testdata/review_c01_dialog_test.mjs need it")
	}
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	url := "file:///" + strings.TrimPrefix(filepath.ToSlash(dir), "/") + "/"
	out, err := runNode(t, node, "review_c01_dialog_test.mjs", url)
	if err != nil || !strings.Contains(string(out), "review C01 dialog checks: ok") {
		t.Fatalf("review_c01_dialog_test.mjs: %v\n%s", err, out)
	}
}
