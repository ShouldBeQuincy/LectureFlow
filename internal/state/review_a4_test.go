// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package state

// Independent review of A18: the refresh of material reasons rewrites only
// materials_changed reasons; a job stale for another cause (the glossary)
// keeps its reason and its status when the material set changes.

import (
	"sync/atomic"
	"testing"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

func TestReviewA18OtherReasonsAreNotRewritten(t *testing.T) {
	f := newFixture(t)
	var calls atomic.Int64
	hashers := slidesHashers(f.st, &calls, nil)
	l, other := f.lecture(), f.lecture()
	m := f.boundMaterial("slides.pdf", &l.ID, nil)
	f.allDone(l.ID)
	f.recordHashes(hashers, l.ID)
	run := func() []model.Job {
		t.Helper()
		c, err := InvalidateCourseWith(f.ctx, f.st, hashers, f.course.ID, StaleCause{Kind: StaleMaterials})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	run() // the baseline
	glossary := rGlossary(nil, 2)
	if err := Transition(f.ctx, f.st, model.ScopeLecture, l.ID, model.StageSummary, model.StatusDone, model.StatusStale,
		db.JobFinish{StaleReason: &glossary}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetMaterialLecture(f.ctx, m.ID, &other.ID); err != nil {
		t.Fatal(err)
	}
	run()
	if j := f.lj(l.ID, model.StageSummary); j.Status != model.StatusStale || reasonOf(j) != glossary {
		t.Errorf("summary after unbind: %s %s, want stale %s", j.Status, reasonOf(j), glossary)
	}
	if j := f.lj(l.ID, model.StageTranslate); j.Status != model.StatusStale || reasonOf(j) != rMaterials(nil, []string{"slides.pdf"}) {
		t.Errorf("translate after unbind: %s %s", j.Status, reasonOf(j))
	}
	if err := f.st.SetMaterialLecture(f.ctx, m.ID, &l.ID); err != nil {
		t.Fatal(err)
	}
	run()
	if j := f.lj(l.ID, model.StageSummary); j.Status != model.StatusStale || reasonOf(j) != glossary {
		t.Errorf("summary after rebind: %s %s, want stale %s", j.Status, reasonOf(j), glossary)
	}
	if j := f.lj(l.ID, model.StageRepair); j.Status != model.StatusDone || j.StaleReason != nil {
		t.Errorf("repair (not fed by the slides): %s %s", j.Status, reasonOf(j))
	}
}
