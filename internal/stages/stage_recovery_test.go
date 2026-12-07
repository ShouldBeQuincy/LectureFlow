// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package stages

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/state"
)

// Stop between a successful Run and the scheduler's running -> done CAS.
func TestPrepRecoveryAfterRemovingSource(t *testing.T) {
	e := newEnv(t)
	e.cfg.Storage.KeepOriginalMedia = boolp(false)
	l, dir := e.mediaLecture("audio only")
	j := e.job(model.ScopeLecture, l.ID, model.StagePrep)
	e.drive(j.ID, j.Status, model.StatusQueued, model.StatusRunning)
	stage := &prepStage{d: e.deps(nil), media: wavMedia{&fakeMedia{probe: probeM4A}, 3, t}}
	ctx := sched.WithJob(e.ctx, e.job(model.ScopeLecture, l.ID, model.StagePrep))
	e.must(stage.Run(ctx, l.ID, func(float64) {}))
	if _, err := os.Stat(filepath.Join(dir, "m.mp4")); !os.IsNotExist(err) {
		t.Fatalf("source still present or stat failed: %v", err)
	}
	_, err := os.Stat(filepath.Join(dir, model.AudioFile))
	e.must(err)
	e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
	if e.job(model.ScopeLecture, l.ID, model.StagePrep).Status == model.StatusDone {
		return
	}
	r := e.run(stage, l.ID)
	if r.job.Status != model.StatusDone {
		t.Fatalf("prep after recovery: %s (%v), audio.wav already exists", r.job.Status, r.err)
	}
}

// Build the exact on-disk state after the first rename of replaceFiles,
// before the second rename. No error return or rollback runs on process death.
func TestExportRecoveryBetweenRenames(t *testing.T) {
	e := newEnv(t)
	l, lectureDir := e.mediaLecture("existing export")
	dir := filepath.Join(lectureDir, model.ExportDirName)
	e.must(os.MkdirAll(dir, 0755))
	final := filepath.Join(dir, "lecture.en.txt")
	e.must(os.WriteFile(final, []byte("old"), 0600))
	tmp, err := tmpFor(final)
	e.must(err)
	e.must(os.WriteFile(tmp, []byte("new"), 0600))
	j := e.job(model.ScopeLecture, l.ID, model.StageExport)
	e.drive(j.ID, j.Status, model.StatusQueued, model.StatusRunning)
	for range model.MaxAutoRetries {
		ok, err := state.FailJob(e.ctx, e.st, j.ID, "test interruption", true)
		e.must(err)
		if !ok {
			t.Fatal("expected test setup to queue retry")
		}
		e.drive(j.ID, model.StatusQueued, model.StatusRunning)
	}
	backup, err := tmpFor(final + ".old")
	e.must(err)
	e.must(os.Rename(final, backup))
	e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
	b, err := os.ReadFile(final)
	if err != nil || string(b) != "old" {
		entries, listErr := os.ReadDir(dir)
		t.Fatalf("published export unavailable after recovery: entries=%v listErr=%v readErr=%v", entries, listErr, err)
	}
}

// A transient failure in the post-commit check must be recoverable even
// when replaying the same merge no longer changes any term.
func TestRecoverMissedGlossaryInvalidation(t *testing.T) {
	e, l, hashers := doneLecture(t)
	d := e.deps(nil)
	found := []FoundTerm{{En: "MESI"}}
	checks := 0
	d.Invalidate = func(ctx context.Context, course string, cause state.StaleCause) error {
		checks++
		if checks == 1 {
			return errors.New("injected transient invalidation failure")
		}
		_, err := state.InvalidateCourseWith(ctx, e.st, hashers, course, cause)
		return err
	}
	_, err := MergeTerms(e.ctx, d, e.course.ID, found, model.SourceMaterial)
	e.must(err)
	if checks != 1 {
		t.Fatalf("initial checks = %d, want 1", checks)
	}
	e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
	scheduler, err := sched.New(sched.Options{Store: e.st, Config: e.cfg, DataDir: e.cfg.DataDir, Stages: ByName(d)})
	e.must(err)
	resume := scheduler.PauseDispatch()
	defer resume()
	e.must(scheduler.Start(e.ctx))
	defer scheduler.Stop()
	if got := e.job(model.ScopeLecture, l.ID, model.StageRepair).Status; got != model.StatusStale {
		t.Fatalf("startup check left repair %s", got)
	}
	_, err = MergeTerms(e.ctx, d, e.course.ID, found, model.SourceMaterial)
	e.must(err)
	j := e.job(model.ScopeLecture, l.ID, model.StageRepair)
	h, err := hashers[j.Stage].InputHash(e.ctx, l.ID)
	e.must(err)
	if j.InputHash == nil || h == *j.InputHash {
		t.Fatal("fixture did not change repair inputs")
	}
	if j.Status != model.StatusStale {
		t.Fatalf("repair=%s after recovery and replay, recorded and current hashes differ, invalidation calls=%d", j.Status, checks)
	}
	if checks != 1 || e.job(model.ScopeLecture, l.ID, model.StageASR).Status != model.StatusDone {
		t.Fatalf("unchanged merge or ASR affected after recovery: checks=%d", checks)
	}
}

