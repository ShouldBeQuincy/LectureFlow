// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package colab

// v3.3.x gap 2 (uploadFailLimit): a runtime to which two lectures in a row
// could not upload takes no more lectures and is released at once, instead
// of staying for the lectures planned for it until the idle release. One
// upload that works starts the count again. On the stateful fake with the
// fake clock (the retries in place wait for nothing).

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

// plannedElsewhere is a lecture planned for Colab whose audio never goes up
// ahead (its file does not exist): it keeps the runtime after a lecture's
// own failure (keepFor) without uploading anything itself.
func plannedElsewhere(e *fakeEnv) PlanEntry {
	return PlanEntry{Key: "z", AudioPath: filepath.Join(e.dir, "missing", "audio.wav"), AudioSec: 600, Upload: true}
}

// failUploadOf makes every audio upload of lecture name's own job directory
// answer 503.
func failUploadOf(e *fakeEnv, name string) *fakeFault {
	return e.f.fault(fakeFault{method: http.MethodPut, suffix: "/jobs/" + name + "/audio.flac", times: -1, status: 503})
}

// The production case of 2026-11-18: the uploads of lecture after lecture
// failed while another lecture was planned for the runtime, which stayed
// (13 minutes, until the idle release). Now the second lecture in a row
// releases it: it is handed back to the local devices as the first was, the
// runtime goes with the release reason of a failure. (Red before: the
// runtime stayed for the planned lecture.)
func TestRuntimeReleasedAfterTwoLecturesCouldNotUpload(t *testing.T) {
	e := newFakeEnv(t, t4())
	ctx := context.Background()
	e.b.SetPlan([]PlanEntry{plannedElsewhere(e)})
	failUploadOf(e, "a")
	failUploadOf(e, "b")

	_, err := e.b.Transcribe(ctx, e.lecture(t, "a"), nil)
	if Code(err) != CodeUploadFailed || !IsFallback(err) {
		t.Fatalf("a: %v (code %s), want a hand-back with %s", err, Code(err), CodeUploadFailed)
	}
	e.b.handbacksSettled()
	if st := e.b.Status(ctx); st.State != StateRunning || e.f.wasReleased() {
		t.Fatalf("after one lecture: state %s, released %v, want the runtime kept for the planned lecture", st.State, e.f.wasReleased())
	}
	if ok, w := e.b.CanDispatch(ctx, 600); !ok {
		t.Fatalf("after one lecture the runtime takes no lecture (%q)", w)
	}

	_, err = e.b.Transcribe(ctx, e.lecture(t, "b"), nil)
	if Code(err) != CodeUploadFailed || !IsFallback(err) {
		t.Fatalf("b: %v (code %s), want a hand-back with %s", err, Code(err), CodeUploadFailed)
	}
	e.b.handbacksSettled()
	st := e.b.Status(ctx)
	if !e.f.wasReleased() || st.State != StateReleased || st.LastRelease == nil || st.LastRelease.Reason != ReleaseFailed {
		t.Fatalf("after two lectures: released %v, state %s, last release %+v, want released (%s)",
			e.f.wasReleased(), st.State, st.LastRelease, ReleaseFailed)
	}
	if st.LastError == nil || st.LastError.Code != CodeUploadFailed {
		t.Errorf("last error %+v, want %s", st.LastError, CodeUploadFailed)
	}
	if e.f.hasDir(base + "/jobs/b") {
		t.Error("b's job directory left on the runtime")
	}
	if !strings.Contains(e.log.String(), "failed for lectures in a row") || !strings.Contains(e.log.String(), "lectures=2") {
		t.Errorf("the log does not say why the runtime went: %s", e.log.String())
	}
	e.checkSecrets(t)
}

// While the runtime is being released after the second failure nothing is
// dispatched to it: the hand-back sets it stopping before Transcribe
// returns.
func TestRuntimeTakesNoLectureOnceTwoCouldNotUpload(t *testing.T) {
	e := newFakeEnv(t, t4())
	ctx := context.Background()
	arrived, letGo := heldRelease(t, e.f)
	e.b.SetPlan([]PlanEntry{plannedElsewhere(e)})
	failUploadOf(e, "a")
	failUploadOf(e, "b")
	if _, err := e.b.Transcribe(ctx, e.lecture(t, "a"), nil); Code(err) != CodeUploadFailed {
		t.Fatalf("a: %v", err)
	}
	if _, err := e.b.Transcribe(ctx, e.lecture(t, "b"), nil); Code(err) != CodeUploadFailed {
		t.Fatalf("b: %v", err)
	}
	waitClosed(t, arrived, "the release")
	if ok, _ := e.b.CanDispatch(ctx, 600); ok {
		t.Error("a lecture may be dispatched to the runtime being released")
	}
	if _, err := e.b.Transcribe(ctx, e.lecture(t, "c"), nil); !IsBusy(err) {
		t.Errorf("c: %v (code %s), want IsBusy while the runtime is released", err, Code(err))
	}
	letGo()
	e.b.handbacksSettled()
	if !e.f.wasReleased() {
		t.Error("not released")
	}
}

