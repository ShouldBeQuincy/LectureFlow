// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"testing"
	"time"

	"lectureflow/internal/model"
)

func TestRetakeCancelWhileScanLocked(t *testing.T) {
	igpu := devRow(model.DeviceOVGPU, 200, 1)
	ft := newFakeTest(2)
	de := newDevEnv(t, []model.ASRDevice{igpu}, func(o *Options) { o.DeviceTest = ft.run })
	de.start()
	l := reviewPreempted(t, de, ft, igpu)
	de.s.scanMu.Lock()
	locked := true
	defer func() {
		if locked {
			de.s.scanMu.Unlock()
		}
	}()
	// Let the waiting self-test reach retakeSlot while this lock is held.
	time.Sleep(2 * de.s.scanInterval)
	start := time.Now()
	st, err := de.s.CancelDeviceTest(igpu.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != DeviceTestCancelled {
		t.Errorf("cancel returned %q while scan lock was held, want cancelled", st.State)
	}
	if elapsed := time.Since(start); elapsed >= de.s.cancelWait {
		t.Errorf("cancel waited %v for the scan lock", elapsed)
	}
	de.s.scanMu.Unlock()
	locked = false
	de.asr.release(l.ID)
}
