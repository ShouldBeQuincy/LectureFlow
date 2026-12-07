// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package stages

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/state"
)

// ---------- C-01: the export commit, stopped after every file operation ----------

type reviewOp struct {
	name string
	do   func(dir string) error
}

// reviewExportOps are the file operations of replaceFiles for pairs and
// obsolete, in its order: every old file aside, every new file in place,
// every aside file removed.
func reviewExportOps(pairs, obsolete []string) []reviewOp {
	var ops []reviewOp
	olds := append(append([]string{}, pairs...), obsolete...)
	for _, n := range olds {
		ops = append(ops, reviewOp{"aside " + n, func(dir string) error {
			return os.Rename(filepath.Join(dir, n), filepath.Join(dir, n+".old.tmp"))
		}})
	}
	for _, n := range pairs {
		ops = append(ops, reviewOp{"publish " + n, func(dir string) error {
			return os.Rename(filepath.Join(dir, n+".tmp"), filepath.Join(dir, n))
		}})
	}
	for _, n := range olds {
		ops = append(ops, reviewOp{"drop " + n, func(dir string) error {
			return os.Remove(filepath.Join(dir, n+".old.tmp"))
		}})
	}
	return ops
}

// reviewDir lists dir as "name=content" lines, sorted.
func reviewDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name()+"/")
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, e.Name()+"="+string(b))
	}
	sort.Strings(out)
	return out
}

func TestReviewEngExportCrashPoints(t *testing.T) {
	pairs := []string{"L.bi.vtt", "L.en.txt", "L.md"}
	obsolete := []string{"Old title.md"}
	ops := reviewExportOps(pairs, obsolete)
	published := len(pairs) + len(obsolete) + len(pairs) // ops done once every new file is in place
	for _, jobState := range []string{"requeued", "failed", "done", "stale"} {
		for k := 0; k <= len(ops); k++ {
			if (jobState == "done" || jobState == "stale") && k < published {
				continue // a run cannot finish before its files are in place
			}
			t.Run(fmt.Sprintf("%s/after %02d ops", jobState, k), func(t *testing.T) {
				e := newEnv(t)
				l, lectureDir := e.mediaLecture("export")
				dir := filepath.Join(lectureDir, model.ExportDirName)
				e.must(os.MkdirAll(dir, 0o755))
				for _, n := range append(append([]string{}, pairs...), obsolete...) {
					e.must(os.WriteFile(filepath.Join(dir, n), []byte("old:"+n), 0o600))
				}
				for _, n := range pairs {
					e.must(os.WriteFile(filepath.Join(dir, n+".tmp"), []byte("new:"+n), 0o600))
				}
				j := e.job(model.ScopeLecture, l.ID, model.StageExport)
				e.drive(j.ID, j.Status, model.StatusQueued, model.StatusRunning)
				if jobState == "failed" {
					for range model.MaxAutoRetries {
						ok, err := state.FailJob(e.ctx, e.st, j.ID, "test interruption", true)
						e.must(err)
						if !ok {
							t.Fatal("setup: no retry queued")
						}
						e.drive(j.ID, model.StatusQueued, model.StatusRunning)
					}
				}
				for i := 0; i < k; i++ {
					if err := ops[i].do(dir); err != nil {
						t.Fatalf("setup op %q: %v", ops[i].name, err)
					}
				}
				if jobState == "done" || jobState == "stale" {
					e.drive(j.ID, model.StatusRunning, model.StatusDone)
					if jobState == "stale" {
						e.drive(j.ID, model.StatusDone, model.StatusStale)
					}
				}
				e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
				first := reviewDir(t, dir)
				status := e.job(model.ScopeLecture, l.ID, model.StageExport).Status
				e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
				if second := reviewDir(t, dir); strings.Join(first, "|") != strings.Join(second, "|") {
					t.Errorf("a second start changed the files:\n first %v\n second %v", first, second)
				}
				if s := e.job(model.ScopeLecture, l.ID, model.StageExport).Status; s != status {
					t.Errorf("a second start changed the job: %s then %s", status, s)
				}
				olds, news := 0, 0
				for _, n := range pairs {
					b, err := os.ReadFile(filepath.Join(dir, n))
					switch {
					case err != nil:
						t.Errorf("%s lost: %v (dir %v)", n, err, first)
					case string(b) == "old:"+n:
						olds++
					case string(b) == "new:"+n:
						news++
					default:
						t.Errorf("%s = %q", n, b)
					}
				}
				for _, line := range first {
					if name, _, _ := strings.Cut(line, "="); strings.HasSuffix(name, ".tmp") {
						t.Errorf("temporary file left: %s", line)
					}
				}
				wantStatus := map[string][]string{
					"requeued": {model.StatusQueued},
					"failed":   {model.StatusFailed},
					"done":     {model.StatusDone},
					"stale":    {model.StatusStale},
				}[jobState]
				if !contains(wantStatus, status) {
					t.Errorf("export job %s, want one of %v", status, wantStatus)
				}
				if olds > 0 && news > 0 && status == model.StatusDone {
					t.Errorf("a mixed export (%d old, %d new) is done", olds, news)
				}
				_, oerr := os.Stat(filepath.Join(dir, obsolete[0]))
				if (jobState == "done" || jobState == "stale") && (!os.IsNotExist(oerr) || news != len(pairs)) {
					t.Errorf("finished publish changed: %v", first)
				}
				t.Logf("state=%s k=%d (%s): %d old, %d new, obsolete present=%v, job=%s",
					jobState, k, opName(ops, k), olds, news, oerr == nil, status)
			})
		}
	}
}

