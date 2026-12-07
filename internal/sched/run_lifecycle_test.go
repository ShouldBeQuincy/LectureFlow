// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/colab"
	"lectureflow/internal/db"
	"lectureflow/internal/devices"
	"lectureflow/internal/model"
	"lectureflow/internal/state"
)

// Exercise the component manager's in-use check concurrently with the
// scheduler refreshing the registered job after its start transaction.
func TestWorkerUsesWhileJobsStart(t *testing.T) {
	g := newGate()
	e := newEnv(t, nil, &fakeStage{name: model.StagePrep, res: ResourceCPU, run: g.run})
	const lectures = 24
	for i := 0; i < lectures; i++ {
		e.lecture()
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200000; i++ { // bounded
			select {
			case <-stop:
				return
			default:
			}
			_ = e.s.WorkerUses()
		}
	}()
	e.start()
	// Four CPU slots: let the runs go through in turns so start() runs 24 times.
	deadline := time.Now().Add(10 * time.Second)
	released := false
	for time.Now().Before(deadline) {
		if _, _, runs := g.stats(); runs >= 4 && !released {
			close(g.release) // every later run returns at once
			released = true
		}
		if _, _, runs := g.stats(); runs >= lectures {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	if _, _, runs := g.stats(); runs < lectures {
		t.Fatalf("only %d of %d prep runs started", runs, lectures)
	}
}

// failingDoneStore is the scheduler's store whose running → done write fails
// while fail is set (a transient database error: disk full, SQLITE_BUSY
// from another program holding the file past busy_timeout, an I/O error).
type failingDoneStore struct {
	db.Store
	fail  *atomic.Bool
	fails *atomic.Int32
}

func (s failingDoneStore) CASJobStatus(ctx context.Context, jobID, from, to string, f db.JobFinish) (bool, error) {
	if from == model.StatusRunning && to == model.StatusDone && s.fail.Load() {
		s.fails.Add(1)
		return false, errors.New("database is locked (SQLITE_BUSY)")
	}
	return s.Store.CASJobStatus(ctx, jobID, from, to, f)
}

// A transient database failure must not leave a running job without an owner.
func TestFinishRetriesDoneWrite(t *testing.T) {
	var fail atomic.Bool
	var fails atomic.Int32
	fail.Store(true)
	e := newEnvOpts(t, nil, func(o *Options) { o.Store = failingDoneStore{Store: o.Store, fail: &fail, fails: &fails} },
		instant(model.StagePrep, ResourceCPU))
	l := e.lecture()
	e.start()
	e.waitFor("the failed running→done write", 5*time.Second, func() bool { return fails.Load() >= 1 })
	if tracked := e.s.RunningJobs(); len(tracked) != 1 || tracked[0] != e.lj(l.ID, model.StagePrep).ID {
		t.Fatalf("run not tracked during final write retries: %v", tracked)
	}
	fail.Store(false) // the database is fine again
	e.waitFor("the run to be dropped by the scheduler", 5*time.Second, func() bool { return len(e.s.RunningJobs()) == 0 })

	// Three seconds of scans (5 ms each) and flushes later:
	time.Sleep(3 * time.Second)
	j := e.lj(l.ID, model.StagePrep)
	tracked := len(e.s.RunningJobs())
	cancelErr := e.s.Cancel(j.ID)
	delErr := e.s.DeleteLecture(e.ctx, l.ID, true)
	if j.Status != model.StatusDone || j.Attempt != 0 || tracked != 0 || !errors.Is(cancelErr, state.ErrConflict) || delErr != nil {
		t.Fatalf("job %s is %q in the database 3 s after its stage returned, with %d runs tracked by the scheduler "+
			"(the write failed %d time(s), then the database worked): expected done without a stage retry.\n"+
			"  Cancel:               %v\n  DeleteLecture(force): %v\n  ErrConflict=%v ErrBusy=%v",
			j.ID, j.Status, tracked, fails.Load(), cancelErr, delErr,
			errors.Is(cancelErr, state.ErrConflict), errors.Is(delErr, state.ErrBusy))
	}
}

// TestControlStress (run with -race): jobs start, run and end on the
// three pools while the read-only views and the control operations the API
// calls run from other goroutines. It asserts nothing about the outcome but
// that everything returns in time; the race detector does the rest.
func TestControlStress(t *testing.T) {
	short := func(ctx context.Context, id string, progress func(float64)) error {
		for i := 0; i < 5; i++ {
			progress(float64(i) / 5)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Millisecond):
			}
		}
		return nil
	}
	var e *env
	api := func(ctx context.Context, id string, progress func(float64)) error {
		for i := 0; i < 3; i++ {
			rel, err := e.s.Pool().Acquire(ctx, "deepseek")
			if err != nil {
				return err
			}
			ReportUsage(ctx, 10, 5, 0)
			UpdateStats(ctx, func(st *model.JobStats) { st.Note = "n" })
			progress(float64(i) / 3)
			rel()
		}
		return nil
	}
	e = newEnv(t, nil,
		&fakeStage{name: model.StagePrep, res: ResourceCPU, run: short},
		&fakeStage{name: model.StageASR, res: ResourceGPU, run: short},
		&fakeStage{name: model.StageSummary, res: ResourceAPI, run: api},
		&fakeStage{name: model.StageRepair, res: ResourceAPI, run: api},
		&fakeStage{name: model.StageTranslate, res: ResourceAPI, run: api},
		&fakeStage{name: model.StageExport, res: ResourceCPU, run: short},
	)
	var ls []model.Lecture
	for i := 0; i < 12; i++ {
		ls = append(ls, e.lecture())
	}
	e.start()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	spin := func(fn func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100000 && ctx.Err() == nil; i++ { // bounded
				fn(i)
				time.Sleep(time.Millisecond)
			}
		}()
	}
	spin(func(int) {
		_ = e.s.RunningJobs()
		_, _, _ = e.s.GPUSlots()
		_ = e.s.APIStatus()
		_ = e.s.ProviderWaits()
	})
	spin(func(int) { _ = e.s.GPUStatus(ctx); _ = e.s.PowerStatus(); _ = e.s.DispatchPaused() })
	spin(func(i int) {
		l := ls[i%len(ls)]
		jobs, err := e.st.ListCurrentJobs(ctx, model.ScopeLecture, l.ID)
		if err != nil {
			return
		}
		for _, j := range jobs {
			_ = e.s.WaitingFor(j)
		}
	})
	spin(func(i int) {
		if i%40 != 7 {
			return
		}
		resume := e.s.PauseDispatch()
		time.Sleep(3 * time.Millisecond)
		resume()
	})
	spin(func(i int) {
		if i%25 != 3 {
			return
		}
		l := ls[i%len(ls)]
		for _, stage := range []string{model.StageSummary, model.StageTranslate} {
			_ = e.s.DoAction(ctx, model.ScopeLecture, l.ID, stage, model.ActionCancel)
			_ = e.s.DoAction(ctx, model.ScopeLecture, l.ID, stage, model.ActionRetry)
		}
	})
	spin(func(i int) {
		if i%30 != 11 {
			return
		}
		l := ls[i%len(ls)]
		_ = e.s.DoAction(ctx, model.ScopeLecture, l.ID, model.StagePrep, model.ActionRerun)
		e.s.RequestIncrementalTranslate(l.ID)
		_, _ = e.s.CheckStale(ctx, l.ID)
	})
	spin(func(i int) {
		if i%200 != 150 {
			return
		}
		_ = e.s.SetGPUPaused(true, true)
		_ = e.s.SetGPUPaused(false, false)
	})
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("control operations did not return within 30 s (deadlock?)")
	}
	// A forced delete of half the lectures while the rest still runs.
	for i, l := range ls {
		if i%2 == 0 {
			if err := e.s.DeleteLecture(e.ctx, l.ID, true); err != nil && !errors.Is(err, db.ErrNotFound) {
				t.Errorf("forced delete of lecture %d: %v", i, err)
			}
		}
	}
	stopped := make(chan struct{})
	go func() { e.s.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(20 * time.Second):
		t.Fatal("Stop did not return within 20 s")
	}
}

