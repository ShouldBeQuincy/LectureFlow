// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"lectureflow/internal/claudecli"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// The errors of the Claude Code CLI wire (cli.go). Each is coded
// (llm.cli.*, codes.go; the texts are in testdata/api/error_codes_backend.json
// and web/i18n); the Chinese text is the detail. A detail quotes the
// classified failure of internal/claudecli (fixed English text, enum values,
// numbers and the redacted end of the CLI's stderr), never a prompt, an
// answer or thinking text.
//
// What the user (or the organization) must fix outside LectureFlow —
// install, update, sign in, switch billing, remove a hook, update a CLI
// that does not answer as expected — goes through cliProviderAuth, a
// reached plan limit or paid overage through cliPlanLimit (cli.go): the two
// seams of the scheduler's waits. What is wrong with the request itself
// (an agent's behaviour, an unknown model, a model the plan gives only with
// paid usage credits, a rejected request, a refusal) is permanent.

// cliPreflightError turns a failure of the preflight (locating the CLI,
// `claude --version`, `claude auth status`) into the wire's error; role is
// "" outside a request ("测试连接"). A cancelled ctx stays ctx.Err().
func cliPreflightError(providerID, providerName, role string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var ce *claudecli.Error
	if !errors.As(err, &ce) {
		return cliCrashedError(role, providerName, 0)
	}
	switch ce.Kind {
	case claudecli.KindNotInstalled:
		return cliNotInstalledError(providerID, providerName, false, ce.Detail)
	case claudecli.KindUnsupportedInstall:
		return cliNotInstalledError(providerID, providerName, true, ce.Detail)
	case claudecli.KindTooOld:
		return cliTooOldError(providerID, providerName, ce.CLIVersion, ce.Detail)
	case claudecli.KindIncompatible, claudecli.KindBadOutput:
		// `claude --version` / `auth status` do not answer as this version
		// of LectureFlow expects: updating one of them makes the same request
		// work.
		return cliProviderAuth(providerID, cliIncompatibleError(providerName, ce.CLIVersion, ce.Detail))
	case claudecli.KindCrashed, claudecli.KindTimeout, claudecli.KindStartFailed:
		// A crash, a time-out or a failed start of `claude --version` /
		// `auth status`: nothing says it would happen again.
		return cliCrashedError(role, providerName, 0)
	}
	// A kind this file does not know yet: reported as a crash, for good.
	return sched.Permanent(cliCrashedError(role, providerName, 0))
}

// cliStatusUsable: claudecli.Status.Subscription (logged in, authMethod
// claude.ai, apiProvider empty or firstParty: a cloud provider bills per
// use), not expired, and no API key source (apiKeySource empty or "none").
// The first-party and logged-in conditions are repeated here so that this
// check and Subscription can only agree. An API key, an apiKeyHelper, an
// OAuth token (CLAUDE_CODE_OAUTH_TOKEN, ANTHROPIC_AUTH_TOKEN) or a cloud
// provider is not usable: the init event of a run does not show all of
// these (apiKeySource stays "none" with an OAuth token), so this check is
// the one that keeps such a CLI from running.
func cliStatusUsable(st claudecli.Status, now time.Time) bool {
	return st.Subscription && st.LoggedIn && !st.Expired(now) && (st.APIProvider == "" || st.APIProvider == "firstParty") &&
		(st.APIKeySource == "" || st.APIKeySource == "none")
}

