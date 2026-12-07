// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"io/fs"
	"net/http"
	"testing"
	"testing/fstest"
	"time"
)

func TestCLIPickedTargetMustResolveLocally(t *testing.T) {
	logCapture(t)
	picked := abs("lf-fixture", "picked", "claude.exe")
	local := abs("lf-fixture", "version", "claude.exe")
	for _, tc := range []struct {
		name, target string
		allow        bool
	}{
		{"local", local, true}, {"UNC", "//fixture.invalid/share/claude.exe", false},
		{"device", "//./fixture/claude.exe", false}, {"extended", `\\?\C:\fixture\claude.exe`, false},
		{"relative", "fixture/claude.exe", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			resolves, stats := 0, 0
			s := &Server{desktop: &DesktopOptions{Token: testToken}, grants: testGrants(&now),
				evalSymlinks: func(string) (string, error) { resolves++; return tc.target, nil },
				statSource: func(p string) (fs.FileInfo, error) {
					stats++
					if tc.allow && p != local {
						t.Error("wrong local target inspected")
					}
					return fs.Stat(fstest.MapFS{"chosen": {Mode: 0o755}}, "chosen")
				},
			}
			registerCLIPick(t, s, picked)
			err := s.claudeCLIPathCheck(t.Context(), picked)
			if resolves != 1 {
				t.Error("the pick was not resolved exactly once")
			}
			if tc.allow {
				if err != nil || stats != 1 {
					t.Error("the local target was not accepted and checked once")
				}
			} else {
				checkCLIValidationError(t, err, http.StatusBadRequest, CodeClaudeCLIPathInvalid)
				if stats != 0 {
					t.Error("non-local target reached file inspection")
				}
			}
		})
	}
}