// TestProviderHoldStress (run with -race): twelve jobs of one
// subscription provider whose answers switch between a plan limit (with a
// near reset time, with none), a sign-in that needs the user, a transient
// error and success, while the user resumes the provider, cancels and
// retries jobs, and the views are read. Then the provider answers for
// good and is resumed once: every job must end done (none left queued
// behind a hold nobody ends, none failed by a wait signal, none running
// for good), and no job may have been started more often than the number
// of resumes allows (a requeue loop).
func TestProviderHoldStress(t *testing.T) {
	se := newSubEnv(t, nil)
	var phase atomic.Int32 // 0: mixed answers, 1: always ok
	se.setOutcome(func(jobID string, n int32) error {
		if phase.Load() == 1 {
			return nil
		}
		switch n % 5 {
		case 0:
			return PlanLimit("sub1", time.Time{}, "", planErr("llm.sub.plan_limit"))
		case 1:
			return PlanLimit("sub1", time.Now().Add(30*time.Second), "", planErr("llm.sub.plan_limit"))
		case 2:
			return ProviderAuth("sub1", planErr("llm.sub.sign_in_needed"))
		case 3:
			return errors.New("transient: connection reset")
		}
		return nil
	})
	var ms []model.Material
	for i := 0; i < 12; i++ {
		ms = append(ms, se.material("m"+string(rune('a'+i))+".pdf"))
	}
	se.start()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	var resumes atomic.Int32
	spin := func(fn func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100000 && ctx.Err() == nil; i++ { // bounded
				fn(i)
				time.Sleep(time.Millisecond)
			}
		}()
	}
	spin(func(i int) {
		if i%20 == 9 {
			resumes.Add(1)
			se.s.ResumeProvider("sub1")
		}
	})
	spin(func(i int) {
		_ = se.s.ProviderWaits()
		for _, m := range ms {
			if j, err := se.st.GetCurrentJob(ctx, model.ScopeMaterial, m.ID, model.StageMaterialExtract); err == nil {
				_ = se.s.WaitingFor(j)
			}
		}
	})
	spin(func(i int) {
		if i%35 != 17 {
			return
		}
		m := ms[i%len(ms)]
		_ = se.s.DoAction(ctx, model.ScopeMaterial, m.ID, model.StageMaterialExtract, model.ActionCancel)
		_ = se.s.DoAction(ctx, model.ScopeMaterial, m.ID, model.StageMaterialExtract, model.ActionRetry)
	})
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("operations did not return within 30 s (deadlock?)")
	}
	sentMixed := se.sends.Load()
	// The provider answers from now on; the user ends its wait once, and
	// retries what the stress left failed (a transient error's retries used
	// up) or cancelled.
	phase.Store(1)
	deadline := time.Now().Add(20 * time.Second)
	var left []string
	for round := 0; time.Now().Before(deadline); round++ {
		if round%100 == 0 { // every second: a wait registered by a request still in flight when phase changed
			se.s.ResumeProvider("sub1")
		}
		left = left[:0]
		for _, m := range ms {
			j := se.mjob(m)
			switch j.Status {
			case model.StatusDone:
				continue
			case model.StatusFailed, model.StatusCancelled:
				_ = se.s.DoAction(se.ctx, model.ScopeMaterial, m.ID, model.StageMaterialExtract, model.ActionRetry)
			}
			left = append(left, m.Filename+":"+j.Status+"/"+se.s.WaitingFor(j))
		}
		if len(left) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(left) > 0 {
		t.Fatalf("after the provider answered and was resumed, %d jobs did not end done within 20 s: %v\nprovider waits: %+v",
			len(left), left, se.s.ProviderWaits())
	}
	// No requeue loop: while the answers were mixed, a request went out only
	// as a trial after a resume (or at the start), as a job's transient
	// retry, or while the provider was verified. A loop would send
	// thousands in 3 s (scans every 5 ms).
	if max := int32(12*3) + resumes.Load()*12; sentMixed > max {
		t.Fatalf("%d requests were sent in 3 s of mixed answers with %d resumes (more than %d): jobs are restarted in a loop",
			sentMixed, resumes.Load(), max)
	}
	t.Logf("requests sent during the mixed phase: %d, resumes: %d", sentMixed, resumes.Load())
}

