// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"strings"
	"testing"
	"time"

	"lectureflow/internal/model"
)

// Review finding 1 (2026-11-28): the CLI reported paid overage in use
// (isUsingOverage=true, paid overage not allowed) and then crashed or ended
// without a result line. The overage already read must still pause the
// provider: one inference, no automatic second one, and the request ends
// with the overage wait (not an ordinary success), which the pool is told
// before the slot is free.
func TestReviewPaidOverageInterruptedBeforeFinal(t *testing.T) {
	for _, tcse := range []struct{ name, ending string }{
		{"crash", "exit 7\n"},
		{"missing_result", "exit 0\n"},
	} {
		t.Run(tcse.name, func(t *testing.T) {
			f := useFakeCLI(t)
			tc := newCLITestClient(t)
			tc.c.Backoff = []time.Duration{time.Millisecond}
			sp := newSlotPool(1)
			tc.c.pool = sp
			until := time.Now().Add(time.Hour).Unix()
			script := cliSuccessScript("partial", cliRateLimitAt(true, until), cliUsage)
			prefix, _, ok := strings.Cut(script, `stdout {"type":"result"`)
			if !ok {
				t.Fatal("fixture has no result line")
			}
			f.script("run-1", prefix+tcse.ending)
			f.script("run-2", cliSuccessScript("unexpected second run", "", cliUsage))
			res, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "test", "test", false)
			runs, paused := len(f.runs()), CLIOveragePaused(tc.p.ID)
			if runs != 1 || !paused {
				t.Fatalf("inferences=%d (want 1), overage paused=%t (want true), returned=%q err=%v", runs, paused, res.Text, err)
			}
			cliMustWaitOverage(t, err, tc.p.ID, time.Unix(until, 0))
			_, _, notes, inUse := sp.state()
			if len(notes) != 1 || inUse[0] != 1 {
				t.Fatalf("the pool was told %v with slots in use %v, want the overage wait once, before the slot was free", notes, inUse)
			}
			cliMustWaitOverage(t, notes[0], tc.p.ID, time.Unix(until, 0))
		})
	}
}