// cliStatusError is nil for a usable CLI (cliStatusUsable); otherwise the
// reason it must not run, read from authMethod, loggedIn, the expiry and
// apiProvider: an expired claude.ai sign-in is signed out (expired), a
// claude.ai sign-in through a cloud provider is wrong billing naming the
// provider, no sign-in is signed out, anything else is wrong billing naming
// the method.
func cliStatusError(providerID, providerName string, st claudecli.Status, now time.Time) error {
	subscription := st.AuthMethod == "claude.ai"
	cloud := st.APIProvider != "" && st.APIProvider != "firstParty"
	switch {
	case cliStatusUsable(st, now):
		return nil
	case subscription && st.Expired(now):
		return cliSignedOutError(providerID, providerName, true, "`claude auth status`: the sign-in has expired")
	case subscription && st.LoggedIn && cloud:
		// a subscription sign-in routed through a cloud provider
		return cliWrongBillingError(providerID, providerName, st.APIProvider, nil,
			"`claude auth status`: apiProvider "+cleanAuthMethod(st.APIProvider))
	case subscription && st.LoggedIn && st.APIKeySource != "" && st.APIKeySource != "none":
		// a subscription sign-in with an API key source that wins over it
		return cliWrongBillingError(providerID, providerName, st.APIKeySource, nil,
			"`claude auth status`: apiKeySource "+cleanAuthMethod(st.APIKeySource))
	case !st.LoggedIn || st.AuthMethod == "" || st.AuthMethod == "none":
		return cliSignedOutError(providerID, providerName, false, "`claude auth status`: not signed in")
	}
	return cliWrongBillingError(providerID, providerName, st.AuthMethod, nil,
		"`claude auth status`: authMethod "+cleanAuthMethod(st.AuthMethod))
}

func cliNotInstalledError(providerID, providerName string, npmShim bool, detail string) error {
	params := map[string]any{"provider": providerName}
	if npmShim {
		params["extra"] = []model.ErrorInfo{{Code: CodeCLINpmShim}}
	}
	return cliProviderAuth(providerID, model.Errorf(CodeCLINotInstalled, params,
		fmt.Errorf("找不到可用的 Claude Code CLI（提供商「%s」），请安装原生版 Claude Code 或在设置中指定 claude 可执行文件的路径，然后重新检测：%s", providerName, detail)))
}

func cliTooOldError(providerID, providerName, version, detail string) error {
	params := map[string]any{"provider": providerName, "version": version, "min_version": claudecli.MinVersion}
	return cliProviderAuth(providerID, model.Errorf(CodeCLITooOld, params,
		fmt.Errorf("Claude Code CLI 版本过旧（%s，需要 %s 或更新的版本；提供商「%s」），请在终端运行 claude update 后重新检测：%s", version, claudecli.MinVersion, providerName, detail)))
}

// cliIncompatibleError is not wrapped: the callers decide (a CLI that does
// not answer as expected is the provider_auth wait; a request LectureFlow
// itself made unusable is permanent).
func cliIncompatibleError(providerName, version, detail string) error {
	params := map[string]any{"provider": providerName, "version": version}
	return model.Errorf(CodeCLIIncompatible, params,
		fmt.Errorf("Claude Code CLI 的行为与 LectureFlow 预期的不一致（提供商「%s」），请把两者都更新到最新版本：%s", providerName, detail))
}

func cliSignedOutError(providerID, providerName string, expired bool, detail string) error {
	params := map[string]any{"provider": providerName, "expired": expired}
	return cliProviderAuth(providerID, model.Errorf(CodeCLISignedOut, params,
		fmt.Errorf("Claude Code CLI 没有登录或登录已过期（提供商「%s」），请在终端运行 claude auth login 后重新检测：%s", providerName, detail)))
}

