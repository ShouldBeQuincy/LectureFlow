// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"strings"
	"testing"
	"time"

	"lectureflow/internal/model"
)

func TestRCReproResumeAfterSignInLosesBillingProtection(t *testing.T) {
	testExplicitCLIResume(t, true)
}

func TestCLIExplicitRetryAfterOrdinaryLimitChecksBilling(t *testing.T) {
	testExplicitCLIResume(t, false)
}

func testExplicitCLIResume(t *testing.T, signIn bool) {
	t.Helper()
	e := newBillingGuardFixture(t)
	hold := model.WaitPlanLimit
	if signIn {
		hold = model.WaitProviderAuth
		e.fake.scriptFile("run-1", "login-expired.txt")
	} else {
		e.fake.scriptFile("run-1", "plan-session-limit.txt")
	}
	rate := cliRateLimitAt(true, e.clock.Load()+3600)
	script := cliSuccessScript("second", rate, cliUsage)
	e.fake.script("run-2", strings.Replace(script, "stdout "+rate, "sleep 20s\nstdout "+rate, 1))
	e.start(t)
	select {
	case <-e.stage.returns:
	case <-time.After(8 * time.Second):
		t.Fatal("first request did not return")
	}
	billingGuardWait(t, "initial provider hold", func() bool {
		w, ok := e.scheduler.ProviderWaits()[e.provider]
		return ok && w.Reason == hold && w.Detail == "" && len(e.scheduler.RunningJobs()) == 0
	})
	if signIn {
		WarmCLI(e.provider)
		if !WaitCLIBackground(8*time.Second) || !CLIReady(e.provider) {
			t.Fatal("fake CLI not ready again")
		}
	}
	e.scheduler.ResumeProvider(e.provider)
	select {
	case <-e.stage.stream:
	case <-time.After(8 * time.Second):
		t.Fatal("the trial after the resume did not stream")
	}
	if runs := e.runsAfterScanUpTo(t, 3); runs != 2 {
		t.Fatalf("fake inference starts = %d, want 2 (refused + trial)", runs)
	}
}
