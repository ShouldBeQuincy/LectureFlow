// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"context"
	"math/rand/v2"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/model"
)

// Review, round 2, of scanLock (the FIFO scan lock with a cancellable wait):
// mutual exclusion, FIFO order, a grant racing a cancel, Unlock of an
// unlocked lock; and in the scheduler, cancel during a forced delete and
// the wait of control operations behind self-tests.

// reviewQueued waits until l has n waiters.
func reviewQueued(t *testing.T, l *scanLock, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		l.mu.Lock()
		got := len(l.waiters)
		l.mu.Unlock()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d waiters, want %d", got, n)
		}
		runtime.Gosched()
	}
}

// reviewFree reports whether l is free with an empty queue.
func reviewFree(l *scanLock) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.held && len(l.waiters) == 0
}

// Lock, LockContext (often cancelled while waiting) and TryLock from 16
// goroutines: never two holders (a plain counter under -race and an
// atomic check), and the lock ends free.
func TestReview2ScanLockMutualExclusion(t *testing.T) {
	var l scanLock
	var inside atomic.Int32
	var overlaps atomic.Int32
	counter := 0
	var cancelled atomic.Int64
	var wg sync.WaitGroup
	for w := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(w), 7))
			for range 400 {
				got := false
				switch r.IntN(3) {
				case 0:
					l.Lock()
					got = true
				case 1:
					ctx, cancel := context.WithTimeout(context.Background(), time.Duration(r.IntN(300))*time.Microsecond)
					got = l.LockContext(ctx)
					cancel()
					if !got {
						cancelled.Add(1)
					}
				default:
					got = l.TryLock()
				}
				if !got {
					continue
				}
				if inside.Add(1) != 1 {
					overlaps.Add(1)
				}
				counter++
				if r.IntN(4) == 0 {
					runtime.Gosched()
				}
				inside.Add(-1)
				l.Unlock()
			}
		}()
	}
	wg.Wait()
	t.Logf("%d critical sections, %d cancelled waits", counter, cancelled.Load())
	if overlaps.Load() != 0 {
		t.Fatalf("%d overlapping holders", overlaps.Load())
	}
	if !reviewFree(&l) {
		t.Fatal("the lock did not end free with an empty queue")
	}
}

// Twenty waiters (Lock and LockContext alternately) get the lock in the
// order they queued; TryLock never barges past them.
func TestReview2ScanLockFIFOMany(t *testing.T) {
	var l scanLock
	l.Lock()
	var order []int // appended under l
	var wg sync.WaitGroup
	for i := 1; i <= 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				l.Lock()
			} else if !l.LockContext(context.Background()) {
				t.Errorf("waiter %d: LockContext failed without a cancel", i)
				return
			}
			order = append(order, i)
			l.Unlock()
		}()
		reviewQueued(t, &l, i)
	}
	if l.TryLock() {
		t.Fatal("TryLock barged past 20 waiters")
	}
	l.Unlock()
	wg.Wait()
	want := make([]int, 20)
	for i := range want {
		want[i] = i + 1
	}
	if !slices.Equal(order, want) {
		t.Fatalf("acquisition order %v", order)
	}
	if !reviewFree(&l) {
		t.Fatal("the lock did not end free")
	}
}

// The holder's Unlock and the waiter's cancel at the same moment, many
// times: the waiter either holds the lock (and nobody else) or not, and
// once it is done the lock is free with an empty queue: never lost to a
// cancelled waiter, never given twice.
func TestReview2ScanLockGrantCancelRace(t *testing.T) {
	const rounds = 5000
	var won, lost int
	for i := range rounds {
		var l scanLock
		l.Lock()
		ctx, cancel := context.WithCancel(context.Background())
		res := make(chan bool, 1)
		go func() { res <- l.LockContext(ctx) }()
		reviewQueued(t, &l, 1)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); <-start; l.Unlock() }()
		go func() { defer wg.Done(); <-start; cancel() }()
		close(start)
		wg.Wait()
		var got bool
		select {
		case got = <-res:
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: LockContext did not return", i)
		}
		if got {
			won++
			if l.TryLock() {
				t.Fatalf("round %d: the lock was free while the waiter held it", i)
			}
			l.Unlock()
		} else {
			lost++
		}
		if !reviewFree(&l) {
			l.mu.Lock()
			held, n := l.held, len(l.waiters)
			l.mu.Unlock()
			t.Fatalf("round %d (acquired %v): lock left held=%v with %d waiters", i, got, held, n)
		}
	}
	t.Logf("%d rounds: the waiter kept the lock %d times, gave it up %d times", rounds, won, lost)
}