// TestDeviceStress (run with -race): asr jobs on two devices while
// the power reading flips (the policy interrupts and requeues runs), device
// self-tests start, yield and are cancelled, devices are paused, and the
// device views are read. Everything must return in time; at the end, once
// the machine is on AC and nothing is paused, every asr job is done
// (nothing is left queued or running for good).
func TestDeviceStress(t *testing.T) {
	cuda, npu := devRow(model.DeviceCUDA0, 1, 1), devRow(model.DeviceOVNPU, 2, 1)
	ft := newFakeTest(2)
	de := newDevEnv(t, []model.ASRDevice{cuda, npu}, func(o *Options) { o.DeviceTest = ft.run })
	de.power.set(onACLaptop)
	var ls []model.Lecture
	for i := 0; i < 8; i++ {
		ls = append(ls, de.lectureOn(autoOn(cuda)))
	}
	de.asr.mu.Lock()
	de.asr.hook = func(ctx context.Context, lectureID, device string) error {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(15 * time.Millisecond):
			return nil
		}
	}
	de.asr.mu.Unlock()
	de.start()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	spin := func(fn func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100000 && ctx.Err() == nil; i++ { // bounded
				fn(i)
				time.Sleep(time.Millisecond)
			}
		}()
	}
	spin(func(int) { _ = de.s.DeviceStatuses(); _ = de.s.PowerStatus(); _, _, _ = de.s.GPUSlots() })
	spin(func(i int) {
		_, _ = de.s.DeviceTest(model.DeviceCUDA0)
		_ = de.s.DevicePaused(model.DeviceOVNPU)
		for _, l := range ls {
			if j, err := de.st.GetCurrentJob(ctx, model.ScopeLecture, l.ID, model.StageASR); err == nil {
				_ = de.s.WaitingFor(j)
			}
		}
	})
	spin(func(i int) {
		switch i % 60 {
		case 10:
			de.power.set(onBattery)
		case 40:
			de.power.set(onACLaptop)
		}
	})
	spin(func(i int) {
		switch i % 90 {
		case 5:
			_, _ = de.s.StartDeviceTest(ctx, model.DeviceOVNPU)
		case 50:
			_, _ = de.s.CancelDeviceTest(model.DeviceOVNPU)
		case 70:
			_ = de.s.SetDevicePaused(model.DeviceCUDA0, true, true)
		case 80:
			_ = de.s.SetDevicePaused(model.DeviceCUDA0, false, false)
		}
	})
	spin(func(i int) { // lets a self-test's candidates end
		select {
		case ft.step <- struct{}{}:
		default:
		}
		select {
		case <-ft.started:
		default:
		}
	})
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("device operations did not return within 30 s (deadlock?)")
	}
	// Settle: AC, nothing paused, no self-test.
	de.power.set(onACLaptop)
	_ = de.s.SetDevicePaused(model.DeviceCUDA0, false, false)
	_, _ = de.s.CancelDeviceTest(model.DeviceOVNPU)
	drain := make(chan struct{})
	go func() { // a cancelled test may still be sending
		for {
			select {
			case <-drain:
				return
			case <-ft.started:
			case ft.step <- struct{}{}:
			}
		}
	}()
	defer close(drain)
	deadline := time.Now().Add(20 * time.Second)
	var left []string
	for time.Now().Before(deadline) {
		left = left[:0]
		for _, l := range ls {
			j := de.lj(l.ID, model.StageASR)
			// cancelled: the device pause with cancelRunning is a user cancel
			if j.Status != model.StatusDone && j.Status != model.StatusCancelled {
				left = append(left, j.Status+"/"+de.s.WaitingFor(j))
			}
		}
		if len(left) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(left) > 0 {
		t.Fatalf("%d asr jobs did not end (done or cancelled) within 20 s after the stress (status/waiting_for): %v", len(left), left)
	}
}

