// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
package sched

import (
	"testing"
	"time"

	"lectureflow/internal/model"
)

func TestLoginChangeRequeuesStageThroughTransition(t *testing.T) {
	se := newSubEnv(t, nil)
	se.setOutcome(func(_ string, n int32) error {
		if n == 1 {
			return ProviderWaitAlreadyNoted(ProviderAuth("sub1", planErr("llm.test.sign_in_needed")))
		}
		return nil
	})
	m := se.material("a.pdf")
	se.start()
	se.waitFor("the stage to run again after its login changed", 10*time.Second, func() bool {
		return se.mjob(m).Status == model.StatusDone
	})
	if got := se.sends.Load(); got != 2 {
		t.Fatalf("stage calls = %d, want requeued and completed", got)
	}
	if j := se.mjob(m); j.Attempt != 0 || se.s.WaitingFor(j) != "" {
		t.Fatalf("stage was stranded: %+v, wait %q", j, se.s.WaitingFor(j))
	}
}
