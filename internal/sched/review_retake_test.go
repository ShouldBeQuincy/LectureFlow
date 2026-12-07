// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"context"
	"math/rand/v2"
	"os"
	"runtime/pprof"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/devices"
	"lectureflow/internal/model"
	"lectureflow/internal/state"
)

// Review of retakeSlot waiting for the scan lock (race fix 2026-12-01):
// liveness with slow scans, cancel latency behind a long holder of the scan
// lock, dispatch latency, and a stress run of every scan lock user.

// reviewSlowPower makes every scan take d longer once on is set: readPower
// runs under scanMu at the start of each scan (a slow scan, as on a large
// library).
func reviewSlowPower(o *Options, on *atomic.Bool, d time.Duration) {
	read := o.Power
	o.Power = func() devices.Power {
		if on.Load() {
			time.Sleep(d)
		}
		return read()
	}
}

// reviewPreempted starts a 2-candidate self-test of igpu, lets the first
// candidate finish and has a pipeline job on igpu preempt the second one:
// the test then waits for its device in waitDeviceFree.
func reviewPreempted(t *testing.T, de *devEnv, ft *fakeTest, igpu model.ASRDevice) model.Lecture {
	t.Helper()
	if _, err := de.s.StartDeviceTest(de.ctx, igpu.ID); err != nil {
		t.Fatal(err)
	}
	de.waitTest(igpu.ID, DeviceTestRunning)
	<-ft.started
	ft.step <- struct{}{}
	de.waitFor("second candidate", 5*time.Second, func() bool { st, _ := de.s.DeviceTest(igpu.ID); return st.Step == 2 })
	l := de.lectureOn(autoOn(igpu))
	de.s.Kick()
	de.waitRunningOn(l, igpu.ID)
	de.waitTest(igpu.ID, DeviceTestWaiting)
	return l
}

// Scans slower than their interval hold the scan lock almost all the time;
// a preempted self-test still starts over once its device is free.
func TestReviewSelfTestRetakesWhileScansAreSlow(t *testing.T) {
	igpu := devRow(model.DeviceOVGPU, 200, 1)
	ft := newFakeTest(2)
	var slow atomic.Bool
	de := newDevEnv(t, []model.ASRDevice{igpu}, func(o *Options) {
		o.DeviceTest = ft.run
		o.ScanInterval = 50 * time.Millisecond
		reviewSlowPower(o, &slow, 120*time.Millisecond)
	})
	de.start()
	l := reviewPreempted(t, de, ft, igpu)
	slow.Store(true)
	time.Sleep(400 * time.Millisecond) // scans now run back to back
	start := time.Now()
	de.asr.release(l.ID)
	de.waitFor("asr done", 10*time.Second, func() bool { return de.lj(l.ID, model.StageASR).Status == model.StatusDone })
	select {
	case <-ft.started:
		t.Logf("the self-test started over %v after its device's job was released (scans of 120 ms every 50 ms)", time.Since(start))
	case <-time.After(10 * time.Second):
		slow.Store(false)
		t.Fatal("the preempted self-test did not start over within 10 s of its device becoming free while scans were slower than their interval")
	}
	slow.Store(false)
	ft.step <- struct{}{}
	ft.step <- struct{}{}
	de.waitTest(igpu.ID, DeviceTestDone)
}

// A forced delete holds the scan lock while the lecture's job stops; a
// preempted self-test is cancelled meanwhile. Measures how long the cancel
// takes and that the test still ends cancelled (no deadlock).
func TestReviewSelfTestCancelBehindForcedDelete(t *testing.T) {
	igpu := devRow(model.DeviceOVGPU, 200, 1)
	ft := newFakeTest(2)
	de := newDevEnv(t, []model.ASRDevice{igpu}, func(o *Options) { o.DeviceTest = ft.run })
	const stopTakes = 4 * time.Second // longer than CancelWait (3 s here)
	de.asr.mu.Lock()
	de.asr.hook = func(ctx context.Context, id, dev string) error {
		<-ctx.Done()
		time.Sleep(stopTakes) // a worker that takes a while to end
		return ctx.Err()
	}
	de.asr.mu.Unlock()
	de.start()
	l := reviewPreempted(t, de, ft, igpu)
	delDone := make(chan error, 1)
	go func() { delDone <- de.s.DeleteLecture(context.Background(), l.ID, true) }()
	time.Sleep(200 * time.Millisecond) // the delete holds scanMu now
	start := time.Now()
	st, err := de.s.CancelDeviceTest(igpu.ID)
	t.Logf("CancelDeviceTest returned after %v with state %q (err %v)", time.Since(start), st.State, err)
	de.waitFor("cancelled self-test", 15*time.Second, func() bool {
		st, _ := de.s.DeviceTest(igpu.ID)
		return st.State == DeviceTestCancelled
	})
	t.Logf("state cancelled %v after the cancel", time.Since(start))
	select {
	case err := <-delDone:
		t.Logf("forced delete returned %v, %v after the cancel", err, time.Since(start))
	case <-time.After(20 * time.Second):
		t.Fatal("the forced delete did not return")
	}
}

