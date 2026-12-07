// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

// Independent review, rounds 2 and 3 of the engine line: the retries of a
// run's final writes (CL-C2), the reconciliation of running rows no run
// owns, and the frozen WorkerUse of a run (CL-C1).

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/config"
	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/state"
)

// r3Faults decides which writes of the scheduler's store fail. The hooks
// are set before the scheduler starts and use atomics themselves.
type r3Faults struct {
	cas  func(id, from, to string) error // a status write, also inside a transaction
	list func() error                    // the reconciliation's listing of running rows
}

type r3Store struct {
	db.Store
	f *r3Faults
}

func (s r3Store) Tx(ctx context.Context, fn func(db.Store) error) error {
	return s.Store.Tx(ctx, func(tx db.Store) error {
		s.Store = tx
		return fn(s)
	})
}

func (s r3Store) CASJobStatus(ctx context.Context, id, from, to string, f db.JobFinish) (bool, error) {
	if s.f.cas != nil {
		if err := s.f.cas(id, from, to); err != nil {
			return false, err
		}
	}
	return s.Store.CASJobStatus(ctx, id, from, to, f)
}

func (s r3Store) ListCurrentJobsByStatus(ctx context.Context, statuses ...string) ([]model.Job, error) {
	if s.f.list != nil && len(statuses) == 1 && statuses[0] == model.StatusRunning {
		if err := s.f.list(); err != nil {
			return nil, err
		}
	}
	return s.Store.ListCurrentJobsByStatus(ctx, statuses...)
}

var errR3 = errors.New("review: database is locked (SQLITE_BUSY)")

// failFirst fails the first n status writes from → to.
func failFirst(n int32, from, to string, fails *atomic.Int32) func(id, f, t string) error {
	return func(_, f, t string) error {
		if f == from && t == to && fails.Add(1) <= n {
			return errR3
		}
		return nil
	}
}

// r3Stage counts its runs and how many overlap.
type r3Stage struct {
	mu        sync.Mutex
	cur, max  int
	runs      atomic.Int32
	behaviour func(ctx context.Context, run int32) error
}

func (g *r3Stage) run(ctx context.Context, _ string, _ func(float64)) error {
	n := g.runs.Add(1)
	g.mu.Lock()
	g.cur++
	if g.cur > g.max {
		g.max = g.cur
	}
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.cur--
		g.mu.Unlock()
	}()
	return g.behaviour(ctx, n)
}

func (g *r3Stage) overlap() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.max
}

