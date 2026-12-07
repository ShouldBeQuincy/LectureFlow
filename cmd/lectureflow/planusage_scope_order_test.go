// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/api"
	"lectureflow/internal/config"
	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
	"lectureflow/internal/state"
)

// Let a running stage finish after Retry reads a real course snapshot and
// before it publishes that snapshot. Other scheduler reads run normally.
type afterUsageScopeList struct{}
type usageScopeStore struct{ db.Store }

func (s usageScopeStore) ListCurrentJobs(ctx context.Context, scope, id string) ([]model.Job, error) {
	jobs, err := s.Store.ListCurrentJobs(ctx, scope, id)
	if after, ok := ctx.Value(afterUsageScopeList{}).(func()); ok && err == nil {
		after()
	}
	return jobs, err
}

type usageFilenameStage struct{ *blockingStage }

func (usageFilenameStage) Name() string                 { return model.StageFilenameRule }
func (usageFilenameStage) Resource() sched.ResourceKind { return sched.ResourceAPI }

func TestCodexUsageIdleAfterConcurrentCourseRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	st, err := db.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.Default()
	set := settings.New(st, cfg)
	name, kind := "test plan", model.ProviderCodexCompat
	if err := set.AckExperimental(ctx, kind, settings.ExperimentalTextVersion); err != nil {
		t.Fatal(err)
	}
	p, err := set.CreateProvider(ctx, settings.ProviderInput{Name: &name, Type: &kind})
	if err != nil {
		t.Fatal(err)
	}
	if err := set.SetRole(ctx, model.RoleOrganizer, p.ID, "test-model", model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	course := model.Course{ID: db.NewID(), Name: "Test course"}
	if err := st.CreateCourse(ctx, course); err != nil {
		t.Fatal(err)
	}
	if _, err := state.EnqueueAux(ctx, st, model.ScopeCourse, course.ID, model.StageFilenameRule); err != nil {
		t.Fatal(err)
	}
	seed := model.Job{ID: db.NewID(), Scope: model.ScopeCourse, ScopeID: course.ID, Stage: model.StageGlossarySeed, Status: model.StatusPending, IsCurrent: true}
	if err := st.InsertJob(ctx, seed); err != nil {
		t.Fatal(err)
	}
	for _, step := range [][2]string{{model.StatusPending, model.StatusQueued}, {model.StatusQueued, model.StatusCancelled}} {
		if err := state.TransitionJob(ctx, st, seed.ID, step[0], step[1], db.JobFinish{}); err != nil {
			t.Fatal(err)
		}
	}

	q := newCountingQuerier()
	act := newUsageActivity(q, set)
	defer act.stop(time.Second)
	var elapsed atomic.Int64
	act.now = func() time.Time { return time.Unix(0, elapsed.Load()) }
	hub := api.NewHub()
	defer hub.Close()
	stage := usageFilenameStage{&blockingStage{started: make(chan string, 1), release: make(chan struct{})}}
	s, err := sched.New(sched.Options{
		Store: usageScopeStore{st}, Settings: set, Config: cfg, DataDir: dir, Events: usageEvents{Hub: hub, act: act},
		Stages: map[string]sched.Stage{stage.Name(): stage}, ScanInterval: time.Hour,
		GPUQuery: func(context.Context) (sched.GPUMem, error) { return sched.GPUMem{}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	select {
	case <-stage.started:
	case <-ctx.Done():
		t.Fatal("the filename job did not start")
	}
	release := sync.OnceFunc(func() { close(stage.release) })
	var endQuery string
	afterList := sync.OnceFunc(func() {
		release()
		select {
		case endQuery = <-q.ch:
		case <-time.After(2 * time.Second): // a scheduler that serializes the two publications may finish after Retry returns
		}
	})
	retryCtx := context.WithValue(ctx, afterUsageScopeList{}, afterList)
	if err := s.Retry(retryCtx, model.ScopeCourse, course.ID, seed.Stage, ""); err != nil {
		t.Fatal(err)
	}
	release() // also covers implementations that no longer publish a scope snapshot
	if endQuery == "" {
		endQuery = q.asked(t)
	}
	if endQuery != p.ID {
		t.Fatalf("the end-of-job refresh used provider %q", endQuery)
	}
	job, err := st.GetCurrentJob(ctx, model.ScopeCourse, course.ID, stage.Name())
	if err != nil || job.Status != model.StatusDone {
		t.Fatalf("filename job status %q, error %v", job.Status, err)
	}
	running, err := st.ListCurrentJobsByStatus(ctx, model.StatusRunning)
	if err != nil || len(running) != 0 {
		t.Fatalf("expected an idle scheduler, got %d running jobs, error %v", len(running), err)
	}
	elapsed.Store(int64(usagePollInterval))
	act.poll()
	act.wg.Wait()
	q.mu.Lock()
	defer q.mu.Unlock()
	if n := len(q.ids); n != 1 {
		t.Fatalf("quota queries after one job finish and one idle tick: got %d, want 1", n)
	}
}
