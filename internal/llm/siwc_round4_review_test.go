// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

// Review P2-SIWC, phase 3 (round 4): a call admitted under A is still on the
// wire when the user signs in to B, and then the call is cancelled (the user
// cancels the job, or the stage stops its other requests after a failure).
// The attempt ends for the cancel, settle finds the admitted sign-in ended,
// and the wire asks changedSIWC whether a current sign-in exists — with the
// call's cancelled context. Round 4 bounds that read with authCall, which
// answers a done context with an error at once; the "no current sign-in"
// branch then holds the provider for provider_auth although B is signed in
// (ruling 1: nothing of the old call may put a wait on the new sign-in).

import (
	"context"
	"testing"
	"time"

	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

func TestP2SIWCCancelledOldCallDoesNotHoldB(t *testing.T) {
	e := newP2SEnvPool(t, 0, true) // the scheduler's own pool, as the application wires it
	e.signIn(p2sA)
	h := e.wire.hold(1) // A's request is on the wire
	ctx, cancel := context.WithCancel(e.ctx)
	done := e.goComplete(ctx)
	h.await(t, "A's request on the wire")
	e.switchToB(true)
	cancel() // the call is cancelled: its attempt ends for it
	r := e.wait(done)
	time.Sleep(50 * time.Millisecond)
	e.log(r)
	e.wantAccount(p2sB)
	if w := e.waitOf(); w == model.WaitProviderAuth {
		t.Errorf("DEFECT P2-SIWC(r4 cancel): cancelling the old call held the provider, now signed in as B, for %q", w)
	}
}

// Round 4 records the usage of every attempt before its fatal branch. The
// cases that need it: a stream under A that began and then failed (with or
// without its usage), read after B signed in — settle turns such an attempt
// into a login change, and its spent tokens must still be in the provider's
// local record (added after the mutation run showed that moving the record
// back after the fatal branch survived every test: the truncated and refused
// answers no longer take that branch).
func TestP2SIWCLateFailedStreamOfAKeepsItsUsage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		usage   bool
		missing bool
	}{{"failed_after_reporting_usage", true, false}, {"failed_before_any_usage", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newP2SEnv(t, 0)
			e.signIn(p2sA)
			ans := llmtest.ResponsesAnswer{Mode: llmtest.ResponsesFailed, Code: "server_error"}
			if tc.usage {
				ans.Usage = &llmtest.ResponsesUsage{Input: 900, Cached: 100, Output: 50}
			}
			e.resp.Next(ans)
			h := e.wire.hold(1)
			done := e.goComplete(e.ctx)
			h.await(t, "A's request on the wire")
			e.switchToB(true)
			h.open()
			r := e.wait(done)
			e.log(r)
			recs := e.rec.all()
			for _, u := range recs {
				t.Logf("recorded: prompt %d, completion %d, missing %t", u.PromptTokens, u.CompletionTokens, u.UsageMissing)
			}
			e.noPostWithB("(late failed stream)")
			if len(recs) != 1 || recs[0].ProviderID != e.p.ID || recs[0].UsageMissing != tc.missing {
				t.Errorf("DEFECT P2-SIWC(r4 usage): the stream A began is not in the provider's local record as it should be (%d records)", len(recs))
			}
		})
	}
}

// The same for codex_compat (changedCodex has the same bounded read): its
// own fake sign-in (codex_test.go), the next login begun while the old call
// is on the wire, then the old call cancelled.
func TestP2SIWCCodexCancelledOldCallDoesNotHoldSuccessor(t *testing.T) {
	x := newP2SCodex(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := x.c.Complete(WithTarget(ctx, model.LLMSnapshot{ProviderID: x.p.ID, Model: subModel}), "summary", "SYSTEM", "USER", false)
		done <- err
	}()
	x.g.await(t, "the old Codex call on the wire")
	x.auth.startNextLogin()
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the call did not return")
	}
	time.Sleep(50 * time.Millisecond)
	t.Logf("provider hold now: %q", x.hold())
	if h := x.hold(); h == model.WaitProviderAuth {
		t.Errorf("DEFECT P2-SIWC(r4 cancel, codex): cancelling the old call held the provider for %q although the next login is current", h)
	}
}

// The stage-level trigger of the same thing, emulated as stages.parallel
// does it (stages.go: the first fatal error of one request cancels the
// context of the others): two calls of one stage admitted under A — one
// waiting for its API pool slot, one on the wire — the user signs in to B,
// the waiting one finds its sign-in ended and returns the requeue signal
// (no hold: B is current), the stage cancels the other, whose attempt then
// ends for the cancel.
func TestP2SIWCParallelSiblingCancelDoesNotHoldB(t *testing.T) {
	e := newP2SEnv(t, 2)
	e.signIn(p2sA)
	onWire := e.wire.hold(1) // the sibling's request is on the wire
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	sibling := e.goComplete(ctx)
	onWire.await(t, "the sibling's request on the wire")
	slot := e.pool.gate(2) // the other call waits for its slot
	first := e.goComplete(ctx)
	slot.await(t, "the other call at its API pool slot")
	e.switchToB(true)
	slot.open()
	r1 := e.wait(first)
	cancel() // stages.parallel: the first fatal error stops the others
	r2 := e.wait(sibling)
	time.Sleep(50 * time.Millisecond)
	t.Logf("first: %q (requeue signal %t); sibling: %q", codeOf(r1.err), isRequeue(r1.err), codeOf(r2.err))
	e.log(r2)
	e.wantAccount(p2sB)
	if !isRequeue(r1.err) {
		t.Fatalf("precondition: the first call did not return the requeue signal: %v", r1.err)
	}
	if w := e.waitOf(); w == model.WaitProviderAuth {
		t.Errorf("DEFECT P2-SIWC(r4 cancel, parallel stage): the sibling cancelled by the stage held the provider, now signed in as B, for %q", w)
	}
}

func isRequeue(err error) bool { return sched.IsLoginChangedRequeue(err) }
