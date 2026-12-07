// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package colab

// v3.3.x gap 1 (awake.go): NeedsAwake while a lecture runs or a release is
// retried, for releaseAwakeMax at most; then the session becomes a lost
// runtime the card warns about (Status.Leftover) and Tick still tries it.
// All on the stateful fake with the fake clock.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/model"
)

// stuckRelease runs lecture l1, cancels it while it transcribes, and lets
// every release of its runtime fail (POST unassign answers 500): the
// session stays stopping.
func stuckRelease(t *testing.T, e *fakeEnv) {
	t.Helper()
	e.b.cancelWait = 300 * time.Millisecond
	e.f.fault(fakeFault{method: http.MethodPost, suffix: "/tun/m/unassign/gpu-fake-1", times: -1, status: 500})
	e.f.hold("l1")
	lctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startLecture(e, lctx, e.lecture(t, "l1"))
	e.transcribingNow(t)
	cancel()
	if err := waitErr(t, done); Code(err) != CodeCancelled {
		t.Fatalf("l1: %v (code %s), want %s", err, Code(err), CodeCancelled)
	}
	e.b.handbacksSettled()
	if st := e.b.Status(context.Background()); st.State != StateStopping {
		t.Fatalf("state %s after the failed release, want %s", st.State, StateStopping)
	}
}

// failLostKV refuses to write kv colab.lost while fail is set.
type failLostKV struct {
	KV
	mu   sync.Mutex
	fail bool
}

func (k *failLostKV) set(v bool) {
	k.mu.Lock()
	k.fail = v
	k.mu.Unlock()
}

func (k *failLostKV) SetKV(ctx context.Context, key, value string) error {
	k.mu.Lock()
	fail := k.fail && key == KVLost
	k.mu.Unlock()
	if fail {
		return errors.New("disk I/O error")
	}
	return k.KV.SetKV(ctx, key, value)
}

func lostEndpoints(t *testing.T, kv KV) []string {
	t.Helper()
	v, _, _ := kv.GetKV(context.Background(), KVLost)
	if v == "" {
		return nil
	}
	var list []lostRuntime
	if err := json.Unmarshal([]byte(v), &list); err != nil {
		t.Fatalf("kv %s %q: %v", KVLost, v, err)
	}
	var out []string
	for _, l := range list {
		out = append(out, l.Endpoint)
	}
	return out
}

