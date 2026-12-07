// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package model

import (
	"strconv"
	"time"
)

// Subscription providers (user 2026-11-23; lead freeze, shared with the
// Claude Code CLI provider: .coordination/providers/shared-contract.md).
//
// A provider type belongs to a family (the group the settings page shows).
// The options of one family are independent of each other: each signs in by
// itself, keeps its own credential and is never a fallback for another one.
// What a type can do is a row of the capability table below; the settings
// validation, the scheduler and the pages read the row instead of comparing
// type names.

// Provider types added to v1.1 A5.1's provider.type (migration 016).
const (
	// ProviderChatGPTPlan is "Use your ChatGPT plan": OpenAI's Sign in with
	// ChatGPT for open-source and local apps, under LectureFlow's own
	// registered client. Only auth.openai.com and api.openai.com.
	ProviderChatGPTPlan = "chatgpt_plan"
	// ProviderCodexCompat is "Codex Compatibility (Experimental)": the
	// protocol of the open-source Codex client. Off until the user has read
	// and confirmed the risk notice; never a fallback of ProviderChatGPTPlan.
	ProviderCodexCompat = "codex_compat"
	// ProviderClaudeCLI is the Claude subscription through the official
	// Claude Code CLI (the Anthropic session's provider; LectureFlow keeps
	// no credential for it).
	ProviderClaudeCLI = "claude_cli"
)

// ProviderTypes are the valid values of Provider.Type, in the order of
// migration 016's CHECK.
var ProviderTypes = []string{ProviderOpenAI, ProviderAnthropic, ProviderChatGPTPlan, ProviderCodexCompat, ProviderClaudeCLI}

// ValidProviderType reports whether s is one of ProviderTypes.
func ValidProviderType(s string) bool {
	for _, t := range ProviderTypes {
		if s == t {
			return true
		}
	}
	return false
}

// Credential tracks of oauth_credential.track. A credential sealed for one
// track cannot be opened as the other.
const (
	TrackSIWC  = "siwc"  // ProviderChatGPTPlan
	TrackCodex = "codex" // ProviderCodexCompat
)

// waiting_for values of the subscription providers.
const (
	// WaitPlanLimit: the subscription's usage limit is reached (or, with
	// the parameter reason=overage, the service reports that paid overage
	// is being spent and the provider's AllowOverage is off). Not a rate
	// limit: nothing backs off and retries, and the API pool keeps its
	// concurrency. A reset time is shown only when the service reported one.
	WaitPlanLimit = "plan_limit"
	// WaitProviderAuth: the provider needs the user to sign in again.
	WaitProviderAuth = "provider_auth"
)

// The parameterised forms of WaitPlanLimit (oai-step4; like offpeak: and
// retry_backoff:). The scheduler (sched.ProviderWaitState.WaitingFor) gives
// a job of a provider waiting for its plan limit exactly one of:
//
//	plan_limit             the service gave no reset time: one request tries
//	                       again every sched.PlanLimitProbeInterval
//	plan_limit:<unix s>    the service said when the limit resets (Unix
//	                       seconds, UTC); requests go again from then on
//	plan_limit:overage     the service reports that paid overage is being
//	                       spent and the provider's AllowOverage is off; it
//	                       waits until the user acts (no trial, no time)
//
// provider_auth (WaitProviderAuth) has no parameter: it waits until the user
// signs in again (or otherwise makes the provider usable) and says so.
const (
	WaitPlanLimitPrefix  = WaitPlanLimit + ":"
	WaitPlanLimitOverage = WaitPlanLimitPrefix + "overage"
)

// WaitPlanLimitUntil is the waiting_for of a plan limit the service said
// resets at t: "plan_limit:" + t's Unix seconds.
func WaitPlanLimitUntil(t time.Time) string {
	return WaitPlanLimitPrefix + strconv.FormatInt(t.Unix(), 10)
}

// Provider families (ProviderCaps.Family).
const (
	FamilyOpenAI    = "openai"
	FamilyAnthropic = "anthropic"
)

// ProviderCaps.Auth.
const (
	AuthAPIKey     = "api_key"
	AuthOAuthSIWC  = "oauth_siwc"
	AuthOAuthCodex = "oauth_codex"
	AuthCLILogin   = "cli_login"
)

// ProviderCaps.Wire.
const (
	WireChatCompletions   = "chat_completions"
	WireAnthropicMessages = "anthropic_messages"
	WireResponses         = "responses"
	WireCLIStream         = "cli_stream"
)

// ProviderCaps.ModelCatalog.
const (
	CatalogProbe  = "probe"  // the existing "探测模型"
	CatalogServer = "server" // the service lists the models of the signed-in account
	CatalogStatic = "static" // a built-in list plus a model id typed by hand
)

// ProviderCaps.Effort.
const (
	EffortTiers4     = "tiers4"     // RoleParams.Thinking, where settings.SupportsThinking allows it
	EffortPerModel   = "per_model"  // RoleParams.Effort, one of EffortLevels
	EffortUnverified = "unverified" // nothing documents it: the model's default until verified against the service
	EffortNone       = "none"
)

