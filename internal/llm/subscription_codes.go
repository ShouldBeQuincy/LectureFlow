// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"fmt"
	"net/http"

	"lectureflow/internal/model"
)

// Error codes of the subscription wires (task brief W2: prefix llm.sub.*).
// Every code has provider (the provider's name); the errors of Complete add
// role and retries (transport retries made), some more. The Chinese texts
// with their {param} placeholders go into
// testdata/api/error_codes_backend.json (the lead's), the zh-CN and en texts
// into web/i18n/_parts/oai-llm.*.json (CodeSubTimeLimit: oai-llm2.*.json).
//
// The text of an error from the sign-in (SubscriptionAuth) never goes into
// these errors' text, the call log or the service log: it may hold a refresh
// token, a client id or an e-mail address. Only its kind does (authKind);
// errors.As still finds it in the chain.
const (
	// CodeSubSignInNeeded: the provider needs the user to sign in again (the
	// sign-in reports so, or the service still refuses after one refreshed
	// sign-in). The job waits with waiting_for provider_auth and goes on by
	// itself once the user has signed in.
	CodeSubSignInNeeded = "llm.sub.sign_in_needed" // provider (role, retries)
	// CodeSubTokenUnavailable: the sign-in could not give a token for a
	// temporary reason, after the retries. Not permanent.
	CodeSubTokenUnavailable = "llm.sub.token_unavailable" // provider (role, retries)
	// CodeSubPlanLimit: a usage limit of the subscription — the plan's or one
	// the service sets for this app; the service does not say which — is
	// reached. The job waits with waiting_for plan_limit; nothing is retried
	// here.
	CodeSubPlanLimit = "llm.sub.plan_limit" // provider (role, retries)
	// CodeSubUnsupportedField: the service does not take a field or value of
	// the request; param names it ("unknown" when the service did not).
	CodeSubUnsupportedField = "llm.sub.unsupported_field" // provider, role, retries, model, param
	// CodeSubNotEligible: the account may not use its plan here.
	CodeSubNotEligible = "llm.sub.not_eligible" // provider (role, retries)
	// CodeSubRejected: any other rejection of the request; code is the
	// service's cleaned error code ("" = none).
	CodeSubRejected = "llm.sub.rejected" // provider, role, retries, status, code, model
	// CodeSubEffortUnsupported: the role asks for a reasoning effort the
	// provider type cannot send (the settings refuse it; a snapshot may still
	// hold one).
	CodeSubEffortUnsupported = "llm.sub.effort_unsupported" // provider, role, model, effort
	// CodeSubInvalidRequest: the request cannot be sent as it is (the prompt
	// is not valid UTF-8, a parameter is not one the wire can send); the
	// same request would fail again.
	CodeSubInvalidRequest          = "llm.sub.invalid_request"           // provider, role, model
	CodeSubFastResponseUnavailable = "llm.sub.fast_response_unavailable" // provider, role, model
	// CodeSubTimeLimit: CodeTimeLimit of the subscription wires — the answer
	// was still streaming when the attempt timeout ran out; permanent, not
	// sent again (SEC4 M4). Its own code because CodeTimeLimit's text
	// suggests lowering the thinking level, which these providers do not
	// take; this one suggests a faster model only.
	CodeSubTimeLimit = "llm.sub.time_limit" // provider, role, retries, seconds, model
)

// The codes above are listed in ErrorCodes (codes.go).

// subParams are the params every error of a call has.
func subParams(call callInfo, retries int, kv ...any) map[string]any {
	p := map[string]any{"provider": call.providerName, "role": call.role, "retries": retries}
	for i := 0; i+1 < len(kv); i += 2 {
		p[kv[i].(string)] = kv[i+1]
	}
	return p
}

// hiddenCause is an error whose text is msg and whose chain holds cause:
// errors.Is and errors.As see cause, nothing prints its text.
type hiddenCause struct {
	msg   string
	cause error
}

func (e *hiddenCause) Error() string { return e.msg }
func (e *hiddenCause) Unwrap() error { return e.cause }

// authCause is the detail msg of an error caused by the sign-in: msg and the
// sign-in error's kind, never its text; cause stays in the chain.
func authCause(msg string, cause error) error {
	if cause == nil {
		return &hiddenCause{msg: msg}
	}
	return &hiddenCause{msg: msg + "（登录：" + authKind(cause) + "）", cause: cause}
}

// signInNeededError is the coded error of sched.ProviderAuth. cause is the
// sign-in's error (its kind is shown, not its text); detail, when not "",
// is this package's own description of the service's answer (class and
// cleaned identifiers).
func signInNeededError(call callInfo, retries int, cause error, detail string) error {
	return signInNeeded(subParams(call, retries), call.providerName, cause, detail)
}

func signInNeeded(params map[string]any, provider string, cause error, detail string) error {
	msg := fmt.Sprintf("提供商「%s」需要重新登录 ChatGPT：请在设置页重新登录，登录后等待中的任务会自动继续", provider)
	if detail != "" {
		msg += "（" + detail + "）"
	}
	return model.Errorf(CodeSubSignInNeeded, params, authCause(msg, cause))
}

// tokenUnavailableError: the sign-in failed for a temporary reason.
func tokenUnavailableError(call callInfo, retries int, cause error) error {
	return tokenUnavailable(subParams(call, retries), call.providerName, cause)
}

func tokenUnavailable(params map[string]any, provider string, cause error) error {
	return model.Errorf(CodeSubTokenUnavailable, params, authCause(
		fmt.Sprintf("暂时无法取得提供商「%s」的 ChatGPT 登录凭据：网络或登录服务暂时不可用，请稍后点击重试", provider), cause))
}