// Every outcome of a run, with its final status write failing 1, 3 (the
// retries win) or 4 times (the retries are used up and the next scan
// reconciles the row as a restart would): the stage never runs twice at
// once, nothing of the run stays registered, and a write that succeeded in
// a retry is not followed by another run.
func TestReviewEngR3FinalWriteFaults(t *testing.T) {
	blockUntilCancelled := func(ctx context.Context, _ int32) error {
		<-ctx.Done()
		return ctx.Err()
	}
	type want struct {
		status        string
		runs, attempt int32
	}
	for _, tc := range []struct {
		name      string
		from, to  string
		behaviour func(ctx context.Context, run int32) error
		cancel    bool
		retried   want // the write fails 1 or 3 times
		exhausted want // the write fails 4 times
	}{
		{"done", model.StatusRunning, model.StatusDone,
			func(context.Context, int32) error { return nil }, false,
			want{model.StatusDone, 1, 0}, want{model.StatusDone, 2, 1}},
		{"permanent", model.StatusRunning, model.StatusFailed,
			func(context.Context, int32) error { return Permanent(errors.New("permanent fixture")) }, false,
			want{model.StatusFailed, 1, 0}, want{model.StatusFailed, 2, 1}},
		{"retry", model.StatusRunning, model.StatusFailed,
			func(_ context.Context, run int32) error {
				if run == 1 {
					return errors.New("retry fixture")
				}
				return nil
			}, false,
			want{model.StatusDone, 2, 1}, want{model.StatusDone, 2, 1}},
		// A user's cancel whose write is lost: the reconciliation requeues
		// the row (startup policy), so the stage runs again.
		{"cancel", model.StatusRunning, model.StatusCancelled, blockUntilCancelled, true,
			want{model.StatusCancelled, 1, 0}, want{model.StatusRunning, 2, 1}},
	} {
		for _, n := range []int32{1, 3, 4} {
			t.Run(fmt.Sprintf("%s/%d failures", tc.name, n), func(t *testing.T) {
				var fails atomic.Int32
				f := &r3Faults{cas: failFirst(n, tc.from, tc.to, &fails)}
				g := &r3Stage{behaviour: tc.behaviour}
				e := newEnvOpts(t, nil, func(o *Options) { o.Store = r3Store{o.Store, f} },
					&fakeStage{name: model.StagePrep, res: ResourceCPU, run: g.run})
				l := e.lecture()
				id := e.lj(l.ID, model.StagePrep).ID
				e.start()
				if tc.cancel {
					e.waitFor("the first run", 5*time.Second, func() bool { return g.runs.Load() == 1 })
					if err := e.s.Cancel(id); err != nil {
						t.Fatalf("cancel: %v", err)
					}
				}
				w := tc.retried
				if n == 4 {
					w = tc.exhausted
				}
				var j model.Job
				e.waitFor("the final state", 10*time.Second, func() bool {
					j = e.lj(l.ID, model.StagePrep)
					return j.Status == w.status && g.runs.Load() == w.runs && int32(j.Attempt) == w.attempt
				})
				// Nothing more happens afterwards.
				time.Sleep(300 * time.Millisecond)
				j = e.lj(l.ID, model.StagePrep)
				if j.Status != w.status || g.runs.Load() != w.runs || int32(j.Attempt) != w.attempt || g.overlap() != 1 || j.ID != id {
					t.Fatalf("status %s runs %d attempt %d overlap %d (job %s, was %s), want %+v",
						j.Status, g.runs.Load(), j.Attempt, g.overlap(), j.ID, id, w)
				}
				if tc.cancel && n == 4 {
					t.Logf("the cancel whose write failed %d times: the stage runs again (attempt %d, %s)", n, j.Attempt, j.Status)
					if err := e.s.Cancel(id); err != nil {
						t.Fatalf("second cancel: %v", err)
					}
					e.waitStatus(l.ID, model.StagePrep, model.StatusCancelled)
				}
				e.waitFor("the run to leave the scheduler", 5*time.Second, func() bool { return len(e.s.RunningJobs()) == 0 })
				if reviewPrio(e, id) {
					t.Error("the pool priority of the job is left behind")
				}
			})
		}
	}
}

// While the final write is retried the run stays the owner of the job:
// it is listed, a cancel reaches it, a retry is refused, a scan does not
// start it again. Once the retries are used up and dispatch is held, the
// row stays running without an owner (cancel and force delete are refused)
// until dispatch resumes; then it is reconciled once and runs once more.
func TestReviewEngR3OwnershipDuringAndAfterRetries(t *testing.T) {
	var broken atomic.Bool
	var fails atomic.Int32
	broken.Store(true)
	f := &r3Faults{cas: func(_, from, to string) error {
		if from == model.StatusRunning && to == model.StatusDone && broken.Load() {
			fails.Add(1)
			return errR3
		}
		return nil
	}}
	g := &r3Stage{behaviour: func(context.Context, int32) error { return nil }}
	e := newEnvOpts(t, nil, func(o *Options) { o.Store = r3Store{o.Store, f} },
		&fakeStage{name: model.StagePrep, res: ResourceCPU, run: g.run})
	l := e.lecture()
	id := e.lj(l.ID, model.StagePrep).ID
	e.start()
	e.waitFor("the first failed write", 5*time.Second, func() bool { return fails.Load() >= 1 })
	// During the retries.
	if tracked := e.s.RunningJobs(); len(tracked) != 1 || tracked[0] != id || !reviewPrio(e, id) {
		t.Fatalf("during the retries: tracked %v, priority %v", tracked, reviewPrio(e, id))
	}
	if err := e.s.Retry(e.ctx, model.ScopeLecture, l.ID, model.StagePrep, ""); !errors.Is(err, state.ErrConflict) {
		t.Fatalf("retry during the final write: %v, want a conflict", err)
	}
	for range 10 { // bounded
		e.s.scan()
	}
	if g.runs.Load() != 1 {
		t.Fatalf("%d runs during the retries", g.runs.Load())
	}
	// Dispatch is held before the retries are used up (about 2 s).
	resume := e.s.PauseDispatch()
	defer resume()
	e.waitFor("the retries to be used up", 6*time.Second, func() bool { return fails.Load() == 4 && len(e.s.RunningJobs()) == 0 })
	broken.Store(false)
	time.Sleep(400 * time.Millisecond) // scans every 5 ms, all held
	j := e.lj(l.ID, model.StagePrep)
	cancelErr := e.s.Cancel(id)
	delErr := e.s.DeleteLecture(e.ctx, l.ID, true)
	t.Logf("held dispatch, retries used up: status %s attempt %d runs %d; cancel: %v; force delete: %v",
		j.Status, j.Attempt, g.runs.Load(), cancelErr, delErr)
	if j.Status != model.StatusRunning || g.runs.Load() != 1 || !errors.Is(cancelErr, state.ErrConflict) || !errors.Is(delErr, state.ErrBusy) {
		t.Fatalf("with dispatch held the orphan row changed: %s, runs %d, cancel %v, delete %v", j.Status, g.runs.Load(), cancelErr, delErr)
	}
	resume()
	j = e.waitStatus(l.ID, model.StagePrep, model.StatusDone)
	time.Sleep(200 * time.Millisecond)
	if g.runs.Load() != 2 || g.overlap() != 1 || j.Attempt != 1 || len(e.s.RunningJobs()) != 0 {
		t.Fatalf("after the reconciliation: runs %d overlap %d attempt %d tracked %v", g.runs.Load(), g.overlap(), j.Attempt, e.s.RunningJobs())
	}
}