func TestReview2ScanLockUnlockOfUnlockedPanics(t *testing.T) {
	var l scanLock
	defer func() {
		if recover() == nil {
			t.Fatal("Unlock of an unlocked scanLock did not panic")
		}
	}()
	l.Unlock()
}

// The scenario of round 1's P2-2 through the real forced delete: the delete
// holds the scan lock for seconds while the lecture's job stops; a
// preempted self-test cancelled meanwhile reports its final state at once.
func TestReview2CancelBehindForcedDeleteReturnsFinalState(t *testing.T) {
	igpu := devRow(model.DeviceOVGPU, 200, 1)
	ft := newFakeTest(2)
	de := newDevEnv(t, []model.ASRDevice{igpu}, func(o *Options) { o.DeviceTest = ft.run })
	de.asr.mu.Lock()
	de.asr.hook = func(ctx context.Context, id, dev string) error {
		<-ctx.Done()
		time.Sleep(4 * time.Second)
		return ctx.Err()
	}
	de.asr.mu.Unlock()
	de.start()
	l := reviewPreempted(t, de, ft, igpu)
	delDone := make(chan error, 1)
	go func() { delDone <- de.s.DeleteLecture(context.Background(), l.ID, true) }()
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	st, err := de.s.CancelDeviceTest(igpu.ID)
	took := time.Since(start)
	t.Logf("CancelDeviceTest during the forced delete: %q after %v (err %v)", st.State, took, err)
	if err != nil || st.State != DeviceTestCancelled || took > time.Second {
		t.Errorf("CancelDeviceTest returned %q, err %v, after %v; want cancelled at once", st.State, err, took)
	}
	select {
	case err := <-delDone:
		if err != nil {
			t.Errorf("forced delete: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the forced delete did not return")
	}
}

// Control operations queue behind self-tests that keep trying to take
// their slots back, with scans slower than their interval: how long a
// PauseDispatch and a delete of a draft wait for the scan lock.
func TestReview2ControlOpsBehindRetryingSelfTests(t *testing.T) {
	cuda, igpu := devRow(model.DeviceCUDA0, 300, 1), devRow(model.DeviceOVGPU, 400, 1)
	fts := map[string]*fakeTest{model.DeviceCUDA0: newFakeTest(2), model.DeviceOVGPU: newFakeTest(2)}
	var slow atomic.Bool
	de := newDevEnv(t, []model.ASRDevice{cuda, igpu}, func(o *Options) {
		o.DeviceTest = func(ctx context.Context, dev model.ASRDevice, env DeviceTestEnv) (model.DeviceBenchmark, error) {
			return fts[dev.ID].run(ctx, dev, env)
		}
		o.ScanInterval = 50 * time.Millisecond
		reviewSlowPower(o, &slow, 120*time.Millisecond)
	})
	de.start()
	for _, d := range []model.ASRDevice{cuda, igpu} {
		ft := fts[d.ID]
		if _, err := de.s.StartDeviceTest(de.ctx, d.ID); err != nil {
			t.Fatal(err)
		}
		de.waitTest(d.ID, DeviceTestRunning)
		<-ft.started
		ft.step <- struct{}{}
		de.waitFor("second candidate of "+d.ID, 5*time.Second, func() bool { st, _ := de.s.DeviceTest(d.ID); return st.Step == 2 })
	}
	lc, li := de.lectureOn(fixedOn(cuda)), de.lectureOn(fixedOn(igpu))
	de.s.Kick()
	de.waitRunningOn(lc, cuda.ID)
	de.waitRunningOn(li, igpu.ID)
	de.waitTest(cuda.ID, DeviceTestWaiting)
	de.waitTest(igpu.ID, DeviceTestWaiting)
	slow.Store(true)
	time.Sleep(400 * time.Millisecond)
	var pause, del []time.Duration
	for range 6 {
		start := time.Now()
		resume := de.s.PauseDispatch()
		pause = append(pause, time.Since(start))
		resume()
		time.Sleep(30 * time.Millisecond)
	}
	for range 3 {
		d := de.draft()
		start := time.Now()
		if err := de.s.DeleteLecture(de.ctx, d.ID, false); err != nil {
			t.Fatal(err)
		}
		del = append(del, time.Since(start))
	}
	slow.Store(false)
	slices.Sort(pause)
	slices.Sort(del)
	t.Logf("scans of 120 ms every 50 ms, two self-tests retrying: PauseDispatch waited %v; delete of a draft %v", pause, del)
	if pause[len(pause)-1] > 2*time.Second || del[len(del)-1] > 2*time.Second {
		t.Errorf("a control operation waited too long: PauseDispatch max %v, delete max %v", pause[len(pause)-1], del[len(del)-1])
	}
	de.asr.release(lc.ID)
	de.asr.release(li.ID)
}