// ProviderCaps.AccountUsage.
const (
	UsageNone        = "none"
	UsageBalance     = "balance"      // Provider.BalanceAPI
	UsagePlanWindows = "plan_windows" // PlanUsage
)

// ProviderCaps is what a provider type can do. A capability nobody has
// verified takes its conservative value; verifying it changes this table and
// nothing else.
type ProviderCaps struct {
	Family             string // FamilyOpenAI, FamilyAnthropic, or "" for another OpenAI-compatible service
	Auth               string
	Wire               string
	ModelCatalog       string
	Effort             string
	FastResponse       bool // role may request the catalog's priority service tier
	MaxOutputTokens    bool // RoleParams.MaxTokens is sent
	Temperature        bool // RoleParams.Temperature is sent
	Batch              bool // batched translation (RoleParams.Batch)
	AccountUsage       string
	DetectsPaidOverage bool // the wire reports when a request uses paid overage
	ResetCredits       bool // rate-limit reset credits can be listed and used
	EquivCost          bool // the API-equivalent cost is recorded and shown
	DailyBudget        bool // counts toward the daily budget and its "unpriced" notice
	StartupPing        bool // the start-up diagnosis sends a connectivity request
	LimitResetKnown    bool // on a reached limit the service says when it resets
	Experimental       bool // off until the user confirms the risk notice
}

// CapsFor returns the capabilities of a provider type. An unknown type has
// those of ProviderOpenAI's wire with nothing optional: the caller has
// already refused it in validation.
func CapsFor(ptype string) ProviderCaps {
	switch ptype {
	case ProviderOpenAI:
		return ProviderCaps{
			Family: FamilyOpenAI, Auth: AuthAPIKey, Wire: WireChatCompletions, ModelCatalog: CatalogProbe,
			Effort: EffortTiers4, MaxOutputTokens: true, Temperature: true, Batch: true,
			AccountUsage: UsageBalance, DailyBudget: true, StartupPing: true,
		}
	case ProviderAnthropic:
		return ProviderCaps{
			Family: FamilyAnthropic, Auth: AuthAPIKey, Wire: WireAnthropicMessages, ModelCatalog: CatalogProbe,
			Effort: EffortTiers4, MaxOutputTokens: true, Temperature: true, Batch: true,
			AccountUsage: UsageNone, DailyBudget: true, StartupPing: true,
		}
	case ProviderChatGPTPlan:
		// OpenAI's documentation lists max_output_tokens and temperature as
		// fields to omit, says nothing of reasoning effort, and offers no
		// way to read the plan's usage or its reset time.
		return ProviderCaps{
			Family: FamilyOpenAI, Auth: AuthOAuthSIWC, Wire: WireResponses, ModelCatalog: CatalogServer,
			Effort: EffortUnverified, Batch: true, AccountUsage: UsageNone, EquivCost: true, FastResponse: true,
		}
	case ProviderCodexCompat:
		return ProviderCaps{
			Family: FamilyOpenAI, Auth: AuthOAuthCodex, Wire: WireResponses, ModelCatalog: CatalogServer,
			Effort: EffortPerModel, Batch: true, AccountUsage: UsagePlanWindows, ResetCredits: true,
			EquivCost: true, LimitResetKnown: true, Experimental: true, FastResponse: true,
		}
	case ProviderClaudeCLI:
		// The Anthropic session's values (decisions D10, raised by D19 after
		// the real trial with Claude Code 2.1.330): every answer carries a
		// rate_limit_event with the plan's windows, their reset times and
		// whether paid overage is in use, so the plan's usage is known
		// passively (from the last request only) and so is the reset time of
		// a reached limit.
		return ProviderCaps{
			Family: FamilyAnthropic, Auth: AuthCLILogin, Wire: WireCLIStream, ModelCatalog: CatalogStatic,
			Effort: EffortPerModel, Batch: true, AccountUsage: UsagePlanWindows, EquivCost: true,
			DetectsPaidOverage: true, LimitResetKnown: true,
		}
	}
	return ProviderCaps{Auth: AuthAPIKey, Wire: WireChatCompletions, ModelCatalog: CatalogProbe, Effort: EffortNone, DailyBudget: true}
}

// TrackOf returns the credential track of a provider type, "" when the type
// keeps no OAuth credential.
func TrackOf(ptype string) string {
	switch CapsFor(ptype).Auth {
	case AuthOAuthSIWC:
		return TrackSIWC
	case AuthOAuthCodex:
		return TrackCodex
	}
	return ""
}

// CatalogModel is one model of a service's own list (ModelCatalog
// CatalogServer). Only ID is always there; the official list documents no
// more than ID, DisplayName and whether the model is listed.
type CatalogModel struct {
	ID             string   `json:"id"`
	DisplayName    string   `json:"display_name,omitempty"`
	EffortLevels   []string `json:"effort_levels,omitempty"`  // as the service declares them, lowest first
	DefaultEffort  string   `json:"default_effort,omitempty"` // what the model uses when no effort is sent
	ContextWindow  int      `json:"context_window,omitempty"`
	ModelSpecialty string   `json:"model_specialty,omitempty"`
	// nil means an old cache without tier information; a pointer to an empty
	// slice means the server explicitly declared no tiers.
	ServiceTiers *[]ServiceTier `json:"service_tiers,omitempty"`
}