// cliWrongBillingError: the CLI would not bill the subscription. vars are
// the billing / routing variables of the environment that decided it
// (claudecli.BillingVarsIn; names only), authMethod the method the CLI
// reported ("" = not known). Each one that is known adds its sentence
// (CodeCLIBillingVars, CodeCLIAuthMethod); both are params as well.
func cliWrongBillingError(providerID, providerName, authMethod string, vars []string, detail string) error {
	m := cleanAuthMethod(authMethod)
	names := make([]string, 0, len(vars))
	for _, v := range vars {
		names = append(names, cleanVarName(v))
	}
	params := map[string]any{"provider": providerName, "auth_method": m, "vars": names}
	var extra []model.ErrorInfo
	if len(names) > 0 {
		extra = append(extra, model.ErrorInfo{Code: CodeCLIBillingVars, Params: map[string]any{"vars": names}})
	}
	if authMethod != "" {
		extra = append(extra, model.ErrorInfo{Code: CodeCLIAuthMethod, Params: map[string]any{"auth_method": m}})
	}
	if len(extra) > 0 {
		params["extra"] = extra
	}
	why := "认证方式 " + m
	if len(names) > 0 {
		why = "环境变量 " + strings.Join(names, ", ")
	}
	return cliProviderAuth(providerID, model.Errorf(CodeCLIWrongBilling, params,
		fmt.Errorf("Claude Code CLI 现在不会使用订阅额度（%s），没有发出请求（提供商「%s」）；按 API 用量付费请改用 Anthropic API 提供商：%s", why, providerName, detail)))
}

// reVarName is what an environment variable's name must look like to be
// quoted.
var reVarName = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)

// cleanVarName returns a variable's name when it is a plain identifier, else
// "other".
func cleanVarName(s string) string {
	if reVarName.MatchString(s) {
		return s
	}
	return "other"
}

// cliPlanLimitError normalizes a reset time reported by the CLI. A missing
// or elapsed time gives the wait no deadline.
func cliPlanLimitError(providerID, providerName string, resetsAt *time.Time, reason, detail string) error {
	var until time.Time
	if resetsAt != nil && resetsAt.After(cliNow()) {
		until = *resetsAt
	}
	return cliPlanLimitWaitError(providerID, providerName, until, reason, detail)
}

// cliPlanLimitWaitError builds the error from the decided wait. Its deadline
// may pass between recording the pause and returning the error.
func cliPlanLimitWaitError(providerID, providerName string, until time.Time, reason, detail string) error {
	params := map[string]any{"provider": providerName, "resets_at": "", "reason": reason}
	var extra []model.ErrorInfo
	when := "没有给出恢复时间"
	if !until.IsZero() {
		until = until.UTC()
		at := until.Format(time.RFC3339)
		params["resets_at"] = at
		extra = append(extra, model.ErrorInfo{Code: CodeCLIPlanResets, Params: map[string]any{"resets_at": at}})
		when = "将于 " + at + " 恢复"
	}
	what := "套餐额度已用完"
	if reason == cliReasonOverage {
		what = "已开始使用付费的超额额度，按设置暂停使用"
		extra = append(extra, model.ErrorInfo{Code: CodeCLIOverage})
	}
	if len(extra) > 0 {
		params["extra"] = extra
	}
	return cliPlanLimit(providerID, until, reason, model.Errorf(CodeCLIPlanLimit, params,
		fmt.Errorf("Claude Code CLI 的%s（提供商「%s」，%s）：%s", what, providerName, when, detail)))
}

// cliReasonOverage is the reason of a pause for paid overage: the param
// reason of CodeCLIPlanLimit and the Detail of the scheduler's plan_limit
// wait.
const cliReasonOverage = sched.DetailOverage

func cliBadModelError(call callInfo, retries int, detail string) error {
	params := map[string]any{"role": call.role, "retries": retries, "provider": call.providerName, "model": call.model}
	return model.Errorf(CodeCLIBadModel, params,
		fmt.Errorf("Claude Code CLI 不认识模型 %s，或账户无权使用它（%s；提供商「%s」），请在设置中为该角色换一个模型：%s", call.model, call.role, call.providerName, detail))
}

// cliModelNeedsCreditsError: the model needs paid usage credits on the
// user's Claude plan (the CLI refused it at once; Fable 5.2 on a Team plan).
// The request's own problem: another model, or credits turned on at
// claude.ai; waiting for a reset does not help.
func cliModelNeedsCreditsError(call callInfo, retries int, detail string) error {
	params := map[string]any{"role": call.role, "retries": retries, "provider": call.providerName, "model": call.model}
	return model.Errorf(CodeCLIModelNeedsCredits, params,
		fmt.Errorf("Claude Code CLI 报告模型 %s 在这个 Claude 套餐上需要付费的 usage credits 才能使用（%s；提供商「%s」），没有继续；请在设置中为该角色换一个模型，或在 claude.ai 的用量设置里开通后再试：%s", call.model, call.role, call.providerName, detail))
}

