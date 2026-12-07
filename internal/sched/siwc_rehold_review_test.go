// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

// Review P2-SIWC (e), the scheduler's side: the Responses wire tells the
// pool a wait inside the attempt's slot (settleResponses → NoteProviderWait).
// If the user's sign-in ends the wait (OnSignedIn → ResumeProvider) before
// that run ends, the run's end must not register the signal again — which it
// does not when the stage returns the signal marked ProviderWaitAlreadyNoted.
//
// Phase 2 fixture change: the first version also had a stage return the
// signal unmarked and called the re-registration a defect. Registering an
// unmarked signal at the run's end is the scheduler's contract (finish →
// holdProvider), so that half is gone; whether the Responses wire returns
// its waits marked is asserted on the real wire, in package llm
// (TestP2SIWCWireWaitsCarryNotedMark, internal/llm/siwc_fix_review_test.go):
// this package cannot import llm.

import (
	"testing"
	"time"

	"lectureflow/internal/model"
)

func TestP2SIWCRunEndHoldsAgainAfterSignIn(t *testing.T) {
	se := newSubEnv(t, nil)
	noted, resumed := make(chan struct{}), make(chan struct{})
	se.setOutcome(func(_ string, n int32) error {
		if n != 1 {
			return nil
		}
		w := ProviderAuth("sub1", planErr("llm.test.sign_in_needed"))
		se.s.Pool().NoteProviderWait(w) // the wire, inside the slot
		close(noted)
		select { // the user signs in meanwhile
		case <-resumed:
		case <-time.After(10 * time.Second):
		}
		return ProviderWaitAlreadyNoted(w) // as the wire returns it
	})
	m := se.material("a.pdf")
	se.start()
	select {
	case <-noted:
	case <-time.After(10 * time.Second):
		t.Fatal("the request was not sent")
	}
	if w := se.s.ProviderWaits()["sub1"]; w.Reason != model.WaitProviderAuth {
		t.Fatalf("precondition: the wire's signal is not held: %+v", se.s.ProviderWaits())
	}
	se.s.ResumeProvider("sub1") // OnSignedIn of the new sign-in
	if w := se.s.ProviderWaits(); len(w) != 0 {
		t.Fatalf("precondition: the sign-in did not end the wait: %+v", w)
	}
	close(resumed)
	var final model.Job
	se.waitFor("the run's end to settle", 10*time.Second, func() bool {
		final = se.mjob(m)
		return final.Status == model.StatusDone ||
			final.Status == model.StatusQueued && se.s.WaitingFor(final) == model.WaitProviderAuth
	})
	held := se.s.ProviderWaits()["sub1"]
	t.Logf("after the sign-in and the run's end: job %s waiting_for %q, provider hold %q, requests %d",
		final.Status, se.s.WaitingFor(final), held.WaitingFor(), se.sends.Load())
	if held.Reason == model.WaitProviderAuth || final.Status != model.StatusDone {
		t.Errorf("CONTROL broken: a signal the wire marked as already noted was held again at the run's end after the sign-in had ended its wait")
	}
}

// Phase 2, adversarial (lead ruling 1: a call whose sign-in changed must not
// make its stage fail for good). glossary_review is one of
// failsOnProviderWait: it does not go back to the queue on a wait signal.
// Phase 3 fixture change: the wire's answer to a login change when a current
// sign-in exists is now its own signal, LoginChangedRequeue (round 4,
// wire_responses.go changedSIWC / changedCodex); in round 3 it was a plain
// marked wait with no hold, which is what the stage returned here before.
// The assertion is unchanged.
func TestP2SIWCAdvReviewOnLoginChangeWithCurrentSignIn(t *testing.T) {
	se, _ := subReviewEnv(t, nil)
	se.setOutcome(func(_ string, n int32) error {
		if n == 1 {
			return LoginChangedRequeue(ProviderAuth("sub1", planErr("llm.test.sign_in_needed")))
		}
		return nil
	})
	se.start()
	j := se.waitReview("the review to settle", func(j model.Job) bool {
		return j.Status == model.StatusFailed || j.Status == model.StatusDone
	})
	t.Logf("review: %s, attempt %d, runs %d, provider holds %v", j.Status, j.Attempt, se.runCount(j.ID), se.s.ProviderWaits())
	if j.Status == model.StatusFailed {
		t.Errorf("DEFECT P2-SIWC(adv-review): a login change with a current sign-in made glossary_review fail (no automatic retry); ruling 1 says the stage must be requeued and admitted again")
	}
}

