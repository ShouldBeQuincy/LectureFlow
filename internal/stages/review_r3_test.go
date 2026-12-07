// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package stages

// Independent review, rounds 2 and 3 of the engine line: the export
// recovery's rule for completed publishes, the stream task's recovery, and
// the owed glossary checks of every writer of the glossary version.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/glossary"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/state"
)

func r3Names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

// CL-C2 meets the export recovery: the export published its files (the
// lecture has a new name), a backup of an old name could not be removed,
// and the final status write was lost, so the job is still running when
// the application stops. The next start treats it as interrupted: the old
// name comes back for a moment, the requeued export removes it again, and
// export/ ends with exactly the new files.
func TestReviewEngR3ExportPublishedButStatusLost(t *testing.T) {
	e := newEnv(t)
	d := e.deps(nil)
	l := e.lecture("Stream Ciphers", "a.mp4")
	e.insertSentences(l.ID, []model.Sentence{{LectureID: l.ID, Idx: 0, StartMS: 0, EndMS: 1000, ASRText: "Hi.", RepairedText: "Hi.", ZhStatus: model.ZhNone}})
	dir := filepath.Join(model.LectureDir(e.cfg.DataDir, l.CourseID, l.ID), model.ExportDirName)
	export := func() { e.must((&exportStage{d: d}).Run(e.ctx, l.ID, func(float64) {})) }
	export()
	first := r3Names(t, dir)
	oldContent, err := os.ReadFile(filepath.Join(dir, first[0]))
	e.must(err)
	// The lecture gets its number: every export file has a new name.
	termStart, rec := "2026-09-28", "2026-10-06T09:00"
	e.must(e.st.SetCourseCalendar(e.ctx, e.course.ID, &termStart, nil))
	e.must(e.st.SetLectureRecordedAt(e.ctx, l.ID, &rec, model.RecordedAtUser))
	export()
	second := r3Names(t, dir)
	if len(first) == 0 || len(second) != len(first) || second[0] == first[0] {
		t.Fatalf("names before %v, after %v", first, second)
	}
	// What a failed step 3 leaves, with the job still running.
	e.must(os.WriteFile(filepath.Join(dir, first[0]+".old.tmp"), oldContent, 0o600))
	j := e.job(model.ScopeLecture, l.ID, model.StageExport)
	e.drive(j.ID, j.Status, model.StatusQueued, model.StatusRunning)
	e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
	if s := e.job(model.ScopeLecture, l.ID, model.StageExport).Status; s != model.StatusQueued {
		t.Fatalf("export after the start: %s", s)
	}
	t.Logf("after the start: %v", r3Names(t, dir))
	export() // the requeued job
	if got := r3Names(t, dir); strings.Join(got, "|") != strings.Join(second, "|") {
		t.Errorf("export/ after the requeued run: %v, want %v", got, second)
	}
}

// Information: an export that completed and was then replaced by a new
// pending export (an incremental translation), with a backup of an old
// name left behind. The current export job is neither done nor stale, so
// the start restores the old name; the pending export removes it when it
// runs.
func TestReviewEngR3ExportBackupUnderAReplacedExport(t *testing.T) {
	e := newEnv(t)
	l, lectureDir := e.mediaLecture("renamed")
	dir := filepath.Join(lectureDir, model.ExportDirName)
	e.must(os.MkdirAll(dir, 0o755))
	e.markDone(model.ScopeLecture, l.ID, model.StageTranslate)
	e.markDone(model.ScopeLecture, l.ID, model.StageExport)
	e.must(os.WriteFile(filepath.Join(dir, "New title.md"), []byte("new"), 0o600))
	e.must(os.WriteFile(filepath.Join(dir, "Old title.md.old.tmp"), []byte("old"), 0o600))
	started, err := state.StartIncrementalTranslate(e.ctx, e.st, l.ID)
	if err != nil || !started {
		t.Fatalf("incremental translate: %v %v", started, err)
	}
	e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
	t.Logf("export job %s; export/ after the start: %v",
		e.job(model.ScopeLecture, l.ID, model.StageExport).Status, r3Names(t, dir))
}