// The production case of 2026-11-18: a cancelled lecture whose release
// keeps failing. The machine stays awake while the lecture runs and while
// the release is retried, up to releaseAwakeMax after it began; then it may
// sleep, and the next failing Tick turns the session into a lost runtime:
// the card says a runtime could not be released, kv colab.lost keeps it for
// the next start, Tick still tries it and releases it once Colab answers.
// (Red before: the session stayed stopping for good, with no leftover on
// the card, and nothing said whether the machine could sleep.)
func TestReleaseRetriedKeepsTheMachineAwakeForAWhile(t *testing.T) {
	e := newFakeEnv(t, t4())
	e.b.cancelWait = 300 * time.Millisecond
	ctx := context.Background()
	if e.b.NeedsAwake() {
		t.Fatal("NeedsAwake while idle without a session")
	}
	e.f.fault(fakeFault{method: http.MethodPost, suffix: "/tun/m/unassign/gpu-fake-1", times: -1, status: 500})
	e.f.hold("l1")
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := startLecture(e, lctx, e.lecture(t, "l1"))
	e.transcribingNow(t)
	if !e.b.NeedsAwake() {
		t.Error("NeedsAwake false while the lecture runs")
	}
	cancel()
	if err := waitErr(t, done); Code(err) != CodeCancelled {
		t.Fatalf("l1: %v (code %s), want %s", err, Code(err), CodeCancelled)
	}
	e.b.handbacksSettled()
	if st := e.b.Status(ctx); st.State != StateStopping {
		t.Fatalf("state %s after the failed release, want %s", st.State, StateStopping)
	}
	if !e.b.NeedsAwake() {
		t.Error("NeedsAwake false while the release is retried")
	}

	// Tick retries within the limit: the session stays, the machine awake.
	e.clk.Advance(releaseAwakeMax - time.Minute)
	e.b.Tick(ctx)
	if st := e.b.Status(ctx); st.State != StateStopping || st.Leftover != nil {
		t.Fatalf("within the limit: state %s, leftover %+v, want the session stopping", st.State, st.Leftover)
	}
	if !e.b.NeedsAwake() {
		t.Error("NeedsAwake false within the limit")
	}

	// The limit passes: the machine may sleep at once, ...
	e.clk.Advance(time.Minute)
	if e.b.NeedsAwake() {
		t.Error("NeedsAwake still true past releaseAwakeMax")
	}
	// ... and the next failing Tick leaves the warning of a runtime that
	// could not be released.
	e.b.Tick(ctx)
	st := e.b.Status(ctx)
	if st.State == StateStopping || st.Runtime != nil {
		t.Errorf("past the limit: state %s, runtime %+v, want no live session", st.State, st.Runtime)
	}
	if lo := st.Leftover; lo == nil || lo.Code != CodeReleaseFailed || lo.Accelerator != "T4" {
		t.Errorf("leftover %+v, want the T4 runtime with %s", st.Leftover, CodeReleaseFailed)
	}
	if got := lostEndpoints(t, e.kv); len(got) != 1 || got[0] != "gpu-fake-1" {
		t.Errorf("kv %s endpoints %v, want gpu-fake-1", KVLost, got)
	}
	if _, ok := sessionRecordOf(t, e); ok {
		t.Error("the session record stays beside the lost runtime")
	}
	if e.b.NeedsAwake() {
		t.Error("NeedsAwake true for the lost runtime past the limit")
	}
	if !strings.Contains(e.log.String(), "releasing the runtime keeps failing") {
		t.Errorf("the log does not say the release was given up: %s", e.log.String())
	}
	if e.f.wasReleased() {
		t.Fatal("released although Colab refuses")
	}

	// Colab answers again: Tick releases it and the warning goes.
	e.f.clearFaults()
	e.b.Tick(ctx)
	if !e.f.wasReleased() {
		t.Error("the lost runtime was not released once Colab answered")
	}
	if st := e.b.Status(ctx); st.Leftover != nil {
		t.Errorf("leftover %+v after the release", st.Leftover)
	}
	e.checkSecrets(t)
}

// A runtime lost in this run whose release failed keeps the machine awake
// for releaseAwakeMax; one an earlier run lost does not (it is tried at the
// start and by Tick, and shown, as before).
func TestNeedsAwakeForARuntimeLostInThisRun(t *testing.T) {
	e := newFakeEnv(t, t4())
	ctx := context.Background()
	lostAfterAssign(t, e)
	if !e.b.NeedsAwake() {
		t.Error("NeedsAwake false for a runtime whose release just failed")
	}
	e.clk.Advance(releaseAwakeMax)
	if e.b.NeedsAwake() {
		t.Error("NeedsAwake still true past releaseAwakeMax")
	}
	if st := e.b.Status(ctx); st.Leftover == nil {
		t.Error("the lost runtime is no longer shown")
	}

	lg, _ := newTestLogger()
	o := e.b.o
	o.Logger, o.RunID = lg, "run-2"
	b2, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b2.bgCancel)
	if err := b2.Startup(ctx); err != nil {
		t.Fatalf("Startup: %v", err)
	}
	if b2.NeedsAwake() {
		t.Error("a runtime an earlier run lost keeps the machine awake")
	}
	if st := b2.Status(ctx); st.Leftover == nil {
		t.Error("the next start does not show the lost runtime")
	}
}

