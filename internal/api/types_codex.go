// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// The bodies of the account usage and reset credit routes (oai-step7, task
// brief oai-brief-6 T7a; codex_account.go). Only for a provider whose
// capabilities.account_usage is plan_windows (the refresh) or whose
// capabilities.reset_credits is true (the credits): no other answer changes.
//
// Counts, times and display text come from the service. Missing values are
// left out (the page shows "不可用"). The *_known / *_exact flags say which
// numbers it gave. The local account_binding accompanies the credit list
// and its confirmation. Access tokens, account IDs and authorization URLs
// never appear in these views.

import (
	"encoding/json"

	"lectureflow/internal/resources"
)

// CreditAccountBinding is an opaque, local reference to the sign-in that
// produced a credit list. Only omission selects the legacy request behaviour.
type CreditAccountBinding string

func (b *CreditAccountBinding) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil || value == "" {
		return errCreditPrecondition
	}
	*b = CreditAccountBinding(value)
	return nil
}

// ResetCreditsView is GET /api/providers/{id}/reset-credits.
//
//	available           how many credits can be used: the service's count
//	                    when available_exact, else the number of available
//	                    credits listed (the list may be cut short: the page
//	                    shows "至少 N", and "不可用" when it is 0 with an
//	                    empty list — never "0 available")
//	available_exact     the service gave the count
//	total_earned        the credits earned so far; only when the service
//	                    gave it (total_earned_known)
//	total_earned_known  the service gave total_earned
//	credits             the credits listed, the soonest to expire first,
//	                    those without an expiry last (always an array)
type ResetCreditsView struct {
	Available        int                  `json:"available"`
	AvailableExact   bool                 `json:"available_exact"`
	TotalEarned      *int                 `json:"total_earned,omitempty"`
	TotalEarnedKnown bool                 `json:"total_earned_known"`
	Credits          []ResetCreditView    `json:"credits"`
	AccountBinding   CreditAccountBinding `json:"account_binding,omitempty"`
}

// ResetCreditView is one credit of ResetCreditsView.
//
//	id           what POST .../reset-credits/consume takes as credit_id
//	type         the service's reset type (e.g. codex_rate_limits); omitted
//	             when it gave none that is an identifier
//	status       available | redeeming | redeemed | unknown
//	title,
//	description  the service's texts as they are (not translated); omitted
//	             when it gave none
//	granted_at   when it was granted (RFC 3339, UTC); omitted when the
//	             service gave no readable time
//	expires_at   when it expires (RFC 3339, UTC); omitted: it does not expire
type ResetCreditView struct {
	ID          string `json:"id"`
	Type        string `json:"type,omitempty"`
	Status      string `json:"status"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	GrantedAt   string `json:"granted_at,omitempty"`
	ExpiresAt   string `json:"expires_at,omitempty"`
}

// ResetCreditConsumeRequest is the body of POST
// /api/providers/{id}/reset-credits/consume: redeem_request_id is the
// idempotency key of one reset attempt (a UUID the page makes with
// crypto.randomUUID() when the user opens the confirmation, and sends again
// unchanged when the user retries that attempt); credit_id names the credit
// to use (omitted: the service picks one). A new client echoes the list's
// account_binding. Omitting it pins the request to its entry login only.
type ResetCreditConsumeRequest struct {
	RedeemRequestID string               `json:"redeem_request_id"`
	CreditID        string               `json:"credit_id,omitempty"`
	AccountBinding  CreditAccountBinding `json:"account_binding,omitempty"`
}

// ResetCreditConsumeView is the 200 answer of POST .../reset-credits/consume.
//
//	code                 reset (a credit was used, the windows were reset) |
//	                     nothing_to_reset (no window needed a reset) |
//	                     no_credit (no credit, or not the one named) |
//	                     already_redeemed (this redeem_request_id was used
//	                     before and succeeded: nothing more was used)
//	credit_id            the credit used, when the service named it
//	windows_reset        how many windows were reset; only when the service
//	                     said (windows_reset_known)
//	windows_reset_known  the service gave windows_reset
//	plan_usage           the account usage (as ProviderAccountView.plan_usage):
//	                     read again for reset, already_redeemed and
//	                     nothing_to_reset
//	plan_usage_refreshed that reading answered in time (R115); false: no
//	                     reading (no_credit), or it failed (plan_usage is the
//	                     one from before, stale, with error) or is still
//	                     running (plan_usage is the one from before; the
//	                     page learns of the new one by SSE "changed"
//	                     provider_usage)
type ResetCreditConsumeView struct {
	Code               string               `json:"code"`
	CreditID           string               `json:"credit_id,omitempty"`
	WindowsReset       *int                 `json:"windows_reset,omitempty"`
	WindowsResetKnown  bool                 `json:"windows_reset_known"`
	PlanUsage          *resources.PlanUsage `json:"plan_usage"`
	PlanUsageRefreshed bool                 `json:"plan_usage_refreshed"`
}
