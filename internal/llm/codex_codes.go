// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"fmt"

	"lectureflow/internal/model"
)

// Error codes of the Codex dialect (oai-brief-4 T6b: prefix llm.codex.*).
// The errors of Complete have provider, role and retries (transport retries
// made), some more; those of "测试连接" and "探测模型" provider only (and
// status where the text names it). The Chinese texts with their {param}
// placeholders go into testdata/api/error_codes_backend.json (the lead's),
// the zh-CN and en texts into web/i18n/_parts/oai-codex.*.json. No text
// suggests that the track is approved, endorsed or supported by OpenAI.
//
// What the two dialects share keeps its llm.sub.* code on this track too: a
// sign-in that needs the user (CodeSubSignInNeeded) or could not give a
// token or account id for now (CodeSubTokenUnavailable), a request that
// cannot be sent as it is (CodeSubInvalidRequest), an answer still
// streaming at the attempt timeout (CodeSubTimeLimit).
const (
	// CodeCodexUsageLimit: the ChatGPT account's usage limit (or a quota of
	// its credits or organisation) is reached. The job waits with
	// waiting_for plan_limit — until the reset time the service gave, or
	// with one trial request now and then when it gave none; nothing is
	// retried here and nothing switches to another provider or way of
	// paying.
	CodeCodexUsageLimit = "llm.codex.usage_limit" // provider (role, retries)
	// CodeCodexQuotaExhausted: the account's credits or quota are used up
	// (insufficient_quota, credit_balance_exhausted,
	// organization_usage_limit_exceeded) and the service gave no time when
	// they come back. The job waits with waiting_for plan_limit (a trial
	// request now and then), as for CodeCodexUsageLimit; the text says the
	// user may have to add credits or ask the workspace's admin. With a
	// reset time the same codes are CodeCodexUsageLimit.
	CodeCodexQuotaExhausted = "llm.codex.quota_exhausted" // provider (role, retries)
	// CodeCodexNotIncluded: the account's plan does not include this usage
	// (usage_not_included).
	CodeCodexNotIncluded = "llm.codex.not_included" // provider (role, retries)
	// CodeCodexWorkspaceDenied: the account's workspace does not allow it
	// (codex_workspace_access_denied, invalid_workspace_selected).
	CodeCodexWorkspaceDenied = "llm.codex.workspace_denied" // provider (role, retries)
	// CodeCodexBlocked: the service's bot protection stopped the request
	// before the endpoint (a Cloudflare block or challenge page); LectureFlow
	// does not get around it.
	CodeCodexBlocked = "llm.codex.blocked" // provider, status (role, retries)
	// CodeCodexRejected: any other rejection; code is the service's cleaned
	// error code ("" = none). The track is not supported by OpenAI, so the
	// service may also refuse a request of this client.
	CodeCodexRejected = "llm.codex.rejected" // provider, role, retries, status, code, model
)

// codexKind is the text that names a provider's track in the errors.
const codexKind = "Codex 兼容，实验性"

// codexQuotaCodes are the codes of respClassPlanLimit that are a used-up
// quota or credit balance rather than the plan's usage window
// (codex-subscription-protocol 2.7 lists them together, apart from
// usage_limit_reached).
var codexQuotaCodes = map[string]bool{"insufficient_quota": true, "credit_balance_exhausted": true, "organization_usage_limit_exceeded": true}

// codexPlanLimit is the coded error of a plan limit on the Codex track: a
// used-up quota without a reset time is CodeCodexQuotaExhausted, anything
// else CodeCodexUsageLimit.
func codexPlanLimit(params map[string]any, provider string, f responsesFailure) error {
	if codexQuotaCodes[f.code] && f.resetsAt.IsZero() {
		return model.Errorf(CodeCodexQuotaExhausted, params, fmt.Errorf(
			"提供商「%s」（%s）使用的 ChatGPT 账户的额度已用尽，服务端没有给出恢复时间：可能需要你在 ChatGPT 里补充额度，或联系工作区管理员。它的请求已暂停；LectureFlow 不会自动改用其他提供商或计费方式（%s）",
			provider, codexKind, f.describe()))
	}
	return codexUsageLimit(params, provider, f)
}

func codexUsageLimit(params map[string]any, provider string, f responsesFailure) error {
	return model.Errorf(CodeCodexUsageLimit, params, fmt.Errorf(
		"提供商「%s」（%s）使用的 ChatGPT 账户已达到用量上限，它的请求已暂停。LectureFlow 不会自动改用其他提供商或计费方式（%s）",
		provider, codexKind, f.describe()))
}

func codexNotEligible(params map[string]any, provider string, f responsesFailure) error {
	if f.code == codexNotIncluded {
		return model.Errorf(CodeCodexNotIncluded, params, fmt.Errorf(
			"提供商「%s」（%s）使用的 ChatGPT 账户的套餐不包含这种用量，请求无法完成：可以在设置中为该角色换用其他提供商（%s）",
			provider, codexKind, f.describe()))
	}
	return model.Errorf(CodeCodexWorkspaceDenied, params, fmt.Errorf(
		"提供商「%s」（%s）使用的 ChatGPT 工作区不允许这种用法（可能已被工作区管理员关闭），请求无法完成：可以在设置中为该角色换用其他提供商（%s）",
		provider, codexKind, f.describe()))
}

func codexBlockedErr(params map[string]any, provider string, status int) error {
	params["status"] = status
	return model.Errorf(CodeCodexBlocked, params, fmt.Errorf(
		"提供商「%s」（%s）的请求被服务端的防护拦下（HTTP %d），没有到达接口。LectureFlow 不做任何规避，原样重试多半仍会被拦下；可以在设置中为该角色换用其他提供商",
		provider, codexKind, status))
}

func codexRejectedError(call callInfo, retries int, e *attemptErr, f responsesFailure) error {
	return model.Errorf(CodeCodexRejected, subParams(call, retries, "status", e.status, "code", f.code, "model", call.model), fmt.Errorf(
		"提供商「%s」（%s）的请求被服务端拒绝（%s，HTTP %d；模型 %s）：重试同一请求不会有不同的结果。这种接入方式不受官方支持，服务端也可能不接受这样的请求；请检查模型名，或在设置中为该角色换用其他模型或提供商（%s）",
		call.providerName, codexKind, call.role, e.status, call.model, e.body))
}

// The coded errors by dialect: the official dialect keeps its llm.sub.*
// errors; the Codex dialect has the ones above.

func (d *responsesDialect) planLimitError(call callInfo, retries int, f responsesFailure) error {
	if d.kind == dialectCodex {
		return codexPlanLimit(subParams(call, retries), call.providerName, f)
	}
	return planLimitError(call, retries, f)
}

func (d *responsesDialect) notEligibleError(call callInfo, retries int, f responsesFailure) error {
	if d.kind == dialectCodex {
		return codexNotEligible(subParams(call, retries), call.providerName, f)
	}
	return notEligibleError(call, retries, f)
}

func (d *responsesDialect) rejectedError(call callInfo, retries int, e *attemptErr, f responsesFailure) error {
	if d.kind == dialectCodex {
		return codexRejectedError(call, retries, e, f)
	}
	return subRejectedError(call, retries, e, f)
}

func (d *responsesDialect) blockedError(call callInfo, retries int, f responsesFailure) error {
	return codexBlockedErr(subParams(call, retries), call.providerName, f.status)
}
