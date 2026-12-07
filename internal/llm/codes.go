// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"errors"

	"lectureflow/internal/model"
)

// Error codes of the client (v2 P14.3). The errors of Complete are
// *model.CodedError (job.error stores the code and params, the Chinese text
// is the detail); the Chinese texts with their {param} placeholders are in
// testdata/api/error_codes_backend.json. role params hold a role id
// (model.Role*), translated by the front end before interpolation.
const (
	// target resolution
	CodeSnapshotProviderDeleted = "llm.snapshot_provider_deleted" // provider
	CodeNoModel                 = "llm.no_model"                  // role
	CodeNoAPIKey                = "llm.no_api_key"                // provider
	CodeUnknownRole             = "llm.unknown_role"              // role (config.toml only)
	CodeProviderNotConfigured   = "llm.provider_not_configured"   // role, provider (config.toml only)
	// CodeWireUnavailable: the provider's type speaks a wire (model.Wire*)
	// this build cannot send yet.
	CodeWireUnavailable = "llm.wire_unavailable" // provider

	// the last failure of a request (SPEC §12, §17.6, appendix D2); every
	// one has role and retries (transport retries made), some more
	CodeTruncated     = "llm.truncated"            // role, retries, provider, model, max_tokens (0 = the server's limit)
	CodeRefusal       = "llm.refusal"              // role, retries, provider, model, category ("" = none given)
	CodeNetwork       = "llm.network"              // role, retries
	CodeTimeout       = "llm.timeout"              // role, retries, seconds
	CodeIdleTimeout   = "llm.idle_timeout"         // role, retries, seconds (the idle timeout of a streamed request; SEC4 M5)
	CodeTimeLimit     = "llm.time_limit"           // role, retries, seconds, provider, model (a streamed answer still coming at the attempt timeout; SEC4 M4)
	CodeBadResponse   = "llm.bad_response"         // role, retries
	CodeRejected      = "llm.rejected"             // role, retries, status, provider, model
	CodeNoBalance     = "llm.insufficient_balance" // role, retries, provider
	CodeRateLimited   = "llm.rate_limited"         // role, retries
	CodeOverloaded    = "llm.overloaded"           // role, retries
	CodeServerError   = "llm.server_error"         // role, retries, status
	CodeRequestFailed = "llm.request_failed"       // role, retries, status, provider, model

	// "测试连接" and "探测模型" (A5.3); the provider's own body is only in the detail
	CodeProbeNoModel       = "llm.probe.no_model"             //
	CodeProbeNoModelNoList = "llm.probe.no_model_list_failed" //
	CodeProbeBadBaseURL    = "llm.probe.bad_base_url"         //
	CodeProbeTimeout       = "llm.probe.timeout"              // seconds
	CodeProbeNetwork       = "llm.probe.network"              //
	CodeProbeHTTP          = "llm.probe.http"                 // status
	CodeProbeNotJSON       = "llm.probe.not_json"             //
	CodeProbeBadModelList  = "llm.probe.bad_model_list"       //
	CodeProbeNoAPIKey      = "llm.probe.no_api_key"           // provider
	// CodeProbeFailed: a failed probe whose error has no code of its own.
	CodeProbeFailed = "llm.probe.failed"

	// the Claude Code CLI (model.WireCLIStream, cli.go); a rate limit, an
	// overload, a time-out, a refusal and a truncation keep the codes above
	CodeCLINotInstalled    = "llm.cli.not_installed"     // provider; extra CodeCLINpmShim when only an npm launcher was found
	CodeCLINpmShim         = "llm.cli.npm_shim"          // (an extra sentence of CodeCLINotInstalled)
	CodeCLITooOld          = "llm.cli.too_old"           // provider, version, min_version
	CodeCLIIncompatible    = "llm.cli.incompatible"      // provider, version ("" = not known)
	CodeCLISignedOut       = "llm.cli.signed_out"        // provider, expired
	CodeCLIWrongBilling    = "llm.cli.wrong_billing"     // provider, auth_method ("unknown" = not known), vars (the billing variables of the environment; [] = none); extra CodeCLIBillingVars, CodeCLIAuthMethod
	CodeCLIBillingVars     = "llm.cli.billing_vars"      // vars (an extra sentence of CodeCLIWrongBilling)
	CodeCLIAuthMethod      = "llm.cli.auth_method"       // auth_method (an extra sentence of CodeCLIWrongBilling)
	CodeCLIPlanLimit       = "llm.cli.plan_limit"        // provider, resets_at (RFC 3339, "" = not given), reason ("" | "overage"); extra CodeCLIPlanResets, CodeCLIOverage
	CodeCLIPlanResets      = "llm.cli.plan_limit_resets" // resets_at (an extra sentence of CodeCLIPlanLimit)
	CodeCLIOverage         = "llm.cli.overage"           // (an extra sentence of CodeCLIPlanLimit, reason overage)
	CodeCLIBadModel        = "llm.cli.bad_model"         // role, retries, provider, model
	CodeCLIUnexpectedAgent = "llm.cli.unexpected_agent"  // role, retries, provider
	CodeCLIHooksActive     = "llm.cli.hooks_active"      // role, retries, provider (a Claude Code hook ran; the detail names its event)
	CodeCLIBadOutput       = "llm.cli.bad_output"        // role, retries, provider
	CodeCLICrashed         = "llm.cli.crashed"           // role ("" outside a request), retries, provider

	// CodeCLIModelNeedsCredits: the model needs paid usage credits on the
	// user's Claude plan (permanent: another model, or credits turned on).
	CodeCLIModelNeedsCredits = "llm.cli.model_needs_credits" // role, retries, provider, model
)