// A failed final stats write retries the same snapshot, without re-running
// the stage or charging its token usage to the job a second time.
type flakyFinalStatsStore struct {
	db.Store
	writes atomic.Int32
}

func (s *flakyFinalStatsStore) SetJobStats(ctx context.Context, id string, st model.JobStats) error {
	if st.Note == "final stats fixture" && s.writes.Add(1) == 1 {
		return errors.New("transient stats write")
	}
	return s.Store.SetJobStats(ctx, id, st)
}

func TestFinishRetriesFinalStatsOnce(t *testing.T) {
	store := new(flakyFinalStatsStore)
	var runs atomic.Int32
	stage := &fakeStage{name: model.StagePrep, res: ResourceCPU, run: func(ctx context.Context, _ string, _ func(float64)) error {
		runs.Add(1)
		ReportUsage(ctx, 11, 5, 3)
		UpdateStats(ctx, func(st *model.JobStats) { st.Note = "final stats fixture" })
		return nil
	}}
	e := newEnvOpts(t, nil, func(o *Options) { store.Store = o.Store; o.Store = store; o.ProgressMinInterval = time.Hour }, stage)
	l := e.lecture()
	e.start()
	j := e.waitStatus(l.ID, model.StagePrep, model.StatusDone)
	if store.writes.Load() != 2 || runs.Load() != 1 || j.Attempt != 0 || j.Stats.Note != "final stats fixture" || j.Stats.PromptTokens != 11 || j.Stats.CompletionTokens != 5 {
		t.Fatalf("writes=%d runs=%d attempt=%d stats=%+v", store.writes.Load(), runs.Load(), j.Attempt, j.Stats)
	}
}

