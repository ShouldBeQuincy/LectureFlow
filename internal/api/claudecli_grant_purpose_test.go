// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
	"time"

	"lectureflow/internal/settings"
)

func checkCLIValidationError(t *testing.T, err error, status int, code string) {
	t.Helper()
	var he *httpError
	if !errors.As(err, &he) {
		t.Errorf("validation returned %T, want %d %s", err, status, code)
	} else if he.status != status || he.info.Code != code {
		t.Errorf("validation returned %d %s, want %d %s", he.status, he.info.Code, status, code)
	}
}

func TestCLIPathGrantPurposeAndDeadline(t *testing.T) {
	logCapture(t)
	path := abs("lf-fixture", "offline-tools", "claude.exe")
	for _, tc := range []struct {
		name, grant string
		age         time.Duration
		execution   bool
		wantCode    string
		wantChecks  int // both resolution and regular-file inspection on a successful read
	}{
		{"ordinary read just before expiry", "file", pathGrantTTL - time.Nanosecond, false, "", 1},
		{"ordinary read at expiry", "file", pathGrantTTL, false, "upload.path_not_allowed", 0},
		{"ordinary read with folder permission", "folder", 0, false, "upload.path_not_allowed", 0},
		{"execution with current read permission", "file", 0, true, CodeClaudeCLIPathNotGranted, 0},
		{"execution with expired read permission", "file", pathGrantTTL, true, CodeClaudeCLIPathNotGranted, 0},
		{"execution with folder permission", "folder", 0, true, CodeClaudeCLIPathNotGranted, 0},
		{"execution without permission", "", 0, true, CodeClaudeCLIPathNotGranted, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			g := testGrants(&now)
			switch tc.grant {
			case "file":
				g.add([]string{path})
			case "folder":
				g.addFolders([]string{path})
			}
			now = now.Add(tc.age)
			var resolves, stats int
			s := &Server{desktop: &DesktopOptions{}, grants: g}
			s.evalSymlinks = func(p string) (string, error) {
				resolves++
				if tc.execution {
					// Stop at the first file check even if a purpose check regresses.
					return "", fs.ErrNotExist
				}
				return p, nil
			}
			s.statSource = func(string) (fs.FileInfo, error) {
				stats++
				return fs.Stat(fstest.MapFS{"chosen": {Mode: 0o444}}, "chosen")
			}
			var err error
			if tc.execution {
				err = s.claudeCLIPathCheck(t.Context(), path)
			} else {
				_, _, err = s.checkSourcePath(t.Context(), path)
			}
			if tc.wantCode != "" {
				checkCLIValidationError(t, err, http.StatusForbidden, tc.wantCode)
			} else if err != nil {
				t.Error("ordinary read permission did not authorize the in-memory file check")
			}
			if resolves != tc.wantChecks || stats != tc.wantChecks {
				t.Errorf("file checks: resolve=%d, stat=%d; want %d each", resolves, stats, tc.wantChecks)
			}
			if tc.execution && tc.grant == "file" && tc.age < pathGrantTTL && !s.useGrant(t.Context(), path) {
				t.Error("the execution check consumed the ordinary read permission")
			}
		})
	}
}

// Register through the real handler with a recorder: no server, connection,
// file, or program is involved. The production lookup and stat hooks below
// are exercised entirely in memory.
func registerCLIPick(t *testing.T, s *Server, path string) {
	t.Helper()
	b, err := json.Marshal(map[string]any{"paths": []string{path}, "kind": "executable"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/app/path-grants", bytes.NewReader(b))
	r.Header.Set(PathGrantHeader, pathGrantSecret(testToken))
	w := httptest.NewRecorder()
	s.postPathGrants(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("register executable pick: status %d", w.Code)
	}
}

func TestCLIExecutablePickIsSingleUseAndFixed(t *testing.T) {
	logCapture(t)
	now := time.Unix(1000, 0)
	path := abs("lf-fixture", "picked", "claude.exe")
	resolves, stats := 0, 0
	s := &Server{desktop: &DesktopOptions{Token: testToken}, grants: testGrants(&now),
		evalSymlinks: func(p string) (string, error) { resolves++; return p, nil },
		statSource: func(string) (fs.FileInfo, error) {
			stats++
			return fs.Stat(fstest.MapFS{"chosen": {Mode: 0o755}}, "chosen")
		},
	}
	registerCLIPick(t, s, path)
	_, _, err := s.checkSourcePath(t.Context(), path)
	checkCLIValidationError(t, err, http.StatusForbidden, "upload.path_not_allowed")
	if resolves != 0 || stats != 0 {
		t.Fatal("a read inspected the executable pick")
	}
	now = now.Add(10*time.Minute - time.Nanosecond)
	if err := s.claudeCLIPathCheck(t.Context(), path); err != nil {
		t.Fatal("an unexpired executable pick was not accepted")
	}
	refused := func() {
		t.Helper()
		checkCLIValidationError(t, s.claudeCLIPathCheck(t.Context(), path), http.StatusForbidden, CodeClaudeCLIPathNotGranted)
	}
	refused()
	registerCLIPick(t, s, path)
	now = now.Add(5 * time.Minute)
	s.grants.renew() // a successful upload must not extend the executable pick
	now = now.Add(5 * time.Minute)
	refused()
	if resolves != 1 || stats != 1 {
		t.Errorf("one valid pick: resolve=%d stat=%d, want 1 each", resolves, stats)
	}
	// Two independent picks have their own deadlines, even if for one name.
	registerCLIPick(t, s, path)
	now = now.Add(time.Minute)
	registerCLIPick(t, s, path)
	now = now.Add(9 * time.Minute)
	if err := s.claudeCLIPathCheck(t.Context(), path); err != nil {
		t.Fatal("the newer pick was not accepted")
	}
	refused()
	if resolves != 2 || stats != 2 {
		t.Errorf("expired duplicate reached inspection: resolve=%d stat=%d", resolves, stats)
	}
}

func TestCLIPathClassificationsBeforeInspection(t *testing.T) {
	logCapture(t)
	for _, tc := range []struct {
		name, spelling string
		local          bool
	}{
		{"local native file", abs("lf-fixture", "offline-tools", "claude.exe"), true},
		{"relative", "lf-fixture/claude.exe", false},
		{"UNC", "//fixture.invalid/share/claude.exe", false},
		{"device", "//./fixture/claude.exe", false},
		{"file URI", "file:///lf-fixture/offline-tools/claude.exe", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// This classifier sees just a name. Calling it on a hypothetical
			// resolved target says nothing about which name a caller supplies.
			if (settings.ClaudeCLIPathError(tc.spelling) == nil) != tc.local {
				t.Error("unexpected local-target classification")
			}
			checks := 0
			s := &Server{desktop: &DesktopOptions{}, evalSymlinks: func(string) (string, error) {
				checks++
				return "", fs.ErrNotExist
			}}
			err := s.claudeCLIPathCheck(t.Context(), tc.spelling)
			if tc.local {
				checkCLIValidationError(t, err, http.StatusForbidden, CodeClaudeCLIPathNotGranted)
			} else {
				checkCLIValidationError(t, err, http.StatusBadRequest, CodeClaudeCLIPathInvalid)
			}
			if checks != 0 {
				t.Errorf("the ungranted path incurred %d file checks", checks)
			}
		})
	}
}
