// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/state"
)

func orphanReview(t *testing.T, e *env, last bool) string {
	t.Helper()
	e.configureJanitor()
	e.enqueueReview()
	id := e.review().ID
	e.drive(id, db.JobFinish{}, model.StatusQueued, model.StatusRunning)
	if last {
		for range model.MaxAutoRetries {
			if ok, err := state.FailJob(e.ctx, e.st, id, "interrupted fixture", true); err != nil || !ok {
				t.Fatalf("prepare attempt: %v %v", ok, err)
			}
			e.drive(id, db.JobFinish{}, model.StatusRunning)
		}
	}
	if err := e.st.SetKV(e.ctx, model.KVGlossaryReviewDirtyPrefix+e.course.ID, "1"); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestImportedOrphanReviewConsumesDirtyOnce(t *testing.T) {
	for _, last := range []bool{false, true} {
		t.Run(fmt.Sprintf("final_%t", last), func(t *testing.T) {
			tr := instant(model.StageTranslate, ResourceAPI)
			tr.hash = func(context.Context, string) (string, error) { return "changed", nil }
			e := newEnv(t, nil, tr)
			// A fallback before incremental resume would invalidate this done
			// translation, making it ineligible for the owed incremental run.
			l := e.lecture()
			beforeTr := e.lj(l.ID, model.StageTranslate).ID
			e.stagesDone(l.ID, model.StageTranslate)
			if err := e.st.SetJobInputHash(e.ctx, beforeTr, "old"); err != nil {
				t.Fatal(err)
			}
			e.zhSentences(l.ID, model.ZhStale)
			pub := e.term("public")
			id := orphanReview(t, e, last)
			if err := e.st.SetKV(e.ctx, "import.dispatch_paused", "1"); err != nil {
				t.Fatal(err)
			}
			e.s.reconcileRuns.Store(true)
			e.start()
			e.s.scan()
			before, err := e.st.GetCourse(e.ctx, e.course.ID)
			if err != nil {
				t.Fatal(err)
			}
			if e.review().Status != model.StatusRunning || e.dirty() != "1" || e.tier(pub.ID) != model.TierEnforce || e.lj(l.ID, model.StageTranslate).ID != beforeTr {
				t.Fatal("paused scan changed orphan, dirty flag or term")
			}
			if err := e.st.SetKV(e.ctx, "import.dispatch_paused", ""); err != nil {
				t.Fatal(err)
			}
			e.s.scan()
			if e.lj(l.ID, model.StageTranslate).ID == beforeTr {
				t.Fatal("deferred incremental translation lost before orphan fallback")
			}
			firstCurrent := e.review().ID
			// Let another reconciliation and the startup sweep see the same end.
			e.s.reconcileRuns.Store(true)
			e.s.scan()
			e.s.Stop()
			e.s = e.newScheduler()
			e.start()
			v, _, err := e.st.GetKV(e.ctx, kvReviewFallbackPrefix+e.course.ID)
			if err != nil {
				t.Fatal(err)
			}
			old, err := e.st.GetJob(e.ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			cur := e.review()
			after, err := e.st.GetCourse(e.ctx, e.course.ID)
			if err != nil {
				t.Fatal(err)
			}
			e.ev.mu.Lock()
			notices := 0
			for _, change := range e.ev.changed {
				if change == "terms:"+e.course.ID {
					notices++
				}
			}
			e.ev.mu.Unlock()
			if last && notices != 1 || !last && notices != 0 {
				t.Fatalf("%d fallback term notifications", notices)
			}
			if last {
				if e.dirty() != "" || old.Status != model.StatusFailed || cur.ID == id || v != reviewStamp(old) || e.tier(pub.ID) != model.TierReference || after.GlossaryVersion != before.GlossaryVersion+1 {
					t.Fatalf("final orphan: old=%s current=%s stamp=%q dirty=%q version %d -> %d", old.Status, cur.ID, v, e.dirty(), before.GlossaryVersion, after.GlossaryVersion)
				}
				if cur.ID != firstCurrent {
					t.Fatal("restart replaced the follow-up review again")
				}
			} else if cur.ID != id || cur.Status != model.StatusQueued || cur.Attempt != 1 || e.dirty() != "1" || v != "" || after.GlossaryVersion != before.GlossaryVersion {
				t.Fatalf("requeued orphan: %+v dirty=%q stamp=%q", cur, e.dirty(), v)
			}
		})
	}
}

type failedReviewReads struct {
	db.Store
	reads *atomic.Int32
}

func (s failedReviewReads) Tx(ctx context.Context, fn func(db.Store) error) error {
	return s.Store.Tx(ctx, func(tx db.Store) error {
		s.Store = tx
		return fn(s)
	})
}

func (s failedReviewReads) GetJob(ctx context.Context, id string) (model.Job, error) {
	j, err := s.Store.GetJob(ctx, id)
	// FailJob reads the failed attempt once to decide if it can retry.
	if err == nil && j.Stage == model.StageGlossaryReview && j.Status == model.StatusFailed && s.reads.Add(1) > 1 {
		return model.Job{}, errR3
	}
	return j, err
}

func TestOrphanReviewReadFailureKeepsDirtyAndRecovery(t *testing.T) {
	e := newEnv(t, nil)
	pub := e.term("public")
	id := orphanReview(t, e, true)
	e.s.st = failedReviewReads{e.st, new(atomic.Int32)}
	if err := e.s.recoverUntrackedRuns(e.ctx); !errors.Is(err, errR3) {
		t.Fatalf("lost read error: %v (dirty %q)", err, e.dirty())
	}
	if e.review().ID != id || e.review().Status != model.StatusRunning || e.dirty() != "1" {
		t.Fatal("lost the recoverable review")
	}
	e.s.st = e.st
	if err := e.s.recoverUntrackedRuns(e.ctx); err != nil {
		t.Fatal(err)
	}
	if e.review().ID == id || e.dirty() != "" || e.tier(pub.ID) != model.TierReference {
		t.Fatal("healthy retry did not apply the fallback before consuming dirty")
	}
}

func TestFinalWriteTerminalErrorsStopAtAnyAttempt(t *testing.T) {
	for _, terminal := range []error{state.ErrConflict, db.ErrNotFound} {
		for _, at := range []int{1, 2} {
			calls := 0
			err := retryFinalWrite(func(ctx context.Context) error {
				calls++
				deadline, timed := ctx.Deadline()
				if calls == 1 && timed {
					t.Fatal("first attempt has a deadline")
				}
				if calls > 1 && (!timed || time.Until(deadline) <= 0 || time.Until(deadline) > 3*time.Second) {
					t.Fatalf("retry deadline %v", deadline)
				}
				if calls >= at {
					return fmt.Errorf("final write: %w", terminal)
				}
				return errR3
			})
			if calls != at || !errors.Is(err, terminal) {
				t.Fatalf("terminal %v at %d: %d calls, %v", terminal, at, calls, err)
			}
		}
	}
}

func TestFinalWriteRetryBudgetStartsAtFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		var attempts []time.Duration
		err := retryFinalWrite(func(ctx context.Context) error {
			attempts = append(attempts, time.Since(started))
			deadline, ok := ctx.Deadline()
			if len(attempts) == 1 {
				if ok {
					t.Fatal("deadline on the first attempt")
				}
				time.Sleep(7 * time.Second)
			} else if !ok || deadline.Sub(started) != 10*time.Second {
				t.Fatalf("retry %d has deadline %v, want 3s after first failure", len(attempts)-1, deadline)
			}
			return errR3
		})
		want := []time.Duration{0, 7150 * time.Millisecond, 7600 * time.Millisecond, 8950 * time.Millisecond}
		if !errors.Is(err, errR3) || !slices.Equal(attempts, want) {
			t.Fatalf("attempts at %v, error %v", attempts, err)
		}
	})
}
