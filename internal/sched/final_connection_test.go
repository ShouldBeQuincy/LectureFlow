// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

// Signal at entry to the real SQLite write. Only the final stats have a duration.
type finalStatsSignal struct {
	db.Store
	began  chan model.JobStats
	once   sync.Once
	result chan error
}

func (s *finalStatsSignal) SetJobStats(ctx context.Context, id string, stats model.JobStats) error {
	if stats.DurationMS == 0 {
		return s.Store.SetJobStats(ctx, id, stats)
	}
	s.once.Do(func() { s.began <- stats })
	err := s.Store.SetJobStats(ctx, id, stats)
	select {
	case s.result <- err:
	default:
	}
	return err
}

func setupFinalConnection(t *testing.T) (*env, string, chan struct{}, chan model.JobStats, chan error) {
	t.Helper()
	started, finish := make(chan struct{}), make(chan struct{})
	writing := make(chan model.JobStats, 1)
	result := make(chan error, 1)
	stage := &fakeStage{name: model.StagePrep, res: ResourceCPU, run: func(ctx context.Context, _ string, _ func(float64)) error {
		close(started)
		select {
		case <-finish:
			UpdateStats(ctx, func(st *model.JobStats) { st.Note = "completed stage fixture" })
			time.Sleep(5 * time.Millisecond)
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	e := newEnvOpts(t, nil, func(o *Options) {
		o.Store = &finalStatsSignal{Store: o.Store, began: writing, result: result}
		o.ProgressMinInterval = time.Hour
	}, stage)
	l := e.lecture()
	e.start()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("stage did not start")
	}
	return e, l.ID, finish, writing, result
}

func TestStopWhileFirstFinalWriteWaitsForConnection(t *testing.T) {
	e, id, finish, writing, _ := setupFinalConnection(t)
	stopped := make(chan struct{})
	var final model.JobStats
	err := e.st.Tx(e.ctx, func(db.Store) error {
		close(finish)
		select {
		case final = <-writing:
		case <-time.After(5 * time.Second):
			return errors.New("final stats did not reach the store")
		}
		go func() { e.s.Stop(); close(stopped) }()
		select {
		case <-e.s.baseCtx.Done():
		case <-time.After(5 * time.Second):
			return errors.New("shutdown did not start")
		}
		select {
		case <-stopped:
			return errors.New("Stop returned while the only connection was held")
		case <-time.After(200 * time.Millisecond):
		}
		return nil // release the connection so the final stats and done can commit
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not finish after the connection was released")
	}
	j := e.lj(id, model.StagePrep)
	if j.Status != model.StatusDone || j.Attempt != 0 {
		t.Fatalf("after Stop: status %s, attempt %d", j.Status, j.Attempt)
	}
	if final.DurationMS <= 0 || final.Note != "completed stage fixture" || !reflect.DeepEqual(j.Stats, final) {
		t.Fatalf("persisted stats %+v, final write %+v", j.Stats, final)
	}
}

func TestFinalWriteWaitsForSQLiteWriter(t *testing.T) {
	e, id, finish, writing, result := setupFinalConnection(t)
	// An independent pool on the same file competes for SQLite's WAL writer.
	other, err := db.OpenDB(filepath.Join(filepath.Dir(e.dataDir), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	tx, err := other.BeginTx(e.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(e.ctx, "INSERT INTO kv(key,value) VALUES (?,?)", "test.writer", "held"); err != nil {
		t.Fatal(err)
	}
	close(finish)
	select {
	case <-writing:
	case <-time.After(5 * time.Second):
		t.Fatal("final stats did not reach the store")
	}
	select {
	case first := <-result:
		var sqliteErr interface{ Code() int }
		if !errors.As(first, &sqliteErr) || sqliteErr.Code()&255 != 5 {
			t.Fatalf("first write: %v, want SQLITE_BUSY", first)
		}
		t.Logf("first SQLite writer wait: %v", first)
	case <-time.After(12 * time.Second):
		t.Fatal("SQLite busy_timeout did not end the first write")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	e.waitStatus(id, model.StagePrep, model.StatusDone)
	j := e.lj(id, model.StagePrep)
	if j.Attempt != 0 || j.Stats.DurationMS == 0 {
		t.Fatalf("after releasing writer: attempt %d duration %d", j.Attempt, j.Stats.DurationMS)
	}
}