// Review R103: a runtime held between lectures keeps the machine awake
// until its idle release is due plus releaseAwakeMax (asleep, no Tick would
// release it and it stays billed); past that bound it does not. With the
// defaults (5 minutes idle) that is 20 minutes after the lecture ended.
func TestIdleRuntimeNeedsAwakeUntilItsIdleReleaseIsDue(t *testing.T) {
	e := newFakeEnv(t, t4())
	ctx := context.Background()
	if _, err := e.b.Transcribe(ctx, e.lecture(t, "l1"), nil); err != nil {
		t.Fatal(err)
	}
	e.b.removalsSettled()
	if st := e.b.Status(ctx); st.State != StateRunning {
		t.Fatalf("state %s after the lecture, want the runtime held", st.State)
	}
	if !e.b.NeedsAwake() {
		t.Error("NeedsAwake false for a runtime held between lectures")
	}
	e.b.mu.Lock()
	until := e.b.sess.lastJobEnd.Add(time.Duration(e.b.settings.IdleReleaseMin)*time.Minute + releaseAwakeMax)
	e.b.mu.Unlock()
	if e.b.settings.IdleReleaseMin != 5 || until.Sub(e.clk.Now()) > 20*time.Minute {
		t.Fatalf("idle release after %d minutes, bound %s from now; want the defaults (5 minutes, 20 in all)",
			e.b.settings.IdleReleaseMin, until.Sub(e.clk.Now()))
	}
	e.clk.Advance(until.Sub(e.clk.Now()) - time.Second)
	if !e.b.NeedsAwake() {
		t.Error("NeedsAwake false a second before the bound")
	}
	e.clk.Advance(2 * time.Second)
	if e.b.NeedsAwake() {
		t.Error("NeedsAwake still true past the idle release plus releaseAwakeMax")
	}
	if err := e.b.QueueDrained(ctx); err != nil {
		t.Fatal(err)
	}
}

// The bound of a session without a lecture: the idle release (after the
// last lecture, else after the runtime became ready, else after it was
// asked for) or the fair-use window's end, whichever is first, plus
// releaseAwakeMax; a stopping one releaseAwakeMax after its release began.
func TestAwakeUntilBounds(t *testing.T) {
	e := newFakeEnv(t, t4())
	t0 := e.clk.Now()
	overhead := time.Duration(e.b.o.Defaults.OverheadSec) * time.Second
	windowEnd := t0.Add(FairWindow - overhead)
	for _, tc := range []struct {
		name string
		idle int
		s    *liveSession
		want time.Time
	}{
		{"after the last lecture", 5, &liveSession{rec: sessionRecord{State: StateRunning, RequestedAt: t0, ReadyAt: t0.Add(time.Minute)},
			lastJobEnd: t0.Add(time.Hour)}, t0.Add(time.Hour + 5*time.Minute + releaseAwakeMax)},
		{"ready, no lecture yet", 5, &liveSession{rec: sessionRecord{State: StateRunning, RequestedAt: t0, ReadyAt: t0.Add(time.Minute)}},
			t0.Add(time.Minute + 5*time.Minute + releaseAwakeMax)},
		{"being borrowed", 5, &liveSession{rec: sessionRecord{State: StateQueued, RequestedAt: t0}}, t0.Add(5*time.Minute + releaseAwakeMax)},
		{"the longest idle setting", 60, &liveSession{rec: sessionRecord{State: StateRunning, RequestedAt: t0},
			lastJobEnd: t0.Add(time.Hour)}, t0.Add(2*time.Hour + releaseAwakeMax)},
		{"the window ends first", 60, &liveSession{rec: sessionRecord{State: StateRunning, RequestedAt: t0},
			lastJobEnd: t0.Add(3*time.Hour + 30*time.Minute)}, windowEnd.Add(releaseAwakeMax)},
		{"stopping", 60, &liveSession{rec: sessionRecord{State: StateStopping, RequestedAt: t0}, lastJobEnd: t0.Add(time.Hour),
			stoppingAt: t0.Add(90 * time.Minute)}, t0.Add(90*time.Minute + releaseAwakeMax)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e.b.mu.Lock()
			e.b.settings.IdleReleaseMin = tc.idle
			got := e.b.awakeUntilLocked(tc.s)
			e.b.mu.Unlock()
			if !got.Equal(tc.want) {
				t.Errorf("awake until %s, want %s", got.Sub(t0), tc.want.Sub(t0))
			}
		})
	}
}

