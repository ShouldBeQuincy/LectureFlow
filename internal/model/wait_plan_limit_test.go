// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package model

import (
	"strings"
	"testing"
	"time"
)

// oai-step4: the parameterised plan_limit values.
func TestWaitPlanLimitValues(t *testing.T) {
	at := time.Date(2026, 11, 24, 14, 20, 0, 0, time.FixedZone("CST", 8*3600))
	if got := WaitPlanLimitUntil(at); got != "plan_limit:1795501200" {
		t.Fatalf("WaitPlanLimitUntil = %q", got)
	}
	if WaitPlanLimitOverage != "plan_limit:overage" || WaitPlanLimitPrefix != "plan_limit:" {
		t.Fatalf("%q %q", WaitPlanLimitOverage, WaitPlanLimitPrefix)
	}
	// Every form starts with plan_limit, none collides with another wait.
	for _, v := range []string{WaitPlanLimitUntil(at), WaitPlanLimitOverage} {
		if !strings.HasPrefix(v, WaitPlanLimit) {
			t.Errorf("%q", v)
		}
	}
	for _, other := range []string{WaitAPISlot, WaitBudget, WaitCPUSlot, WaitProviderAuth} {
		if strings.HasPrefix(other, WaitPlanLimit) {
			t.Errorf("%q collides", other)
		}
	}
}

// An unknown provider type (refused by validation before it gets here)
// counts toward the daily budget and is keyed: the scheduler neither leaves
// it outside the budget nor holds it for a sign-in (oai-step4, review R106).
func TestCapsForUnknownTypeCountsTowardTheBudget(t *testing.T) {
	c := CapsFor("no-such-type")
	if !c.DailyBudget || c.Auth != AuthAPIKey {
		t.Fatalf("unknown type: %+v", c)
	}
}