// Review R103: on a larger GPU two lectures run at once, so when the second
// upload in a row fails another lecture, uploaded already, may still be
// transcribing there. It finishes on the runtime (its GPU time is not
// thrown away); no new lecture goes there meanwhile; its end releases the
// runtime. (Red before: the release killed it and it was handed back.)
func TestUploadFailuresLetTheRunningLectureFinish(t *testing.T) {
	e := newFakeEnv(t, DefaultSettings()) // paid: the L4, two lectures at once
	ctx := context.Background()
	e.b.RefreshAccount(ctx)
	if e.b.Slots() != 2 {
		t.Fatalf("slots %d on %s, want 2", e.b.Slots(), e.b.Settings().Accelerator)
	}
	e.b.SetPlan([]PlanEntry{plannedElsewhere(e)})
	e.f.hold("a")
	da := startLecture(e, ctx, e.lecture(t, "a"))
	if n := e.transcribingNow(t); n != "a" {
		t.Fatalf("transcribing %q, want a", n)
	}
	failUploadOf(e, "b")
	failUploadOf(e, "c")
	if _, err := e.b.Transcribe(ctx, e.lecture(t, "b"), nil); Code(err) != CodeUploadFailed {
		t.Fatalf("b: %v (code %s)", err, Code(err))
	}
	if _, err := e.b.Transcribe(ctx, e.lecture(t, "c"), nil); Code(err) != CodeUploadFailed || !IsFallback(err) {
		t.Fatalf("c: %v (code %s), want a hand-back with %s", err, Code(err), CodeUploadFailed)
	}
	e.b.handbacksSettled()
	if e.f.wasReleased() {
		t.Fatal("the runtime was released under the lecture still transcribing on it")
	}
	select {
	case err := <-da:
		t.Fatalf("a ended while it was held: %v (code %s)", err, Code(err))
	default:
	}
	if st := e.b.Status(ctx); st.State != StateRunning || len(st.Jobs) != 1 || st.Jobs[0].JobID != "a" {
		t.Fatalf("state %s, lectures %+v, want the runtime running a only", st.State, st.Jobs)
	}
	if ok, _ := e.b.CanDispatch(ctx, 600); ok {
		t.Error("a lecture may be dispatched to the runtime the uploads failed for")
	}
	if _, err := e.b.Transcribe(ctx, e.lecture(t, "d"), nil); !IsBusy(err) {
		t.Errorf("d: %v (code %s), want IsBusy", err, Code(err))
	}
	if !strings.Contains(e.log.String(), "released once the lectures running on it end") {
		t.Errorf("the log does not say the runtime waits for its lectures: %s", e.log.String())
	}

	e.f.release("a")
	if err := waitErr(t, da); err != nil {
		t.Fatalf("a: %v (code %s), want it done on the runtime", err, Code(err))
	}
	e.b.handbacksSettled()
	st := e.b.Status(ctx)
	if !e.f.wasReleased() || st.State != StateReleased || st.LastRelease == nil || st.LastRelease.Reason != ReleaseFailed {
		t.Fatalf("after a: released %v, state %s, last release %+v, want released (%s)",
			e.f.wasReleased(), st.State, st.LastRelease, ReleaseFailed)
	}
	e.checkSecrets(t)
}

// One audio upload that works in between starts the count again: a, then
// c failing with b's working between them leave the runtime for the
// planned lecture.
func TestUploadThatWorksStartsTheCountAgain(t *testing.T) {
	e := newFakeEnv(t, t4())
	ctx := context.Background()
	e.b.SetPlan([]PlanEntry{plannedElsewhere(e)})
	failUploadOf(e, "a")
	failUploadOf(e, "c")
	if _, err := e.b.Transcribe(ctx, e.lecture(t, "a"), nil); Code(err) != CodeUploadFailed {
		t.Fatalf("a: %v", err)
	}
	if _, err := e.b.Transcribe(ctx, e.lecture(t, "b"), nil); err != nil {
		t.Fatalf("b: %v (code %s)", err, Code(err))
	}
	if _, err := e.b.Transcribe(ctx, e.lecture(t, "c"), nil); Code(err) != CodeUploadFailed {
		t.Fatalf("c: %v", err)
	}
	e.b.handbacksSettled()
	e.b.removalsSettled()
	if st := e.b.Status(ctx); st.State != StateRunning || e.f.wasReleased() {
		t.Fatalf("state %s, released %v, want the runtime kept (the count started again with b)", st.State, e.f.wasReleased())
	}
	if err := e.b.QueueDrained(ctx); err != nil {
		t.Fatal(err)
	}
}
