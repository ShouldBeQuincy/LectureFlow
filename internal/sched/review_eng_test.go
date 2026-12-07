// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

// Independent review of the engine-line patch (C-02): the hand-over
// between an attempt that is still finishing and the retry of the same job.

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

// reviewCancelStore holds the first running → cancelled only, after it is
// committed (pausedCancelStore would hold every later cancellation too).
type reviewCancelStore struct {
	db.Store
	first     atomic.Bool
	committed chan struct{}
	resume    chan struct{}
}

func (s *reviewCancelStore) CASJobStatus(ctx context.Context, id, from, to string, f db.JobFinish) (bool, error) {
	ok, err := s.Store.CASJobStatus(ctx, id, from, to, f)
	if ok && from == model.StatusRunning && to == model.StatusCancelled && s.first.CompareAndSwap(false, true) {
		close(s.committed)
		<-s.resume
	}
	return ok, err
}

// reviewHandover starts a prep job, cancels it and holds the old attempt
// right after its running → cancelled is committed.
func reviewHandover(t *testing.T) (e *env, j model.Job, started chan struct{}, oldDone <-chan struct{}, firstCancel chan error, release func()) {
	t.Helper()
	store := &reviewCancelStore{committed: make(chan struct{}), resume: make(chan struct{})}
	started = make(chan struct{}, 8)
	stage := &fakeStage{name: model.StagePrep, res: ResourceCPU, run: func(ctx context.Context, _ string, _ func(float64)) error {
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}}
	e = newEnvOpts(t, nil, func(o *Options) {
		store.Store = o.Store
		o.Store = store
	}, stage)
	release = sync.OnceFunc(func() { close(store.resume) })
	t.Cleanup(release)
	l := e.lecture()
	e.start()
	reviewWait(t, started, "first attempt")
	j, err := e.st.GetCurrentJob(e.ctx, model.ScopeLecture, l.ID, model.StagePrep)
	if err != nil {
		t.Fatal(err)
	}
	e.s.mu.Lock()
	oldDone = e.s.running[j.ID].done
	e.s.mu.Unlock()
	firstCancel = make(chan error, 1)
	go func() { firstCancel <- e.s.Cancel(j.ID) }()
	reviewWait(t, store.committed, "the old attempt's cancelled status")
	return e, j, started, oldDone, firstCancel, release
}

func reviewWait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func reviewPrio(e *env, id string) bool {
	e.s.pool.mu.Lock()
	defer e.s.pool.mu.Unlock()
	_, ok := e.s.pool.prios[id]
	return ok
}