// A shutdown while the final write is retried: Stop returns within the
// retries' bound, the row is left running for the next start's recovery,
// and no reconciliation touches it after the stop.
func TestReviewEngR3StopDuringFinalRetries(t *testing.T) {
	var fails atomic.Int32
	f := &r3Faults{cas: func(_, from, to string) error {
		if from == model.StatusRunning && to == model.StatusDone {
			fails.Add(1)
			return errR3
		}
		return nil
	}}
	g := &r3Stage{behaviour: func(context.Context, int32) error { return nil }}
	e := newEnvOpts(t, nil, func(o *Options) { o.Store = r3Store{o.Store, f} },
		&fakeStage{name: model.StagePrep, res: ResourceCPU, run: g.run})
	l := e.lecture()
	e.start()
	e.waitFor("the first failed write", 5*time.Second, func() bool { return fails.Load() >= 1 })
	began := time.Now()
	e.s.Stop()
	took := time.Since(began)
	j := e.lj(l.ID, model.StagePrep)
	t.Logf("Stop took %v with the final write failing; job %s attempt %d, %d failed writes, %d runs", took, j.Status, j.Attempt, fails.Load(), g.runs.Load())
	if took > 4*time.Second || j.Status != model.StatusRunning || g.runs.Load() != 1 || len(e.s.RunningJobs()) != 0 {
		t.Fatalf("stop: %v, status %s, runs %d, tracked %v", took, j.Status, g.runs.Load(), e.s.RunningJobs())
	}
	f.cas = nil
	if err := state.Recover(e.ctx, e.st, e.dataDir); err != nil {
		t.Fatal(err)
	}
	if j = e.lj(l.ID, model.StagePrep); j.Status != model.StatusQueued || j.Attempt != 1 {
		t.Fatalf("after the next start's recovery: %s attempt %d", j.Status, j.Attempt)
	}
}

// The reconciliation itself fails (its listing twice, then its write
// once): each failure is tried again by a later scan, not sooner than a
// second later, and the row is reconciled exactly once.
func TestReviewEngR3ReconciliationFailures(t *testing.T) {
	var doneFails, listFails, failFails atomic.Int32
	var mu sync.Mutex
	var at []time.Time
	stamp := func() {
		mu.Lock()
		at = append(at, time.Now())
		mu.Unlock()
	}
	f := &r3Faults{
		cas: func(_, from, to string) error {
			if from == model.StatusRunning && to == model.StatusDone && doneFails.Add(1) <= 4 {
				return errR3
			}
			if from == model.StatusRunning && to == model.StatusFailed && failFails.Add(1) == 1 {
				stamp()
				return errR3
			}
			return nil
		},
		list: func() error {
			if doneFails.Load() >= 4 && listFails.Add(1) <= 2 {
				stamp()
				return errR3
			}
			return nil
		},
	}
	g := &r3Stage{behaviour: func(context.Context, int32) error { return nil }}
	e := newEnvOpts(t, nil, func(o *Options) { o.Store = r3Store{o.Store, f} },
		&fakeStage{name: model.StagePrep, res: ResourceCPU, run: g.run})
	l := e.lecture()
	e.start()
	var j model.Job
	e.waitFor("the reconciled job to finish", 15*time.Second, func() bool {
		j = e.lj(l.ID, model.StagePrep)
		return j.Status == model.StatusDone
	})
	mu.Lock()
	defer mu.Unlock()
	if len(at) != 3 || g.runs.Load() != 2 || j.Attempt != 1 || g.overlap() != 1 {
		t.Fatalf("%d failed reconciliations, runs %d, attempt %d, overlap %d", len(at), g.runs.Load(), j.Attempt, g.overlap())
	}
	for i := 1; i < len(at); i++ {
		if gap := at[i].Sub(at[i-1]); gap < 900*time.Millisecond {
			t.Errorf("reconciliation %d came %v after the failed one", i+1, gap)
		}
	}
}

