// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

import (
	"io/fs"
	"path/filepath"
	"runtime"
	"testing"
	"testing/fstest"
)

func fixtureToolsDir() string {
	if runtime.GOOS == "windows" {
		return `C:\lf-fixture\tools`
	}
	return "/lf-fixture/tools"
}

func TestLocateLocalNameBeforeInspection(t *testing.T) {
	local := filepath.Join(fixtureToolsDir(), exeName())
	for _, tc := range []struct {
		name, input string
		allow       bool
	}{
		{"local", local, true}, {"relative", "fixture/claude.exe", false},
		{"URI", "file:///fixture/claude.exe", false}, {"UNC", "//fixture.invalid/share/claude.exe", false},
		{"device", `\\.\fixture\claude.exe`, false}, {"extended", `\\?\C:\fixture\claude.exe`, false},
		{"NT device", `\??\C:\fixture\claude.exe`, false}, {"NUL", local + "\x00", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if localCLIName(tc.input) != tc.allow {
				t.Error("wrong local name classification")
			}
			if tc.allow {
				return
			}
			checks := 0
			l := executableLocator{
				resolve: func(string) (string, error) { checks++; return "", fs.ErrNotExist },
				stat:    func(string) (fs.FileInfo, error) { checks++; return nil, fs.ErrNotExist },
			}
			if _, err := l.candidate(tc.input); err == nil || checks != 0 {
				t.Error("invalid name reached inspection")
			}
			// Neither PATH nor the native install fallback may inspect it as a directory.
			if _, err := l.search([]string{tc.input}, tc.input); err == nil || checks != 0 {
				t.Error("invalid directory reached discovery")
			}
		})
	}
}

func TestLocateResolvedTargetBeforeDispatch(t *testing.T) {
	root := fixtureToolsDir()
	for _, route := range []string{"override", "PATH", "native"} {
		dir := root
		if route == "native" {
			dir = filepath.Join(root, ".local", "bin")
		}
		candidate := filepath.Join(dir, exeName())
		local := filepath.Join(root, "versions", exeName())
		for _, tc := range []struct {
			name, target string
			allow        bool
		}{
			{"local", local, true}, {"UNC", "//fixture.invalid/share/claude.exe", false},
			{"device", `\\.\fixture\claude.exe`, false}, {"relative", "fixture/claude.exe", false},
		} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				resolves, candidateStats, dispatches := 0, 0, 0
				l := executableLocator{
					resolve: func(p string) (string, error) {
						if p != candidate {
							return "", fs.ErrNotExist
						} // other (shim) candidates
						resolves++
						return tc.target, nil
					},
					stat: func(p string) (fs.FileInfo, error) {
						if p != candidate && p != tc.target {
							return nil, fs.ErrNotExist
						}
						candidateStats++
						return fs.Stat(fstest.MapFS{"native": {Mode: 0o755}}, "native")
					},
				}
				var got string
				var err error
				switch route {
				case "override":
					got, err = l.candidate(candidate)
				case "PATH":
					got, err = l.search([]string{root}, "")
				case "native":
					got, err = l.search(nil, root)
				}
				// This counter is the entire downstream: never start a process or send anything.
				if err == nil {
					dispatches++
				}
				if resolves != 1 {
					t.Errorf("candidate resolutions=%d, want 1", resolves)
				}
				if tc.allow {
					if got != local || dispatches != 1 || candidateStats != 1 {
						t.Error("resolved local executable was not dispatched exactly once")
					}
				} else if got != "" || dispatches != 0 || candidateStats != 0 {
					t.Error("non-local target reached inspection or dispatch")
				}
			})
		}
	}
}
