// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/llm/llmtest"
)

// The classification of the Responses adapter's failures (responses.go):
// every class from an HTTP answer in both body shapes, and that a used-up
// plan is never throttling.

func TestResponsesHTTPErrorClasses(t *testing.T) {
	resets := time.Unix(1735689600, 0).UTC()
	for name, tc := range map[string]struct {
		status    int
		body      string
		header    http.Header
		class     responsesErrClass
		code      string
		param     string
		resetsAt  time.Time
		retryable bool
		ra        time.Duration
	}{
		"401 error object": {401, `{"error":{"code":"subscription_sharing_invalid_user","message":"m"}}`, nil, respClassReauth, "subscription_sharing_invalid_user", "", time.Time{}, false, 0},
		"401 detail":       {401, `{"detail":"Unauthorized"}`, nil, respClassReauth, "", "", time.Time{}, false, 0},
		"401 any code":     {401, `{"error":{"code":"rate_limit_exceeded"}}`, nil, respClassReauth, "rate_limit_exceeded", "", time.Time{}, false, 0},
		"403 scope":        {403, `{"error":{"code":"chatpass_v2_scope_not_authorized"}}`, nil, respClassReauth, "chatpass_v2_scope_not_authorized", "", time.Time{}, false, 0},
		"plan limit":       {429, `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"m"}}`, nil, respClassPlanLimit, "subscription_sharing_usage_limit_exceeded", "", time.Time{}, false, 0},
		"plan limit, retry-after ignored": {429, `{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}`, http.Header{"Retry-After": {"30"}},
			respClassPlanLimit, "subscription_sharing_usage_limit_exceeded", "", time.Time{}, false, 30 * time.Second},
		"plan limit as detail": {429, `{"detail":"subscription_sharing_usage_limit_exceeded"}`, nil, respClassPlanLimit, "subscription_sharing_usage_limit_exceeded", "", time.Time{}, false, 0},
		"second dialect's plan limit": {429, `{"error":{"type":"usage_limit_reached","plan_type":"pro","resets_at":1735689600,"limit_window_minutes":300}}`, nil,
			respClassPlanLimit, "usage_limit_reached", "", resets, false, 0},
		"resets_at of another type": {429, `{"error":{"type":"usage_limit_reached","resets_at":"soon"}}`, nil, respClassPlanLimit, "usage_limit_reached", "", time.Time{}, false, 0},
		"resets_at out of range":    {429, `{"error":{"type":"usage_limit_reached","resets_at":99999999999999}}`, nil, respClassPlanLimit, "usage_limit_reached", "", time.Time{}, false, 0},
		"insufficient quota": {429, `{"error":{"type":"insufficient_quota","code":"insufficient_quota","message":"m"}}`, nil,
			respClassPlanLimit, "insufficient_quota", "", time.Time{}, false, 0},
		"plain 429":        {429, `{"error":{"code":"rate_limit_exceeded"}}`, http.Header{"Retry-After": {"7"}}, respClassRateLimited, "rate_limit_exceeded", "", time.Time{}, true, 7 * time.Second},
		"429 without body": {429, ``, nil, respClassRateLimited, "", "", time.Time{}, true, 0},
		"unsupported": {400, `{"error":{"code":"subscription_sharing_unsupported_capability","param":"temperature","message":"m"}}`, nil,
			respClassUnsupported, "subscription_sharing_unsupported_capability", "temperature", time.Time{}, false, 0},
		"unsupported, odd param": {400, `{"error":{"code":"subscription_sharing_unsupported_capability","param":"Bearer tok_test_x y"}}`, nil,
			respClassUnsupported, "subscription_sharing_unsupported_capability", "other", time.Time{}, false, 0},
		"not eligible":            {403, `{"error":{"code":"subscription_sharing_user_not_eligible"}}`, nil, respClassNotEligible, "subscription_sharing_user_not_eligible", "", time.Time{}, false, 0},
		"usage unavailable":       {503, `{"error":{"code":"subscription_sharing_usage_unavailable"}}`, nil, respClassTransient, "subscription_sharing_usage_unavailable", "", time.Time{}, true, 0},
		"user unavailable":        {503, `{"detail":"Service Unavailable"}`, nil, respClassTransient, "", "", time.Time{}, true, 0},
		"a new _unavailable code": {403, `{"error":{"code":"something_unavailable"}}`, nil, respClassTransient, "something_unavailable", "", time.Time{}, false, 0},
		"500":                     {500, `<html>oops</html>`, nil, respClassTransient, "", "", time.Time{}, true, 0},
		"502":                     {502, ``, nil, respClassTransient, "", "", time.Time{}, true, 0},
		"route":                   {403, `{"error":{"code":"subscription_sharing_route_not_supported"}}`, nil, respClassPermanent, "subscription_sharing_route_not_supported", "", time.Time{}, false, 0},
		"403 detail":              {403, `{"detail":"Forbidden"}`, nil, respClassPermanent, "", "", time.Time{}, false, 0},
		"404":                     {404, `{"error":{"code":"not_found"}}`, nil, respClassPermanent, "not_found", "", time.Time{}, false, 0},
		"400 unknown":             {400, `{"error":{"type":"invalid_request_error","code":null}}`, nil, respClassPermanent, "invalid_request_error", "", time.Time{}, false, 0},
		"gateway string error":    {400, `{"error":"bad gateway thing"}`, nil, respClassPermanent, "", "", time.Time{}, false, 0},
		"code with a message":     {400, `{"error":{"code":"Not An Identifier, see https://x"}}`, nil, respClassPermanent, "other", "", time.Time{}, false, 0},
	} {
		ae, f := respDialect(responsesFields{}).httpFailure(tc.status, tc.header, []byte(tc.body))
		if f.class != tc.class || f.code != tc.code || f.param != tc.param || !f.resetsAt.Equal(tc.resetsAt) || f.status != tc.status {
			t.Errorf("%s: failure %+v", name, f)
		}
		if ae.kind != failStatus || ae.status != tc.status || ae.retryable() != tc.retryable || ae.retryAfter != tc.ra || ae.inStream {
			t.Errorf("%s: attemptErr %+v (retryable %v)", name, ae, ae.retryable())
		}
		if strings.Contains(ae.err.Error()+ae.body, "message") || strings.Contains(ae.body, "oops") || strings.Contains(ae.body, "tok_test") {
			t.Errorf("%s: the body in the error: %v / %s", name, ae.err, ae.body)
		}
	}
}