// A glossary review whose final write is lost for good ends failed through
// the reconciliation. At a restart the same row gets the review's fallback
// (resumeReviewFlags); the question is whether the running scheduler does
// the same.
func TestReviewEngR3ReviewOrphanFallback(t *testing.T) {
	var fails atomic.Int32
	var armed atomic.Bool
	f := &r3Faults{cas: func(_, from, to string) error {
		if armed.Load() && from == model.StatusRunning && to == model.StatusFailed && fails.Add(1) <= 4 {
			return errR3
		}
		return nil
	}}
	rs := newReviewStage()
	e := newEnvOpts(t, nil, func(o *Options) { o.Store = r3Store{o.Store, f} }, rs)
	e.configureJanitor()
	pub := e.term("public")
	e.enqueueReview()
	// The review is on its last attempt: the reconciliation fails it for
	// good, as the startup recovery would.
	id := e.review().ID
	e.drive(id, db.JobFinish{}, model.StatusQueued, model.StatusRunning)
	for range model.MaxAutoRetries {
		if ok, err := state.FailJob(e.ctx, e.st, id, "test interruption", true); err != nil || !ok {
			t.Fatalf("setting up attempts: %v %v", ok, err)
		}
		if e.review().Attempt < model.MaxAutoRetries {
			e.drive(id, db.JobFinish{}, model.StatusRunning)
		}
	}
	armed.Store(true)
	e.start()
	rs.waitStarted(t)
	rs.finish(t, Permanent(errors.New("review fixture")))
	j := e.waitReview("the review to end", func(j model.Job) bool { return j.Status == model.StatusFailed })
	time.Sleep(500 * time.Millisecond)
	inProcess := e.tier(pub.ID)
	// The fallback's own check ran: it owes nothing to the next start.
	if v, _, err := e.st.GetKV(e.ctx, model.KVPendingJanitorPrefix+e.course.ID); err != nil || (inProcess == model.TierReference && v != "") {
		t.Errorf("after the fallback and its check the marker is %q (%v)", v, err)
	}
	// What a restart does with the same row.
	e.s.Stop()
	e.s = e.newScheduler(rs)
	e.start()
	afterRestart := e.tier(pub.ID)
	t.Logf("review %s after %d failed writes; tier of the common word: %s in the running scheduler, %s after a restart",
		j.Status, fails.Load(), inProcess, afterRestart)
	if afterRestart != model.TierReference {
		t.Fatalf("the restart did not apply the fallback: %s", afterRestart)
	}
	if inProcess != model.TierReference {
		t.Errorf("the reconciled review got no fallback until the restart (tier %s)", inProcess)
	}
}

// The WorkerUse of a run comes from start(), not from the test's fixture:
// a material extraction that runs is listed with its job id, and is gone
// when it ended. Callers read it while runs start and finish (-race).
func TestReviewEngR3WorkerUseOfARealRun(t *testing.T) {
	g := newGate()
	e := newEnv(t, nil, &fakeStage{name: model.StageMaterialExtract, res: ResourceCPU, run: g.run})
	var ms []model.Material
	for range 6 {
		ms = append(ms, e.material())
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200000; i++ { // bounded
			select {
			case <-stop:
				return
			default:
			}
			for _, u := range e.s.WorkerUses() {
				if u.What != UseMaterial || u.Backend != config.ComponentBase || u.ID == "" {
					t.Errorf("unexpected use %+v", u)
					return
				}
			}
		}
	}()
	e.start()
	e.waitFor("four extractions to run", 5*time.Second, func() bool { _, _, runs := g.stats(); return runs >= 4 })
	uses := e.s.WorkerUses()
	running := map[string]bool{}
	for _, id := range e.s.RunningJobs() {
		running[id] = true
	}
	if len(uses) != 4 || len(running) != 4 {
		t.Fatalf("%d uses for %d running extractions: %+v", len(uses), len(running), uses)
	}
	for _, u := range uses {
		if !running[u.ID] {
			t.Errorf("use %+v is no running job", u)
		}
	}
	close(g.release)
	for _, m := range ms {
		e.waitStatusScope(model.ScopeMaterial, m.ID, model.StageMaterialExtract, model.StatusDone)
	}
	e.waitFor("the runs to leave", 5*time.Second, func() bool { return len(e.s.RunningJobs()) == 0 })
	close(stop)
	wg.Wait()
	if uses := e.s.WorkerUses(); len(uses) != 0 {
		t.Fatalf("uses after the runs ended: %+v", uses)
	}
}

