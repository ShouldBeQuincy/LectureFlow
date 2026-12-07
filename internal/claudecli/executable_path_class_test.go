// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

import (
	"runtime"
	"testing"
)

func TestCLIExecutableTargetNameIsLocal(t *testing.T) {
	// checkExecutable is the name-only check shared by Run and probe. Supply
	// candidate target spellings in memory, without resolving or opening one.
	local := "/lf-fixture/offline-tools/claude"
	if runtime.GOOS == "windows" {
		local = "C:/lf-fixture/offline-tools/claude.exe"
	}
	for _, tc := range []struct {
		name, target string
		allow        bool
	}{
		{"local native file", local, true},
		{"relative name", "lf-fixture/claude.exe", false},
		{"file URI", "file:///lf-fixture/offline-tools/claude.exe", false},
		{"UNC name", "//fixture.invalid/share/claude.exe", false},
		{"device name", "//./fixture/claude.exe", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if allowed := checkExecutable(tc.target) == nil; allowed != tc.allow {
				t.Errorf("execution precheck accepted=%t, want %t", allowed, tc.allow)
			}
		})
	}
}