func opName(ops []reviewOp, k int) string {
	if k == 0 {
		return "nothing done"
	}
	return "last: " + ops[k-1].name
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// failingLectureStore fails the n-th GetLecture: startup recovery stops in
// the middle of the export directory, as a process that dies there would.
type failingLectureStore struct {
	db.Store
	calls, failAt int
}

func (s *failingLectureStore) GetLecture(ctx context.Context, id string) (model.Lecture, error) {
	s.calls++
	if s.calls == s.failAt {
		return model.Lecture{}, errors.New("injected: recovery interrupted")
	}
	return s.Store.GetLecture(ctx, id)
}

// A recovery that is itself interrupted between two restores converges on
// the next start.
func TestReviewEngExportRecoveryInterrupted(t *testing.T) {
	pairs := []string{"L.bi.vtt", "L.en.txt", "L.md"}
	ops := reviewExportOps(pairs, nil)
	for _, failAt := range []int{1, 2} {
		t.Run(fmt.Sprintf("stops at restore %d", failAt), func(t *testing.T) {
			e := newEnv(t)
			l, lectureDir := e.mediaLecture("export")
			dir := filepath.Join(lectureDir, model.ExportDirName)
			e.must(os.MkdirAll(dir, 0o755))
			for _, n := range pairs {
				e.must(os.WriteFile(filepath.Join(dir, n), []byte("old:"+n), 0o600))
				e.must(os.WriteFile(filepath.Join(dir, n+".tmp"), []byte("new:"+n), 0o600))
			}
			j := e.job(model.ScopeLecture, l.ID, model.StageExport)
			e.drive(j.ID, j.Status, model.StatusQueued, model.StatusRunning)
			for i := 0; i < 4; i++ { // all three aside, the first one published
				e.must(ops[i].do(dir))
			}
			err := state.Recover(e.ctx, &failingLectureStore{Store: e.st, failAt: failAt}, e.cfg.DataDir)
			if err == nil {
				t.Fatal("the injected interruption did not stop the recovery")
			}
			for range 2 {
				e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
			}
			got := reviewDir(t, dir)
			want := []string{"L.bi.vtt=new:L.bi.vtt", "L.en.txt=old:L.en.txt", "L.md=old:L.md"}
			if strings.Join(got, "|") != strings.Join(want, "|") {
				t.Errorf("after an interrupted recovery: %v, want %v", got, want)
			}
			if s := e.job(model.ScopeLecture, l.ID, model.StageExport).Status; s != model.StatusQueued {
				t.Errorf("export job %s", s)
			}
		})
	}
}

// Files of the user's own and of another lecture next to the backups.
func TestReviewEngExportRecoveryNames(t *testing.T) {
	e := newEnv(t)
	a, aDir := e.mediaLecture("A")
	b, bDir := e.mediaLecture("B")
	for _, l := range []model.Lecture{a, b} {
		e.markDone(model.ScopeLecture, l.ID, model.StageExport)
	}
	dirA, dirB := filepath.Join(aDir, model.ExportDirName), filepath.Join(bDir, model.ExportDirName)
	e.must(os.MkdirAll(filepath.Join(dirA, "sub"), 0o755))
	e.must(os.MkdirAll(dirB, 0o755))
	write := func(dir, name, content string) {
		t.Helper()
		e.must(os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	write(dirA, "A.md", "export A")
	write(dirA, "keep.txt", "user file")
	write(dirA, "keep.txt.old.tmp", "older user file")
	write(dirA, filepath.Join("sub", "inner.old.tmp"), "in a folder")
	write(dirA, ".old.tmp", "no stem")
	write(dirA, "y.old.0.tmp", "number 0")
	write(dirA, "y.old.10.tmp", "number 10")
	write(dirB, "B.md", "export B")
	write(dirB, "B.md.tmp", "unfinished B")
	// the lecture directory itself: never an export backup
	write(aDir, "audio.wav.old.tmp", "old audio")
	for range 2 {
		e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
	}
	gotA, gotB := reviewDir(t, dirA), reviewDir(t, dirB)
	wantA := []string{"A.md=export A", "keep.txt=user file", "sub/"}
	if strings.Join(gotA, "|") != strings.Join(wantA, "|") {
		t.Errorf("export of A: %v, want %v", gotA, wantA)
	}
	if strings.Join(gotB, "|") != "B.md=export B" {
		t.Errorf("export of B: %v", gotB)
	}
	if entries, _ := os.ReadDir(filepath.Join(dirA, "sub")); len(entries) != 0 {
		t.Errorf("sub: %v", entries)
	}
	if _, err := os.Stat(filepath.Join(aDir, "audio.wav")); !os.IsNotExist(err) {
		t.Errorf("a backup outside export/ was restored: %v", err)
	}
	for _, l := range []model.Lecture{a, b} {
		if s := e.job(model.ScopeLecture, l.ID, model.StageExport).Status; s != model.StatusDone {
			t.Errorf("export of %s: %s", l.Title, s)
		}
	}
}

// A completed rename can leave its obsolete backup held until restart.
func TestRecoverRenamedExportDropsObsoleteBackup(t *testing.T) {
	e := newEnv(t)
	l, lectureDir := e.mediaLecture("renamed")
	dir := filepath.Join(lectureDir, model.ExportDirName)
	e.must(os.MkdirAll(dir, 0o755))
	e.markDone(model.ScopeLecture, l.ID, model.StageExport)
	e.must(os.WriteFile(filepath.Join(dir, "New title.md"), []byte("new"), 0o600))
	e.must(os.WriteFile(filepath.Join(dir, "Old title.md.old.tmp"), []byte("old"), 0o600))
	e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
	got := reviewDir(t, dir)
	if strings.Join(got, "|") != "New title.md=new" {
		t.Errorf("export directory after the start: %v, want only the finished run's file", got)
	}
	if s := e.job(model.ScopeLecture, l.ID, model.StageExport).Status; s != model.StatusDone {
		t.Errorf("finished export is %s after the start", s)
	}
}

// Information: two backups of one file. tmpFor numbers a backup only while
// out.old.tmp is held, so the numbered one is the newer of the two unless
// the plain one was written later.
func TestReviewEngExportTwoBackups(t *testing.T) {
	e := newEnv(t)
	_, lectureDir := e.mediaLecture("two backups")
	dir := filepath.Join(lectureDir, model.ExportDirName)
	e.must(os.MkdirAll(dir, 0o755))
	e.must(os.WriteFile(filepath.Join(dir, "L.md.old.1.tmp"), []byte("leftover of an earlier run"), 0o600))
	e.must(os.WriteFile(filepath.Join(dir, "L.md.old.tmp"), []byte("previous version"), 0o600))
	e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
	t.Logf("restored from two backups: %v", reviewDir(t, dir))
}

// ---------- C-03: which audio.wav a recovered prep accepts ----------

func TestReviewEngPrepRecoveryMatrix(t *testing.T) {
	patch := func(off int, b ...byte) func(t *testing.T, path string) {
		return func(t *testing.T, path string) {
			t.Helper()
			f, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if _, err := f.WriteAt(b, int64(off)); err != nil {
				t.Fatal(err)
			}
		}
	}
	cases := []struct {
		name     string
		keep     bool
		external bool
		audio    func(t *testing.T, path string) // nil: a valid 2 s WAV
		want     string
	}{
		{name: "valid", want: model.StatusDone},
		{name: "keep_original_media=true", keep: true, want: model.StatusFailed},
		{name: "media outside the lecture directory", external: true, want: model.StatusFailed},
		{name: "no audio.wav", audio: func(t *testing.T, path string) { os.Remove(path) }, want: model.StatusFailed},
		{name: "empty", audio: func(t *testing.T, path string) { os.Truncate(path, 0) }, want: model.StatusFailed},
		{name: "header only", audio: func(t *testing.T, path string) { os.Truncate(path, 44) }, want: model.StatusFailed},
		{name: "a directory", audio: func(t *testing.T, path string) { os.Remove(path); os.Mkdir(path, 0o755) }, want: model.StatusFailed},
		{name: "not RIFF", audio: patch(0, 'X'), want: model.StatusFailed},
		{name: "float samples", audio: patch(20, 3, 0), want: model.StatusFailed},
		{name: "8 bit", audio: patch(34, 8, 0), want: model.StatusFailed},
		{name: "RIFF longer than the file", audio: func(t *testing.T, path string) {
			fi, _ := os.Stat(path)
			os.Truncate(path, fi.Size()-1000)
		}, want: model.StatusFailed},
		{name: "silent", audio: func(t *testing.T, path string) { writeLevelWAV(t, path, 2, 0) }, want: model.StatusDone},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.cfg.Storage.KeepOriginalMedia = boolp(c.keep)
			l, dir := e.mediaLecture("L")
			if c.external {
				ext := filepath.Join(e.root, "elsewhere", "rec.mp4")
				e.must(e.st.SetLectureMedia(e.ctx, l.ID, ext))
			}
			e.must(os.Remove(filepath.Join(dir, "m.mp4")))
			path := filepath.Join(dir, model.AudioFile)
			writeWAV(t, path, 2)
			if c.audio != nil {
				c.audio(t, path)
			}
			r := e.run(&prepStage{d: e.deps(nil)}, l.ID)
			if r.job.Status != c.want {
				t.Fatalf("prep is %s (%v), want %s", r.job.Status, r.err, c.want)
			}
			if c.want == model.StatusFailed && (!sched.IsPermanent(r.err) || codeOf(r.err) != CodePrepMediaMissing) {
				t.Errorf("error %v, want the permanent %s", r.err, CodePrepMediaMissing)
			}
			if c.name == "silent" && (r.stats.WarningInfo == nil || r.stats.WarningInfo.Code != WarnPrepLowVolume) {
				t.Errorf("low volume not judged again: %+v", r.stats.WarningInfo)
			}
		})
	}
}

// Information: an audio.wav whose sizes were never written (an encoder
// stopped early leaves 0 in both size fields) is taken as it is. prep never
// publishes such a file (it renames only what ffmpeg finished).
func TestReviewEngPrepRecoveryUnsizedWAV(t *testing.T) {
	e := newEnv(t)
	e.cfg.Storage.KeepOriginalMedia = boolp(false)
	l, dir := e.mediaLecture("L")
	e.must(os.Remove(filepath.Join(dir, "m.mp4")))
	path := filepath.Join(dir, model.AudioFile)
	writeWAV(t, path, 2)
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	e.must(err)
	_, err = f.WriteAt([]byte{0, 0, 0, 0}, 4)
	e.must(err)
	e.must(f.Close())
	fi, err := os.Stat(path)
	e.must(err)
	e.must(os.Truncate(path, fi.Size()/2))
	r := e.run(&prepStage{d: e.deps(nil)}, l.ID)
	t.Logf("half a WAV with RIFF size 0: prep %s (%v)", r.job.Status, r.err)
}

// The full path through the recovery: what the first attempt recorded
// (stream state) is still there, and the warning of a truncated source,
// which only the original could show, is gone after the recovery.
func TestReviewEngPrepRecoveryKeepsFirstAttemptResults(t *testing.T) {
	e := newEnv(t)
	e.cfg.Storage.KeepOriginalMedia = boolp(false)
	l, dir := e.mediaLecture("audio only")
	probe := `{"streams": [{"index": 0, "codec_type": "audio", "codec_name": "aac"}], "format": {"format_name": "mov,mp4,m4a,3gp,3g2,mj2", "duration": "20.0"}}`
	j := e.job(model.ScopeLecture, l.ID, model.StagePrep)
	e.drive(j.ID, j.Status, model.StatusQueued, model.StatusRunning)
	stage := &prepStage{d: e.deps(nil), media: wavMedia{&fakeMedia{probe: probe}, 9.77, t}}
	e.must(stage.Run(sched.WithJob(e.ctx, e.job(model.ScopeLecture, l.ID, model.StagePrep)), l.ID, func(float64) {}))
	if _, err := os.Stat(filepath.Join(dir, "m.mp4")); !os.IsNotExist(err) {
		t.Fatalf("the original is still there: %v", err)
	}
	before := e.streamState(l.ID)
	e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
	r := e.run(stage, l.ID)
	if r.job.Status != model.StatusDone {
		t.Fatalf("prep after the recovery: %s (%v)", r.job.Status, r.err)
	}
	if after := e.streamState(l.ID); after != before {
		t.Errorf("stream state %+v, was %+v", after, before)
	}
	t.Logf("warning after the recovery: %q %+v (the first attempt had prep.media_truncated)", r.stats.Warning, r.stats.WarningInfo)
}

// Resume a transcode interrupted after publishing and removing the upload.
func TestStreamRecoveryAfterRemovingSource(t *testing.T) {
	e := newEnv(t)
	e.cfg.Storage.KeepOriginalMedia = boolp(false)
	l, dir := e.mediaLecture("transcode")
	fm := &fakeMedia{probe: probeHEVC}
	if r := e.run(&prepStage{d: e.deps(nil), media: fm}, l.ID); r.err != nil || r.job.Status != model.StatusDone {
		t.Fatalf("prep %v %s", r.err, r.job.Status)
	}
	j := e.job(model.ScopeLecture, l.ID, model.StageStream)
	e.drive(j.ID, j.Status, model.StatusQueued, model.StatusRunning)
	stage := &streamStage{d: e.deps(nil), media: fm}
	e.must(stage.Run(sched.WithJob(e.ctx, e.job(model.ScopeLecture, l.ID, model.StageStream)), l.ID, func(float64) {}))
	if _, err := os.Stat(filepath.Join(dir, "m.mp4")); !os.IsNotExist(err) {
		t.Fatalf("the original is still there: %v", err)
	}
	if st := e.streamState(l.ID); st.Status != StreamReady {
		t.Fatalf("stream state %+v", st)
	}
	if _, err := os.Stat(filepath.Join(dir, model.StreamFile)); err != nil {
		t.Fatalf("stream.mp4: %v", err)
	}
	e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
	if s := e.job(model.ScopeLecture, l.ID, model.StageStream).Status; s != model.StatusQueued {
		t.Fatalf("interrupted stream = %s, want queued", s)
	}
	r := e.run(stage, l.ID)
	if r.job.Status != model.StatusDone {
		t.Errorf("stream task after the recovery: %s (%v); stream.mp4 is complete", r.job.Status, r.err)
	}
	if st := e.streamState(l.ID); st.Status != StreamReady {
		t.Errorf("stream state after the recovery: %+v; stream.mp4 is complete", st)
	}
}

// The recovery of the stream task (reviewer's increment) takes only the
// playback file that was recorded as ready and is still the same file.
func TestReviewEngStreamRecoveryRequiresPublishedFile(t *testing.T) {
	for _, c := range []struct {
		name string
		keep bool
		mod  func(e *env, lectureID, dir string)
	}{
		{"stream.mp4 gone", false, func(e *env, _, dir string) { e.must(os.Remove(filepath.Join(dir, model.StreamFile))) }},
		{"another size", false, func(e *env, _, dir string) {
			e.must(os.WriteFile(filepath.Join(dir, model.StreamFile), []byte("x"), 0o644))
		}},
		{"recorded as failed", false, func(e *env, id, _ string) {
			e.deps(nil).setStreamState(e.ctx, id, model.StreamState{Status: StreamFailed})
		}},
		{"keep_original_media=true", true, func(*env, string, string) {}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.cfg.Storage.KeepOriginalMedia = boolp(false)
			l, dir := e.mediaLecture("transcode")
			fm := &fakeMedia{probe: probeHEVC}
			if r := e.run(&prepStage{d: e.deps(nil), media: fm}, l.ID); r.err != nil || r.job.Status != model.StatusDone {
				t.Fatalf("prep %v %s", r.err, r.job.Status)
			}
			j := e.job(model.ScopeLecture, l.ID, model.StageStream)
			e.drive(j.ID, j.Status, model.StatusQueued, model.StatusRunning)
			stage := &streamStage{d: e.deps(nil), media: fm}
			e.must(stage.Run(sched.WithJob(e.ctx, e.job(model.ScopeLecture, l.ID, model.StageStream)), l.ID, func(float64) {}))
			e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
			c.mod(e, l.ID, dir)
			e.cfg.Storage.KeepOriginalMedia = boolp(c.keep)
			r := e.run(&streamStage{d: e.deps(nil), media: fm}, l.ID)
			if r.job.Status != model.StatusFailed || !sched.IsPermanent(r.err) || codeOf(r.err) != MediaOriginalMissing {
				t.Errorf("stream task: %s (%v), want the permanent %s", r.job.Status, r.err, MediaOriginalMissing)
			}
		})
	}
}

