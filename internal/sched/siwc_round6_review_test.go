// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

// Review P2-SIWC, phase 4 (round 6): the pool takes a prepared wire wait
// once. Each new wait signal is a new object, so a signal that comes after
// the user ended the hold must be registered again, and only the signal
// already delivered is refused.

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/model"
)

func TestP2SIWCOneShotNoteDistinctWaitsEachRegister(t *testing.T) {
	st, set := poolSettings(t)
	sub := insertSubProvider(t, st, set, "sub1", model.ProviderChatGPTPlan)
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	// holdReason says the reset time with a plan limit ("plan_limit:<unix>").
	held := func(reason string) bool { return strings.HasPrefix(pool.holdReason(sub.ID), reason) }
	for _, tc := range []struct {
		name, reason string
		mk           func() error
	}{
		{"provider_auth", model.WaitProviderAuth, func() error { return ProviderAuth(sub.ID, errors.New("p2s: sign in")) }},
		{"plan_limit", model.WaitPlanLimit, func() error {
			return PlanLimit(sub.ID, time.Now().Add(time.Hour), "", errors.New("p2s: used up"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := ProviderWaitForNote(tc.mk())
			if !pool.NoteProviderWait(first) || !held(tc.reason) {
				t.Fatalf("precondition: the first signal was not registered (hold %q)", pool.holdReason(sub.ID))
			}
			if !pool.resumeProvider(sub.ID) || pool.holdReason(sub.ID) != "" {
				t.Fatalf("precondition: the user's resume did not end the hold")
			}
			if pool.NoteProviderWait(first) || pool.holdReason(sub.ID) != "" {
				t.Errorf("the signal already delivered renewed the hold the user ended (hold %q)", pool.holdReason(sub.ID))
			}
			second := ProviderWaitForNote(tc.mk())
			if !pool.NoteProviderWait(second) || !held(tc.reason) {
				t.Errorf("DEFECT P2-SIWC(r6 note once): a new %s signal after the resume was not registered (hold %q)", tc.name, pool.holdReason(sub.ID))
			}
			if !fromHold(second) || ProviderWaitForNote(second) != second {
				t.Errorf("the registered signal is not marked delivered, or changed identity when prepared again")
			}
			pool.resumeProvider(sub.ID)
		})
	}
}

// The round-6 wire shape at the run's end (the scheduler half of
// TestP2SIWCWireWaitsCarryNotedMark): the wire prepares its wait
// (ProviderWaitForNote), the pool takes it inside the slot, the user's
// sign-in ends the hold, and the stage returns the same object, as is or
// wrapped: the run's end must not hold the provider again. Control: a
// prepared wait that never reached the pool is registered at the run's end.
func TestP2SIWCRunEndSeesDeliveredWireWait(t *testing.T) {
	for _, tc := range []struct {
		name               string
		deliver, wrap      bool
		wantHeldAtRunsEnd  bool
		wantFinalJobStatus string
	}{
		{"delivered_as_returned", true, false, false, model.StatusDone},
		{"delivered_wrapped_by_the_stage", true, true, false, model.StatusDone},
		{"control_prepared_not_delivered", false, false, true, model.StatusQueued},
	} {
		t.Run(tc.name, func(t *testing.T) {
			se := newSubEnv(t, nil)
			noted, resumed := make(chan struct{}), make(chan struct{})
			se.setOutcome(func(_ string, n int32) error {
				if n != 1 {
					return nil
				}
				w := ProviderWaitForNote(ProviderAuth("sub1", planErr("llm.test.sign_in_needed")))
				if tc.deliver && !se.s.Pool().NoteProviderWait(w) {
					t.Error("precondition: the pool refused the wire's first notification")
				}
				close(noted)
				select { // the user signs in meanwhile
				case <-resumed:
				case <-time.After(10 * time.Second):
				}
				if tc.wrap {
					return fmt.Errorf("stage: %w", w)
				}
				return w
			})
			m := se.material("a.pdf")
			se.start()
			select {
			case <-noted:
			case <-time.After(10 * time.Second):
				t.Fatal("the request was not sent")
			}
			if tc.deliver {
				if w := se.s.ProviderWaits()["sub1"]; w.Reason != model.WaitProviderAuth {
					t.Fatalf("precondition: the wire's signal is not held: %+v", se.s.ProviderWaits())
				}
				se.s.ResumeProvider("sub1") // OnSignedIn of the new sign-in
				if w := se.s.ProviderWaits(); len(w) != 0 {
					t.Fatalf("precondition: the sign-in did not end the wait: %+v", w)
				}
			}
			close(resumed)
			var final model.Job
			se.waitFor("the run's end to settle", 10*time.Second, func() bool {
				final = se.mjob(m)
				return final.Status == model.StatusDone ||
					final.Status == model.StatusQueued && se.s.WaitingFor(final) == model.WaitProviderAuth
			})
			held := se.s.ProviderWaits()["sub1"]
			t.Logf("after the run's end: job %s waiting_for %q, provider hold %q, requests %d",
				final.Status, se.s.WaitingFor(final), held.WaitingFor(), se.sends.Load())
			if got := held.Reason == model.WaitProviderAuth; got != tc.wantHeldAtRunsEnd || final.Status != tc.wantFinalJobStatus {
				t.Errorf("DEFECT P2-SIWC(r6 note once): provider held at the run's end %t (want %t), job %s (want %s)",
					got, tc.wantHeldAtRunsEnd, final.Status, tc.wantFinalJobStatus)
			}
		})
	}
}
