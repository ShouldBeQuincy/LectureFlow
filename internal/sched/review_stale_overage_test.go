// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"lectureflow/internal/model"
)

// Review (2026-12-01, paid-overage capability gate): a provider row whose
// allow_overage column is still true from an older build. reviewOverageTrace
// records every decision of the pool that reads the column
// (needsBillingClearLocked and what depends on it) along one script: a
// first trial answered normally, a paid-overage hold, an ordinary plan
// limit after it, a job asking while held, "现在重试", and a trial after it.
func reviewOverageTrace(t *testing.T, ptype string, allow bool) []string {
	t.Helper()
	st, set := poolSettings(t)
	id := "review-" + ptype
	row := model.Provider{ID: id, Name: "Review " + ptype, Type: ptype, MaxConcurrency: 4, BalanceAPI: model.BalanceNone, AllowOverage: allow}
	if err := st.InsertProvider(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	if err := set.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, ok := set.Provider(id); !ok || got.AllowOverage != allow {
		t.Fatalf("%s: stored allow_overage %v, want %v", ptype, got.AllowOverage, allow)
	}
	clk := newFakeNow(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: clk.Now})
	var out []string
	note := func(step string) {
		reason, trial := holdGate(pool, id, clk.Now())
		pool.hmu.Lock()
		billing, check := false, false
		if w := pool.waits[id]; w != nil {
			billing, check = pool.needsBillingClearLocked(id, w), w.checkBilling
		}
		pool.hmu.Unlock()
		held := pool.ProviderWaits()[id].WaitingFor()
		out = append(out, fmt.Sprintf("%s: gate=%q trial=%v held=%q checkBilling=%v needsBillingClear=%v", step, reason, trial, held, check, billing))
	}
	trial := func(job string) {
		rel := acquired(t, "trial "+job, pool, jobCtx(job), id)
		pool.trialEvent(job, RequestEvent{Phase: RequestEnd, ProviderID: id, Outcome: model.LLMOutcomeOK})
		rel()
		pool.trialEnded(job, true)
	}
	ask := func(job string) string {
		ctx, cancel := context.WithCancel(jobCtx(job))
		defer cancel()
		rel, errc := acquireAsync(pool, ctx, id)
		select {
		case r := <-rel:
			r()
			return "granted"
		case err := <-errc:
			if w, ok := AsProviderWait(err); ok {
				return "held " + (ProviderWaitState{Reason: w.Reason, Until: w.Until, Detail: w.Detail}).WaitingFor()
			}
			return "error " + err.Error()
		case <-time.After(300 * time.Millisecond):
			return "blocked"
		}
	}

	note("fresh")
	trial("J1")
	note("first answer")
	pool.NoteProviderWait(PlanLimit(id, time.Time{}, DetailOverage, planErr("llm.test.overage")))
	note("paid-overage hold")
	pool.NoteProviderWait(PlanLimit(id, time.Time{}, "", planErr("llm.test.plan_limit")))
	note("ordinary limit after it")
	pool.NoteProviderWait(PlanLimit(id, time.Time{}, DetailOverage, planErr("llm.test.overage")))
	note("paid-overage hold again")
	out = append(out, "job while held: "+ask("J2"))
	out = append(out, fmt.Sprintf("resume: %v", pool.resumeProvider(id)))
	note("after resume")
	trial("J3")
	note("answer after resume")
	return out
}

// For the types without DetectsPaidOverage the stale bit changes nothing
// the pool decides; for the Claude CLI the same script does differ, so the
// trace is sensitive to the bit.
func TestReviewStaleOverageBitInertInPool(t *testing.T) {
	for _, typ := range []string{model.ProviderCodexCompat, model.ProviderChatGPTPlan} {
		off, on := reviewOverageTrace(t, typ, false), reviewOverageTrace(t, typ, true)
		t.Logf("%s, stale true:\n  %s", typ, joinLines(on))
		if !slices.Equal(off, on) {
			t.Errorf("%s: a stored allow_overage changes the pool:\noff:\n  %s\non:\n  %s", typ, joinLines(off), joinLines(on))
		}
		for _, line := range on {
			if line == "" {
				continue
			}
			if want := "needsBillingClear=true"; len(line) >= len(want) && line[len(line)-len(want):] == want {
				t.Errorf("%s: %s", typ, line)
			}
		}
	}
	off, on := reviewOverageTrace(t, model.ProviderClaudeCLI, false), reviewOverageTrace(t, model.ProviderClaudeCLI, true)
	t.Logf("claude_cli, off:\n  %s\nclaude_cli, on:\n  %s", joinLines(off), joinLines(on))
	if slices.Equal(off, on) {
		t.Fatalf("claude_cli: the trace does not depend on allow_overage; the comparison above proves nothing")
	}
}

func joinLines(lines []string) string {
	s := ""
	for i, l := range lines {
		if i > 0 {
			s += "\n  "
		}
		s += l
	}
	return s
}
