// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package resources

// The subscription providers' usage (oai-step5, shared contract §4, §5):
// what the resource bar and the dashboard show of a provider whose
// capabilities.equiv_cost is true — the tokens LectureFlow recorded (the
// usual Today / Total), their API-equivalent cost (public API prices times
// those tokens; never what the user pays), the requests whose answer had no
// usage, and the plan usage as the service reports it. Nothing here is
// computed from the tokens beyond the stored equivalent cost: the plan's
// remaining usage and its reset time are never inferred.

import (
	"time"

	"lectureflow/internal/model"
)

// ChatGPTUsageURL is ChatGPT's own usage page: the official sign-in's
// documentation asks apps to link it from their usage display ("管理用量").
const ChatGPTUsageURL = "https://chatgpt.com/settings/usage"

// ClaudeUsageURL is the usage page of the Claude account the Claude Code
// CLI is signed in with (ccli-step4: "管理用量" of a cli_login provider).
const ClaudeUsageURL = "https://claude.ai/settings/usage"

// manageUsageURLs are the services' usage pages by ProviderCaps.Auth (the
// sign-in track decides whose account it is). The official ChatGPT sign-in
// documents it; the Codex-compatible track signs in to a ChatGPT account
// too, so it gets the same page (R115: also before a usage snapshot
// exists, or while not signed in; that the page shows this track's usage
// is codexusage.ManageURL's assumption, to be confirmed in the joint test);
// Claude's for the Claude Code CLI.
var manageUsageURLs = map[string]string{model.AuthOAuthSIWC: ChatGPTUsageURL, model.AuthOAuthCodex: ChatGPTUsageURL, model.AuthCLILogin: ClaudeUsageURL}

// ManageUsageURL is the usage page of a provider type's service, "" when
// none is known.
func ManageUsageURL(ptype string) string { return manageUsageURLs[model.CapsFor(ptype).Auth] }

// PlanUsage is model.PlanUsage on the wire: the same fields, with
// fetched_at omitted while nothing was fetched (RFC 3339, UTC). Error
// (oai-step7) is only in GET /api/providers/{id}/account and its refresh:
// why the provider's last query of its usage failed (then stale is set
// when an older answer is shown, available false when there is none).
type PlanUsage struct {
	Available bool               `json:"available"`
	Plan      string             `json:"plan,omitempty"`
	Windows   []model.PlanWindow `json:"windows,omitempty"`
	Credits   *model.PlanCredits `json:"credits,omitempty"`
	ManageURL string             `json:"manage_url,omitempty"`
	FetchedAt string             `json:"fetched_at,omitempty"`
	Stale     bool               `json:"stale,omitempty"`
	Passive   bool               `json:"passive,omitempty"`
	Overage   string             `json:"overage,omitempty"`
	Error     *model.ErrorInfo   `json:"error,omitempty"`
}

// PlanUsageView converts a reported plan usage.
func PlanUsageView(u model.PlanUsage) *PlanUsage {
	v := &PlanUsage{Available: u.Available, Plan: u.Plan, Windows: u.Windows, Credits: u.Credits, ManageURL: u.ManageURL,
		Stale: u.Stale, Passive: u.Passive, Overage: u.Overage}
	if !u.FetchedAt.IsZero() {
		v.FetchedAt = u.FetchedAt.UTC().Format(time.RFC3339)
	}
	return v
}

// PlanUsageOf is what LectureFlow knows of a provider's plan usage without a
// snapshot: nil for a type without the API-equivalent cost (the API-key
// types), else {available: false} with the service's usage page when there
// is one. The official ChatGPT sign-in offers no way to read the plan's
// usage, and LectureFlow neither asks nor estimates it: this is always its
// value.
func PlanUsageOf(p model.Provider) *PlanUsage {
	if !p.Caps().EquivCost {
		return nil
	}
	return &PlanUsage{Available: false, ManageURL: ManageUsageURL(p.Type)}
}

// PlanUsageFrom is PlanUsageOf with the account usage snapshots (oai-step7,
// internal/planusage's Get; nil = none): a provider whose
// capabilities.account_usage is plan_windows shows its snapshot when there
// is one, every other provider (chatgpt_plan included) exactly
// PlanUsageOf. get only reads memory: the resource bar's snapshot never
// causes a query.
func PlanUsageFrom(p model.Provider, get func(providerID string) (model.PlanUsage, bool)) *PlanUsage {
	caps := p.Caps()
	if caps.EquivCost && caps.AccountUsage == model.UsagePlanWindows && get != nil {
		if u, ok := get(p.ID); ok {
			return PlanUsageView(u)
		}
	}
	return PlanUsageOf(p)
}

// EquivTotal sums the subscription columns of usage_daily rows: the
// API-equivalent cost (nil while no request had one) in its currency,
// whether it is a partial sum (some requests with usage had no equivalent
// cost: equiv_unpriced_requests, or a cost in another currency, which is
// never added), and the requests whose answer had no usage.
type EquivTotal struct {
	Cost     *float64
	Currency string
	Partial  bool
	Missing  int64
}

// Add adds one usage_daily row.
func (t *EquivTotal) Add(u model.UsageDaily) {
	t.Missing += u.UsageMissingRequests
	if u.EquivUnpricedRequests > 0 {
		t.Partial = true
	}
	if u.EquivCost == nil {
		return
	}
	switch {
	case t.Cost == nil:
		c := *u.EquivCost
		t.Cost, t.Currency = &c, u.EquivCurrency
	case u.EquivCurrency != t.Currency:
		t.Partial = true
	default:
		c := *t.Cost + *u.EquivCost
		t.Cost = &c
	}
}

// Fields returns the wire values of Provider (and the API's ProviderUsage):
// equiv_cost_today, equiv_currency ("" without a cost), equiv_partial and
// usage_missing_requests, the last two always set.
func (t EquivTotal) Fields() (cost *float64, currency string, partial *bool, missing *int64) {
	p, m := t.Partial, t.Missing
	if t.Cost != nil {
		c := *t.Cost
		cost, currency = &c, t.Currency
	}
	return cost, currency, &p, &m
}

// fillSubscription sets the subscription fields of a provider row: no
// estimated cost, currency or unpriced count for a provider outside the
// daily budget, and the equivalent cost and plan usage for one with the
// equiv_cost capability (the plan usage from planUsage, Deps.PlanUsage:
// memory only). The API-key types' rows are left as they are.
func fillSubscription(row *Provider, p model.Provider, eq EquivTotal, planUsage func(string) (model.PlanUsage, bool)) {
	caps := p.Caps()
	if !caps.DailyBudget {
		row.CostToday, row.CostUnpricedRequests, row.Currency = nil, 0, nil
	}
	if caps.EquivCost {
		row.EquivCostToday, row.EquivCurrency, row.EquivPartial, row.UsageMissingRequests = eq.Fields()
		row.PlanUsage = PlanUsageFrom(p, planUsage)
	}
}
