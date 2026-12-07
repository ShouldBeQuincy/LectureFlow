// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"lectureflow/internal/model"
)

func TestProviderWaitCarriesTheCodedError(t *testing.T) {
	coded := model.Errorf("llm.test.plan_limit", map[string]any{"provider": "Plan"}, errors.New("用量已达上限"))
	until := time.Date(2026, 11, 24, 14, 20, 0, 0, time.UTC)

	err := PlanLimit("p1", until, DetailOverage, coded)
	w, ok := AsProviderWait(fmt.Errorf("stage: %w", err))
	if !ok {
		t.Fatal("not found through a wrapping error")
	}
	if w.Reason != model.WaitPlanLimit || w.ProviderID != "p1" || !w.Until.Equal(until) || w.Detail != DetailOverage {
		t.Errorf("plan limit: %+v", w)
	}
	// Until the scheduler acts on it, it is the permanent coded error.
	if !IsPermanent(err) {
		t.Error("a plan limit is retried")
	}
	var ce *model.CodedError
	if !errors.As(err, &ce) || ce.Info.Code != "llm.test.plan_limit" {
		t.Errorf("coded error lost: %v", err)
	}
	if err.Error() != coded.Error() {
		t.Errorf("text %q, want the coded error's %q", err.Error(), coded.Error())
	}

	// No reset time unless the service gave one.
	w, _ = AsProviderWait(PlanLimit("p1", time.Time{}, "", coded))
	if !w.Until.IsZero() || w.Detail != "" {
		t.Errorf("plan limit without a time: %+v", w)
	}
}

func TestProviderAuth(t *testing.T) {
	coded := model.Errorf("llm.test.signed_out", nil, errors.New("需要重新登录"))
	err := ProviderAuth("p2", coded)
	w, ok := AsProviderWait(err)
	if !ok || w.Reason != model.WaitProviderAuth || w.ProviderID != "p2" || !w.Until.IsZero() || w.Detail != "" {
		t.Errorf("provider auth: %+v (%v)", w, ok)
	}
	if !IsPermanent(err) {
		t.Error("a sign-in error is retried")
	}
}

func TestOtherErrorsAreNotProviderWaits(t *testing.T) {
	for _, err := range []error{nil, errors.New("x"), Permanent(errors.New("x"))} {
		if w, ok := AsProviderWait(err); ok || w != nil {
			t.Errorf("%v: found %+v", err, w)
		}
	}
	// A wait is not a rate limit: the two reasons are their own values.
	if model.WaitPlanLimit == model.WaitAPISlot || model.WaitProviderAuth == model.WaitAPISlot {
		t.Error("waiting reasons collide")
	}
}