// A run whose row was taken away while it ran (here failed behind the
// scheduler's back): its final write is a conflict, which no retry can
// change. The run leaves at once, without the retries' waits, and the row
// stays as the other writer left it.
func TestReviewEngR3ConflictEndsTheRetries(t *testing.T) {
	release := make(chan struct{})
	g := &r3Stage{behaviour: func(context.Context, int32) error {
		select {
		case <-release:
		case <-time.After(20 * time.Second): // bounded
		}
		return nil
	}}
	e := newEnv(t, nil, &fakeStage{name: model.StagePrep, res: ResourceCPU, run: g.run})
	l := e.lecture()
	id := e.lj(l.ID, model.StagePrep).ID
	e.start()
	e.waitFor("the run", 5*time.Second, func() bool { return g.runs.Load() == 1 })
	if _, err := state.FailJob(e.ctx, e.st, id, "taken away", false); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	close(release)
	e.waitFor("the run to leave", 5*time.Second, func() bool { return len(e.s.RunningJobs()) == 0 })
	took := time.Since(began)
	time.Sleep(300 * time.Millisecond)
	j := e.lj(l.ID, model.StagePrep)
	t.Logf("the conflicting final write ended the run after %v; job %s, %d runs", took, j.Status, g.runs.Load())
	if took > time.Second || j.Status != model.StatusFailed || g.runs.Load() != 1 || j.Attempt != 0 {
		t.Fatalf("after %v: %s, runs %d, attempt %d", took, j.Status, g.runs.Load(), j.Attempt)
	}
}

// A final write that is slow, not failing: the only database connection is
// busy for a while when the run ends (another writer in this process). The
// write used to wait for it. The stage ran once and the job ends done with
// its final statistics.
func TestReviewEngR3SlowFinalWrite(t *testing.T) {
	for _, hold := range []time.Duration{2 * time.Second, 4 * time.Second, 7 * time.Second} {
		t.Run(hold.String(), func(t *testing.T) {
			release := make(chan struct{})
			g := &r3Stage{behaviour: func(context.Context, int32) error {
				select {
				case <-release:
				case <-time.After(20 * time.Second): // bounded
				}
				time.Sleep(20 * time.Millisecond)
				return nil
			}}
			e := newEnv(t, nil, &fakeStage{name: model.StagePrep, res: ResourceCPU, run: g.run})
			l := e.lecture()
			e.start()
			e.waitFor("the run", 5*time.Second, func() bool { return g.runs.Load() == 1 })
			began := time.Now()
			if err := e.st.Tx(e.ctx, func(db.Store) error {
				close(release)
				time.Sleep(hold)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var j model.Job
			e.waitFor("the job to end", 10*time.Second, func() bool {
				j = e.lj(l.ID, model.StagePrep)
				return j.Status == model.StatusDone && len(e.s.RunningJobs()) == 0
			})
			time.Sleep(300 * time.Millisecond)
			j = e.lj(l.ID, model.StagePrep)
			t.Logf("connection busy for %v: %s after %v, %d runs, attempt %d, duration_ms %d",
				hold, j.Status, time.Since(began).Round(100*time.Millisecond), g.runs.Load(), j.Attempt, j.Stats.DurationMS)
			if g.runs.Load() != 1 || j.Attempt != 0 {
				t.Errorf("the finished stage ran %d times (attempt %d)", g.runs.Load(), j.Attempt)
			}
			if j.Stats.DurationMS == 0 {
				t.Error("the final statistics of the run were not written")
			}
		})
	}
}