// Review R103 item 3: the session given up after its release kept failing
// still blocks a new borrowing until its runtime is released (as while it
// was stopping: never two runtimes billed because of it); after a restart
// a lost runtime blocks nothing, as before. (Red before: CanDispatch said
// yes at once and a second runtime was asked for.)
func TestGivenUpRuntimeBlocksANewBorrowing(t *testing.T) {
	e := newFakeEnv(t, t4())
	ctx := context.Background()
	stuckRelease(t, e)
	e.clk.Advance(releaseAwakeMax + time.Minute)
	e.b.Tick(ctx)
	if st := e.b.Status(ctx); st.Leftover == nil || st.State == StateStopping {
		t.Fatalf("state %s, leftover %+v: the release was not given up", st.State, st.Leftover)
	}
	posts := e.f.count(func() int { return e.f.assignPosts })
	if ok, w := e.b.CanDispatch(ctx, 600); ok {
		t.Errorf("CanDispatch yes (%q) while the given-up runtime is not released", w)
	}
	if _, err := e.b.Transcribe(ctx, e.lecture(t, "l2"), nil); !IsBusy(err) {
		t.Errorf("l2: %v (code %s), want IsBusy", err, Code(err))
	}
	if n := e.f.count(func() int { return e.f.assignPosts }); n != posts {
		t.Errorf("%d more runtimes asked for while the given-up one is not released", n-posts)
	}

	lg, _ := newTestLogger()
	o := e.b.o
	o.Logger, o.RunID = lg, "run-2"
	b2, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b2.bgCancel)
	_ = b2.Startup(ctx)
	if st := b2.Status(ctx); st.Leftover == nil {
		t.Error("the next start does not show the runtime")
	}
	if ok, w := b2.CanDispatch(ctx, 600); !ok {
		t.Errorf("after a restart CanDispatch says no (%q): a lost runtime blocks nothing there", w)
	}

	e.f.clearFaults()
	e.b.Tick(ctx)
	if !e.f.wasReleased() {
		t.Fatal("the given-up runtime was not released once Colab answered")
	}
	if ok, w := e.b.CanDispatch(ctx, 600); !ok {
		t.Errorf("CanDispatch no (%q) once the runtime was released", w)
	}
}

// Review R103 item 5: a release that began for the fair-use window and is
// given up sets the window's cooldown, as its success would have. (Red
// before: no cooldown, and a new runtime could be borrowed at once.)
func TestGivenUpWindowReleaseSetsTheCooldown(t *testing.T) {
	e := newFakeEnv(t, t4())
	ctx := context.Background()
	if _, err := e.b.Transcribe(ctx, e.lecture(t, "l1"), nil); err != nil {
		t.Fatal(err)
	}
	e.b.removalsSettled()
	e.f.fault(fakeFault{method: http.MethodPost, suffix: "/tun/m/unassign/gpu-fake-1", times: -1, status: 500})
	e.clk.Advance(FairWindow)
	e.b.Tick(ctx) // the window's release, which fails
	if st := e.b.Status(ctx); st.State != StateStopping || st.CooldownUntil != nil {
		t.Fatalf("after the failed window release: state %s, cooldown %v, want stopping without one", st.State, st.CooldownUntil)
	}
	e.clk.Advance(releaseAwakeMax)
	e.b.Tick(ctx) // given up
	st := e.b.Status(ctx)
	if st.Leftover == nil || st.CooldownUntil == nil || !st.CooldownUntil.After(e.clk.Now()) {
		t.Fatalf("given up: leftover %+v, cooldown %v, want both", st.Leftover, st.CooldownUntil)
	}
	if v, ok, _ := e.kv.GetKV(ctx, KVCooldown); !ok || v == "" {
		t.Error("the cooldown is not stored")
	}
	e.f.clearFaults()
	e.b.Tick(ctx)
	if !e.f.wasReleased() {
		t.Fatal("not released once Colab answered")
	}
	if ok, w := e.b.CanDispatch(ctx, 600); ok || w != model.WaitRemoteWindow {
		t.Errorf("CanDispatch %v %q after the release, want the window's cooldown", ok, w)
	}
}

