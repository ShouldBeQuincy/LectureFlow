// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"testing"
	"time"

	"lectureflow/internal/model"
)

func TestP2SIWCLoginChangeRequeueClearsJobError(t *testing.T) {
	se := newSubEnv(t, nil)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	se.setOutcome(func(_ string, n int32) error {
		if n == 1 {
			return LoginChangedRequeue(ProviderAuth("sub1", planErr("llm.test.sign_in_needed")))
		}
		<-release
		return nil
	})
	m := se.material("a.pdf")
	se.start()
	se.waitFor("the new admission to start", 10*time.Second, func() bool {
		return se.sends.Load() >= 2 && se.mjob(m).Status == model.StatusRunning
	})
	j := se.mjob(m)
	if j.Error != nil && *j.Error != "" {
		t.Errorf("a requeued login change retained a sign-in error: %q", *j.Error)
	}
}