// A used-up plan and ordinary throttling arrive as HTTP 429 alike; they are
// different classes, and only throttling is retried.
func TestResponsesPlanLimitIsNotRateLimit(t *testing.T) {
	d := respDialect(responsesFields{})
	planAE, plan := d.httpFailure(429, nil, []byte(`{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}`))
	rateAE, rate := d.httpFailure(429, nil, []byte(`{"error":{"code":"rate_limit_exceeded"}}`))
	if plan.class == rate.class || plan.class != respClassPlanLimit || rate.class != respClassRateLimited {
		t.Fatalf("classes %v %v", plan.class, rate.class)
	}
	if planAE.retryable() || !planAE.permanent || !rateAE.retryable() || rateAE.permanent {
		t.Errorf("plan %+v rate %+v", planAE, rateAE)
	}
	// A used-up quota is not throttling either.
	if quotaAE, quota := d.httpFailure(429, nil, []byte(`{"error":{"type":"insufficient_quota"}}`)); quota.class != respClassPlanLimit || quotaAE.retryable() {
		t.Errorf("quota %v %+v", quota.class, quotaAE)
	}
	if !respClassPlanLimit.permanent() || respClassRateLimited.permanent() || respClassTransient.permanent() {
		t.Error("permanent()")
	}
	// In a stream as well.
	planS := streamFailure(d.failure(0, readResponsesError([]byte(`{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}`))))
	rateS := streamFailure(d.failure(0, readResponsesError([]byte(`{"code":"rate_limit_exceeded"}`))))
	if planS.retryable() || !rateS.retryable() || planS.status != 429 || rateS.status != 429 {
		t.Errorf("stream: plan %+v rate %+v", planS, rateS)
	}
}