// The stream task of a source without video: its outcome audio_only is
// recorded and, under keep_original_media = false, the upload is removed
// like after a transcode. Stopped before running → done, the requeued task
// must finish as well, and leave the recorded state alone.
func TestReviewEngR3StreamAudioOnlyRecovery(t *testing.T) {
	e := newEnv(t)
	e.cfg.Storage.KeepOriginalMedia = boolp(false)
	l, dir := e.mediaLecture("audio")
	e.markDone(model.ScopeLecture, l.ID, model.StagePrep)
	stage := &streamStage{d: e.deps(nil), media: &fakeMedia{probe: probeAudio5s}}
	run := func() error { return stage.Run(e.ctx, l.ID, func(float64) {}) }
	e.must(run())
	if st := e.streamState(l.ID); st.Status != StreamAudioOnly {
		t.Fatalf("stream state %+v", st)
	}
	if _, err := os.Stat(filepath.Join(dir, "m.mp4")); !os.IsNotExist(err) {
		t.Fatalf("the upload is still there: %v", err)
	}
	// The task again, as after an interruption before running → done.
	if err := run(); err != nil {
		t.Errorf("the requeued stream task: %v", err)
	}
	if st := e.streamState(l.ID); st.Status != StreamAudioOnly {
		t.Errorf("stream state after the requeued task: %+v", st)
	}
	// keep_original_media = true: a missing upload stays an error.
	e.cfg.Storage.KeepOriginalMedia = boolp(true)
	if err := (&streamStage{d: e.deps(nil), media: &fakeMedia{probe: probeAudio5s}}).Run(e.ctx, l.ID, func(float64) {}); !sched.IsPermanent(err) || codeOf(err) != MediaOriginalMissing {
		t.Errorf("keep_original_media = true: %v, want the permanent %s", err, MediaOriginalMissing)
	}
}

func r3Marker(e *env, kind string) string {
	prefix := model.KVPendingGlossaryPrefix
	if kind == state.StaleJanitor {
		prefix = model.KVPendingJanitorPrefix
	}
	v, _, err := e.st.GetKV(e.ctx, prefix+e.course.ID)
	e.must(err)
	return v
}

// The review stage itself, not interrupted: a model review that changes
// terms and one that falls back to the rules both run their check once and
// leave no marker, so the next start has nothing to make up.
func TestReviewEngR3ReviewStageClearsItsMarker(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(e *env, id string)
		failed  bool
	}{
		{"model review", func(e *env, id string) {
			e.fake.Handle(llmtest.RoleGlossaryJanitor, func(string, string) string {
				return fmt.Sprintf(`{"actions": [{"id": %q, "action": "disable", "reason": "Generic word."}]}`, id)
			})
		}, false},
		{"rule fallback", func(e *env, _ string) {
			e.fake.FailNext(llmtest.RoleGlossaryJanitor, 1, llmtest.FailHTTP401)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			d := e.janitorDeps()
			public := e.term2("public", "公钥", model.SourceMaterial, nil)
			tc.prepare(e, public.ID)
			e.enqueueReview()
			v0 := e.glossaryVersion()
			r := e.run(e.stage(d, model.StageGlossaryReview), e.course.ID)
			if (r.err != nil) != tc.failed {
				t.Fatalf("review: %v", r.err)
			}
			if e.glossaryVersion() == v0 {
				t.Fatal("the review changed nothing")
			}
			var janitor int
			for _, c := range e.invalCauses() {
				if c.Kind == state.StaleJanitor {
					janitor++
				}
			}
			if v := r3Marker(e, state.StaleJanitor); v != "" || janitor != 1 || r3Marker(e, state.StaleGlossary) != "" {
				t.Errorf("after the review: janitor marker %q, glossary marker %q, %d janitor checks", v, r3Marker(e, state.StaleGlossary), janitor)
			}
			calls := 0
			e.must(state.ResumeGlossaryChecks(e.ctx, e.st, func(context.Context, string, state.StaleCause) error {
				calls++
				return nil
			}))
			if calls != 0 {
				t.Errorf("the next start made up %d checks", calls)
			}
		})
	}
}

