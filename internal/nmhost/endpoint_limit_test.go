// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package nmhost

import (
	"path/filepath"
	"strings"
	"testing"
)

// A10 review: a Darwin sun_path holds 103 path bytes plus its NUL, so the
// default path is kept at exactly 103 bytes and replaced from 104 on.
func TestDarwinSocketPathLimitBoundary(t *testing.T) {
	const home = "/Users/"
	suffix := len(filepath.Join("x", "LectureFlow", "run", "nm.sock")) - len("x")
	for _, tc := range []struct {
		total    int
		fallback bool
	}{{103, false}, {104, true}} {
		dir := home + strings.Repeat("u", tc.total-suffix-len(home))
		def := filepath.Join(dir, "LectureFlow", "run", "nm.sock")
		if len(def) != tc.total {
			t.Fatalf("test setup: %d bytes, want %d", len(def), tc.total)
		}
		got := unixEndpointFor(dir, 7, true)
		if tc.fallback && got != filepath.Join("/tmp", "lectureflow-nm-7", "nm.sock") {
			t.Errorf("%d bytes: %q, want the /tmp fallback", tc.total, got)
		}
		if !tc.fallback && got != def {
			t.Errorf("%d bytes: %q, want the default %q", tc.total, got, def)
		}
	}
}
