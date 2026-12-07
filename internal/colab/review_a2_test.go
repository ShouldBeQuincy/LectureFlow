// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package colab

// Independent review of the a2 fixes (A03, A07): restart recovery around the
// two writes of persistNew, recovery after a refused borrowing, and when the
// window cooldown may or may not be set after a retried release.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
)

// failSessionKV refuses to write kv colab.session while fail is set: what is
// stored then is what a crash right after the colab.lost write leaves.
type failSessionKV struct {
	KV
	mu   sync.Mutex
	fail bool
}

func (k *failSessionKV) SetKV(ctx context.Context, key, value string) error {
	k.mu.Lock()
	fail := k.fail && key == KVSession
	k.mu.Unlock()
	if fail {
		return errors.New("disk I/O error")
	}
	return k.KV.SetKV(ctx, key, value)
}

// reviewOldSession borrows a runtime for lecture "a" (multi fake:
// gpu-fake-1) and then forgets the session the way a release refused for
// want of a credential does: the record stays, b.sess is nil.
func reviewOldSession(t *testing.T) *fakeEnv {
	t.Helper()
	e := newFakeEnv(t, t4())
	e.f.mu.Lock()
	e.f.multi = true
	e.f.mu.Unlock()
	if _, err := e.b.Transcribe(context.Background(), e.lecture(t, "a"), nil); err != nil {
		t.Fatal(err)
	}
	// Another runtime of the account that LectureFlow did not borrow: it
	// stays (and keeps the fake's list from being empty, which the fake
	// would answer as null instead of [] as Colab does).
	e.f.mu.Lock()
	e.f.live = append(e.f.live, "not-ours")
	e.f.mu.Unlock()
	e.b.removalsSettled()
	if ep := sessionEndpoint(t, e.kv); ep != "gpu-fake-1" {
		t.Fatalf("session record of %q, want gpu-fake-1", ep)
	}
	e.b.mu.Lock()
	e.b.sess = nil
	e.b.mu.Unlock()
	return e
}

// restart starts the next run of the app on the same database.
func reviewRestart(t *testing.T, e *fakeEnv) *Backend {
	t.Helper()
	lg, _ := newTestLogger()
	o := e.b.o
	o.KV, o.Logger, o.RunID = e.kv, lg, "run-2"
	b2, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b2.bgCancel)
	if err := b2.Startup(context.Background()); err != nil {
		t.Fatalf("Startup: %v", err)
	}
	return b2
}

// A03 / SPEC §4.7: the app ends between the colab.lost write and the new
// colab.session write. The next start still knows the old runtime and
// releases it.
func TestReviewA03CrashBetweenTheTwoWritesKeepsTheOldRuntime(t *testing.T) {
	e := reviewOldSession(t)
	ctx := context.Background()
	fk := &failSessionKV{KV: e.kv, fail: true}
	e.b.o.KV = fk
	s := &liveSession{rec: sessionRecord{Version: recordVersion, State: StateQueued, NotebookHash: "new-hash", Accelerator: "T4", RequestedAt: e.clk.Now()}}
	e.b.mu.Lock()
	e.b.sess = s
	e.b.mu.Unlock()
	e.b.persistNew(ctx, s) // the session record write fails: the state a crash leaves
	if got := lostEndpoints(t, e.kv); len(got) != 1 || got[0] != "gpu-fake-1" {
		t.Fatalf("lost endpoints %v, want gpu-fake-1", got)
	}
	if ep := sessionEndpoint(t, e.kv); ep != "gpu-fake-1" {
		t.Fatalf("session record of %q after the crash, want the old gpu-fake-1", ep)
	}
	b2 := reviewRestart(t, e)
	if live := e.f.liveEndpoints(); len(live) != 1 || live[0] != "not-ours" {
		t.Errorf("assigned %v after the next start, want only the runtime that is not ours", live)
	}
	if st := b2.Status(ctx); st.Leftover != nil {
		t.Errorf("leftover %+v after the next start released the runtime", st.Leftover)
	}
}

// A03: the colab.lost write fails, the borrowing stops; the app then ends.
// No second runtime was asked for, and the next start releases the old one.
func TestReviewA03RefusedBorrowThenRestartReleasesTheOldRuntime(t *testing.T) {
	e := reviewOldSession(t)
	ctx := context.Background()
	fk := &failLostKV{KV: e.kv}
	fk.set(true)
	e.b.o.KV = fk
	posts := e.f.count(func() int { return e.f.assignPosts })
	if _, err := e.b.acquire(ctx, e.b.Settings(), &jobProgress{b: e.b, out: func(Event) {}}); !IsBusy(err) {
		t.Fatalf("acquire: %v, want busy", err)
	}
	if n := e.f.count(func() int { return e.f.assignPosts }); n != posts {
		t.Fatalf("assign POSTs %d -> %d after the refused borrowing", posts, n)
	}
	if live := e.f.liveEndpoints(); len(live) != 2 || live[0] != "gpu-fake-1" {
		t.Fatalf("assigned %v, want the old gpu-fake-1 and not-ours", live)
	}
	reviewRestart(t, e)
	if live := e.f.liveEndpoints(); len(live) != 1 || live[0] != "not-ours" {
		t.Errorf("assigned %v after the next start, want only the runtime that is not ours", live)
	}
}