// Every writer of the glossary version (P3-6): stopped after its commit
// and before its check, the next start makes the check up with the same
// result as the check right after the commit (status and reason of every
// job), with the import pause set or not, without a model request and
// without touching a lecture that waits; the start after that finds
// nothing to do.
func TestReviewEngR3GlossaryWritersResumeLikeTheOrdinaryCheck(t *testing.T) {
	now := time.Now()
	type op struct {
		name  string
		kind  string
		setup func(e *env) // before the change, in both runs, checked at once
		do    func(e *env) // the change whose check is owed
	}
	var public model.Term
	var fallbackVersion int
	ops := []op{
		{"term edit (HTTP writers' transaction)", state.StaleGlossary, nil, func(e *env) {
			e.must(e.st.Tx(e.ctx, func(tx db.Store) error {
				t := model.Term{ID: db.NewID(), CourseID: e.course.ID, En: "MESI", EnKey: db.EnKey("MESI"), Zh: "MESI 协议", Source: model.SourceManual, Enabled: true, Locked: true}
				if err := tx.InsertTerm(e.ctx, t); err != nil {
					return err
				}
				_, err := state.BumpGlossaryForCheck(e.ctx, tx, e.course.ID, state.StaleGlossary)
				return err
			}))
		}},
		{"rule fallback", state.StaleJanitor, func(e *env) {
			public = e.term2("public", "公共", model.SourceMaterial, nil)
		}, func(e *env) {
			rep, changed, err := glossary.RunFallback(e.ctx, e.st, e.course.ID, now)
			e.must(err)
			if !changed {
				e.t.Fatal("the fallback changed nothing")
			}
			fallbackVersion = rep.Version
		}},
		{"undo", state.StaleJanitor, func(e *env) {
			public = e.term2("public", "公共", model.SourceMaterial, nil)
			rep, _, err := glossary.RunFallback(e.ctx, e.st, e.course.ID, now)
			e.must(err)
			fallbackVersion = rep.Version
		}, func(e *env) {
			_, err := glossary.Undo(e.ctx, e.st, e.course.ID, fallbackVersion, public.ID, now)
			e.must(err)
		}},
		{"model review", state.StaleJanitor, func(e *env) {
			public = e.term2("Ada Lovelace", "", model.SourceMaterial, nil)
		}, func(e *env) {
			applied, err := applyJanitor(e.ctx, e.st, e.course.ID, []janitorAction{{ID: public.ID, Action: model.JanitorDisable, Reason: "test"}}, "test", "test", now, "", nil)
			e.must(err)
			if !applied.changed {
				e.t.Fatal("the review changed nothing")
			}
		}},
	}
	for _, o := range ops {
		t.Run(o.name, func(t *testing.T) {
			prepare := func() (*env, model.Lecture, func(context.Context, string, state.StaleCause) error) {
				e, l, hashers := doneLecture(t)
				check := func(ctx context.Context, course string, cause state.StaleCause) error {
					_, err := state.InvalidateCourseWith(ctx, e.st, hashers, course, cause)
					return err
				}
				if o.setup != nil {
					o.setup(e)
					// whatever the setup changed is checked (and re-run is not needed: both runs share it)
					e.must(check(e.ctx, e.course.ID, state.StaleCause{Kind: o.kind}))
					for _, kind := range []string{state.StaleGlossary, state.StaleJanitor} {
						e.must(state.CheckPendingGlossary(e.ctx, e.st, e.course.ID, kind, check))
					}
				}
				return e, l, check
			}
			// the ordinary path
			e1, l1, check1 := prepare()
			o.do(e1)
			if r3Marker(e1, o.kind) == "" {
				t.Fatal("no marker after the commit")
			}
			e1.must(state.CheckPendingGlossary(e1.ctx, e1.st, e1.course.ID, o.kind, check1))
			if v := r3Marker(e1, o.kind); v != "" {
				t.Errorf("the ordinary check left the marker %q", v)
			}
			want := reviewJobs(e1, l1)
			t.Logf("ordinary check: %v", want)

			for _, paused := range []bool{false, true} {
				e, l, _ := prepare()
				o.do(e) // the process ends here
				owed := r3Marker(e, o.kind)
				other := state.StaleJanitor
				if o.kind == state.StaleJanitor {
					other = state.StaleGlossary
				}
				if owed == "" || r3Marker(e, other) != "" {
					t.Fatalf("markers after the commit: %s %q, %s %q", o.kind, owed, other, r3Marker(e, other))
				}
				if paused {
					e.must(e.st.SetKV(e.ctx, "import.dispatch_paused", "1"))
				}
				idle := e.lecture("idle", "m.mp4")
				idleBefore := reviewJobs(e, idle)
				chats := len(e.fake.Requests(""))
				for start := 1; start <= 2; start++ {
					e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
					s, err := sched.New(sched.Options{Store: e.st, Config: e.cfg, DataDir: e.cfg.DataDir, Stages: ByName(e.deps(nil))})
					e.must(err)
					var resume func()
					if !paused {
						resume = s.PauseDispatch()
					}
					e.must(s.Start(e.ctx))
					got := reviewJobs(e, l)
					s.Stop()
					if resume != nil {
						resume()
					}
					if strings.Join(got, "\n") != strings.Join(want, "\n") {
						t.Errorf("paused=%v start %d: made-up check:\n%s\nordinary check:\n%s", paused, start, strings.Join(got, "\n"), strings.Join(want, "\n"))
					}
					if v := r3Marker(e, o.kind); v != "" {
						t.Errorf("paused=%v start %d: marker %q", paused, start, v)
					}
				}
				if after := reviewJobs(e, idle); strings.Join(after, "|") != strings.Join(idleBefore, "|") {
					t.Errorf("paused=%v: waiting lecture changed: %v, was %v", paused, after, idleBefore)
				}
				if n := len(e.fake.Requests("")); n != chats {
					t.Errorf("paused=%v: %d model requests during the made-up check", paused, n-chats)
				}
			}
		})
	}
}
