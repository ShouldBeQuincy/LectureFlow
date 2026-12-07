// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"testing"
	"time"

	"lectureflow/internal/claudecli"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

func TestCLIRunErrorPlanLimitKeepsAttemptWait(t *testing.T) {
	// The parsed fields of rate-limit-rejected-sdk.txt, with a future reset
	// so the test keeps the same meaning after the fixture's date passes.
	reset := cliNow().Add(time.Hour).Truncate(time.Second).UTC()
	paid := &claudecli.Limits{Status: "rejected", Type: "seven_day", ResetsAt: &reset,
		Overage: claudecli.Overage{Status: "allowed", Known: true, InUse: true}}
	noReset := *paid
	noReset.ResetsAt = nil
	past := reset.Add(-2 * time.Hour)
	expired := *paid
	expired.ResetsAt = &past
	ordinary := &claudecli.Limits{Status: "rejected", ResetsAt: &reset, Overage: claudecli.Overage{Known: true}}
	unknown := &claudecli.Limits{Status: "rejected", ResetsAt: &reset, Overage: claudecli.Overage{Status: "allowed"}}

	saved := cliRT.runtime()
	t.Cleanup(func() {
		ConfigureCLI(saved)
		resetCLIState()
	})
	configure := func(allow bool) {
		rt := noCLIRuntime()
		if allow {
			rt.AllowOverage = func(string) bool { return true }
		}
		ConfigureCLI(rt)
	}

	for _, tc := range []struct {
		name   string
		limits *claudecli.Limits
		allow  bool
		after  func(string) // between recording this reply and returning its error
		detail string
	}{
		{name: "sdk_rejected_with_paid_overage", limits: paid, detail: sched.DetailOverage},
		{name: "paid_overage_without_reset", limits: &noReset, detail: sched.DetailOverage},
		{name: "paid_overage_with_expired_reset", limits: &expired, detail: sched.DetailOverage},
		{name: "explicit_opt_in", limits: paid, allow: true},
		{name: "ordinary_rejection", limits: ordinary},
		{name: "overage_status_without_usage_flag", limits: unknown},
		{name: "no_limit_event"},
		{name: "later_reply_and_opt_in", limits: paid, detail: sched.DetailOverage, after: func(id string) {
			noteCLILimits(id, ordinary)
			configure(true)
		}},
		{name: "later_opt_out_and_paid_reply", limits: paid, allow: true, after: func(id string) {
			configure(false)
			noteCLILimits(id, paid)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configure(tc.allow)
			call := callInfo{provider: t.Name(), providerName: "Sub"}
			ce := &claudecli.Error{Kind: claudecli.KindPlanLimit, Limits: tc.limits}
			if tc.limits != nil {
				ce.ResetsAt = tc.limits.ResetsAt
			}
			var until time.Time
			if ce.ResetsAt != nil && ce.ResetsAt.After(cliNow()) {
				until = *ce.ResetsAt
			}

			paused, pauseUntil := noteCLILimits(call.provider, ce.Limits)
			if paused != (tc.detail == sched.DetailOverage) || paused && !pauseUntil.Equal(until) {
				t.Fatalf("unexpected decision for this reply: paused=%v until=%v", paused, pauseUntil)
			}
			if tc.after != nil {
				tc.after(call.provider)
			}

			err, retry := cliRunErrorWithPause(call, ce, cliReady{}, 0, paused, pauseUntil)
			if retry {
				t.Fatal("a rejected plan-limit request was marked for retry")
			}
			mustWait(t, err, call.provider, model.WaitPlanLimit, until, tc.detail)
			mustCode(t, err, CodeCLIPlanLimit, true, "reason", tc.detail)
		})
	}
}

func TestCLIRunErrorWithPauseBoundaries(t *testing.T) {
	call := callInfo{provider: "p1", providerName: "Sub"}
	reset := cliNow().Add(time.Hour).Truncate(time.Second).UTC()
	// This attempt recorded a pause earlier. Its deadline has since passed.
	until := reset.Add(-2 * time.Hour)

	t.Run("uses_the_captured_deadline", func(t *testing.T) {
		ce := &claudecli.Error{Kind: claudecli.KindPlanLimit, ResetsAt: &reset}
		err, retry := cliRunErrorWithPause(call, ce, cliReady{}, 0, true, until)
		if retry {
			t.Fatal("a paused plan-limit request was marked for retry")
		}
		mustWait(t, err, call.provider, model.WaitPlanLimit, until, sched.DetailOverage)
		mustCode(t, err, CodeCLIPlanLimit, true, "resets_at", until.Format(time.RFC3339))
	})

	t.Run("model_needs_credits", func(t *testing.T) {
		ce := &claudecli.Error{Kind: claudecli.KindModelNeedsCredits, Detail: "credits_required"}
		err, retry := cliRunErrorWithPause(call, ce, cliReady{}, 0, true, until)
		if retry {
			t.Fatal("a model that needs credits was marked for retry")
		}
		mustCode(t, err, CodeCLIModelNeedsCredits, true)
		mustWait(t, err, call.provider, "", time.Time{}, "")
	})
}
