// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexusage

import (
	"fmt"
	"strings"

	"lectureflow/internal/model"
)

// Kind is the class of an Error.
type Kind string

const (
	// KindSignIn: the sign-in gave no usable token or account id, or the
	// service still refused it after one renewal. Only the user can change
	// that (Error.NeedsUser).
	KindSignIn Kind = "sign_in"
	// KindTemporary: the network, a timeout, the service busy or failing
	// (HTTP 429, 5xx), or the sign-in failing for a temporary reason.
	KindTemporary Kind = "temporary"
	// KindRejected: the service refused the request (another 4xx).
	KindRejected Kind = "rejected"
	// KindBlocked: the service's bot protection stopped the request (a
	// Cloudflare block or challenge page, HTTP 403). Nothing tries to get
	// around it.
	KindBlocked Kind = "blocked"
	// KindBadAnswer: the answer is not what the endpoint returns (not a JSON
	// object, a redirect, too long, an unknown result code).
	KindBadAnswer Kind = "bad_answer"
	// KindInvalid: the caller's arguments cannot be sent (an empty or
	// malformed redeem request id or credit id). Nothing was sent.
	KindInvalid Kind = "invalid"
)

// Error codes of this package (SPEC-v2 P14.3): Error.Info gives one of them
// with exactly the params of ErrorParams. No param ever carries a token, an
// account id or anything of an answer's body. The catalog entries and the
// texts are the lead's (testdata/api/error_codes_backend.json, web/i18n;
// proposed texts in web/i18n/_parts/oai-codex.*).
const (
	CodeSignInNeeded   = "codexusage.sign_in_needed"  // sign in again
	CodeTemporary      = "codexusage.temporary"       // the service cannot be reached now: try again later
	CodeRejected       = "codexusage.rejected"        // the service refused the request (status, code)
	CodeBlocked        = "codexusage.blocked"         // the service's protection stopped the request; LectureFlow does not get around it
	CodeBadAnswer      = "codexusage.bad_answer"      // an answer LectureFlow cannot read
	CodeInvalidRequest = "codexusage.invalid_request" // the request cannot be sent as it is
	// CodeConsumeUnknown: ConsumeResetCredit failed after its request may
	// have reached the service (Error.MaybeSent): whether the reset was used
	// is not known. Read the usage again; a retry with the same redeem
	// request id should not use a second credit (the service treats the id
	// as the attempt's idempotency key; LectureFlow cannot guarantee it).
	CodeConsumeUnknown = "codexusage.consume_unknown"
)

// ErrorCodes lists the codes this package defines.
var ErrorCodes = []string{CodeSignInNeeded, CodeTemporary, CodeRejected, CodeBlocked, CodeBadAnswer, CodeInvalidRequest, CodeConsumeUnknown}

// ErrorParams lists each code's params (Error.Info sends exactly these).
var ErrorParams = map[string][]string{
	CodeSignInNeeded:   {},
	CodeTemporary:      {},
	CodeRejected:       {"status", "code"},
	CodeBlocked:        {},
	CodeBadAnswer:      {},
	CodeInvalidRequest: {},
	CodeConsumeUnknown: {},
}

// Ops of an Error.
const (
	OpUsage        = "usage"
	OpResetCredits = "reset_credits"
	OpConsume      = "consume"
)

// Error is the error of every call of Client. Its text names the operation,
// the kind, the HTTP status and the service's cleaned error code — never a
// token, an account id or any of an answer's body.
type Error struct {
	Op     string // OpUsage, OpResetCredits, OpConsume
	Kind   Kind
	Status int    // the HTTP status; 0 = none
	Code   string // the service's error code, cleaned (a lower-case identifier or "other"); "" = none
	// MaybeSent (ConsumeResetCredit only): the request may have reached the
	// service, so whether the credit was used is not known. A retry must
	// reuse the same redeem request id.
	MaybeSent bool
	// err: the cause (the transport's, the context's, the sign-in's); its
	// text is never part of Error's.
	err error
}

func (e *Error) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "codexusage: %s: %s", e.Op, e.Kind)
	if e.Status > 0 {
		fmt.Fprintf(&b, ", HTTP %d", e.Status)
	}
	if e.Code != "" {
		b.WriteString(", code " + e.Code)
	}
	if e.MaybeSent {
		b.WriteString(", the request may have reached the service")
	}
	return b.String()
}

// Unwrap gives the cause: errors.Is(err, context.Canceled) and the like
// see it, and errors.As finds the sign-in's error.
func (e *Error) Unwrap() error { return e.err }

// NeedsUser reports an error only the user can resolve (sign in again).
func (e *Error) NeedsUser() bool { return e.Kind == KindSignIn }

// code is the error's code (see the constants).
func (e *Error) code() string {
	if e.Op == OpConsume && e.MaybeSent {
		return CodeConsumeUnknown
	}
	switch e.Kind {
	case KindSignIn:
		return CodeSignInNeeded
	case KindRejected:
		return CodeRejected
	case KindBlocked:
		return CodeBlocked
	case KindBadAnswer:
		return CodeBadAnswer
	case KindInvalid:
		return CodeInvalidRequest
	}
	return CodeTemporary
}

// Info is the error as a coded error for the API (model.ErrorInfo), with
// exactly the params of ErrorParams.
func (e *Error) Info() model.ErrorInfo {
	code := e.code()
	params := map[string]any{}
	if code == CodeRejected {
		params["status"] = e.Status
		params["code"] = e.Code
	}
	return model.ErrorInfo{Code: code, Params: params, Detail: e.Error()}
}
