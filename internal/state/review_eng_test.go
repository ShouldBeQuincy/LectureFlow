// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package state

// Independent review of the engine-line patch (C-05): what the material
// baseline keeps and drops when one lecture is rerun while another one is
// still stale, and that the recorded sources stay bounded.

import (
	"sync/atomic"
	"testing"

	"lectureflow/internal/model"
)

func TestReviewEngMaterialOriginsOfOtherLectures(t *testing.T) {
	f := newFixture(t)
	a, b, other := f.lecture(), f.lecture(), f.lecture()
	ma := f.boundMaterial("a.pdf", &a.ID, nil)
	mb := f.boundMaterial("b.pdf", &b.ID, nil)
	hashers := slidesHashers(f.st, new(atomic.Int64), nil)
	for _, l := range []model.Lecture{a, b} {
		f.allDone(l.ID)
		f.recordHashes(hashers, l.ID)
	}
	check := func() {
		t.Helper()
		if _, err := InvalidateCourseWith(f.ctx, f.st, hashers, f.course.ID, StaleCause{Kind: StaleMaterials}); err != nil {
			t.Fatal(err)
		}
	}
	origins := func() map[string][]materialSeen {
		t.Helper()
		base, ok, err := loadBaseline(f.ctx, f.st, f.course.ID)
		if err != nil || !ok {
			t.Fatalf("baseline: ok=%v err=%v", ok, err)
		}
		return base.Origins
	}
	check()
	for _, m := range []model.Material{ma, mb} {
		if err := f.st.SetMaterialLecture(f.ctx, m.ID, &other.ID); err != nil {
			t.Fatal(err)
		}
	}
	check()
	aSummary, aTranslate := f.lj(a.ID, model.StageSummary), f.lj(a.ID, model.StageTranslate)
	bSummary, bTranslate := f.lj(b.ID, model.StageSummary), f.lj(b.ID, model.StageTranslate)
	for _, j := range []model.Job{aSummary, aTranslate, bSummary, bTranslate} {
		if j.Status != model.StatusStale {
			t.Fatalf("%s: %s", j.Stage, j.Status)
		}
	}
	if got := origins(); len(got) != 4 {
		t.Fatalf("origins after the rebinding: %v", got)
	}
	// A's translate is rerun: its summary is still the current, stale job.
	if err := Rerun(f.ctx, f.st, f.dataDir, model.ScopeLecture, a.ID, model.StageTranslate); err != nil {
		t.Fatal(err)
	}
	check()
	got := origins()
	if _, found := got[aTranslate.ID]; found {
		t.Errorf("replaced translate job of A still has a source: %v", got[aTranslate.ID])
	}
	for name, j := range map[string]model.Job{"summary of A": aSummary, "summary of B": bSummary, "translate of B": bTranslate} {
		if refs := got[j.ID]; len(refs) != 1 {
			t.Errorf("%s lost its source: %v", name, refs)
		}
	}
	// A later change of B's and A's set is explained from the recorded source.
	f.boundMaterial("extra.pdf", &b.ID, nil)
	f.boundMaterial("more.pdf", &a.ID, nil)
	check()
	for _, stage := range []string{model.StageSummary, model.StageTranslate} {
		if got, want := reasonOf(f.lj(b.ID, stage)), rMaterials([]string{"extra.pdf"}, []string{"b.pdf"}); got != want {
			t.Errorf("%s of B: %s, want %s", stage, got, want)
		}
	}
	if got, want := reasonOf(f.lj(a.ID, model.StageSummary)), rMaterials([]string{"more.pdf"}, []string{"a.pdf"}); got != want {
		t.Errorf("summary of A: %s, want %s", got, want)
	}
	// Everything rerun and finished: nothing is left to explain.
	f.redo(hashers, a, b)
	check()
	if got := origins(); len(got) != 0 {
		t.Errorf("origins after every stale job was replaced: %v", got)
	}
}

// Rebinding and rerunning again and again keeps the baseline's sources at
// the jobs that are stale now.
func TestReviewEngMaterialOriginsStayBounded(t *testing.T) {
	f := newFixture(t)
	l, other := f.lecture(), f.lecture()
	m := f.boundMaterial("slides.pdf", &l.ID, nil)
	hashers := slidesHashers(f.st, new(atomic.Int64), nil)
	f.allDone(l.ID)
	f.recordHashes(hashers, l.ID)
	check := func() {
		t.Helper()
		if _, err := InvalidateCourseWith(f.ctx, f.st, hashers, f.course.ID, StaleCause{Kind: StaleMaterials}); err != nil {
			t.Fatal(err)
		}
	}
	check()
	targets := []*string{&other.ID, &l.ID}
	for i := range 6 {
		if err := f.st.SetMaterialLecture(f.ctx, m.ID, targets[i%2]); err != nil {
			t.Fatal(err)
		}
		check()
		base, ok, err := loadBaseline(f.ctx, f.st, f.course.ID)
		if err != nil || !ok {
			t.Fatalf("baseline: ok=%v err=%v", ok, err)
		}
		if len(base.Origins) != 2 { // summary and translate of l
			t.Fatalf("round %d: %d sources recorded: %v", i, len(base.Origins), base.Origins)
		}
		f.redo(hashers, l)
		check()
		if base, _, _ := loadBaseline(f.ctx, f.st, f.course.ID); len(base.Origins) != 0 {
			t.Fatalf("round %d after the rerun: %v", i, base.Origins)
		}
	}
}
