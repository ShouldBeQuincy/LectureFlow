// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"errors"
	"time"

	"lectureflow/internal/model"
)

// ProviderWaitError says that a provider cannot take requests until
// something outside the request changes: its subscription's usage limit is
// reached, or the user has to sign in again. It is how a wire of
// internal/llm tells the scheduler which waiting_for the lecture is in
// (shared contract of the subscription providers, decisions D23).
//
// It is not a rate limit. Nothing backs off and retries, and the API pool
// keeps its concurrency.
//
// The scheduler acts on it (provider_hold.go): the job goes back to the
// queue with the provider's waiting_for and the coded error in Err, and the
// provider is held. IsPermanent is true for it, so anything else that sees
// it (a stage, a caller outside the scheduler) treats it like
// Permanent(Err): it is never retried.
type ProviderWaitError struct {
	// Reason is the waiting_for value: model.WaitPlanLimit or
	// model.WaitProviderAuth.
	Reason     string
	ProviderID string
	// Until is when the service said the limit resets. Zero when it gave no
	// time; it is never computed from anything else.
	Until time.Time
	// Detail narrows a plan limit: "" for a used-up limit, DetailOverage
	// when the service reports that paid overage is being spent and the
	// provider's AllowOverage is off.
	Detail string
	// Err is the coded error for the job's record. It is permanent.
	Err error
}

// DetailOverage is ProviderWaitError.Detail of a plan limit that is paid
// overage being spent.
const DetailOverage = "overage"

func (e *ProviderWaitError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return "provider " + e.ProviderID + " waits: " + e.Reason
}

func (e *ProviderWaitError) Unwrap() error { return e.Err }

// PlanLimit reports that the provider's subscription cannot be used for now.
// until is the reset time the service gave, or the zero time; detail is ""
// or DetailOverage; err is the coded error for the job's record.
func PlanLimit(providerID string, until time.Time, detail string, err error) error {
	return &ProviderWaitError{Reason: model.WaitPlanLimit, ProviderID: providerID, Until: until, Detail: detail, Err: Permanent(err)}
}

// ProviderAuth reports that the provider needs the user: sign in again, or
// whatever else only the user can do to make it usable. err is the coded
// error for the job's record.
func ProviderAuth(providerID string, err error) error {
	return &ProviderWaitError{Reason: model.WaitProviderAuth, ProviderID: providerID, Err: Permanent(err)}
}

// AsProviderWait returns the ProviderWaitError err is or wraps.
func AsProviderWait(err error) (*ProviderWaitError, bool) {
	var w *ProviderWaitError
	if errors.As(err, &w) {
		return w, true
	}
	return nil, false
}