// planLimitError is the coded error of sched.PlanLimit.
func planLimitError(call callInfo, retries int, f responsesFailure) error {
	return planLimit(subParams(call, retries), call.providerName, f)
}

func planLimit(params map[string]any, provider string, f responsesFailure) error {
	return model.Errorf(CodeSubPlanLimit, params, fmt.Errorf(
		"已达到 ChatGPT 套餐或此应用的用量上限（提供商「%s」），它的请求已暂停。LectureFlow 不会自动改用其他计费方式；可以在 ChatGPT 的设置中查看用量（%s）",
		provider, f.describe()))
}

func unsupportedFieldError(call callInfo, retries int, f responsesFailure) error {
	param := f.param
	if param == "" {
		param = "unknown"
	}
	return model.Errorf(CodeSubUnsupportedField, subParams(call, retries, "model", call.model, "param", param), fmt.Errorf(
		"ChatGPT 套餐的接口不接受这次请求的参数 %s（%s；提供商 %s，模型 %s）：重试同一请求不会有不同的结果，请在设置中检查该角色的模型与参数（%s）",
		param, call.role, call.providerName, call.model, f.describe()))
}

func notEligibleError(call callInfo, retries int, f responsesFailure) error {
	return notEligible(subParams(call, retries), call.providerName, f)
}

func notEligible(params map[string]any, provider string, f responsesFailure) error {
	return model.Errorf(CodeSubNotEligible, params, fmt.Errorf(
		"这个 ChatGPT 账户目前不能在 LectureFlow 中使用它的套餐（提供商「%s」）：可以在设置中为该角色换用其他提供商（%s）",
		provider, f.describe()))
}

func subRejectedError(call callInfo, retries int, e *attemptErr, f responsesFailure) error {
	return model.Errorf(CodeSubRejected, subParams(call, retries, "status", e.status, "code", f.code, "model", call.model), fmt.Errorf(
		"通过 ChatGPT 套餐发出的请求被拒绝（%s，HTTP %d；提供商 %s，模型 %s）：重试同一请求不会有不同的结果，请检查模型名，或在设置中为该角色换用其他模型（%s）",
		call.role, e.status, call.providerName, call.model, e.body))
}

func effortUnsupportedError(call callInfo, effort string) error {
	return model.Errorf(CodeSubEffortUnsupported,
		map[string]any{"provider": call.providerName, "role": call.role, "model": call.model, "effort": effort},
		fmt.Errorf("提供商「%s」不能发送推理努力程度 %s（%s，模型 %s）：请在设置中把该角色的推理努力程度改回默认，然后点击重试",
			call.providerName, effort, call.role, call.model))
}

// subTimeLimitError is finalError's failTimeLimit for the subscription
// wires (CodeSubTimeLimit): the same failure and params as CodeTimeLimit
// (plus retries as every error of these wires), a text that suggests a
// faster model and says that the same request would use the plan's usage
// again — not that it is billed, and nothing of a thinking level.
func subTimeLimitError(call callInfo, retries int, e *attemptErr) error {
	tried := ""
	if retries > 0 {
		tried = fmt.Sprintf("，已重试 %d 次", retries)
	}
	return model.Errorf(CodeSubTimeLimit, subParams(call, retries, "seconds", call.timeout.Seconds(), "model", call.model), fmt.Errorf(
		"提供商「%s」的请求在单次请求的时限内没有输出完（%s，单次请求上限 %s%s；模型 %s）：服务仍在输出时被中止，原样重试多半会再次超时，并再次消耗订阅的用量；可以为该角色换用更快的模型，然后点击重试：%w",
		call.providerName, call.role, call.timeout, tried, call.model, e.err))
}

// invalidRequestError: buildBody refused the request. Its error names the
// problem with a fixed text, never the prompt.
func invalidRequestError(call callInfo, err error) error {
	return model.Errorf(CodeSubInvalidRequest,
		map[string]any{"provider": call.providerName, "role": call.role, "model": call.model},
		fmt.Errorf("提供商「%s」的这次请求无法原样发送（%s，模型 %s）：提示词含有无效的 UTF-8 字符，或参数不能发送；重试同一请求不会有不同的结果：%w",
			call.providerName, call.role, call.model, err))
}

func fastResponseUnavailableError(call callInfo) error {
	return model.Errorf(CodeSubFastResponseUnavailable,
		map[string]any{"provider": call.providerName, "role": call.role, "model": call.model},
		fmt.Errorf("这个模型不再提供快速回应，请关闭开关或更新模型列表（%s，%s）", call.providerName, call.model))
}

// responsesFinalError is finalError for the last failure of a call whose
// class is temporary (respClassTransient, respClassRateLimited) although its
// HTTP status alone would not be retried (a 4xx other than 429):
// finalError would call it a rejected request and point at the API key.
// Any other failure is finalError's.
func responsesFinalError(call callInfo, e *attemptErr, f responsesFailure, retries int) error {
	if e.kind != failStatus || e.status == http.StatusTooManyRequests || e.status >= 500 {
		return finalError(call, e, retries)
	}
	tried := ""
	if retries > 0 {
		tried = fmt.Sprintf("，已重试 %d 次", retries)
	}
	switch f.class {
	case respClassRateLimited:
		return model.Errorf(CodeRateLimited, map[string]any{"role": call.role, "retries": retries},
			fmt.Errorf("LLM 请求被限流（%s，HTTP %d%s），请稍后点击重试：%s", call.role, e.status, tried, e.body))
	case respClassTransient:
		return model.Errorf(CodeServerError, map[string]any{"role": call.role, "retries": retries, "status": e.status},
			fmt.Errorf("LLM 服务暂时不可用（%s，HTTP %d%s），请稍后点击重试：%s", call.role, e.status, tried, e.body))
	}
	return finalError(call, e, retries)
}
