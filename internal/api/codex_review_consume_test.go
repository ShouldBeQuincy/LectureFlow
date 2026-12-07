// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"net/http"
	"strings"
	"testing"

	"lectureflow/internal/codexusage"
	"lectureflow/internal/llm/llmtest"
)

// consumeThrice sends the same confirmed consume three times, the fake
// service answering 500 (outcome unknown), then middle, then 400.
func consumeThrice(t *testing.T, middle string) (do func() (int, string)) {
	t.Helper()
	ce := newCodexEnv(t)
	var list ResetCreditsView
	ce.call("GET", ce.path("/reset-credits"), nil, http.StatusOK, &list)
	if list.AccountBinding == "" {
		t.Fatal("missing test login binding")
	}
	body := map[string]any{"redeem_request_id": "00000000-0000-4000-8000-000000000123", "credit_id": "credit-2", "account_binding": list.AccountBinding}
	ce.cx.NextConsume(llmtest.WhamAnswer{Status: http.StatusInternalServerError}, llmtest.WhamAnswer{Body: `{"code":"` + middle + `"}`},
		llmtest.WhamAnswer{Status: http.StatusBadRequest, Body: `{"error":{"code":"invalid_request"}}`})
	return func() (int, string) {
		r, b := ce.do("POST", ce.path("/reset-credits/consume"), body)
		return r.StatusCode, string(b)
	}
}

// Review finding 2 (2026-11-28): a consume whose outcome was unknown, retried
// by the user with the same redeem_request_id, answered nothing_to_reset or
// no_credit. Neither says whether the first try used a credit (the dialog
// keeps showing it as unknown), so a further retry that the service refuses
// is still 502 codexusage.consume_unknown, not codexusage.rejected. The real
// handler, against the repository's fake service.
func TestReviewUncertainCreditSurvivesInconclusiveRetry(t *testing.T) {
	for _, middle := range []string{"nothing_to_reset", "no_credit"} {
		t.Run(middle, func(t *testing.T) {
			do := consumeThrice(t, middle)
			if st, b := do(); st != http.StatusBadGateway || !strings.Contains(b, codexusage.CodeConsumeUnknown) {
				t.Fatalf("first: %d %s", st, b)
			}
			if st, b := do(); st != http.StatusOK || !strings.Contains(b, `"code":"`+middle+`"`) {
				t.Fatalf("second: %d %s", st, b)
			}
			if st, b := do(); st != http.StatusBadGateway || !strings.Contains(b, codexusage.CodeConsumeUnknown) {
				t.Fatalf("after uncertain -> %s -> rejected: got %d %s; want 502 %s", middle, st, b, codexusage.CodeConsumeUnknown)
			}
		})
	}
}

// The answers that settle the request do end the unknown outcome: after
// reset (used now) or already_redeemed (used before), a refused retry is
// the service's refusal, 409 codexusage.rejected.
func TestReviewSettledCreditEndsUnknown(t *testing.T) {
	for _, middle := range []string{"reset", "already_redeemed"} {
		t.Run(middle, func(t *testing.T) {
			do := consumeThrice(t, middle)
			if st, b := do(); st != http.StatusBadGateway || !strings.Contains(b, codexusage.CodeConsumeUnknown) {
				t.Fatalf("first: %d %s", st, b)
			}
			if st, b := do(); st != http.StatusOK || !strings.Contains(b, `"code":"`+middle+`"`) {
				t.Fatalf("second: %d %s", st, b)
			}
			if st, b := do(); st != http.StatusConflict || !strings.Contains(b, codexusage.CodeRejected) {
				t.Fatalf("after uncertain -> %s -> rejected: got %d %s; want 409 %s", middle, st, b, codexusage.CodeRejected)
			}
		})
	}
}