// Review R103 item 4: when kv colab.lost cannot be written, the session
// and its record stay (stopping) instead of the record going without any
// other trace of the runtime; the next Tick tries again. (Red before: the
// record was deleted all the same.)
func TestGiveUpKeepsTheSessionWhenTheLostListCannotBeSaved(t *testing.T) {
	var fk *failLostKV
	e := newFakeEnv(t, t4(), func(o *Options) {
		fk = &failLostKV{KV: o.KV}
		o.KV = fk
	})
	ctx := context.Background()
	stuckRelease(t, e)
	fk.set(true)
	e.clk.Advance(releaseAwakeMax + time.Minute)
	e.b.Tick(ctx)
	if st := e.b.Status(ctx); st.State != StateStopping || st.Leftover != nil {
		t.Errorf("state %s, leftover %+v, want the session still stopping", st.State, st.Leftover)
	}
	if rec, ok := sessionRecordOf(t, e); !ok || rec.Endpoint != "gpu-fake-1" {
		t.Errorf("session record %+v (present %v), want it kept", rec, ok)
	}
	if got := lostEndpoints(t, e.kv); len(got) != 0 {
		t.Errorf("kv %s %v, want nothing written", KVLost, got)
	}
	if ok, _ := e.b.CanDispatch(ctx, 600); ok {
		t.Error("CanDispatch yes while the session is still being released")
	}
	fk.set(false)
	e.b.Tick(ctx)
	if st := e.b.Status(ctx); st.State == StateStopping || st.Leftover == nil {
		t.Errorf("once kv works: state %s, leftover %+v, want the lost runtime", st.State, st.Leftover)
	}
	if _, ok := sessionRecordOf(t, e); ok {
		t.Error("the session record stays beside the lost runtime")
	}
	if got := lostEndpoints(t, e.kv); len(got) != 1 || got[0] != "gpu-fake-1" {
		t.Errorf("kv %s endpoints %v, want gpu-fake-1", KVLost, got)
	}
}

// The same for adoptRecord (an earlier run's session that could not be
// released at the start): its record goes only once kv colab.lost holds
// the runtime. (Red before: deleted although the write failed.)
func TestAdoptRecordKeepsTheRecordWhenTheLostListCannotBeSaved(t *testing.T) {
	e := newFakeEnv(t, t4())
	ctx := context.Background()
	rec := sessionRecord{Version: recordVersion, State: StateRunning, NotebookHash: newNotebookHash(), Accelerator: "T4",
		Endpoint: "gpu-fake-1", RequestedAt: e.clk.Now(), RunID: "run-0"}
	raw, _ := json.Marshal(rec)
	if err := e.kv.SetKV(ctx, KVSession, string(raw)); err != nil {
		t.Fatal(err)
	}
	e.f.mu.Lock()
	e.f.assigned = true
	e.f.mu.Unlock()
	e.f.fault(fakeFault{method: http.MethodPost, suffix: "/tun/m/unassign/gpu-fake-1", times: -1, status: 500})
	fk := &failLostKV{KV: e.kv}
	lg, _ := newTestLogger()
	o := e.b.o
	o.Logger, o.RunID, o.KV = lg, "run-2", fk
	b2, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b2.bgCancel)
	_ = b2.Startup(ctx) // the release fails: a leftover
	if st := b2.Status(ctx); st.Leftover == nil {
		t.Fatal("no leftover after the failed release at the start")
	}
	fk.set(true)
	b2.Tick(ctx)
	if _, ok := sessionRecordOf(t, e); !ok {
		t.Error("the record went although kv colab.lost could not be written")
	}
	if st := b2.Status(ctx); st.Leftover == nil {
		t.Error("the leftover went")
	}
	fk.set(false)
	b2.Tick(ctx)
	if _, ok := sessionRecordOf(t, e); ok {
		t.Error("the record stays once kv works")
	}
	if got := lostEndpoints(t, e.kv); len(got) != 1 || got[0] != "gpu-fake-1" {
		t.Errorf("kv %s endpoints %v, want gpu-fake-1", KVLost, got)
	}
	if st := b2.Status(ctx); st.Leftover == nil {
		t.Error("the lost runtime is not shown")
	}
}
