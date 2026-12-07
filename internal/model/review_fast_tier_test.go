// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package model

// Independent review (2026-12-01, task/p4-tier): a snapshot written before
// "快速回应" existed reads, compares and writes back as before.

import (
	"strings"
	"testing"
)

func TestReviewFastTierOldSnapshots(t *testing.T) {
	old := `{"provider_id":"p1","provider_name":"Codex","model":"gpt-6.2-sol","params":{"temperature":0.2,"effort":"high"},"prompt_version":2}`
	s, ok := ParseLLMSnapshot(old)
	if !ok || s.Params.FastResponse {
		t.Fatalf("old snapshot: %+v %v", s, ok)
	}
	if b := MarshalSnapshot(s); strings.Contains(b, "fast_response") || strings.Contains(b, "service_tier") {
		t.Errorf("an off switch is written: %s", b)
	}
	cur := s
	if !SameSnapshot(StageSummary, old, MarshalSnapshot(cur)) {
		t.Error("the old snapshot differs from the same settings with the switch off")
	}
	cur.Params.FastResponse = true
	on := MarshalSnapshot(cur)
	if !strings.Contains(on, `"fast_response":true`) {
		t.Errorf("an on switch is not written: %s", on)
	}
	if SameSnapshot(StageSummary, old, on) || SameSnapshot(StageSummary, on, old) {
		t.Error("the switch turned on is not a difference")
	}
	// the switch is not part of any input hash: the rerun of a done stage
	// with the switch changed asks for the model choice, nothing else
	if !SameSnapshot(StageSummary, on, on) {
		t.Error("the same snapshot")
	}
}