// While the old attempt has not handed back the job id, the retry stays
// queued through any number of scans: it is not started, the old run stays
// the one counted, and the queued retry can still be cancelled. Afterwards
// nothing of the id is left behind, and a further retry runs and can be
// cancelled.
func TestReviewEngRetryQueuedBehindOldAttempt(t *testing.T) {
	e, j, started, oldDone, firstCancel, release := reviewHandover(t)
	if err := e.s.Retry(e.ctx, j.Scope, j.ScopeID, j.Stage, ""); err != nil {
		t.Fatal(err)
	}
	for range 20 { // bounded: scans while the old attempt is held
		e.s.scan()
	}
	select {
	case <-started:
		t.Fatal("the retry started while the old attempt still held the job id")
	default:
	}
	if got := e.lj(j.ScopeID, j.Stage); got.Status != model.StatusQueued || got.Attempt != j.Attempt+1 {
		t.Fatalf("retry: %s attempt %d", got.Status, got.Attempt)
	}
	if n := e.s.countRunning(ResourceCPU); n != 1 {
		t.Errorf("CPU runs counted while the old attempt finishes: %d, want 1", n)
	}
	// the queued retry is the user's to cancel
	if err := e.s.Cancel(j.ID); err != nil {
		t.Fatalf("cancel of the queued retry: %v", err)
	}
	if got := e.lj(j.ScopeID, j.Stage); got.Status != model.StatusCancelled {
		t.Fatalf("after cancelling the queued retry: %s", got.Status)
	}
	release()
	reviewWait(t, oldDone, "the old attempt's end")
	if err := <-firstCancel; err != nil {
		t.Fatal(err)
	}
	e.waitFor("the old attempt out of the running table", 2*time.Second, func() bool { return len(e.s.RunningJobs()) == 0 })
	if reviewPrio(e, j.ID) {
		t.Error("pool priority left behind")
	}
	if n := e.s.countRunning(ResourceCPU); n != 0 {
		t.Errorf("CPU runs counted with nothing running: %d", n)
	}
	// a further retry runs, is tracked and can be cancelled
	if err := e.s.Retry(e.ctx, j.Scope, j.ScopeID, j.Stage, ""); err != nil {
		t.Fatal(err)
	}
	reviewWait(t, started, "the next attempt")
	if !reviewPrio(e, j.ID) || e.s.countRunning(ResourceCPU) != 1 {
		t.Errorf("next attempt: priority %v, CPU runs %d", reviewPrio(e, j.ID), e.s.countRunning(ResourceCPU))
	}
	if err := e.s.Cancel(j.ID); err != nil {
		t.Fatalf("cancel of the next attempt: %v", err)
	}
	if got := e.lj(j.ScopeID, j.Stage); got.Status != model.StatusCancelled || got.Attempt != j.Attempt+2 {
		t.Errorf("after the last cancel: %s attempt %d", got.Status, got.Attempt)
	}
	if reviewPrio(e, j.ID) || len(e.s.RunningJobs()) != 0 {
		t.Error("the last attempt left its registration behind")
	}
}

// The retry starts by itself once the old attempt has handed the id back:
// no kick from outside, within a few scan intervals.
func TestReviewEngRetryStartsAfterOldAttemptEnds(t *testing.T) {
	e, j, started, oldDone, firstCancel, release := reviewHandover(t)
	if err := e.s.Retry(e.ctx, j.Scope, j.ScopeID, j.Stage, ""); err != nil {
		t.Fatal(err)
	}
	e.s.scan()
	begin := time.Now()
	release()
	reviewWait(t, started, "the retry")
	waited := time.Since(begin)
	reviewWait(t, oldDone, "the old attempt's end")
	if err := <-firstCancel; err != nil {
		t.Fatal(err)
	}
	if waited > 2*time.Second {
		t.Errorf("the retry waited %v after the old attempt was released", waited)
	}
	e.s.mu.Lock()
	r := e.s.running[j.ID]
	e.s.mu.Unlock()
	if r == nil || r.job.Attempt != j.Attempt+1 {
		t.Fatalf("running entry after the hand-over: %+v", r)
	}
	if !reviewPrio(e, j.ID) || e.s.countRunning(ResourceCPU) != 1 {
		t.Errorf("retry: priority %v, CPU runs %d", reviewPrio(e, j.ID), e.s.countRunning(ResourceCPU))
	}
	if err := e.s.Cancel(j.ID); err != nil {
		t.Fatal(err)
	}
}

func TestFinishingRunPreservesReplacement(t *testing.T) {
	e, j, _, oldDone, cancelled, release := reviewHandover(t)
	// Inject the interleaving excluded by tryStart, after the old CAS and
	// before its deferred cleanup, to exercise the independent ownership check.
	next := &run{job: j, done: make(chan struct{})}
	next.job.Attempt++
	e.s.mu.Lock()
	e.s.running[j.ID] = next
	e.s.pool.setPriority(next.job, "")
	e.s.mu.Unlock()
	defer func() {
		e.s.mu.Lock()
		delete(e.s.running, j.ID)
		e.s.pool.clearPriority(j.ID)
		e.s.mu.Unlock()
	}()
	release()
	reviewWait(t, oldDone, "old cleanup")
	if err := <-cancelled; err != nil {
		t.Fatal(err)
	}
	e.s.mu.Lock()
	current := e.s.running[j.ID]
	e.s.mu.Unlock()
	if current != next || !reviewPrio(e, j.ID) {
		t.Fatal("old cleanup removed the replacement registration or its priority")
	}
}
