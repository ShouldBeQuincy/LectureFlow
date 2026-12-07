// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// C214: while Colab asks for a reCAPTCHA the reason is seen without a hover
// — the workbench's Colab warning and the resource panel's Colab card (with
// "打开 Colab", opened only by the user's click), the collapsed panel's Colab
// cell, a lecture's status line (in a waiting reason's colour, also when it
// changes in place), the lecture page not calling the lecture "processed in
// the background" — and heard once when it appears. The device card's
// waiting_for decides when an entry has it; otherwise the lecture does
// (testdata/colab_captcha_test.mjs on a DOM stand-in).
func TestColabCaptchaSurfaces(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed: the JavaScript checks of testdata/colab_captcha_test.mjs need it")
	}
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	url := "file:///" + strings.TrimPrefix(filepath.ToSlash(dir), "/") + "/"
	out, err := runNode(t, node, "colab_captcha_test.mjs", url)
	if err != nil || !strings.Contains(string(out), "colab captcha checks: ok") {
		t.Fatalf("colab_captcha_test.mjs: %v\n%s", err, out)
	}
}
