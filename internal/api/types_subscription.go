// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// The subscription providers' views and bodies (oai-step5, lead freeze in
// .claude/oai-brief-3.md W5a; shared contract §2, §4, §5). Field names are
// snake_case; everything a view adds is omitted for the API-key types.
//
// Never in any of them: an access or refresh token, a client id, the
// account's subject. The account's e-mail (or name) is only in
// ProviderAuthView.AccountLabel; the authorization URL only in
// ProviderLoginView.AuthURL while the sign-in waits for the browser, and
// never in a log (String, GoString and LogValue leave it out).

import (
	"fmt"
	"log/slog"

	"lectureflow/internal/model"
	"lectureflow/internal/resources"
)

// ProviderCapsView is ProviderView.capabilities: model.ProviderCaps as it
// is, without the family (ProviderView.family).
type ProviderCapsView struct {
	Auth               string `json:"auth"`          // api_key | oauth_siwc | oauth_codex | cli_login
	Wire               string `json:"wire"`          // chat_completions | anthropic_messages | responses | cli_stream
	ModelCatalog       string `json:"model_catalog"` // probe | server | static
	Effort             string `json:"effort"`        // tiers4 | per_model | unverified | none
	FastResponse       bool   `json:"fast_response,omitempty"`
	MaxOutputTokens    bool   `json:"max_output_tokens"`
	Temperature        bool   `json:"temperature"`
	Batch              bool   `json:"batch"`
	AccountUsage       string `json:"account_usage"` // none | balance | plan_windows
	DetectsPaidOverage bool   `json:"detects_paid_overage"`
	ResetCredits       bool   `json:"reset_credits"`
	EquivCost          bool   `json:"equiv_cost"`
	DailyBudget        bool   `json:"daily_budget"`
	StartupPing        bool   `json:"startup_ping"`
	LimitResetKnown    bool   `json:"limit_reset_known"`
	Experimental       bool   `json:"experimental"`
}

// CapsView converts a capability row.
func CapsView(c model.ProviderCaps) ProviderCapsView {
	return ProviderCapsView{
		Auth: c.Auth, Wire: c.Wire, ModelCatalog: c.ModelCatalog, Effort: c.Effort, FastResponse: c.FastResponse,
		MaxOutputTokens: c.MaxOutputTokens, Temperature: c.Temperature, Batch: c.Batch,
		AccountUsage: c.AccountUsage, DetectsPaidOverage: c.DetectsPaidOverage, ResetCredits: c.ResetCredits, EquivCost: c.EquivCost,
		DailyBudget: c.DailyBudget, StartupPing: c.StartupPing, LimitResetKnown: c.LimitResetKnown,
		Experimental: c.Experimental,
	}
}

// ProviderTypeView is one entry of GET /api/provider-types (by type).
type ProviderTypeView struct {
	Family       string           `json:"family"` // openai | anthropic | "" (another OpenAI-compatible service)
	Capabilities ProviderCapsView `json:"capabilities"`
}

// ProviderAuthView.State (the shared contract's auth.state).
const (
	AuthStateNone         = "none"          // not signed in (never, or signed out)
	AuthStateSignedIn     = "signed_in"     // signed in; warning may be set
	AuthStateExpired      = "expired"       // sign in again (error says why)
	AuthStateError        = "error"         // the state cannot be told now, or the sign-in cannot be used (error)
	AuthStateNotInstalled = "not_installed" // cli_login: the CLI is not found
	AuthStateWrongBilling = "wrong_billing" // cli_login: the CLI is not on the subscription's billing
)