// Inside a stream an unknown failure is the server's (retried); the known
// codes keep their class; an error event's code may be at the top or in
// "error".
func TestResponsesStreamFailureClasses(t *testing.T) {
	d := respDialect(responsesFields{})
	for raw, want := range map[string]responsesErrClass{
		`{"error":{"code":"server_error"}}`:                               respClassTransient,
		`{"error":{"code":"brand_new_code"}}`:                             respClassTransient,
		`{}`:                                                              respClassTransient,
		`{"code":"context_length_exceeded"}`:                              respClassPermanent,
		`{"type":"error","error":{"type":"invalid_prompt"}}`:              respClassPermanent,
		`{"code":"subscription_sharing_user_not_eligible"}`:               respClassNotEligible,
		`{"code":"subscription_sharing_invalid_user"}`:                    respClassReauth,
		`{"error":{"code":"usage_limit_reached","resets_at":1735689600}}`: respClassPlanLimit,
		`{"code":"slow_down"}`:                                            respClassRateLimited,
		`{"code":"insufficient_quota"}`:                                   respClassPlanLimit,
	} {
		f := d.failure(0, readResponsesError([]byte(raw)))
		ae := streamFailure(f)
		if f.class != want || !ae.inStream || ae.kind != failStatus || ae.permanent != want.permanent() {
			t.Errorf("%s: %v %+v", raw, f.class, ae)
		}
	}
	if f := d.failure(0, readResponsesError([]byte(`{"error":{"code":"usage_limit_reached","resets_at":1735689600}}`))); f.resetsAt.Unix() != 1735689600 {
		t.Errorf("resets_at %v", f.resetsAt)
	}
	// resets_at is only kept for a plan limit.
	if f := d.failure(429, readResponsesError([]byte(`{"error":{"code":"rate_limit_exceeded","resets_at":1735689600}}`))); !f.resetsAt.IsZero() {
		t.Errorf("resets_at of a rate limit %v", f.resetsAt)
	}
}

// The HTTP errors through send: out.aerr and out.fail, no usage missing (an
// error answer generated nothing).
func TestResponsesSendHTTPError(t *testing.T) {
	srv := llmtest.NewResponses(t)
	srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 403, Body: `{"error":{"code":"subscription_sharing_user_not_eligible"}}`})
	out, err := respSend(t, srv, responsesSendOptions{})
	if err != nil || out.aerr == nil || out.fail.class != respClassNotEligible || out.usageInfo.missing || out.started {
		t.Fatalf("err %v aerr %+v fail %+v", err, out.aerr, out.fail)
	}
	// The server's own 401 for a wrong token.
	srv.RequireAuth("Bearer tok_test_other")
	out, err = respSend(t, srv, responsesSendOptions{})
	if err != nil || out.fail.class != respClassReauth || out.aerr.status != 401 {
		t.Fatalf("401: err %v aerr %+v fail %+v", err, out.aerr, out.fail)
	}
	// The catalog's errors are *responsesError with the class.
	_, _, err = respDialect(responsesFields{}).fetchModels(context.Background(), &http.Client{Transport: srv.Transport()})
	var re *responsesError
	if !errors.As(err, &re) || re.f.class != respClassReauth || !strings.Contains(err.Error(), "HTTP 401") || strings.Contains(err.Error(), "llmtest") {
		t.Fatalf("catalog: %v", err)
	}
}

func TestResponsesErrClassNames(t *testing.T) {
	seen := map[string]bool{}
	for c := respClassNone; c <= respClassBadResponse; c++ {
		n := c.String()
		if n == "" || n == "unknown" || seen[n] {
			t.Errorf("class %d: %q", c, n)
		}
		seen[n] = true
	}
	if responsesErrClass(99).String() != "unknown" || responsesErrClass(-1).String() != "unknown" {
		t.Error("out of range")
	}
}
