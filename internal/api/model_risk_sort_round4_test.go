// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"testing"

	"lectureflow/internal/model"
)

func TestCatalogIDsSortRiskLast(t *testing.T) {
	cat := []model.CatalogModel{
		{ID: "z-mythos"}, {ID: "a-daybreak"},
		{ID: "b-ordinary"}, {ID: "a-special", ModelSpecialty: "cyber"},
		{ID: "a-ordinary"}, {ID: "b-ordinary"},
	}
	got := catalogIDs(cat)
	want := []string{"a-ordinary", "b-ordinary", "a-daybreak", "a-special", "z-mythos"}
	if len(got) != len(want) {
		t.Fatalf("catalog IDs %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("catalog IDs %v, want %v", got, want)
		}
	}
}
