// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package stages

import (
	"fmt"
	"testing"
	"time"

	"lectureflow/internal/ctxbuild"
	"lectureflow/internal/model"
)

func enabledRepairTerms(ens ...string) []model.Term {
	out := make([]model.Term, len(ens))
	for i, en := range ens {
		out[i] = model.Term{En: en, EnKey: ctxbuild.EnKey(en), Enabled: true}
	}
	return out
}

func TestRepairSentenceInitialCapitalOfNonASCIITerm(t *testing.T) {
	ascii := protectedRepairReason("entropy is is high", "Entropy is high", enabledRepairTerms("entropy"))
	other := protectedRepairReason("élan is is high", "Élan is high", enabledRepairTerms("élan"))
	if ascii != "" {
		t.Fatalf("control: the ASCII term is rejected: %s", ascii)
	}
	if protectedRepairReason("élan is high", "Élant is high", enabledRepairTerms("élan")) != "glossary" {
		t.Error("extended term passed as capitalization")
	}
	if other != "" {
		t.Errorf("the same patch for a term starting with a non-ASCII letter is rejected: %s", other)
	}
}

func TestRepairPlanningWithLargeGlossary(t *testing.T) {
	var ens []string
	for i := 0; i < 2000; i++ {
		ens = append(ens, fmt.Sprintf("term number %d", i))
	}
	terms := enabledRepairTerms(ens...)
	// A broken protected identifier must still be detected with this glossary.
	if reason := protectedRepairReason("use sha256 here", "use sha25 here", terms); reason != "identifier" {
		t.Fatalf("reason=%q", reason)
	}
	start := time.Now()
	for i := 0; i < 700; i++ {
		if reason := protectedRepairReason("so the x1 value of the block cipher is what we use sha256 for",
			"so the x1 value of the block cipher is what we use sha256 for, okay", terms); reason != "" {
			t.Fatalf("unexpected rejection: %s", reason)
		}
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("700 patches against 2000 terms took %v on the stage's goroutine", d)
	}
}
