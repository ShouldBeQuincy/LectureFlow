// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package stages

import (
	"os"
	"path/filepath"
	"testing"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/state"
)

func TestRecoverExportChecksLectureCourse(t *testing.T) {
	e := newEnv(t)
	l, own := e.mediaLecture("export")
	e.markDone(model.ScopeLecture, l.ID, model.StageExport)
	other := model.Course{ID: db.NewID(), Name: "Other"}
	e.must(e.st.CreateCourse(e.ctx, other))
	foreign := model.LectureDir(e.cfg.DataDir, other.ID, l.ID)
	for _, dir := range []string{own, foreign} {
		dir = filepath.Join(dir, model.ExportDirName)
		e.must(os.MkdirAll(dir, 0755))
		e.must(os.WriteFile(filepath.Join(dir, "old.md.old.tmp"), []byte("previous"), 0600))
	}
	for range 2 {
		e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
		dir := filepath.Join(foreign, model.ExportDirName)
		if names := r3Names(t, dir); len(names) != 1 || names[0] != "old.md" {
			t.Fatalf("other course's export: %v, want restored old.md", names)
		}
		data, err := os.ReadFile(filepath.Join(dir, "old.md"))
		e.must(err)
		if string(data) != "previous" {
			t.Fatalf("restored content %q", data)
		}
		if names := r3Names(t, filepath.Join(own, model.ExportDirName)); len(names) != 0 {
			t.Fatalf("completed export's backups: %v", names)
		}
		if j := e.job(model.ScopeLecture, l.ID, model.StageExport); j.Status != model.StatusDone {
			t.Fatalf("own export: %s", j.Status)
		}
	}
}

func TestStreamRecoveryRequiresDeletionPolicyAndSuccessfulRecord(t *testing.T) {
	for _, tc := range []struct {
		name   string
		keep   bool
		status string
	}{
		{"keep audio only", true, StreamAudioOnly},
		{"failed record", false, StreamFailed},
		{"absent record", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.cfg.Storage.KeepOriginalMedia = boolp(tc.keep)
			l, dir := e.mediaLecture("stream")
			d := e.deps(nil)
			e.markDone(model.ScopeLecture, l.ID, model.StagePrep)
			if tc.status != "" {
				e.must(d.setStreamState(e.ctx, l.ID, model.StreamState{Status: tc.status}))
			}
			if _, ok, err := StreamStateOf(e.ctx, e.st, l.ID); err != nil || ok != (tc.status != "") {
				t.Fatalf("initial record exists=%v, error=%v", ok, err)
			}
			e.must(os.Remove(filepath.Join(dir, "m.mp4")))
			e.must(os.WriteFile(filepath.Join(dir, model.StreamFile), []byte("leftover"), 0600))
			err := (&streamStage{d: d}).Run(e.ctx, l.ID, func(float64) {})
			if !sched.IsPermanent(err) || codeOf(err) != MediaOriginalMissing || e.streamState(l.ID).Status != StreamFailed {
				t.Fatalf("missing source: %v, record=%+v", err, e.streamState(l.ID))
			}
		})
	}
}