func cliUnexpectedAgentError(call callInfo, retries int, detail string) error {
	params := map[string]any{"role": call.role, "retries": retries, "provider": call.providerName}
	return model.Errorf(CodeCLIUnexpectedAgent, params,
		fmt.Errorf("Claude Code CLI 出现了不允许的行为，已被中止（%s；提供商「%s」），请把 Claude Code 与 LectureFlow 都更新到最新版本：%s", call.role, call.providerName, detail))
}

// cliHooksActiveError: a Claude Code hook ran (most likely a managed hook of
// the organization's settings, which --safe-mode does not turn off); a hook
// can change the prompt, so the request is not completed. The detail names
// the hook's event.
func cliHooksActiveError(call callInfo, retries int, detail string) error {
	params := map[string]any{"role": call.role, "retries": retries, "provider": call.providerName}
	return model.Errorf(CodeCLIHooksActive, params,
		fmt.Errorf("Claude Code CLI 有钩子在运行（%s；提供商「%s」），钩子可能改写提示词，所以没有继续：%s", call.role, call.providerName, detail))
}

func cliBadOutputError(call callInfo, retries int, detail string) error {
	tried := ""
	if retries > 0 {
		tried = fmt.Sprintf("，已重试 %d 次", retries)
	}
	params := map[string]any{"role": call.role, "retries": retries, "provider": call.providerName}
	return model.Errorf(CodeCLIBadOutput, params,
		fmt.Errorf("Claude Code CLI 的输出无法读取（%s；提供商「%s」%s），请稍后点击重试：%s", call.role, call.providerName, tried, detail))
}

// cliCrashedError is not permanent: a crash says nothing about the next run.
func cliCrashedError(role, providerName string, retries int) error {
	tried := ""
	if retries > 0 {
		tried = fmt.Sprintf("，已重试 %d 次", retries)
	}
	params := map[string]any{"role": role, "retries": retries, "provider": providerName}
	return model.Errorf(CodeCLICrashed, params,
		fmt.Errorf("Claude Code CLI 没有正常完成（提供商「%s」%s），请稍后点击重试", providerName, tried))
}

// cliTruncatedError is the job error of an answer cut off at the CLI's
// output limit (which a request cannot raise), also after the retry one
// effort level lower: CodeTruncated with the params of the HTTP wires
// (max_tokens 0 = a limit the request did not set; tried = the effort of
// each attempt, "default" for the model's own). errors.Is(err,
// ErrTruncated) holds.
func cliTruncatedError(call callInfo, efforts []string, retries int) error {
	names := make([]string, len(efforts))
	for i, e := range efforts {
		if e == "" {
			e = "default"
		}
		names[i] = e
	}
	tried := ""
	if retries > 0 {
		tried = fmt.Sprintf("，已重试 %d 次", retries)
	}
	params := map[string]any{"role": call.role, "retries": retries, "provider": call.providerName, "model": call.model,
		"max_tokens": 0, "tried": strings.Join(names, ", ")}
	return model.Errorf(CodeTruncated, params, fmt.Errorf("LLM 输出被截断（%s，回答达到了 Claude Code CLI 的输出长度上限；各次尝试的推理档位：%s%s；provider %s，model %s），可以点击重试，或在设置中为该角色换用其他模型：%w",
		call.role, strings.Join(names, " → "), tried, call.providerName, call.model, ErrTruncated))
}

// cliRunError classifies an attempt for callers without a recorded overage decision.
func cliRunError(call callInfo, ce *claudecli.Error, ready cliReady, attempt int) (err error, retry bool) {
	return cliRunErrorWithPause(call, ce, ready, attempt, false, time.Time{})
}