// Phase 3 (round 4), material_terms, the other stage of failsOnProviderWait:
// a login change with a current sign-in (the wire's LoginChangedRequeue, no
// hold) requeues it like any stage; with nobody signed in (the wire noted a
// provider_auth hold and returns the wait marked) it fails as before.
func TestP2SIWCMaterialTermsOnLoginChange(t *testing.T) {
	for _, tc := range []struct {
		name    string
		current bool
	}{{"current_sign_in_requeues", true}, {"nobody_signed_in_fails_as_before", false}} {
		t.Run(tc.name, func(t *testing.T) {
			se := newSubEnvWith(t, nil, func(se *subEnv) []Stage {
				return []Stage{instant(model.StageMaterialExtract, ResourceCPU),
					&fakeStage{name: model.StageMaterialTerms, res: ResourceAPI, provider: "sub1", run: se.run}}
			})
			se.setOutcome(func(_ string, n int32) error {
				if n != 1 {
					return nil
				}
				w := ProviderAuth("sub1", planErr("llm.test.sign_in_needed"))
				if tc.current {
					return LoginChangedRequeue(w)
				}
				se.s.Pool().NoteProviderWait(w)
				return ProviderWaitAlreadyNoted(w)
			})
			m := se.material("a.pdf")
			tj := func() model.Job { return se.job(model.ScopeMaterial, m.ID, model.StageMaterialTerms) }
			se.start()
			var j model.Job
			se.waitFor("material_terms to settle", 10*time.Second, func() bool {
				got, err := se.st.GetCurrentJob(se.ctx, model.ScopeMaterial, m.ID, model.StageMaterialTerms)
				if err != nil {
					return false // not created yet
				}
				j = got
				return j.Status == model.StatusDone || j.Status == model.StatusFailed
			})
			time.Sleep(50 * time.Millisecond) // many scans: a failed job must stay failed
			j = tj()
			t.Logf("material_terms: %s attempt %d, runs %d, holds %v", j.Status, j.Attempt, se.runCount(j.ID), se.s.ProviderWaits())
			if tc.current && (j.Status != model.StatusDone || j.Attempt != 0 || se.runCount(j.ID) != 2 || len(se.s.ProviderWaits()) != 0) {
				t.Errorf("DEFECT P2-SIWC(r4 terms): a login change with a current sign-in must requeue material_terms once through the queue")
			}
			if !tc.current && (j.Status != model.StatusFailed || se.runCount(j.ID) != 1 || se.s.ProviderWaits()["sub1"].Reason != model.WaitProviderAuth) {
				t.Errorf("DEFECT P2-SIWC(r4 terms): with nobody signed in material_terms must fail as before and the provider wait for a sign-in")
			}
		})
	}
}

// Phase 3 (round 4), RECORD: the scheduler puts a stage back at once for
// every LoginChangedRequeue, with its attempt unchanged and no backoff; it
// has no cap of its own (that the wire cannot return it again and again for
// the same call is the wire's: a new admission takes the current sign-in).
func TestP2SIWCLoginChangedRequeueHasNoCapRecord(t *testing.T) {
	const k = 20
	se := newSubEnv(t, nil)
	se.setOutcome(func(_ string, n int32) error {
		if n <= k {
			return LoginChangedRequeue(ProviderAuth("sub1", planErr("llm.test.sign_in_needed")))
		}
		return nil
	})
	m := se.material("a.pdf")
	se.start()
	start := time.Now()
	j := se.waitMaterial(m, model.StatusDone)
	t.Logf("%d login-change requeues then done in %s: attempt %d, runs %d, sends %d", k, time.Since(start).Round(time.Millisecond), j.Attempt, se.runCount(j.ID), se.sends.Load())
	if j.Attempt != 0 || se.runCount(j.ID) != k+1 {
		t.Errorf("RECORD changed: attempt %d, runs %d", j.Attempt, se.runCount(j.ID))
	}
}
