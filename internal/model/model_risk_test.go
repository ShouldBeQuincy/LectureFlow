// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package model

import "testing"

func TestModelRiskAndOrdinarySelection(t *testing.T) {
	for _, tc := range []struct{ id, specialty, want string }{
		{"gpt-DAYBREAK-blue", "", "daybreak"}, {"ordinary-id", "CYBER", "daybreak"},
		{"claude-MYTHOS-5-2", "", "mythos"}, {"mythos", "", "mythos"},
		{"gpt-6-luna", "", ""}, {"claude-opus-5-5", "", ""},
		{"someday", "", ""}, {"mythology", "", ""},
	} {
		if got := ModelRisk(tc.id, tc.specialty); got != tc.want {
			t.Errorf("%q %q: %q, want %q", tc.id, tc.specialty, got, tc.want)
		}
	}
	cat := []CatalogModel{{ID: "special", ModelSpecialty: "cyber"}}
	ids := []string{"special", "MYTHOS", "gpt-6-luna", "DAYBREAK", "claude-opus-5-5"}
	if got := FirstOrdinaryCatalogModel(ids, cat); got != "gpt-6-luna" {
		t.Fatal(got)
	}
	SortRiskModels(ids, cat)
	if ids[0] != "gpt-6-luna" || ids[1] != "claude-opus-5-5" || ids[2] != "special" {
		t.Fatal(ids)
	}
	if got := FirstOrdinaryCatalogModel([]string{"special", "mythos"}, cat); got != "" {
		t.Fatal(got)
	}
}