// cliSignInRefusal reports the kinds whose error forgets the preflight's
// result (cliRuntimeState.refused): completeCLI classifies them before it
// takes the answer's rate limit state, so that a refused sign-in's limits
// never reach the views as the account's.
func cliSignInRefusal(k claudecli.Kind) bool {
	switch k {
	case claudecli.KindSignedOut, claudecli.KindLoginExpired, claudecli.KindWrongBilling,
		claudecli.KindNotInstalled, claudecli.KindUnsupportedInstall, claudecli.KindTooOld:
		return true
	}
	return false
}

// cliRunErrorWithPause is how a failed run (other than a truncation, and a
// time-out under WithNoDeadlineRetry, which completeCLI handles) ends the request:
// the error to give up with, or retry true for the kinds that are sent
// again with the backoff — throttled, crashed, failed to start, timed out,
// idle, unreadable (an output that did not match the schema among them; its
// tokens were billed and are counted by completeCLI). A sign-in, billing or
// installation failure also forgets the preflight's cached result and makes
// the provider not ready (cliRuntimeState.refused, CLIReady). A kind
// this file does not know is a permanent llm.cli.crashed. attempt is the
// number of retries made. paused and until are this attempt's overage decision,
// captured before another reply or settings change can affect the provider.
func cliRunErrorWithPause(call callInfo, ce *claudecli.Error, ready cliReady, attempt int, paused bool, until time.Time) (err error, retry bool) {
	pid, name := call.provider, call.providerName
	switch ce.Kind {
	case claudecli.KindThrottled, claudecli.KindCrashed, claudecli.KindStartFailed,
		claudecli.KindTimeout, claudecli.KindIdleTimeout, claudecli.KindBadOutput:
		return nil, true
	case claudecli.KindTruncated:
		return sched.Permanent(cliTruncatedError(call, []string{call.effortSent}, attempt)), false
	case claudecli.KindRefusal:
		return sched.Permanent(refusalError(call, "", attempt)), false
	case claudecli.KindPlanLimit:
		if paused {
			return cliPlanLimitWaitError(pid, name, until, cliReasonOverage, ce.Detail), false
		}
		return cliPlanLimitError(pid, name, ce.ResetsAt, "", ce.Detail), false
	case claudecli.KindSignedOut, claudecli.KindLoginExpired:
		return cliRT.refused(pid, ready.login, cliSignedOutError(pid, name, ce.Kind == claudecli.KindLoginExpired, ce.Detail)), false
	case claudecli.KindWrongBilling:
		return cliRT.refused(pid, ready.login, cliWrongBillingError(pid, name, runAuthMethod(ce.Detail), cliEnvBillingVars(ready), ce.Detail)), false
	case claudecli.KindNotInstalled, claudecli.KindUnsupportedInstall:
		return cliRT.refused(pid, ready.login, cliNotInstalledError(pid, name, ce.Kind == claudecli.KindUnsupportedInstall, ce.Detail)), false
	case claudecli.KindTooOld:
		return cliRT.refused(pid, ready.login, cliTooOldError(pid, name, ce.CLIVersion, ce.Detail)), false
	case claudecli.KindBadModel:
		return sched.Permanent(cliBadModelError(call, attempt, ce.Detail)), false
	case claudecli.KindModelNeedsCredits:
		// Not a plan limit that resets: sent again (or after the reset time
		// the CLI gave) it fails the same until the user picks another model
		// or turns usage credits on. Never a throttle for the pool.
		return sched.Permanent(cliModelNeedsCreditsError(call, attempt, ce.Detail)), false
	case claudecli.KindUnexpectedAgent:
		return sched.Permanent(cliUnexpectedAgentError(call, attempt, ce.Detail)), false
	case claudecli.KindHooksActive:
		// The user (or the organization) removes the hook, then the same
		// request works: the provider_auth wait.
		return cliProviderAuth(pid, cliHooksActiveError(call, attempt, ce.Detail)), false
	case claudecli.KindRejected:
		return sched.Permanent(cliRejectedError(call, ce, attempt)), false
	case claudecli.KindIncompatible:
		// Updating the CLI or LectureFlow makes the same request work.
		return cliProviderAuth(pid, cliIncompatibleError(name, cliVersionOf(ce, ready), ce.Detail)), false
	case claudecli.KindInputTooLarge:
		// This request's own problem: sent again it fails again.
		return sched.Permanent(cliIncompatibleError(name, cliVersionOf(ce, ready), ce.Detail)), false
	}
	return sched.Permanent(cliCrashedError(call.role, name, attempt)), false
}

