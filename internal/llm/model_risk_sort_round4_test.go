// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import "testing"

func TestProbeSortedUniqueRiskLast(t *testing.T) {
	got := sortedUnique([]string{"z-mythos", "a-daybreak", "b-ordinary", "a-ordinary", "b-ordinary"}, map[string]bool{})
	want := []string{"a-ordinary", "b-ordinary", "a-daybreak", "z-mythos"}
	if len(got) != len(want) {
		t.Fatalf("sorted models %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sorted models %v, want %v", got, want)
		}
	}
}