// ProviderAuthView is ProviderView.auth and ProviderAccountView.auth, for a
// type whose capabilities.auth is not api_key.
//
//	state           AuthState* (always)
//	account_label   signed_in: the account's e-mail, or its name (the only
//	                field that ever carries it)
//	plan_usage      signed_in, official sign-in only: whether the account
//	                allowed LectureFlow to use its plan (the plan usage
//	                scope was granted)
//	plan            signed_in, experimental track only (oai-step7): the
//	                account's plan type as the service names it (plus,
//	                pro, team, …); omitted when it named none
//	since           signed_in: when the user signed in (RFC 3339, UTC)
//	error           expired and error: why ({code, params}: subauth.*, or
//	                llm.wire_unavailable while a type's sign-in is not
//	                wired in this build); for an experimental type whose
//	                risk notice is not confirmed here, error with
//	                subauth.experimental_not_acked (confirm the notice
//	                again, not "sign in again"; oai-step7)
//	warning         signed_in: subauth.rotated_unsaved or
//	                subauth.no_expires_in (error codes of kind warning)
//	reset_suggested the client registration is the likely cause: offer
//	                "重新注册" (POST .../auth/reset-registration, then a
//	                sign-in)
//	cli_version, cli_path  cli_login only (the Claude Code CLI's session)
type ProviderAuthView struct {
	LoginBinding   string           `json:"login_binding,omitempty"` // signed-in OAuth only, local to this application run
	State          string           `json:"state"`
	AccountLabel   string           `json:"account_label,omitempty"`
	PlanUsage      *bool            `json:"plan_usage,omitempty"`
	Plan           string           `json:"plan,omitempty"`
	Since          string           `json:"since,omitempty"`
	Error          *model.ErrorInfo `json:"error,omitempty"`
	Warning        *model.ErrorInfo `json:"warning,omitempty"`
	ResetSuggested bool             `json:"reset_suggested,omitempty"`
	CLIVersion     string           `json:"cli_version,omitempty"`
	CLIPath        string           `json:"cli_path,omitempty"`
}

// String never shows the account label.
func (a ProviderAuthView) String() string {
	if a.Error != nil {
		return fmt.Sprintf("auth %s (%s)", a.State, a.Error.Code)
	}
	return "auth " + a.State
}

// GoString is String (also for %#v).
func (a ProviderAuthView) GoString() string { return a.String() }

// LogValue keeps the account label out of logs.
func (a ProviderAuthView) LogValue() slog.Value { return slog.StringValue(a.String()) }

// ProviderLoginView.State (oauthkit's sign-in states).
const (
	LoginStateIdle       = "idle"       // no sign-in since the application started
	LoginStateWaiting    = "waiting"    // the user signs in in the browser (auth_url set)
	LoginStateExchanging = "exchanging" // the browser came back: the sign-in is being completed
	LoginStateDone       = "done"       // signed in
	LoginStateFailed     = "failed"     // error says why
	LoginStateCancelled  = "cancelled"  // cancelled (also when LectureFlow dropped the sign-in)
)

// ProviderLoginView is a provider's sign-in (ProviderView.login, the login
// routes' answers, ProviderAccountView.login).
//
//	state            LoginState* (always)
//	auth_url         waiting only: the authorization page the page opens
//	                 when the user clicks (window.lectureflow.openExternal);
//	                 never logged, never in an event or the diagnostics
//	started_at       when the sign-in started (RFC 3339, UTC)
//	error            failed: {code, params} (subauth.*)
//	reset_suggested  failed in a way a stale client registration explains:
//	                 offer "重新注册"
type ProviderLoginView struct {
	State          string           `json:"state"`
	AuthURL        string           `json:"auth_url,omitempty"`
	StartedAt      string           `json:"started_at,omitempty"`
	Error          *model.ErrorInfo `json:"error,omitempty"`
	ResetSuggested bool             `json:"reset_suggested,omitempty"`
}

// String never shows the authorization URL.
func (l ProviderLoginView) String() string {
	if l.Error != nil {
		return fmt.Sprintf("sign-in %s (%s)", l.State, l.Error.Code)
	}
	return "sign-in " + l.State
}

// GoString is String (also for %#v).
func (l ProviderLoginView) GoString() string { return l.String() }

// LogValue keeps the authorization URL out of logs.
func (l ProviderLoginView) LogValue() slog.Value { return slog.StringValue(l.String()) }

