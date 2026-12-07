// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

// v3.3.x gap 1 (keep-awake): a remote backend that needs the machine awake
// beyond the scheduler's runs (RemoteAwaker: the release of a Colab runtime
// is retried after its lecture ended) keeps the power request held; once it
// no longer does, the request goes as before.

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/model"
)

// awakeFakeRemote is a fakeRemote that answers NeedsAwake with need.
type awakeFakeRemote struct {
	*fakeRemote
	mu   sync.Mutex
	need bool
}

func (a *awakeFakeRemote) NeedsAwake() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.need
}

func (a *awakeFakeRemote) setNeed(v bool) {
	a.mu.Lock()
	a.need = v
	a.mu.Unlock()
}

// newAwakeRemoteEnv is newRemoteEnv with the backend answering NeedsAwake
// and the keep-awake hook recorded in rec.
func newAwakeRemoteEnv(t *testing.T, rows []model.ASRDevice, rec *awakeRec) (*remoteEnv, *awakeFakeRemote) {
	t.Helper()
	ar := &awakeFakeRemote{fakeRemote: newFakeRemote()}
	re := &remoteEnv{fr: ar.fakeRemote}
	var de *devEnv
	de = newDevEnv(t, rows, func(o *Options) {
		o.Remote = ar
		o.RemoteBusyPause = 30 * time.Millisecond
		o.KeepAwake = rec.set
		o.OnRemote = func(ctx context.Context, present bool, row model.ASRDevice) {
			if present {
				if _, ok := de.devs.Get(row.ID); !ok {
					de.devs.add(row)
				}
			}
			if _, ok := de.devs.Get(row.ID); ok {
				de.devs.setPresent(row.ID, present)
			}
		}
	})
	re.devEnv = de
	if err := WriteRemotePrefs(de.ctx, de.st, colabOn); err != nil {
		t.Fatal(err)
	}
	de.asr.hook = re.hook
	return re, ar
}

// The lecture on Colab ended (and the local one too) while the backend
// still releases its runtime: the power request stays held — no
// KeepAwake(false) — until the backend no longer needs it, then goes at
// once. (Red before: released as soon as the runs ended, as in production
// on 2026-11-18, when the machine slept while the release was retried.)
func TestRemoteReleaseKeepsThePowerRequest(t *testing.T) {
	cuda := devRow(model.DeviceCUDA0, 300, 1)
	rec := &awakeRec{}
	re, ar := newAwakeRemoteEnv(t, []model.ASRDevice{cuda}, rec)
	l1, l2 := re.lectureOn(autoOn(cuda)), re.lectureOn(autoOn(cuda))
	re.prepDone(l1, l2)
	re.start()
	re.waitRunningOn(l1, model.DeviceCUDA0)
	re.waitRunningOn(l2, model.DeviceColab)
	rec.holdsOnly(t, "while both lectures run")

	ar.setNeed(true) // the backend's runtime: a release that keeps failing
	re.asr.release(l2.ID)
	re.asr.release(l1.ID)
	re.waitStatus(l1.ID, model.StageASR, model.StatusDone)
	re.waitStatus(l2.ID, model.StageASR, model.StatusDone)
	rec.holdsOnly(t, "after the runs ended, while the release is retried")
	if !re.s.RemoteNeedsAwake() {
		t.Fatal("RemoteNeedsAwake is false while the backend needs the machine awake")
	}

	ar.setNeed(false) // released (or given up after its limit)
	rec.heldThenReleased(re.devEnv, "released once the backend no longer needs it")
}

// Nothing runs at all and the backend starts needing the machine awake (a
// release begun by the backend itself, or a runtime lost in this run): the
// request is taken by the next scan's end, released when the need ends,
// and a shutdown releases it before Stop returns.
func TestRemoteNeedAloneTakesThePowerRequest(t *testing.T) {
	cuda := devRow(model.DeviceCUDA0, 300, 1)
	rec := &awakeRec{}
	re, ar := newAwakeRemoteEnv(t, []model.ASRDevice{cuda}, rec)
	re.start()
	time.Sleep(30 * time.Millisecond)
	if got := rec.get(); len(got) != 0 {
		t.Fatalf("calls while idle: %v", got)
	}
	ar.setNeed(true)
	re.waitFor("taken for the backend", 5*time.Second, func() bool { return slices.Equal(rec.get(), []bool{true}) })
	rec.holdsOnly(t, "while the backend needs it")
	ar.setNeed(false)
	rec.heldThenReleased(re.devEnv, "released when the need ended")

	ar.setNeed(true)
	re.waitFor("taken again", 5*time.Second, func() bool { return slices.Equal(rec.get(), []bool{true, false, true}) })
	re.s.Stop()
	if got := rec.get(); !slices.Equal(got, []bool{true, false, true, false}) {
		t.Fatalf("after Stop: KeepAwake calls %v", got)
	}
}

// A backend without NeedsAwake (fakeRemote) changes nothing: the request
// goes with the last run, as before.
func TestRemoteWithoutAwakerReleasesWithTheRuns(t *testing.T) {
	cuda := devRow(model.DeviceCUDA0, 300, 1)
	rec := &awakeRec{}
	re := newRemoteEnv(t, []model.ASRDevice{cuda}, colabOn)
	re.s.keepAwake = rec.set // before start: as Options.KeepAwake
	l1, l2 := re.lectureOn(autoOn(cuda)), re.lectureOn(autoOn(cuda))
	re.prepDone(l1, l2)
	re.start()
	re.waitRunningOn(l1, model.DeviceCUDA0)
	re.waitRunningOn(l2, model.DeviceColab)
	if re.s.RemoteNeedsAwake() {
		t.Fatal("RemoteNeedsAwake without a backend that asks")
	}
	re.asr.release(l2.ID)
	re.asr.release(l1.ID)
	re.waitStatus(l1.ID, model.StageASR, model.StatusDone)
	re.waitStatus(l2.ID, model.StageASR, model.StatusDone)
	rec.heldThenReleased(re.devEnv, "released after the runs")
}
