// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package colab

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
)

type failSessionReadKV struct {
	KV
	mu   sync.Mutex
	fail bool
}

func (k *failSessionReadKV) set(v bool) {
	k.mu.Lock()
	k.fail = v
	k.mu.Unlock()
}

func (k *failSessionReadKV) GetKV(ctx context.Context, key string) (string, bool, error) {
	k.mu.Lock()
	fail := k.fail && key == KVSession
	k.mu.Unlock()
	if fail {
		return "", false, errors.New("disk I/O error")
	}
	return k.KV.GetKV(ctx, key)
}

func markRetiring(t *testing.T, e *fakeEnv) {
	t.Helper()
	e.b.mu.Lock()
	defer e.b.mu.Unlock()
	if e.b.sess == nil || e.b.sess.rec.State != StateRunning {
		t.Fatal("no running session to retire")
	}
	e.b.sess.retiring = true
}

func wantOneRetiringRelease(t *testing.T, e *fakeEnv, reason string) {
	t.Helper()
	e.b.handbacksSettled()
	st := e.b.Status(context.Background())
	if st.State != StateReleased || st.LastRelease == nil || st.LastRelease.Reason != reason {
		t.Fatalf("state %s, release %+v; want released for %s", st.State, st.LastRelease, reason)
	}
	if n := e.f.count(func() int { return e.f.unassignPosts }); n != 1 {
		t.Fatalf("unassign POSTs %d, want one", n)
	}
}

func TestRetiringCancelledLastLectureReleasesOnce(t *testing.T) {
	e := newFakeEnv(t, DefaultSettings())
	a, b := e.lecture(t, "a"), e.lecture(t, "b")
	e.f.hold("a")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startLecture(e, ctx, a)
	e.transcribingNow(t)
	e.b.SetPlan(plan([]Job{a}, b))
	markRetiring(t, e)
	wantRetiringRejectsQueued(t, e, b)
	cancel()
	if err := waitErr(t, done); Code(err) != CodeCancelled {
		t.Fatalf("cancelled lecture: %v (code %s)", err, Code(err))
	}
	wantOneRetiringRelease(t, e, ReleaseCancelled)
}

func TestRetiringFailedLastLectureReleasesOnce(t *testing.T) {
	e := newFakeEnv(t, DefaultSettings())
	a, b := e.lecture(t, "a"), e.lecture(t, "b")
	a.WorkDir = a.OutDir
	a.OutDir = filepath.Join(e.dir, "missing-output")
	e.f.hold("a")
	done := startLecture(e, context.Background(), a)
	e.transcribingNow(t)
	e.b.SetPlan(plan([]Job{a}, b))
	markRetiring(t, e)
	wantRetiringRejectsQueued(t, e, b)
	e.f.release("a")
	if err := waitErr(t, done); Code(err) != CodeLocalWrite {
		t.Fatalf("result write: %v (code %s), want local write failure", err, Code(err))
	}
	wantOneRetiringRelease(t, e, ReleaseFailed)
}

func TestRetiringTickBackstopReleasesOnce(t *testing.T) {
	e := newFakeEnv(t, DefaultSettings())
	ctx := context.Background()
	a, b := e.lecture(t, "a"), e.lecture(t, "b")
	if _, err := e.b.Transcribe(ctx, a, nil); err != nil {
		t.Fatal(err)
	}
	e.b.removalsSettled()
	e.b.SetPlan(plan(nil, b))
	markRetiring(t, e)
	wantRetiringRejectsQueued(t, e, b)
	e.b.Tick(ctx)
	e.b.Tick(ctx)
	wantOneRetiringRelease(t, e, ReleaseFailed)
}

func wantRetiringRejectsQueued(t *testing.T, e *fakeEnv, queued Job) {
	t.Helper()
	if !e.b.Status(context.Background()).Retiring {
		t.Fatal("status does not explain why new lectures wait")
	}
	if slots := e.b.Slots(); slots != 2 {
		t.Fatalf("runtime slots %d, want two so a second lecture could otherwise start", slots)
	}
	if ok, _ := e.b.CanDispatch(context.Background(), queued.DurationSec); ok {
		t.Fatal("queued lecture can dispatch to a retiring runtime")
	}
	if _, err := e.b.Transcribe(context.Background(), queued, nil); !IsBusy(err) {
		t.Fatalf("queued lecture: %v, want busy while the runtime retires", err)
	}
	if n := e.f.count(func() int { return e.f.assignPosts }); n != 1 {
		t.Fatalf("assignment requests %d, want one", n)
	}
}

