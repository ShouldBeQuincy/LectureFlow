// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"context"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

// Pause the old attempt AFTER its final status is visible to other clients.
type pausedCancelStore struct {
	db.Store
	once      sync.Once
	committed chan struct{}
	resume    chan struct{}
}

func (s *pausedCancelStore) CASJobStatus(ctx context.Context, id, from, to string, f db.JobFinish) (bool, error) {
	ok, err := s.Store.CASJobStatus(ctx, id, from, to, f)
	if ok && to == model.StatusCancelled {
		s.once.Do(func() { close(s.committed) })
		<-s.resume
	}
	return ok, err
}

func TestOldAttemptCannotUntrackRetry(t *testing.T) {
	store := &pausedCancelStore{committed: make(chan struct{}), resume: make(chan struct{})}
	started := make(chan struct{}, 2)
	stage := &fakeStage{name: model.StagePrep, res: ResourceCPU, run: func(ctx context.Context, _ string, _ func(float64)) error {
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}}
	e := newEnvOpts(t, nil, func(o *Options) {
		store.Store = o.Store
		o.Store = store
	}, stage)
	resume := sync.OnceFunc(func() { close(store.resume) })
	defer resume()
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for attempt")
		}
	}
	l := e.lecture()
	e.start()
	wait(started)
	j, err := e.st.GetCurrentJob(e.ctx, model.ScopeLecture, l.ID, model.StagePrep)
	if err != nil {
		t.Fatal(err)
	}
	e.s.mu.Lock()
	oldDone := e.s.running[j.ID].done
	e.s.mu.Unlock()
	firstCancel := make(chan error, 1)
	go func() { firstCancel <- e.s.Cancel(j.ID) }()
	wait(store.committed)
	if err := e.s.Retry(e.ctx, j.Scope, j.ScopeID, j.Stage, ""); err != nil {
		t.Fatal(err)
	}
	// Give the queued retry a full dispatch pass while the old CAS is
	// paused. It may already have started or still be awaiting cleanup.
	e.s.scan()
	resume()
	wait(started)
	wait(oldDone)
	if err := <-firstCancel; err != nil {
		t.Fatal(err)
	}
	hasPriority := func() bool {
		e.s.pool.mu.Lock()
		defer e.s.pool.mu.Unlock()
		_, ok := e.s.pool.prios[j.ID]
		return ok
	}
	if !hasPriority() {
		t.Fatal("retry lost its pool priority")
	}
	if err := e.s.Cancel(j.ID); err != nil {
		t.Fatalf("second attempt started but cannot be cancelled: %v", err)
	}
	if hasPriority() {
		t.Fatal("finished retry kept its pool priority")
	}
	final, err := e.st.GetJob(e.ctx, j.ID)
	if err != nil || final.Attempt != j.Attempt+1 || final.Status != model.StatusCancelled {
		t.Fatalf("second cancellation: attempt=%d status=%s err=%v", final.Attempt, final.Status, err)
	}
}
