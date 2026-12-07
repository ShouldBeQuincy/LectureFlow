// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package state

import (
	"context"
	"errors"
	"testing"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

func TestPendingGlossaryCheckKeepsNewVersion(t *testing.T) {
	f := newFixture(t)
	course := f.course.ID
	if err := f.st.SetKV(f.ctx, model.KVPendingGlossaryPrefix+course, "1"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	check := func(ctx context.Context, id string, cause StaleCause) error {
		calls++
		if id != course || cause.Kind != StaleGlossary {
			t.Fatalf("check of %q: %+v", id, cause)
		}
		if calls == 1 {
			// Another merge commits after the read and before the clear.
			return f.st.SetKV(ctx, model.KVPendingGlossaryPrefix+id, "2")
		}
		return nil
	}
	for range 3 {
		if err := ResumeGlossaryChecks(f.ctx, f.st, check); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 {
		t.Fatalf("checks = %d, want one per committed version", calls)
	}
}

func TestPendingGlossaryCheckRetriesHashFailure(t *testing.T) {
	f := newFixture(t)
	l := f.lecture()
	f.allDone(l.ID)
	j := f.lj(l.ID, model.StageRepair)
	if err := f.st.SetJobInputHash(f.ctx, j.ID, "prior"); err != nil {
		t.Fatal(err)
	}
	if err := f.st.SetKV(f.ctx, model.KVPendingGlossaryPrefix+f.course.ID, "1"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	hashers := map[string]Hasher{j.Stage: HasherFunc(func(context.Context, string) (string, error) {
		calls++
		if calls == 1 {
			return "", errors.New("temporary hash failure")
		}
		return "current", nil
	})}
	check := func(ctx context.Context, id string, cause StaleCause) error {
		_, err := InvalidateCourseWith(ctx, f.st, hashers, id, cause)
		return err
	}
	if err := ResumeGlossaryChecks(f.ctx, f.st, check); err == nil {
		t.Fatal("incomplete check reported success")
	}
	for range 2 {
		if err := ResumeGlossaryChecks(f.ctx, f.st, check); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 || f.lj(l.ID, j.Stage).Status != model.StatusStale {
		t.Fatalf("repair after %d hash calls: %s", calls, f.lj(l.ID, j.Stage).Status)
	}
}

func TestPendingGlossaryWaitsForMissingHasher(t *testing.T) {
	f := newFixture(t)
	l := f.lecture()
	f.allDone(l.ID)
	j := f.lj(l.ID, model.StageRepair)
	if err := f.st.SetJobInputHash(f.ctx, j.ID, "old"); err != nil {
		t.Fatal(err)
	}
	key := model.KVPendingGlossaryPrefix + f.course.ID
	if err := f.st.SetKV(f.ctx, key, "7"); err != nil {
		t.Fatal(err)
	}
	hashers := map[string]Hasher{}
	check := func(ctx context.Context, id string, cause StaleCause) error {
		_, err := InvalidateCourseWith(ctx, f.st, hashers, id, cause)
		return err
	}
	if err := ResumeGlossaryChecks(f.ctx, f.st, check); err == nil {
		t.Fatal("missing hasher acknowledged the check")
	}
	if v, _, err := f.st.GetKV(f.ctx, key); err != nil || v != "7" || f.lj(l.ID, j.Stage).Status != model.StatusDone {
		t.Fatalf("before registration: version %q, err %v", v, err)
	}
	hashers[j.Stage] = HasherFunc(func(context.Context, string) (string, error) { return "new", nil })
	if err := ResumeGlossaryChecks(f.ctx, f.st, check); err != nil {
		t.Fatal(err)
	}
	if v, _, err := f.st.GetKV(f.ctx, key); err != nil || v != "" || f.lj(l.ID, j.Stage).Status != model.StatusStale {
		t.Fatalf("after registration: version %q, err %v", v, err)
	}
}

type rejectGlossaryMarker struct {
	db.Store
	err error
}

func (s rejectGlossaryMarker) SetKV(context.Context, string, string) error { return s.err }

func TestGlossaryVersionAndMarkerCommitTogether(t *testing.T) {
	f := newFixture(t)
	c := f.course
	fault := errors.New("marker write interrupted")
	for _, kind := range []string{StaleGlossary, StaleJanitor} {
		err := f.st.Tx(f.ctx, func(tx db.Store) error {
			_, err := BumpGlossaryForCheck(f.ctx, rejectGlossaryMarker{tx, fault}, c.ID, kind)
			return err
		})
		if !errors.Is(err, fault) {
			t.Fatal(err)
		}
		current, err := f.st.GetCourse(f.ctx, c.ID)
		if err != nil || current.GlossaryVersion != c.GlossaryVersion {
			t.Fatalf("marker failure committed version %d: %v", current.GlossaryVersion, err)
		}
	}
}