func TestUntrackedRunRecoveryAfterExhaustedWrites(t *testing.T) {
	var fail atomic.Bool
	var fails atomic.Int32
	fail.Store(true)
	e := newEnvOpts(t, nil, func(o *Options) { o.Store = failingDoneStore{Store: o.Store, fail: &fail, fails: &fails} }, instant(model.StagePrep, ResourceCPU))
	l := e.lecture()
	// An interrupted last attempt must stay failed (startup policy).
	j := e.lj(l.ID, model.StagePrep)
	e.drive(j.ID, db.JobFinish{}, model.StatusQueued, model.StatusRunning)
	for range model.MaxAutoRetries {
		ok, err := state.FailJob(e.ctx, e.st, j.ID, "test interruption", true)
		if err != nil || !ok {
			t.Fatalf("setting up attempts: %v %v", ok, err)
		}
		if e.lj(l.ID, model.StagePrep).Attempt < model.MaxAutoRetries {
			e.drive(j.ID, db.JobFinish{}, model.StatusRunning)
		}
	}
	e.start()
	j = e.waitStatus(l.ID, model.StagePrep, model.StatusFailed)
	if fails.Load() != 4 || j.Attempt != model.MaxAutoRetries || j.Error == nil || *j.Error != model.ErrInterruptedByRestart {
		t.Fatalf("attempt=%d final_error=%v failed_writes=%d", j.Attempt, j.Error, fails.Load())
	}
}

// Fail one CAS, including inside the transaction used for two-edge requeues.
type failFinishEdge struct {
	db.Store
	from, to string
	calls    *atomic.Int32
}

func (s failFinishEdge) Tx(ctx context.Context, fn func(db.Store) error) error {
	return s.Store.Tx(ctx, func(tx db.Store) error {
		s.Store = tx
		return fn(s)
	})
}

