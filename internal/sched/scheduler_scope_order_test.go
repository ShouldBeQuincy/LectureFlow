// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"context"
	"slices"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

// Each hook runs after a read took its snapshot but before it returned it.
type publicationFixture struct {
	db.Store
	job                 model.Job
	afterList, afterGet func()
}

func (f *publicationFixture) GetJob(context.Context, string) (model.Job, error) {
	j := f.job
	if next := f.afterGet; next != nil {
		f.afterGet = nil
		next()
	}
	return j, nil
}

func (f *publicationFixture) SetJobProgress(_ context.Context, _ string, progress float64) error {
	f.job.Progress = progress
	return nil
}

func (f *publicationFixture) SetJobStats(_ context.Context, _ string, stats model.JobStats) error {
	f.job.Stats = stats
	return nil
}

func (f *publicationFixture) ListCurrentJobs(context.Context, string, string) ([]model.Job, error) {
	j := f.job
	if next := f.afterList; next != nil {
		f.afterList = nil
		next()
	}
	return []model.Job{j}, nil
}

type publicationEvents struct {
	NopEvents
	seen     []string
	jobs     []model.Job
	changes  int
	afterJob func()
}

func (e *publicationEvents) Job(j model.Job) {
	e.seen = append(e.seen, j.Status)
	e.jobs = append(e.jobs, j)
	if next := e.afterJob; next != nil {
		e.afterJob = nil
		next()
	}
}

func (e *publicationEvents) Changed(string, string) { e.changes++ }

func TestScopePublicationOrder(t *testing.T) {
	for _, tc := range []struct {
		name, end string
	}{
		{"done", model.StatusDone},
		{"cancelled", model.StatusCancelled},
		{"unchanged", model.StatusRunning},
		{"during_get", model.StatusDone},
		{"reentrant", model.StatusDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := &publicationFixture{job: model.Job{ID: "fixture-job", Scope: model.ScopeCourse, ScopeID: "fixture-course", Status: model.StatusRunning}}
			ev := &publicationEvents{}
			s := &Scheduler{st: f, ev: ev}
			finish := func() {
				f.job.Status = tc.end
				s.emit(ctx, f.job.ID)
			}
			send := func() { s.emitScope(ctx, f.job.Scope, f.job.ScopeID) }
			switch tc.name {
			case "done", "cancelled":
				f.afterList = finish
			case "during_get":
				f.afterGet = finish
				send = func() { s.emit(ctx, f.job.ID) }
			case "reentrant":
				ev.afterJob = finish
			}
			done := make(chan struct{})
			go func() { defer close(done); send() }()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("publication blocked a nested notification")
			}
			if tc.name == "unchanged" {
				if !slices.Equal(ev.seen, []string{model.StatusRunning}) {
					t.Fatalf("published %v", ev.seen)
				}
				return
			}
			if len(ev.seen) != 2 || ev.seen[1] != tc.end {
				t.Fatalf("published %v; want two notifications ending in %s", ev.seen, tc.end)
			}
		})
	}
}

// A short job's committed start, original progress payload and completion
// must reach the receiver even when another read or callback is in flight.
func TestScopeShortJobKeepsTransitions(t *testing.T) {
	for _, when := range []string{"direct", "during_get", "during_callback"} {
		t.Run(when, func(t *testing.T) {
			ctx := t.Context()
			f := &publicationFixture{job: model.Job{ID: "fixture-job", Scope: model.ScopeCourse, ScopeID: "fixture-course", Status: model.StatusQueued}}
			ev := &publicationEvents{}
			s := &Scheduler{st: f, ev: ev}
			shortJob := func() {
				f.job.Status = model.StatusRunning
				s.emitJob(ctx, f.job)
				s.flushRun(&run{job: f.job, live: true, dirty: true, latest: 0.5, statsDirty: true, stats: model.JobStats{PromptTokens: 17}})
				f.job.Status, f.job.Progress = model.StatusDone, 1
				s.emit(ctx, f.job.ID)
			}
			switch when {
			case "direct":
				shortJob()
			case "during_get":
				f.afterGet = shortJob
				s.emit(ctx, f.job.ID)
			case "during_callback":
				ev.afterJob = shortJob
				s.emit(ctx, f.job.ID)
			}
			var steps []string
			for _, j := range ev.jobs {
				switch j.Status {
				case model.StatusRunning:
					if j.Progress == 0 && j.Stats.PromptTokens == 0 {
						steps = append(steps, "start")
					} else if j.Progress == 0.5 && j.Stats.PromptTokens == 17 {
						steps = append(steps, "progress")
					} else {
						t.Fatalf("changed running payload: progress=%v, prompt tokens=%d", j.Progress, j.Stats.PromptTokens)
					}
				case model.StatusDone:
					if j.Progress != 1 {
						t.Fatalf("completion progress=%v", j.Progress)
					}
					if len(steps) == 0 || steps[len(steps)-1] != "done" {
						steps = append(steps, "done")
					}
				}
			}
			t.Logf("statuses=%v, short job=%v", ev.seen, steps)
			if !slices.Equal(steps, []string{"start", "progress", "done"}) {
				t.Fatalf("short job notifications: %v", steps)
			}
			if when == "direct" && ev.changes != 2 {
				t.Errorf("scope change notifications=%d, want two for start and completion", ev.changes)
			}
		})
	}
}

func TestScopeProgressCallbackCanReenter(t *testing.T) {
	f := &publicationFixture{job: model.Job{ID: "fixture-job", Status: model.StatusRunning}}
	ev := &publicationEvents{}
	s := &Scheduler{st: f, ev: ev}
	r := &run{job: f.job, live: true, dirty: true, latest: 0.5}
	ev.afterJob = func() {
		if !r.wmu.TryLock() {
			t.Error("progress handler holds the run write lock")
			return
		}
		r.wmu.Unlock()
		f.job.Status = model.StatusDone
		s.emit(t.Context(), f.job.ID)
	}
	s.flushRun(r)
	if !slices.Equal(ev.seen, []string{model.StatusRunning, model.StatusDone}) {
		t.Fatalf("progress and nested completion: %v", ev.seen)
	}
}