func TestBorrowStopsWhenOldRecordCannotBeRead(t *testing.T) {
	e := reviewOldSession(t)
	ctx := context.Background()
	fk := &failSessionReadKV{KV: e.kv}
	fk.set(true)
	e.b.o.KV = fk
	posts := e.f.count(func() int { return e.f.assignPosts })
	if _, err := e.b.acquire(ctx, e.b.Settings(), &jobProgress{b: e.b, out: func(Event) {}}); !IsBusy(err) {
		t.Fatalf("acquire: %v, want busy after session read fails", err)
	}
	e.b.mu.Lock()
	s := e.b.sess
	e.b.mu.Unlock()
	if s != nil {
		t.Fatalf("live session %+v after refused borrowing", s.rec)
	}
	if ep := sessionEndpoint(t, e.kv); ep != "gpu-fake-1" {
		t.Fatalf("session record of %q, want old gpu-fake-1", ep)
	}
	if got := lostEndpoints(t, e.kv); len(got) != 0 {
		t.Fatalf("lost endpoints %v after read failure", got)
	}
	if n := e.f.count(func() int { return e.f.assignPosts }); n != posts {
		t.Fatalf("assignment requests %d -> %d after read failure", posts, n)
	}
	fk.set(false)
	reviewRestart(t, e)
	if live := e.f.liveEndpoints(); len(live) != 1 || live[0] != "not-ours" {
		t.Fatalf("assigned %v after restart, want only not-ours", live)
	}
}

func TestPersistNewKeepsOldRecordWhenLostWriteFails(t *testing.T) {
	e := newFakeEnv(t, t4())
	ctx := context.Background()
	old := sessionRecord{Version: recordVersion, State: StateStopping, NotebookHash: "old-hash", Accelerator: "T4",
		Endpoint: "old-endpoint", RequestedAt: e.clk.Now(), RunID: "old-run"}
	raw, _ := json.Marshal(old)
	if err := e.kv.SetKV(ctx, KVSession, string(raw)); err != nil {
		t.Fatal(err)
	}
	fk := &failLostKV{KV: e.kv}
	fk.set(true)
	e.b.o.KV = fk
	s := &liveSession{rec: sessionRecord{Version: recordVersion, State: StateQueued, NotebookHash: "new-hash", Accelerator: "T4", RequestedAt: e.clk.Now()}}
	e.b.mu.Lock()
	e.b.sess = s
	e.b.mu.Unlock()
	e.b.persistNew(ctx, s)
	if got := sessionEndpoint(t, e.kv); got != old.Endpoint {
		t.Fatalf("session record endpoint %q, want the old %q", got, old.Endpoint)
	}
	if got := lostEndpoints(t, e.kv); len(got) != 0 {
		t.Fatalf("lost endpoints %v after failed write", got)
	}
	fk.set(false)
	e.b.persistNew(ctx, s)
	if got := lostEndpoints(t, e.kv); len(got) != 1 || got[0] != old.Endpoint {
		t.Fatalf("lost endpoints %v, want old endpoint", got)
	}
}

func TestBorrowStopsWhenOldRuntimeCannotBeRecorded(t *testing.T) {
	e := newFakeEnv(t, t4())
	ctx := context.Background()
	old := sessionRecord{Version: recordVersion, State: StateStopping, NotebookHash: "old-hash", Accelerator: "T4",
		Endpoint: "old-endpoint", RequestedAt: e.clk.Now(), RunID: "old-run"}
	raw, _ := json.Marshal(old)
	if err := e.kv.SetKV(ctx, KVSession, string(raw)); err != nil {
		t.Fatal(err)
	}
	fk := &failLostKV{KV: e.kv}
	fk.set(true)
	e.b.o.KV = fk
	_, err := e.b.acquire(ctx, e.b.Settings(), &jobProgress{b: e.b, out: func(Event) {}})
	if !IsBusy(err) {
		t.Fatalf("acquire: %v, want busy until the old runtime can be recorded", err)
	}
	if got := sessionEndpoint(t, e.kv); got != old.Endpoint {
		t.Fatalf("session record endpoint %q, want old endpoint", got)
	}
	if n := e.f.count(func() int { return e.f.assignPosts }); n != 0 {
		t.Fatalf("assignment requests %d after failed record save", n)
	}
}

func TestWindowReleaseRetryKeepsReasonAndCooldown(t *testing.T) {
	e := newFakeEnv(t, t4())
	ctx := context.Background()
	if _, err := e.b.Transcribe(ctx, e.lecture(t, "a"), nil); err != nil {
		t.Fatal(err)
	}
	e.b.removalsSettled()
	fault := e.f.fault(fakeFault{method: http.MethodPost, suffix: "/tun/m/unassign/gpu-fake-1", times: -1, status: 400})
	if err := e.b.release(ctx, ReleaseWindow); err == nil {
		t.Fatal("initial release unexpectedly succeeded")
	}
	if e.f.faultHits(fault) == 0 {
		t.Fatal("initial release did not reach Colab")
	}
	if st := e.b.Status(ctx); st.State != StateStopping || st.CooldownUntil != nil {
		t.Fatalf("after failed release: state %s, cooldown %v", st.State, st.CooldownUntil)
	}
	e.f.clearFaults()
	e.b.Tick(ctx)
	st := e.b.Status(ctx)
	if st.State != StateReleased || st.LastRelease == nil || st.LastRelease.Reason != ReleaseWindow || st.CooldownUntil == nil {
		t.Fatalf("after retry: state %s, release %+v, cooldown %v", st.State, st.LastRelease, st.CooldownUntil)
	}
	if v, _, err := e.kv.GetKV(ctx, KVCooldown); err != nil || v == "" {
		t.Fatalf("persisted cooldown %q, err %v", v, err)
	}
}