// ProviderWaitView is ProviderView.wait and ProviderAccountView.wait: the
// provider waits in the scheduler (sched.ProviderWaitState).
//
//	waiting_for  what its jobs show: provider_auth, plan_limit,
//	             plan_limit:<unix seconds>, plan_limit:overage
//	reason       plan_limit | provider_auth
//	detail       "overage" (plan_limit only) or omitted
//	until        a usable time when the service said the limit resets
//	             (RFC 3339, UTC); omitted for absent, stale, or repeated
//	             near reset times. Official ChatGPT sign-in supplies no
//	             reset time, and none is inferred.
//	since        when the provider started waiting for this reason
type ProviderWaitView struct {
	WaitingFor string `json:"waiting_for"`
	Reason     string `json:"reason"`
	Detail     string `json:"detail,omitempty"`
	Until      string `json:"until,omitempty"`
	Since      string `json:"since"`
}

// ProviderLogoutResult is the answer of DELETE /api/providers/{id}/auth.
// had_credential: there was a sign-in to end (also one that could not be
// read here: cleared without a revocation). revoked: OpenAI confirmed the
// revocation; false with had_credential: cleared here only (revoke_error
// says why; the user may disconnect LectureFlow in the ChatGPT settings).
type ProviderLogoutResult struct {
	HadCredential bool             `json:"had_credential"`
	Revoked       bool             `json:"revoked"`
	RevokeError   *model.ErrorInfo `json:"revoke_error,omitempty"`
}

// ProviderSignOut is one entry of ExperimentalRevokeResult.sign_outs: a
// provider of the type switched off (by name) and its sign-out before it
// was deleted (ProviderLogoutResult's fields).
type ProviderSignOut struct {
	Provider string `json:"provider"`
	ProviderLogoutResult
}

// ExperimentalRevokeResult is the 200 answer of DELETE
// /api/experimental/{type}/ack: the sign-out of each provider of the type
// whose sign-in LectureFlow keeps, in the settings' order ({} when there
// was none).
type ExperimentalRevokeResult struct {
	SignOuts []ProviderSignOut `json:"sign_outs,omitempty"`
}

// ProviderAccountView is GET /api/providers/{id}/account: the account, the
// sign-in when it is not idle, the plan usage (resources.PlanUsageOf:
// {available: false, manage_url} for the official ChatGPT sign-in, which
// offers no usage to read) and the scheduler's wait.
type ProviderAccountView struct {
	Auth      ProviderAuthView     `json:"auth"`
	Login     *ProviderLoginView   `json:"login,omitempty"`
	PlanUsage *resources.PlanUsage `json:"plan_usage"`
	Wait      *ProviderWaitView    `json:"wait,omitempty"`
}

// LoginRequest is the optional body of POST /api/providers/{id}/auth/login:
// lang is the interface language of the page the browser shows after the
// sign-in (a language of web/i18n; absent or unknown: the saved interface
// language, else English).
type LoginRequest struct {
	Lang string `json:"lang,omitempty"`
}

// ExperimentalAckRequest is the body of POST /api/experimental/{type}/ack:
// the version of the risk notice text the page showed
// (Settings.experimental[type].text_version).
type ExperimentalAckRequest struct {
	TextVersion int `json:"text_version"`
}

// ExperimentalView is one entry of Settings.experimental (by provider
// type): acked = the current notice (text_version) is confirmed here;
// acked_version and at = the stored confirmation, also one of an older
// text (then acked is false and the notice is shown again).
type ExperimentalView struct {
	Acked        bool   `json:"acked"`
	TextVersion  int    `json:"text_version"`
	AckedVersion int    `json:"acked_version,omitempty"`
	At           string `json:"at,omitempty"`
}

// PublicPriceSource is one entry of Settings.public_prices (by family):
// where the built-in public API prices were copied from and the day they
// were read (YYYY-MM-DD), for the note next to the API-equivalent cost.
type PublicPriceSource struct {
	Source string `json:"source"`
	AsOf   string `json:"as_of"`
}
