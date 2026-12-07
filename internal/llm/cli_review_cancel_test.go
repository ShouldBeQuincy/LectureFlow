// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"errors"
	"testing"
	"time"

	"lectureflow/internal/model"
)

// Review finding 6 (2026-11-28): the CLI reported paid overage in use before
// the first eligible assistant event, and the user cancelled then. The call
// still ends as cancelled, but the paid event already read must pause the
// provider as on any other ending (finding 1): the pool is told the overage
// wait, and the next task waits instead of running.
// (FIFO stdout: the fake emits the paid status before the first eligible
// assistant event.)
func TestReviewCancelAfterReportedOverage(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	tc.c.Backoff = nil
	sp := newSlotPool(1)
	tc.c.pool = sp
	resets := time.Now().Add(time.Hour).Unix()
	rate := cliRateLimitAt(true, resets)
	f.script("run-1", "stdout "+cliInitLine+"\nstdout "+rate+"\n"+`stdout {"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"part"}]}}`+"\nhang\n")
	f.script("run-2", cliSuccessScript("next should have waited", "", cliUsage))
	ctx, cancel := context.WithTimeout(tc.ctx("sonnet", "high"), 10*time.Second)
	defer cancel()
	_, err := tc.c.Complete(WithFirstEventHook(ctx, cancel), model.RoleTranslate, "system", "test", false)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel semantics lost: %v", err)
	}
	paused := CLIOveragePaused(tc.p.ID)
	_, _, notes, _ := sp.state()
	_, nextErr := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "system", "next", false)
	if n := len(f.runs()); !paused || n != 1 || nextErr == nil {
		t.Fatalf("after reported overage and cancellation: paused=%t, fake inferences=%d (want 1), nextErr=%v", paused, n, nextErr)
	}
	if len(notes) != 1 {
		t.Fatalf("the cancelled attempt told the pool %v, want the overage wait once", notes)
	}
	cliMustWaitOverage(t, notes[0], tc.p.ID, time.Unix(resets, 0))
	cliMustWaitOverage(t, nextErr, tc.p.ID, time.Unix(resets, 0))
}