// A03: once the database works again, the next borrowing succeeds: the
// refused one leaves no session behind that would keep the backend busy.
func TestReviewA03BorrowWorksAgainAfterARefusal(t *testing.T) {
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
	jp := &jobProgress{b: e.b, out: func(Event) {}}
	if _, err := e.b.acquire(ctx, e.b.Settings(), jp); !IsBusy(err) {
		t.Fatalf("first acquire: %v, want busy", err)
	}
	if st := e.b.Status(ctx); st.State == StateQueued || st.State == StateBooting {
		t.Fatalf("state %s after the refused borrowing", st.State)
	}
	fk.set(false)
	s, err := e.b.acquire(ctx, e.b.Settings(), jp)
	if err != nil || s == nil {
		t.Fatalf("second acquire: %v", err)
	}
	if got := lostEndpoints(t, e.kv); len(got) != 1 || got[0] != "old-endpoint" {
		t.Fatalf("lost endpoints %v, want old-endpoint", got)
	}
	if ep := sessionEndpoint(t, e.kv); ep != "gpu-fake-1" {
		t.Fatalf("session record of %q, want the new gpu-fake-1", ep)
	}
}

func reviewWindowReleaseFails(t *testing.T, e *fakeEnv, reason string) {
	t.Helper()
	ctx := context.Background()
	if _, err := e.b.Transcribe(ctx, e.lecture(t, "a"), nil); err != nil {
		t.Fatal(err)
	}
	e.b.removalsSettled()
	e.f.fault(fakeFault{method: http.MethodPost, suffix: "/tun/m/unassign/gpu-fake-1", times: -1, status: 400})
	if err := e.b.release(ctx, reason); err == nil {
		t.Fatal("first release unexpectedly succeeded")
	}
}

func reviewNoCooldown(t *testing.T, e *fakeEnv, when string) {
	t.Helper()
	ctx := context.Background()
	if st := e.b.Status(ctx); st.CooldownUntil != nil {
		t.Errorf("%s: cooldown until %v", when, st.CooldownUntil)
	}
	if v, _, _ := e.kv.GetKV(ctx, KVCooldown); v != "" {
		t.Errorf("%s: stored cooldown %q", when, v)
	}
}

// A07: while the retried window release keeps failing, nothing is released
// and no cooldown is set; the runtime stays stopping (Tick retries it). The
// cooldown comes only with the release that worked, and exactly one release
// reached Colab.
func TestReviewA07NoCooldownWhileTheRetryStillFails(t *testing.T) {
	e := newFakeEnv(t, t4())
	ctx := context.Background()
	reviewWindowReleaseFails(t, e, ReleaseWindow)
	e.b.Tick(ctx)
	e.b.Tick(ctx)
	if st := e.b.Status(ctx); st.State != StateStopping {
		t.Fatalf("state %s while the release fails, want stopping", st.State)
	}
	reviewNoCooldown(t, e, "retry failed")
	if e.f.wasReleased() {
		t.Fatal("the fake was released although every unassign failed")
	}
	e.f.clearFaults()
	e.b.Tick(ctx)
	st := e.b.Status(ctx)
	if st.State != StateReleased || st.LastRelease == nil || st.LastRelease.Reason != ReleaseWindow || st.CooldownUntil == nil {
		t.Fatalf("after the retry: state %s, release %+v, cooldown %v", st.State, st.LastRelease, st.CooldownUntil)
	}
	if n := e.f.count(func() int { return e.f.unassignPosts }); n != 1 || !e.f.wasReleased() {
		t.Fatalf("unassign POSTs that went through %d, released %v", n, e.f.wasReleased())
	}
	if _, err := e.b.acquire(ctx, e.b.Settings(), &jobProgress{b: e.b, out: func(Event) {}}); Code(err) != CodeWindowCooldown {
		t.Fatalf("borrowing during the cooldown: %v (code %s)", err, Code(err))
	}
}

// A07: a retried release that began for another reason (idle) records that
// reason and sets no window cooldown.
func TestReviewA07RetriedIdleReleaseSetsNoCooldown(t *testing.T) {
	e := newFakeEnv(t, t4())
	ctx := context.Background()
	reviewWindowReleaseFails(t, e, ReleaseIdle)
	e.f.clearFaults()
	e.b.Tick(ctx)
	st := e.b.Status(ctx)
	if st.State != StateReleased || st.LastRelease == nil || st.LastRelease.Reason != ReleaseIdle {
		t.Fatalf("after the retry: state %s, release %+v", st.State, st.LastRelease)
	}
	reviewNoCooldown(t, e, "idle release retried")
}

// A07: the user's own release over a window release that failed keeps the
// user's reason (userRelease); it is recorded as before the fix.
func TestReviewA07UserReleaseOverAFailedWindowRelease(t *testing.T) {
	e := newFakeEnv(t, t4())
	ctx := context.Background()
	reviewWindowReleaseFails(t, e, ReleaseWindow)
	e.f.clearFaults()
	if err := e.b.release(ctx, ReleaseNow); err != nil {
		t.Fatalf("user release: %v", err)
	}
	st := e.b.Status(ctx)
	if st.State != StateReleased || st.LastRelease == nil || st.LastRelease.Reason != ReleaseNow {
		t.Fatalf("after the user's release: state %s, release %+v", st.State, st.LastRelease)
	}
	t.Logf("cooldown after the user's release over a failed window release: %v", st.CooldownUntil)
}