func (s failFinishEdge) CASJobStatus(ctx context.Context, id, from, to string, f db.JobFinish) (bool, error) {
	if from == s.from && to == s.to && s.calls.Add(1) == 1 {
		return false, errors.New("transient final transition")
	}
	return s.Store.CASJobStatus(ctx, id, from, to, f)
}

func TestFinishRetriesOutcomeWithoutRepeatingEffects(t *testing.T) {
	for _, tc := range []struct {
		name, from, to, outcome string
		attempt                 int
		err                     error
	}{
		{"cancel", model.StatusRunning, model.StatusCancelled, model.StatusCancelled, 0, context.Canceled},
		{"remote", model.StatusFailed, model.StatusQueued, model.StatusQueued, 1, colab.NewBusyError()},
		{"power", model.StatusFailed, model.StatusQueued, model.StatusQueued, 1, ErrPowerSuspend},
		{"provider", model.StatusFailed, model.StatusQueued, model.StatusQueued, 0, ProviderAuth("fixture", planErr("llm.sub.sign_in_needed"))},
		{"retry", model.StatusFailed, model.StatusQueued, model.StatusQueued, 1, errors.New("retry fixture")},
		{"permanent", model.StatusRunning, model.StatusFailed, model.StatusFailed, 0, Permanent(errors.New("permanent fixture"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			e := newEnvOpts(t, nil, func(o *Options) { o.Store = failFinishEdge{o.Store, tc.from, tc.to, &calls} })
			l := e.lecture()
			stage := model.StagePrep
			if tc.name == "remote" || tc.name == "power" {
				stage = model.StageASR
			}
			j := e.lj(l.ID, stage)
			e.drive(j.ID, db.JobFinish{}, model.StatusQueued, model.StatusRunning)
			r := &run{job: e.lj(l.ID, stage), scopeID: l.ID, userCancel: tc.name == "cancel"}
			e.s.baseCtx = e.ctx
			if tc.name == "remote" {
				r.device = model.DeviceColab
			}
			if tc.name == "power" {
				r.powerAction = devices.PowerSuspend
				r.powerOnBattery = true
			}
			e.s.running[j.ID] = r
			got := e.s.finish(r, tc.err, time.Second)
			current := e.lj(l.ID, stage)
			if got != tc.outcome || current.Status != tc.outcome || current.Attempt != tc.attempt || calls.Load() != 2 {
				t.Fatalf("finish=%s stored=%s attempt=%d CAS calls=%d", got, current.Status, current.Attempt, calls.Load())
			}
			if tc.name == "remote" && current.Stats.RemoteRequeues != 1 {
				t.Fatalf("remote requeues=%d", current.Stats.RemoteRequeues)
			}
			if tc.name == "power" && current.Stats.PowerInterrupts != 1 {
				t.Fatalf("power interrupts=%d", current.Stats.PowerInterrupts)
			}
		})
	}
}

func TestRecoverUntrackedRunsKeepsLiveAttempt(t *testing.T) {
	e := newEnv(t, nil)
	live, orphan := e.lecture(), e.lecture()
	active := e.lj(live.ID, model.StagePrep)
	interrupted := e.lj(orphan.ID, model.StagePrep)
	for _, j := range []model.Job{active, interrupted} {
		e.drive(j.ID, db.JobFinish{}, model.StatusQueued, model.StatusRunning)
	}
	e.s.running[active.ID] = &run{job: active}
	if err := e.s.recoverUntrackedRuns(e.ctx); err != nil {
		t.Fatal(err)
	}
	if j := e.lj(live.ID, model.StagePrep); j.Status != model.StatusRunning || j.Attempt != 0 {
		t.Fatalf("live attempt: %s/%d", j.Status, j.Attempt)
	}
	if j := e.lj(orphan.ID, model.StagePrep); j.Status != model.StatusQueued || j.Attempt != 1 {
		t.Fatalf("interrupted attempt: %s/%d", j.Status, j.Attempt)
	}
}