// cliRejectedError is the job error of a request the API rejected as
// invalid: the HTTP wires' llm.rejected (role, retries, status, provider,
// model), with the status the CLI reported when it is one of that code's
// (400, 401, 403), else 400.
func cliRejectedError(call callInfo, ce *claudecli.Error, retries int) error {
	status := ce.Status
	if status != http.StatusBadRequest && status != http.StatusUnauthorized && status != http.StatusForbidden {
		status = http.StatusBadRequest
	}
	return finalError(call, &attemptErr{kind: failStatus, status: status, body: ce.Detail}, retries)
}

// cliFinalError is the job error of a failure of the retryable kinds
// (throttled, crashed, failed to start, timeout, idle timeout, unreadable
// output) once the retries are used up, or at once (a time-out under
// WithNoDeadlineRetry). Not permanent, like the HTTP wires' transport
// failures. A throttled run keeps the HTTP codes of its status (429
// llm.rate_limited, 529 llm.overloaded, 5xx llm.server_error); time-outs
// keep llm.timeout and llm.idle_timeout.
func cliFinalError(call callInfo, ce *claudecli.Error, retries int) error {
	switch ce.Kind {
	case claudecli.KindThrottled:
		return finalError(call, &attemptErr{kind: failStatus, status: cliThrottleStatus(ce), body: ce.Detail}, retries)
	case claudecli.KindTimeout:
		return finalError(call, &attemptErr{kind: failTimeout, deadline: true, err: ce}, retries)
	case claudecli.KindIdleTimeout:
		return finalError(call, &attemptErr{kind: failIdle, err: ce}, retries)
	case claudecli.KindBadOutput:
		return cliBadOutputError(call, retries, ce.Detail)
	}
	return cliCrashedError(call.role, call.providerName, retries)
}

// cliThrottleStatus is the HTTP status of a throttled run: the one the CLI
// reported (claudecli.Error.Status) when it is 429, 529 or a 5xx, else 429.
func cliThrottleStatus(ce *claudecli.Error) int {
	if s := ce.Status; s == http.StatusTooManyRequests || s == StatusOverloaded || s >= 500 && s <= 599 {
		return s
	}
	return http.StatusTooManyRequests
}

// reAuthMethod is what an authentication method of the CLI must look like
// to be quoted (`auth status` authMethod, init apiKeySource).
var reAuthMethod = regexp.MustCompile(`^[A-Za-z0-9_.\-]{1,40}$`)

// cleanAuthMethod returns s when it is a short identifier ("api_key",
// "ANTHROPIC_API_KEY"), "unknown" when empty, else "other".
func cleanAuthMethod(s string) string {
	switch {
	case s == "":
		return "unknown"
	case reAuthMethod.MatchString(s):
		return s
	}
	return "other"
}

// reAPIKeySource finds the source claudecli names when the init event says
// the CLI does not use the subscription ("… (apiKeySource ANTHROPIC_API_KEY)").
var reAPIKeySource = regexp.MustCompile(`apiKeySource ([^\s)]+)\)`)

// runAuthMethod is the authentication method of a run refused as wrong
// billing: the init event's apiKeySource when claudecli named it.
func runAuthMethod(detail string) string {
	if m := reAPIKeySource.FindStringSubmatch(detail); m != nil && m[1] != "?" {
		return m[1]
	}
	return ""
}