// A new lecture's prep is dispatched while a preempted self-test keeps
// trying to take its slot back and scans are slower than their interval.
func TestReviewDispatchLatencyWithRetryingSelfTest(t *testing.T) {
	igpu := devRow(model.DeviceOVGPU, 200, 1)
	ft := newFakeTest(2)
	var slow atomic.Bool
	de := newDevEnv(t, []model.ASRDevice{igpu}, func(o *Options) {
		o.DeviceTest = ft.run
		o.ScanInterval = 50 * time.Millisecond
		reviewSlowPower(o, &slow, 120*time.Millisecond)
	})
	de.start()
	l := reviewPreempted(t, de, ft, igpu)
	slow.Store(true)
	time.Sleep(400 * time.Millisecond)
	var lat []time.Duration
	for range 6 {
		start := time.Now()
		l2 := de.lectureOn(autoOn(igpu))
		de.s.Kick()
		de.waitFor("prep done", 10*time.Second, func() bool { return de.lj(l2.ID, model.StagePrep).Status == model.StatusDone })
		lat = append(lat, time.Since(start))
	}
	slow.Store(false)
	slices.Sort(lat)
	t.Logf("prep dispatch latency (scans of 120 ms every 50 ms, a self-test retrying): %v; median %v, max %v", lat, lat[len(lat)/2], lat[len(lat)-1])
	if lat[len(lat)-1] > 3*time.Second {
		t.Errorf("a prep waited %v to be dispatched", lat[len(lat)-1])
	}
	de.asr.release(l.ID)
}