type ServiceTier struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

func SupportsFastResponse(ptype, modelID string, catalog []CatalogModel) bool {
	if !CapsFor(ptype).FastResponse {
		return false
	}
	for _, m := range catalog {
		if m.ID != modelID || m.ServiceTiers == nil {
			continue
		}
		for _, tier := range *m.ServiceTiers {
			if tier.ID == "priority" {
				return true
			}
		}
	}
	return false
}

// claudeCLIEffortLevels are the values of the CLI's --effort (decisions D10).
var claudeCLIEffortLevels = []string{"low", "medium", "high", "xhigh", "max"}

// effortNotOnTheWire are levels a catalog may declare that are not sent as
// reasoning.effort: the Codex client maps "ultra" to another level and a
// multi-agent mode, which LectureFlow does not have.
var effortNotOnTheWire = map[string]bool{"ultra": true}

// EffortLevels returns the reasoning efforts RoleParams.Effort may hold for
// a model of a provider type, lowest first; nil when the type has no
// per-model effort or the catalog declares none for the model. The empty
// Effort (the model's default: nothing is sent) is always allowed and is not
// in the list.
func EffortLevels(ptype, modelID string, catalog []CatalogModel) []string {
	if CapsFor(ptype).Effort != EffortPerModel {
		return nil
	}
	if ptype == ProviderClaudeCLI {
		return append([]string(nil), claudeCLIEffortLevels...)
	}
	for _, m := range catalog {
		if m.ID != modelID {
			continue
		}
		var out []string
		for _, l := range m.EffortLevels {
			if l != "" && !effortNotOnTheWire[l] {
				out = append(out, l)
			}
		}
		return out
	}
	return nil
}

// ValidEffort reports whether effort may be stored for the model: empty
// always, otherwise one of EffortLevels.
func ValidEffort(ptype, modelID string, catalog []CatalogModel, effort string) bool {
	if effort == "" {
		return true
	}
	for _, l := range EffortLevels(ptype, modelID, catalog) {
		if l == effort {
			return true
		}
	}
	return false
}

// LowerEffort returns the level below effort in levels (lowest first), for
// the one retry after a truncated answer; ok is false at the lowest level,
// for an effort that is not in the list and for the model's default.
func LowerEffort(levels []string, effort string) (lower string, ok bool) {
	for i, l := range levels {
		if l == effort && i > 0 {
			return levels[i-1], true
		}
	}
	return "", false
}

// CanQueryPlanUsage reports whether the service supplies an active usage
// query. CLI account windows only come from inference responses.
func (c ProviderCaps) CanQueryPlanUsage() bool {
	return c.AccountUsage == UsagePlanWindows && c.Auth == AuthOAuthCodex
}

// PlanUsage.Overage.
const (
	OverageUnknown   = ""          // the service does not say
	OverageOff       = "off"       // no paid overage on the account
	OverageAvailable = "available" // there is some, and the plan's own usage is not used up
	OverageInUse     = "in_use"    // requests are being paid from it
)

// PlanUsage is a subscription's usage as the service reports it. Nothing in
// it is computed from LectureFlow's own token counts.
type PlanUsage struct {
	// Available is false when the service offers no usage to read; the page
	// then shows only the ManageURL entry.
	Available bool         `json:"available"`
	Plan      string       `json:"plan,omitempty"` // the service's plan name
	Windows   []PlanWindow `json:"windows,omitempty"`
	Credits   *PlanCredits `json:"credits,omitempty"`
	ManageURL string       `json:"manage_url,omitempty"` // the service's own usage page
	FetchedAt time.Time    `json:"fetched_at"`
	// Stale: reading failed and this is the previous answer.
	Stale bool `json:"stale,omitempty"`
	// Passive: the values come from the last request's answer only; there
	// is nothing to ask again.
	Passive bool   `json:"passive,omitempty"`
	Overage string `json:"overage,omitempty"`
}

// PlanWindow is one usage window of a PlanUsage.
type PlanWindow struct {
	ID            string     `json:"id"`               // "primary", "secondary", or the service's id of an additional limit
	Label         string     `json:"label,omitempty"`  // the service's name for it
	Status        string     `json:"status,omitempty"` // the CLI's reported allowed, allowed_warning or rejected
	UsedPercent   *float64   `json:"used_percent,omitempty"`
	WindowSeconds int64      `json:"window_seconds,omitempty"` // 0 = unknown; the page derives "5 小时" and the like from it
	ResetsAt      *time.Time `json:"resets_at,omitempty"`
}

// PlanCredits is the account's credit balance, for display only.
type PlanCredits struct {
	UnlimitedOmitted bool   `json:"-"` // a passive header supplied no valid unlimited flag
	HasCredits       bool   `json:"has_credits"`
	Unlimited        bool   `json:"unlimited,omitempty"`
	Balance          string `json:"balance,omitempty"` // as the service formats it
}