func TestRecoverCompletedExport(t *testing.T) {
	for _, missing := range []bool{false, true} {
		name := "all published"
		if missing {
			name = "partially published"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			l, lectureDir := e.mediaLecture("export")
			dir := filepath.Join(lectureDir, model.ExportDirName)
			e.must(os.MkdirAll(dir, 0755))
			e.markDone(model.ScopeLecture, l.ID, model.StageExport)
			a, b := filepath.Join(dir, "lecture.en.txt"), filepath.Join(dir, "lecture.zh.txt")
			e.must(os.WriteFile(a, []byte("new en"), 0600))
			e.must(os.WriteFile(a+".old.tmp", []byte("old en"), 0600))
			e.must(os.WriteFile(b+".old.1.tmp", []byte("old zh"), 0600))
			wantB := ""
			if !missing {
				wantB = "new zh"
				e.must(os.WriteFile(b, []byte(wantB), 0600))
			}
			for range 2 {
				e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
				for path, wantData := range map[string]string{a: "new en", b: wantB} {
					data, err := os.ReadFile(path)
					if wantData == "" {
						if !os.IsNotExist(err) {
							t.Fatalf("obsolete %s was restored: %q, %v", path, data, err)
						}
						continue
					}
					e.must(err)
					if string(data) != wantData {
						t.Fatalf("%s = %q, want %q", path, data, wantData)
					}
				}
				if got := e.job(model.ScopeLecture, l.ID, model.StageExport).Status; got != model.StatusDone {
					t.Fatalf("export = %s, want done", got)
				}
				entries, err := os.ReadDir(dir)
				e.must(err)
				wantFiles := 2
				if missing {
					wantFiles = 1
				}
				if len(entries) != wantFiles {
					t.Fatalf("unexpected files: %v", entries)
				}
			}
		})
	}
}

func TestPrepRecoveryRequiresPublishedAudio(t *testing.T) {
	e := newEnv(t)
	e.cfg.Storage.KeepOriginalMedia = boolp(false)
	l, dir := e.mediaLecture("missing original")
	e.must(os.Remove(filepath.Join(dir, "m.mp4")))
	e.must(os.WriteFile(filepath.Join(dir, model.AudioFile+".tmp"), []byte("unfinished"), 0600))
	r := e.run(&prepStage{d: e.deps(nil)}, l.ID)
	if !sched.IsPermanent(r.err) || codeOf(r.err) != CodePrepMediaMissing || r.job.Status != model.StatusFailed {
		t.Fatalf("missing input and unpublished audio: status=%s err=%v", r.job.Status, r.err)
	}
}

func TestPrepRecoveryRejectsTruncatedPublishedWAV(t *testing.T) {
	e := newEnv(t)
	e.cfg.Storage.KeepOriginalMedia = boolp(false)
	l, dir := e.mediaLecture("incomplete audio")
	e.must(os.Remove(filepath.Join(dir, "m.mp4")))
	path := filepath.Join(dir, model.AudioFile)
	writeWAV(t, path, 2)
	fi, err := os.Stat(path)
	e.must(err)
	e.must(os.Truncate(path, fi.Size()-32000))
	r := e.run(&prepStage{d: e.deps(nil)}, l.ID)
	if !sched.IsPermanent(r.err) || codeOf(r.err) != CodePrepMediaMissing {
		t.Fatalf("incomplete audio accepted: status=%s err=%v", r.job.Status, r.err)
	}
}

func TestExportRecoveryKeepsBlockedBackup(t *testing.T) {
	e := newEnv(t)
	_, lectureDir := e.mediaLecture("blocked export")
	final := filepath.Join(lectureDir, model.ExportDirName, "lecture.en.txt")
	// An unusable destination is not a published regular file.
	e.must(os.MkdirAll(final, 0755))
	backup := final + ".old.tmp"
	e.must(os.WriteFile(backup, []byte("previous"), 0600))
	e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
	data, err := os.ReadFile(backup)
	e.must(err)
	if string(data) != "previous" {
		t.Fatalf("blocked backup = %q", data)
	}
	e.must(os.Remove(final))
	e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
	data, err = os.ReadFile(final)
	e.must(err)
	if string(data) != "previous" {
		t.Fatalf("restored export = %q", data)
	}
}

func TestRecoverPrepAudioPropagatesCancelledRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), model.AudioFile)
	writeWAV(t, path, 2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ok, err := recoverPrepAudio(ctx, "lecture", path)
	if ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled sample read: accepted=%v err=%v", ok, err)
	}
}