// Every user of the scan lock at once (scans, forced deletes, reruns,
// PauseDispatch, the global and device pauses with cancel) while self-tests
// yield to pipeline jobs and take their slots back: everything keeps moving
// and the scheduler shuts down in time.
func TestReviewRetakeStressNoDeadlock(t *testing.T) {
	cuda, igpu := devRow(model.DeviceCUDA0, 300, 1), devRow(model.DeviceOVGPU, 400, 1)
	var befores, waited, attempts, started atomic.Int64
	quick := func(ctx context.Context, dev model.ASRDevice, env DeviceTestEnv) (model.DeviceBenchmark, error) {
		attempts.Add(1)
		b := model.DeviceBenchmark{Version: model.BenchmarkVersion, Status: model.BenchmarkDone, Results: []model.BenchmarkResult{}}
		for range 20 {
			t0 := time.Now()
			err := env.BeforeCandidate(ctx)
			befores.Add(1)
			if time.Since(t0) > 4*time.Millisecond {
				waited.Add(1)
			}
			if err != nil {
				b.Status = model.BenchmarkCancelled
				return b, nil
			}
			select {
			case <-time.After(15 * time.Millisecond):
				b.Results = append(b.Results, model.BenchmarkResult{Model: "large-v3-turbo", Precision: model.PrecisionFP16, OK: true, RTF: 0.1})
			case <-ctx.Done():
				b.Status = model.BenchmarkCancelled
				return b, nil
			}
		}
		return b, nil
	}
	de := newDevEnv(t, []model.ASRDevice{cuda, igpu}, func(o *Options) {
		o.DeviceTest = quick
		o.DeleteWait = 2 * time.Second
	})
	de.asr.mu.Lock()
	de.asr.hook = func(ctx context.Context, id, dev string) error {
		select {
		case <-time.After(time.Duration(5+rand.IntN(25)) * time.Millisecond):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	de.asr.mu.Unlock()
	de.start()

	var mu sync.Mutex
	var lectures []string
	pick := func() string {
		mu.Lock()
		defer mu.Unlock()
		if len(lectures) == 0 {
			return ""
		}
		return lectures[rand.IntN(len(lectures))]
	}
	launch := func() {
		mu.Lock()
		n := len(lectures)
		mu.Unlock()
		if n >= 12 { // a bounded library: scans stay short enough to interleave
			return
		}
		snap := autoOn(igpu)
		switch rand.IntN(3) {
		case 0:
			snap = fixedOn(cuda)
		case 1:
			snap = fixedOn(igpu) // no other device: preempts igpu's self-test
		}
		l := model.Lecture{ID: db.NewID(), CourseID: de.course.ID, Title: "L", MediaPath: "m.mp4"}
		if err := de.st.CreateLecture(context.Background(), l); err != nil {
			return
		}
		snaps, err := de.s.set.CurrentSnapshots()
		if err != nil {
			return
		}
		snaps[model.StageASR] = model.MarshalSnapshot(snap)
		if state.Launch(context.Background(), de.st, l.ID, snaps) == nil {
			mu.Lock()
			lectures = append(lectures, l.ID)
			mu.Unlock()
			de.s.Kick()
		}
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	counts := map[string]*atomic.Int64{}
	loop := func(name string, every time.Duration, op func()) {
		c := &atomic.Int64{}
		counts[name] = c
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				case <-time.After(every):
				}
				op()
				c.Add(1)
			}
		}()
	}
	ctx := context.Background()
	loop("start tests", 10*time.Millisecond, func() {
		for _, id := range []string{model.DeviceOVGPU, model.DeviceCUDA0} {
			if _, err := de.s.StartDeviceTest(ctx, id); err == nil {
				started.Add(1)
			}
		}
	})
	loop("cancel test", 700*time.Millisecond, func() { de.s.CancelDeviceTest(model.DeviceOVGPU) })
	loop("launch", 40*time.Millisecond, launch)
	loop("forced delete", 100*time.Millisecond, func() {
		if id := pick(); id != "" && de.s.DeleteLecture(ctx, id, true) == nil {
			mu.Lock()
			lectures = slices.DeleteFunc(lectures, func(x string) bool { return x == id })
			mu.Unlock()
		}
	})
	loop("rerun asr", 80*time.Millisecond, func() {
		if id := pick(); id != "" {
			de.s.Rerun(ctx, model.ScopeLecture, id, model.StageASR, "")
		}
	})
	loop("pause dispatch", 40*time.Millisecond, func() {
		resume := de.s.PauseDispatch()
		time.Sleep(3 * time.Millisecond)
		resume()
	})
	loop("gpu pause with cancel", 1500*time.Millisecond, func() {
		de.s.SetGPUPaused(true, true)
		time.Sleep(5 * time.Millisecond)
		de.s.SetGPUPaused(false, false)
	})
	loop("power flip", 500*time.Millisecond, func() {
		// The charger is pulled and plugged back in: on battery the policy
		// cancels the tests it no longer allows; on a laptop on AC only one
		// device is active, so tests yield to work on the other device.
		de.power.set(onBattery)
		time.Sleep(40 * time.Millisecond)
		de.power.set(onACLaptop)
		time.Sleep(150 * time.Millisecond)
		de.power.set(devices.Power{})
	})
	loop("device pause with cancel", 1100*time.Millisecond, func() {
		de.s.SetDevicePaused(model.DeviceOVGPU, true, true)
		time.Sleep(5 * time.Millisecond)
		de.s.SetDevicePaused(model.DeviceOVGPU, false, false)
	})

	time.Sleep(8 * time.Second)
	close(stop)
	joined := make(chan struct{})
	go func() {
		wg.Wait()
		close(joined)
	}()
	select {
	case <-joined:
	case <-time.After(60 * time.Second):
		pprof.Lookup("goroutine").WriteTo(os.Stderr, 2)
		t.Fatal("the stress loops did not end within 60 s (deadlock?)")
	}
	for name, c := range counts {
		t.Logf("%s: %d", name, c.Load())
	}
	t.Logf("BeforeCandidate calls %d, of which %d waited for the device; %d tests started, %d attempts (restarts after a preemption: %d)",
		befores.Load(), waited.Load(), started.Load(), attempts.Load(), attempts.Load()-started.Load())
	if waited.Load() == 0 && attempts.Load() <= started.Load() {
		t.Error("no self-test ever yielded and took its slot back: the stress did not exercise retakeSlot")
	}
	if !de.s.Shutdown(20 * time.Second) {
		pprof.Lookup("goroutine").WriteTo(os.Stderr, 2)
		t.Fatal("the scheduler did not shut down within 20 s")
	}
}