// ---------- C-04: the check made up at the start against the ordinary one ----------

func reviewJobs(e *env, l model.Lecture) []string {
	var out []string
	jobs, err := e.st.ListCurrentJobs(e.ctx, model.ScopeLecture, l.ID)
	e.must(err)
	for _, j := range jobs {
		reason := ""
		if j.StaleReason != nil {
			reason = *j.StaleReason
		}
		out = append(out, fmt.Sprintf("%s:%s:%s", j.Stage, j.Status, reason))
	}
	sort.Strings(out)
	return out
}

func reviewPending(e *env) string {
	v, _, err := e.st.GetKV(e.ctx, "pending_glossary_check:"+e.course.ID)
	e.must(err)
	return v
}

func TestReviewEngGlossaryResumeMatchesOrdinaryCheck(t *testing.T) {
	found := []FoundTerm{{En: "MESI"}}
	// the ordinary path: the check right after the merge
	e1, l1, hashers1 := doneLecture(t)
	d1 := e1.deps(nil)
	d1.Invalidate = func(ctx context.Context, course string, cause state.StaleCause) error {
		_, err := state.InvalidateCourseWith(ctx, e1.st, hashers1, course, cause)
		return err
	}
	_, err := MergeTerms(e1.ctx, d1, e1.course.ID, found, model.SourceMaterial)
	e1.must(err)
	if v := reviewPending(e1); v != "" {
		t.Errorf("ordinary path left the marker %q", v)
	}
	want := reviewJobs(e1, l1)

	for _, c := range []struct {
		name   string
		paused bool // kv import.dispatch_paused = 1
	}{{"killed before the check", false}, {"killed before the check, imported library paused", true}} {
		t.Run(c.name, func(t *testing.T) {
			e, l, _ := doneLecture(t)
			d := e.deps(nil)
			d.Invalidate = nil // the process ends after the commit: no check runs
			_, err := MergeTerms(e.ctx, d, e.course.ID, found, model.SourceMaterial)
			e.must(err)
			if v := reviewPending(e); v == "" {
				t.Fatal("no marker after the commit")
			}
			if c.paused {
				e.must(e.st.SetKV(e.ctx, "import.dispatch_paused", "1"))
			}
			// a second lecture whose jobs wait: nothing may start them
			idle := e.lecture("idle", "m.mp4")
			idleBefore := reviewJobs(e, idle)
			chats := len(e.fake.Requests(""))
			e.must(state.Recover(e.ctx, e.st, e.cfg.DataDir))
			dd := e.deps(nil)
			s, err := sched.New(sched.Options{Store: e.st, Config: e.cfg, DataDir: e.cfg.DataDir, Stages: ByName(dd)})
			e.must(err)
			var resume func()
			if !c.paused {
				resume = s.PauseDispatch()
			}
			e.must(s.Start(e.ctx))
			got := reviewJobs(e, l)
			s.Stop()
			if resume != nil {
				resume()
			}
			norm := func(lines []string, id string) string { return strings.Join(lines, "\n") }
			if norm(got, l.ID) != norm(want, l1.ID) {
				t.Errorf("made-up check:\n%s\nordinary check:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if v := reviewPending(e); v != "" {
				t.Errorf("marker %q after the made-up check", v)
			}
			if after := reviewJobs(e, idle); strings.Join(after, "|") != strings.Join(idleBefore, "|") {
				t.Errorf("waiting lecture changed: %v, was %v", after, idleBefore)
			}
			if n := len(e.fake.Requests("")); n != chats {
				t.Errorf("%d model requests during the made-up check", n-chats)
			}
		})
	}
}

// A marker whose course is gone, and one of a course with nothing to check.
func TestReviewEngGlossaryResumeLeftovers(t *testing.T) {
	e := newEnv(t)
	gone := "01GONE0000000000000000000"
	for _, prefix := range []string{model.KVPendingGlossaryPrefix, model.KVPendingJanitorPrefix} {
		e.must(e.st.SetKV(e.ctx, prefix+gone, "7"))
	}
	other := model.KVJanitorLatestPrefix + gone
	e.must(e.st.SetKV(e.ctx, other, "5"))
	e.must(e.st.SetKV(e.ctx, model.KVPendingGlossaryPrefix+e.course.ID, "3"))
	calls := 0
	check := func(ctx context.Context, id string, cause state.StaleCause) error {
		calls++
		if id != e.course.ID {
			t.Errorf("check of %q", id)
		}
		return nil
	}
	for range 2 {
		e.must(state.ResumeGlossaryChecks(e.ctx, e.st, check))
	}
	for _, prefix := range []string{model.KVPendingGlossaryPrefix, model.KVPendingJanitorPrefix} {
		if _, ok, err := e.st.GetKV(e.ctx, prefix+gone); err != nil || ok {
			t.Errorf("deleted course marker %s still present: %v, err %v", prefix, ok, err)
		}
	}
	if v, _, err := e.st.GetKV(e.ctx, other); err != nil || v != "5" {
		t.Errorf("unrelated key after the sweep: %q, err %v", v, err)
	}
	if calls != 1 || reviewPending(e) != "" {
		t.Errorf("%d checks, marker %q", calls, reviewPending(e))
	}
}

type streamRecordFault struct {
	db.Store
	readErr, writeErr error
}

func (s streamRecordFault) GetKV(ctx context.Context, key string) (string, bool, error) {
	if s.readErr != nil && strings.HasPrefix(key, model.KVStreamPrefix) {
		return "", false, s.readErr
	}
	return s.Store.GetKV(ctx, key)
}

func (s streamRecordFault) SetKV(ctx context.Context, key, value string) error {
	if s.writeErr != nil && strings.HasPrefix(key, model.KVStreamPrefix) {
		return s.writeErr
	}
	return s.Store.SetKV(ctx, key, value)
}

func TestStreamRecoveryRequiresDurableReadyRecord(t *testing.T) {
	e := newEnv(t)
	e.cfg.Storage.KeepOriginalMedia = boolp(false)
	l, dir := e.mediaLecture("transcode")
	fm := &fakeMedia{probe: probeHEVC}
	e.markDone(model.ScopeLecture, l.ID, model.StagePrep)
	d := e.deps(nil)
	fault := errors.New("stream kv temporarily unavailable")
	d.Store = streamRecordFault{Store: e.st, writeErr: fault}
	stage := &streamStage{d: d, media: fm}
	run := func() error { return stage.Run(e.ctx, l.ID, func(float64) {}) }
	if err := run(); !errors.Is(err, fault) {
		t.Fatalf("ready write: got %v, want store error", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "m.mp4")); err != nil {
		t.Fatalf("source before ready commit: %v", err)
	}
	stage.d.Store = e.st
	e.must(run())
	ready := e.streamState(l.ID)
	if ready.Status != StreamReady {
		t.Fatalf("ready state: %+v", ready)
	}
	if _, err := os.Stat(filepath.Join(dir, "m.mp4")); !os.IsNotExist(err) {
		t.Fatalf("source after ready commit: %v", err)
	}
	stage.d.Store = streamRecordFault{Store: e.st, readErr: fault}
	if err := run(); !errors.Is(err, fault) {
		t.Fatalf("ready read: got %v, want store error", err)
	}
	if got := e.streamState(l.ID); got != ready {
		t.Fatalf("temporary read failure overwrote ready: %+v", got)
	}
	stage.d.Store = e.st
	e.must(run())
}