// ErrorCodes lists the codes this package defines: the Claude Code CLI
// wire's (cli_errors.go) and the Codex dialect's (codex_codes.go) after the
// last failures of a request, the subscription wires' (subscription_codes.go)
// last, so that the probe codes, the llm.sub.* codes and llm.sub.time_limit
// keep their places (a test pins them).
var ErrorCodes = []string{
	CodeSnapshotProviderDeleted, CodeNoModel, CodeNoAPIKey, CodeUnknownRole, CodeProviderNotConfigured, CodeWireUnavailable,
	CodeTruncated, CodeRefusal, CodeNetwork, CodeTimeout, CodeIdleTimeout, CodeTimeLimit, CodeBadResponse, CodeRejected, CodeNoBalance,
	CodeRateLimited, CodeOverloaded, CodeServerError, CodeRequestFailed,
	CodeCLINotInstalled, CodeCLINpmShim, CodeCLITooOld, CodeCLIIncompatible, CodeCLISignedOut, CodeCLIWrongBilling,
	CodeCLIBillingVars, CodeCLIAuthMethod, CodeCLIPlanLimit, CodeCLIPlanResets, CodeCLIOverage, CodeCLIBadModel, CodeCLIUnexpectedAgent,
	CodeCLIHooksActive, CodeCLIBadOutput, CodeCLICrashed, CodeCLIModelNeedsCredits,
	CodeCodexUsageLimit, CodeCodexQuotaExhausted, CodeCodexNotIncluded, CodeCodexWorkspaceDenied, CodeCodexBlocked, CodeCodexRejected,
	CodeProbeNoModel, CodeProbeNoModelNoList, CodeProbeBadBaseURL, CodeProbeTimeout, CodeProbeNetwork,
	CodeProbeHTTP, CodeProbeNotJSON, CodeProbeBadModelList, CodeProbeNoAPIKey, CodeProbeFailed,
	CodeSubSignInNeeded, CodeSubTokenUnavailable, CodeSubPlanLimit, CodeSubUnsupportedField,
	CodeSubNotEligible, CodeSubRejected, CodeSubEffortUnsupported, CodeSubFastResponseUnavailable, CodeSubInvalidRequest,
	CodeSubTimeLimit,
}

// probeError is an error of TestConnection / ProbeModels: its text is the
// Chinese message as before (the API caches it as text: "探测模型失败：…")
// and errors.As finds its coded form, with the message as the detail. The
// message never contains the key.
type probeError struct {
	msg   string
	coded *model.CodedError
}

func (e *probeError) Error() string { return e.msg }

// As lets errors.As(err, &ce) with ce *model.CodedError find the coded form.
func (e *probeError) As(target any) bool {
	if p, ok := target.(**model.CodedError); ok {
		*p = e.coded
		return true
	}
	return false
}

func probeErr(code string, params map[string]any, msg string) error {
	return &probeError{msg: msg, coded: &model.CodedError{Info: model.ErrorInfo{Code: code, Params: params}, Err: errors.New(msg)}}
}

// failedTest is the TestResult of a failed test: Error the message,
// ErrorInfo its code with the message as the detail.
func failedTest(err error) TestResult {
	res := TestResult{Error: err.Error()}
	var ce *model.CodedError
	if errors.As(err, &ce) {
		info := ce.Info
		info.Detail = err.Error()
		res.ErrorInfo = &info
	}
	return res
}
