// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package state

import (
	"sync/atomic"
	"testing"

	"lectureflow/internal/model"
)

func TestMaterialOriginsAfterRerun(t *testing.T) {
	f := newFixture(t)
	l, other := f.lecture(), f.lecture()
	m := f.boundMaterial("slides.pdf", &l.ID, nil)
	hashers := slidesHashers(f.st, new(atomic.Int64), nil)
	f.allDone(l.ID)
	f.recordHashes(hashers, l.ID)
	check := func() {
		t.Helper()
		_, err := InvalidateCourseWith(f.ctx, f.st, hashers, f.course.ID, StaleCause{Kind: StaleMaterials})
		if err != nil {
			t.Fatal(err)
		}
	}
	check()
	if err := f.st.SetMaterialLecture(f.ctx, m.ID, &other.ID); err != nil {
		t.Fatal(err)
	}
	check()
	old := f.lj(l.ID, model.StageSummary)
	if old.Status != model.StatusStale {
		t.Fatal(old.Status)
	}
	check() // Same material set: the still-current stale job keeps its origin.
	previous, ok, err := loadBaseline(f.ctx, f.st, f.course.ID)
	if err != nil || !ok {
		t.Fatalf("baseline missing: %v", err)
	}
	if refs := previous.Origins[old.ID]; len(refs) != 1 || refs[0].ID != m.ID {
		t.Fatalf("current stale job lost its recorded input: %v", refs)
	}
	if err := Rerun(f.ctx, f.st, f.dataDir, old.Scope, old.ScopeID, old.Stage); err != nil {
		t.Fatal(err)
	}
	check()
	if f.lj(l.ID, old.Stage).ID == old.ID {
		t.Fatal("rerun did not replace the job")
	}
	base, ok, err := loadBaseline(f.ctx, f.st, f.course.ID)
	if err != nil || !ok {
		t.Fatalf("baseline missing: %v", err)
	}
	if refs, found := base.Origins[old.ID]; found {
		t.Fatalf("superseded job still owns material history after baseline refresh: %v", refs)
	}
}
