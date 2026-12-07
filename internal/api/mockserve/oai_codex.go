// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

// "Codex Compatibility (Experimental)" in the mock (oai-step7, task brief
// oai-brief-6 T7a): its sign-in (simulated like the official one, oai.go),
// its account usage as the service reports it, the rate-limit reset credits
// and the routes of internal/api/codex_account.go, by the real server's
// rules and codes. Nothing here imports internal/codexusage: using a credit
// is simulated, no request leaves this computer.
//
// Scenarios (?mock=…):
//
//	oai_codex         every account usage state at once, one Codex provider
//	                  each (all signed in, the notice confirmed):
//	                    codex              two windows from the usage query (no
//	                                       label; window lengths and reset
//	                                       times) and an additional limit with
//	                                       the service's label and no reset time;
//	                                       a credit balance; four reset credits
//	                                       (one expiring in two days, two later,
//	                                       one that does not expire); waiting
//	                                       for its plan limit with a reset time;
//	                                       the chapters role (effort) on it
//	                    codex-unlimited    unlimited credits, windows without
//	                                       reset times, no reset credit at all
//	                    codex-no-balance   no credit balance; the last query
//	                                       failed (stale, codexusage.temporary)
//	                    codex-passive      only the values of the last answer's
//	                                       headers (passive), no query yet
//	                    codex-failed       never answered: every query fails
//	                                       (codexusage.blocked), and so does the
//	                                       credit list
//	                    codex-never        signed in, never queried (no snapshot,
//	                                       no error; "重新查询" answers)
//	oai_codex_signin  a Codex provider not signed in (its sign-in runs like the
//	                  official one: no "register again" here)
//	oai_codex_reack   the notice's confirmation is of an older text: the signed-in
//	                  provider waits for provider_auth and its account says
//	                  "confirm the risk notice again"
//
// Using a credit (POST .../reset-credits/consume) by its credit_id:
//
//	mock-credit-nothing   nothing_to_reset (the credit stays)
//	mock-credit-network   the connection fails after sending: 502
//	                      codexusage.consume_unknown; the credit was in fact
//	                      used, so a retry with the same redeem_request_id
//	                      answers already_redeemed
//	another available one reset: its windows' used percent drops to 0, the
//	                      credit is redeemed, the plan limit wait ends
//	(none)                the service picks the soonest available (reset), or
//	                      no_credit when there is none
//	unknown or redeemed   no_credit
//
// A redeem_request_id used before (and not unknown) answers
// already_redeemed. GET .../account queries if the active snapshot is
// missing, stale or older than five minutes. The resource bar and dashboard
// only read the snapshot. An explicit refresh queries even if the active
// snapshot is recent, subject to the real service's minimum interval.

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"lectureflow/internal/api"
	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/resources"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
)

// The mock's credit ids with an outcome of their own.
const (
	creditNothing = "mock-credit-nothing"
	creditNetwork = "mock-credit-network"
)

// codexMock is a Codex provider's account usage and credits in the mock.
type codexMock struct {
	lastQuery  time.Time        // active query (successful or not), never a passive observation
	usage      *model.PlanUsage // last observed snapshot; nil: never answered
	afterReset *model.PlanUsage // simulated service result, until a query observes it
	err        *model.ErrorInfo // the last query's failure
	failing    *model.ErrorInfo // every query fails with it (nil: they answer)
	listErr    *model.ErrorInfo // GET reset-credits fails with it (502)
	credits    []api.ResetCreditView
	exact      bool // the service gives available_count
	earned     *int // total_earned_count when given
	keys       map[string]string
}

// codexOf is a Codex provider's mock state, made when missing (st.mu held).
func (st *store) codexOf(id string) *codexMock {
	o := st.oaiSt()
	if o.codex == nil {
		o.codex = map[string]*codexMock{}
	}
	c := o.codex[id]
	if c == nil {
		c = &codexMock{keys: map[string]string{}}
		o.codex[id] = c
	}
	return c
}

// codexPlanUsage is a provider's plan_usage as the real server shows it: the
// snapshot of a plan_windows provider (with the last query's error when
// withError), else resources.PlanUsageOf (st.mu held).
func (st *store) codexPlanUsage(p api.ProviderView, withError bool) *resources.PlanUsage {
	mp := model.Provider{ID: p.ID, Type: p.Type}
	get := func(id string) (model.PlanUsage, bool) {
		if c := st.oaiSt().codex[id]; c != nil && c.usage != nil {
			return *c.usage, true
		}
		return model.PlanUsage{}, false
	}
	v := resources.PlanUsageFrom(mp, get)
	if v != nil && withError && model.CapsFor(p.Type).AccountUsage == model.UsagePlanWindows {
		if c := st.oaiSt().codex[p.ID]; c != nil && c.err != nil {
			e := *c.err
			v.Error = &e
		}
	}
	return v
}

// codexUsage is the usage the mock's query answers (fetched at now): two
// windows of the usage query, an additional limit with its label, a balance.
func codexUsage(now time.Time) *model.PlanUsage {
	f := func(v float64) *float64 { return &v }
	t := func(d time.Duration) *time.Time { x := now.Add(d).UTC().Truncate(time.Minute); return &x }
	return &model.PlanUsage{Available: true, Plan: "plus", ManageURL: resources.ChatGPTUsageURL, FetchedAt: now.UTC().Truncate(time.Second),
		Windows: []model.PlanWindow{
			{ID: "primary", UsedPercent: f(37.5), WindowSeconds: 18000, ResetsAt: t(2*time.Hour + 14*time.Minute)},
			{ID: "secondary", UsedPercent: f(12), WindowSeconds: 604800, ResetsAt: t(4*24*time.Hour + 3*time.Hour)},
			{ID: "codex_bengalfox", Label: "GPT-6.2 Sol", UsedPercent: f(80), WindowSeconds: 18000},
		},
		Credits: &model.PlanCredits{HasCredits: true, Balance: "12.50"}}
}

// codexCredits are the mock's four credits (the soonest to expire first).
func codexCredits(now time.Time) []api.ResetCreditView {
	at := func(d time.Duration) string { return now.Add(d).UTC().Truncate(time.Hour).Format(time.RFC3339) }
	return []api.ResetCreditView{
		{ID: "mock-credit-soon", Type: "codex_rate_limits", Status: "available", Title: "Full reset", Description: "Resets your Codex usage limits.",
			GrantedAt: at(-28 * 24 * time.Hour), ExpiresAt: at(2 * 24 * time.Hour)},
		{ID: creditNothing, Type: "codex_rate_limits", Status: "available", Title: "Full reset", GrantedAt: at(-10 * 24 * time.Hour), ExpiresAt: at(20 * 24 * time.Hour)},
		{ID: creditNetwork, Type: "codex_rate_limits", Status: "available", Title: "Full reset", GrantedAt: at(-9 * 24 * time.Hour), ExpiresAt: at(25 * 24 * time.Hour)},
		{ID: "mock-credit-forever", Type: "codex_rate_limits", Status: "available", Title: "Full reset", GrantedAt: at(-3 * 24 * time.Hour)},
	}
}

// codexStates are the providers of scenario oai_codex, in order.
var codexStates = []string{"codex", "codex-unlimited", "codex-no-balance", "codex-passive", "codex-failed", "codex-never"}

// codexStateNames are their names.
var codexStateNames = map[string]string{
	"codex": "Codex", "codex-unlimited": "Codex · 无限", "codex-no-balance": "Codex · 无余额",
	"codex-passive": "Codex · 被动", "codex-failed": "Codex · 查询失败", "codex-never": "Codex · 未查询",
}

// setupCodexState gives a signed-in Codex provider the account usage state
// of scenario oai_codex (st.mu held or the store not yet shared).
func setupCodexState(s *store, id, state string, now time.Time) {
	o := s.oaiSt()
	since := now.Add(-30 * time.Hour).UTC().Truncate(time.Second)
	o.acc[id] = &oaiAccount{state: api.AuthStateSignedIn, label: oaiLabel, since: since, planType: "plus", stored: true}
	c := s.codexOf(id)
	earned := 6
	c.exact, c.earned = true, &earned
	switch state {
	case "codex":
		c.usage = codexUsage(now.Add(-90 * time.Second))
		c.credits = codexCredits(now)
	case "codex-unlimited":
		u := codexUsage(now.Add(-2 * time.Minute))
		u.Plan = "pro"
		for i := range u.Windows {
			u.Windows[i].ResetsAt = nil
		}
		u.Credits = &model.PlanCredits{HasCredits: true, Unlimited: true}
		c.usage = u
		zero := 0
		c.earned = &zero
	case "codex-no-balance":
		u := codexUsage(now.Add(-47 * time.Minute))
		u.Credits = &model.PlanCredits{HasCredits: false}
		u.Stale = true
		c.usage = u
		c.err = &model.ErrorInfo{Code: "codexusage.temporary", Params: map[string]any{}}
		// The last query failed recently. Opening the page keeps that
		// failure; an explicit refresh is already allowed to try again.
		c.lastQuery = now.Add(-2 * planusage.ForceMinInterval)
		c.credits = codexCredits(now)[:1]
		c.exact, c.earned = false, nil // the list only: "至少 1"
	case "codex-passive":
		f := func(v float64) *float64 { return &v }
		r := now.Add(3 * time.Hour).UTC().Truncate(time.Minute)
		c.usage = &model.PlanUsage{Available: true, Passive: true, ManageURL: resources.ChatGPTUsageURL, FetchedAt: now.Add(-20 * time.Second).UTC().Truncate(time.Second),
			Windows: []model.PlanWindow{{ID: "primary", UsedPercent: f(64), WindowSeconds: 18000, ResetsAt: &r}, {ID: "secondary", UsedPercent: f(21)}}}
		c.credits = codexCredits(now)
	case "codex-failed":
		c.failing = &model.ErrorInfo{Code: "codexusage.blocked", Params: map[string]any{}}
		c.err = c.failing
		c.listErr = c.failing
	case "codex-never":
		c.credits = codexCredits(now)
	}
}

// setupCodexAll is scenario oai_codex: every account usage state at once.
func setupCodexAll(s *store, now time.Time, _ string) {
	setupCodex(s, now, true) // "codex": confirmed, catalog, a plan limit with a reset time
	for _, state := range codexStates[1:] {
		p := newSubProvider(state, codexStateNames[state], model.ProviderCodexCompat, now)
		s.settings.Providers = append(s.settings.Providers, p)
		setupCodexState(s, state, state, now)
	}
	for i := range s.settings.Roles {
		if rv := &s.settings.Roles[i]; rv.Role == model.RoleChapters {
			id, mdl := oaiCodex, "gpt-6.2-sol"
			rv.ProviderID, rv.Model, rv.Thinking, rv.MaxTokens, rv.Default, rv.Effort = &id, &mdl, model.ThinkingOff, nil, false, "high"
		}
	}
}

// setupCodexSignIn is scenario oai_codex_signin: Codex not signed in.
func setupCodexSignIn(s *store, now time.Time, _ string) {
	setupCodex(s, now, false)
	delete(s.oaiSt().acc, oaiCodex)
	delete(s.oaiSt().codex, oaiCodex)
}

// setupCodexReack is scenario oai_codex_reack: a confirmation of an older
// notice text, the provider waiting for provider_auth.
func setupCodexReack(s *store, now time.Time, _ string) {
	setupCodex(s, now, false)
	o := s.oaiSt()
	o.acks[model.ProviderCodexCompat] = settings.ExperimentalAck{At: now.Add(-60 * 24 * time.Hour).UTC().Truncate(time.Second),
		TextVersion: settings.ExperimentalTextVersion - 1}
	o.wait[oaiCodex] = &oaiWait{reason: model.WaitProviderAuth, since: now.Add(-4 * time.Minute).UTC().Truncate(time.Second)}
}

// ---------- routes ----------

func init() {
	mockV3Routes = append(mockV3Routes, func(m *mock, mux *http.ServeMux) {
		mux.HandleFunc("POST /api/providers/{id}/account/refresh", m.api(m.codexRefresh))
	})
}

// notAckedErr is the real server's 409 for an experimental type not
// confirmed here.
func notAckedErr() error {
	return codedErr(http.StatusConflict, settings.CodeExperimentalNotAcked, nil, "使用这种实验性接入之前，请先阅读并确认风险告知")
}

// signInRequiredErr is the real server's 409 of a route that needs the
// provider signed in: its account's error, else provider.sign_in_required.
func signInRequiredErr(p api.ProviderView, auth api.ProviderAuthView) error {
	if auth.Error != nil {
		return subHTTPErr(http.StatusConflict, auth.Error)
	}
	return codedErr(http.StatusConflict, "provider.sign_in_required", map[string]any{"provider": p.Name},
		"提供商「"+p.Name+"」尚未登录：请先在设置页的“提供商”中登录")
}

// codexRouteProvider checks the capability and risk notice before the
// request's own login preconditions (st.mu held).
func (st *store) codexRouteProvider(id, capability string) (api.ProviderView, error) {
	p, err := st.providerOrErr(id)
	if err != nil {
		return p, err
	}
	caps := model.CapsFor(p.Type)
	if capability == "account_usage" && caps.AccountUsage != model.UsagePlanWindows || capability == "reset_credits" && !caps.ResetCredits {
		return p, capabilityErr(p, capability)
	}
	if !st.oaiSt().acked(p.Type) {
		return p, notAckedErr()
	}
	if caps.Auth != model.AuthOAuthCodex { // claude_cli: no query source
		return p, capabilityErr(p, capability)
	}
	return p, nil
}

func (st *store) codexProvider(id, capability string) (api.ProviderView, error) {
	p, err := st.codexRouteProvider(id, capability)
	if err != nil {
		return p, err
	}
	if auth := st.authView(p); auth.State != api.AuthStateSignedIn {
		return p, signInRequiredErr(p, auth)
	}
	return p, nil
}

// queryCodexUsage is the active answer of the simulated service, not the
// passive/local snapshot. Copy before changing its timestamp or windows.
func (c *codexMock) queryCodexUsage(now time.Time) *model.PlanUsage {
	source := c.afterReset
	if source == nil && c.usage != nil && !c.usage.Passive {
		source = c.usage
	}
	if source == nil {
		return codexUsage(now)
	}
	u := *source
	u.FetchedAt, u.Stale = now.UTC().Truncate(time.Second), false
	return &u
}

// refreshCodex simulates one query of p's usage (st.mu held). It reports
// success only when the query actually obtained usage.
func (st *store) refreshCodex(p api.ProviderView, now time.Time) bool {
	c := st.codexOf(p.ID)
	c.lastQuery = now
	if c.failing != nil {
		e := *c.failing
		c.err = &e
		if c.usage != nil {
			c.usage.Stale = true
		}
	} else {
		c.usage, c.err, c.afterReset = c.queryCodexUsage(now), nil, nil
	}
	st.notify(api.ChangedEvent{Kind: "provider_usage", ID: p.ID})
	return c.err == nil && c.usage != nil && c.usage.Available
}

// readCodexUsage models getProviderAccount/freshActiveUsage and the
// planusage query intervals. Only account reads may initiate this query.
func (st *store) readCodexUsage(p api.ProviderView, now time.Time, force bool) {
	if !model.CapsFor(p.Type).CanQueryPlanUsage() || !st.signedIn(p) {
		return
	}
	c := st.codexOf(p.ID)
	interval := planusage.DefaultMinInterval
	if force {
		interval = planusage.ForceMinInterval
	} else if u := c.usage; u != nil && !u.Passive && !u.Stale && !u.FetchedAt.IsZero() {
		if age := now.Sub(u.FetchedAt); age >= 0 && age <= 5*time.Minute {
			return
		}
	}
	if c.lastQuery.IsZero() || now.Sub(c.lastQuery) >= interval {
		st.refreshCodex(p, now)
	}
}

// codexRefresh is POST /api/providers/{id}/account/refresh.
func (m *mock) codexRefresh(w http.ResponseWriter, r *http.Request, s *store) {
	m.withSettings(w, r, s, func(st *store) (int, any, error) {
		p, err := st.codexProvider(r.PathValue("id"), "account_usage")
		if err != nil {
			return 0, nil, err
		}
		st.readCodexUsage(p, time.Now(), true)
		return http.StatusOK, st.accountView(p), nil
	})
}

// codexListCredits is GET /api/providers/{id}/reset-credits.
func (m *mock) codexListCredits(w http.ResponseWriter, r *http.Request, s *store) {
	m.withSettings(w, r, s, func(st *store) (int, any, error) {
		p, err := st.codexProvider(r.PathValue("id"), "reset_credits")
		if err != nil {
			return 0, nil, err
		}
		c := st.codexOf(p.ID)
		if c.listErr != nil {
			return 0, nil, subHTTPErr(http.StatusBadGateway, c.listErr)
		}
		v := c.view()
		v.AccountBinding = st.mockCreditBinding(p)
		return http.StatusOK, v, nil
	})
}

// view is the credit list as GET .../reset-credits answers it.
func (c *codexMock) view() api.ResetCreditsView {
	v := api.ResetCreditsView{AvailableExact: c.exact, Credits: append([]api.ResetCreditView{}, c.credits...)}
	sort.SliceStable(v.Credits, func(i, j int) bool {
		a, b := v.Credits[i].ExpiresAt, v.Credits[j].ExpiresAt
		switch {
		case a == "":
			return false
		case b == "":
			return true
		}
		return a < b
	})
	for _, cr := range c.credits {
		if cr.Status == "available" {
			v.Available++
		}
	}
	if c.earned != nil {
		n := *c.earned
		v.TotalEarned, v.TotalEarnedKnown = &n, true
	}
	return v
}

// mockCreditBinding stands for the real server's opaque account_binding
// (D51: one random handle per provider and sign-in): it changes with each
// mock sign-in (its time). Nothing leaves this process.
func (st *store) mockCreditBinding(p api.ProviderView) api.CreditAccountBinding {
	return api.CreditAccountBinding("mock-list-" + p.ID + "-" + st.authView(p).Since)
}

// uuidShaped is the real server's check of a redeem_request_id.
func uuidShaped(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
		} else if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// mockCreditID is codexusage's check of a credit ID (validID): 1..128
// ASCII letters, digits, ".", "_", ":", "-" (not imported: see above).
func mockCreditID(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == ':' || c == '-') {
			return false
		}
	}
	return true
}

// codexConsume is POST /api/providers/{id}/reset-credits/consume.
func (m *mock) codexConsume(w http.ResponseWriter, r *http.Request, s *store) {
	// account_binding as the real server reads it: omitted is the legacy
	// request; an explicit "" or null, or another sign-in's, is 412
	// codexusage.invalid_request before anything is used.
	var in struct {
		RedeemRequestID string          `json:"redeem_request_id"`
		CreditID        string          `json:"credit_id"`
		AccountBinding  json.RawMessage `json:"account_binding"`
	}
	decodeErr := decodeOneJSON(w, r, &in)
	m.withSettings(w, r, s, func(st *store) (int, any, error) {
		p, err := st.codexRouteProvider(r.PathValue("id"), "reset_credits")
		if err != nil {
			return 0, nil, err
		}
		auth := st.authView(p)
		if decodeErr == nil && in.AccountBinding != nil {
			var binding string
			if json.Unmarshal(in.AccountBinding, &binding) != nil || binding == "" || auth.State != api.AuthStateSignedIn || api.CreditAccountBinding(binding) != st.mockCreditBinding(p) {
				return 0, nil, codedErr(http.StatusPreconditionFailed, "codexusage.invalid_request", nil, "这次请求无法发送：参数不正确")
			}
		}
		if auth.State != api.AuthStateSignedIn {
			return 0, nil, signInRequiredErr(p, auth)
		}
		if decodeErr != nil {
			return 0, nil, decodeErr
		}
		key, credit := strings.ToLower(strings.TrimSpace(in.RedeemRequestID)), strings.TrimSpace(in.CreditID)
		if !uuidShaped(key) {
			return 0, nil, codedErr(http.StatusBadRequest, "request.bad_param", map[string]any{"name": "redeem_request_id"}, "参数 redeem_request_id 无效")
		}
		if credit != "" && !mockCreditID(credit) {
			return 0, nil, codedErr(http.StatusBadRequest, "codexusage.invalid_request", nil, "这次请求无法发送：参数不正确")
		}
		return st.consumeCodex(p, key, credit, time.Now())
	})
}

// consumeCodex simulates using a credit (st.mu held).
func (st *store) consumeCodex(p api.ProviderView, key, credit string, now time.Time) (int, any, error) {
	c := st.codexOf(p.ID)
	answer := func(code string, windows int, creditID string) (int, any, error) {
		out := api.ResetCreditConsumeView{Code: code, CreditID: creditID}
		if windows > 0 {
			out.WindowsReset, out.WindowsResetKnown = &windows, true
		}
		if code == "reset" || code == "already_redeemed" {
			if st.resume(p.ID, now) {
				st.notify(api.ChangedEvent{Kind: "system"})
			}
		}
		switch code {
		case "reset", "already_redeemed", "nothing_to_reset":
			out.PlanUsageRefreshed = st.refreshCodex(p, now)
		}
		out.PlanUsage = st.codexPlanUsage(p, true)
		return http.StatusOK, out, nil
	}
	if prev, ok := c.keys[key]; ok {
		return answer("already_redeemed", 0, prev)
	}
	idx := -1
	for i, cr := range c.credits {
		if cr.Status == "available" && (credit == "" || cr.ID == credit) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return answer("no_credit", 0, "")
	}
	cr := &c.credits[idx]
	if cr.ID == creditNothing && credit != "" {
		return answer("nothing_to_reset", 0, "")
	}
	// the credit is used: windows reset
	cr.Status = "redeemed"
	c.keys[key] = cr.ID
	n := 0
	u := c.queryCodexUsage(now)
	u.Windows = append([]model.PlanWindow(nil), u.Windows...)
	for i := range u.Windows {
		if u.Windows[i].UsedPercent != nil {
			zero := 0.0
			u.Windows[i].UsedPercent = &zero
			n++
		}
	}
	c.afterReset = u
	if cr.ID == creditNetwork {
		// The service performed the reset; the reply was lost. The real
		// handler schedules a reread. In memory the query is immediate.
		st.refreshCodex(p, now)
		return 0, nil, subHTTPErr(http.StatusBadGateway, &model.ErrorInfo{Code: "codexusage.consume_unknown", Params: map[string]any{}})
	}
	return answer("reset", n, cr.ID)
}

// ---------- what the real server shows of every provider ----------

// oaiResourceRows completes the resource bar's provider rows as the real
// server has them (st.mu held): a row for every subscription provider (zero
// when it has no usage today), the plan_usage of each from the snapshots.
func (st *store) oaiResourceRows(rows []resources.Provider) []resources.Provider {
	out := append([]resources.Provider(nil), rows...)
	have := map[string]int{}
	for i, r := range out {
		have[r.ID] = i
	}
	for _, p := range st.settings.Providers {
		if !model.CapsFor(p.Type).EquivCost {
			continue
		}
		if i, ok := have[p.ID]; ok {
			out[i].PlanUsage = st.codexPlanUsage(p, false)
			continue
		}
		part, miss := false, int64(0)
		out = append(out, resources.Provider{ID: p.ID, Name: p.Name, Max: p.MaxConcurrency, EquivPartial: &part,
			UsageMissingRequests: &miss, PlanUsage: st.codexPlanUsage(p, false)})
	}
	return out
}

// oaiUsageRows is the same for the dashboard's usage_today.
func (st *store) oaiUsageRows(rows []api.ProviderUsage) []api.ProviderUsage {
	out := append([]api.ProviderUsage(nil), rows...)
	have := map[string]int{}
	for i, r := range out {
		have[r.ProviderID] = i
	}
	for _, p := range st.settings.Providers {
		if !model.CapsFor(p.Type).EquivCost {
			continue
		}
		if i, ok := have[p.ID]; ok {
			out[i].PlanUsage = st.codexPlanUsage(p, false)
			continue
		}
		part, miss := false, int64(0)
		out = append(out, api.ProviderUsage{ProviderID: p.ID, Name: p.Name, EquivPartial: &part, UsageMissingRequests: &miss,
			PlanUsage: st.codexPlanUsage(p, false)})
	}
	return out
}

// oaiAuthChecks adds the diagnostics' "auth:<name>" row of every provider
// that signs in (api.AuthCheck, the real server's rule), before the first
// provider row (st.mu held).
func (st *store) oaiAuthChecks(checks []api.SystemCheck) []api.SystemCheck {
	var rows []api.SystemCheck
	for _, p := range st.settings.Providers {
		if model.CapsFor(p.Type).Auth == model.AuthAPIKey {
			continue
		}
		mp := model.Provider{ID: p.ID, Name: p.Name, Type: p.Type}
		rows = append(rows, api.AuthCheck(p.Name, mp, st.oaiSt().acked(p.Type), st.authView(p)))
	}
	if len(rows) == 0 {
		return checks
	}
	at := len(checks)
	for i, c := range checks {
		if strings.HasPrefix(c.Name, "api_key:") || strings.HasPrefix(c.Name, "api:") {
			at = i
			break
		}
	}
	out := make([]api.SystemCheck, 0, len(checks)+len(rows))
	out = append(out, checks[:at]...)
	out = append(out, rows...)
	return append(out, checks[at:]...)
}

// ---------- fixtures ----------

// The redeem request ids of the examples (fixed, UUID-shaped).
const (
	exampleKeyReset   = "5f0c6f1e-8e2a-4c1b-9d3e-0a1b2c3d4e5f"
	exampleKeyNothing = "6a1d7e2f-9f3b-4d2c-8e4f-1b2c3d4e5f60"
	exampleKeyNone    = "7b2e8f30-a04c-4e3d-9f50-2c3d4e5f6071"
	exampleKeyNetwork = "8c3f9041-b15d-4f4e-a061-3d4e5f607182"
)

// addCodexExamples adds Codex Compatibility to the examples (oai-step7):
// the account usage states of scenario oai_codex next to scenario oai's
// "codex" provider (which is the first of them), the credits, the four
// results of using one and their errors.
func addCodexExamples(s *store, now time.Time, ex *oaiExamples, errBody func(error) api.ErrorBody) {
	for _, state := range codexStates[1:] {
		p := newSubProvider(state, codexStateNames[state], model.ProviderCodexCompat, now)
		s.settings.Providers = append(s.settings.Providers, p)
		setupCodexState(s, state, state, now)
	}
	setExampleLoginBindings(s)
	ex.CodexProviders, ex.CodexAccounts = map[string]mockLoginProvider{}, map[string]mockLoginAccount{}
	views := map[string]api.ProviderView{}
	for _, p := range s.settings.Providers {
		if p.Type == model.ProviderCodexCompat {
			views[p.ID] = s.subView(s.providerView(p), now)
		}
	}
	for _, state := range codexStates {
		p := views[state]
		ex.CodexProviders[state] = s.loginProviderView(p)
		ex.CodexAccounts[state] = s.loginAccountView(p, s.accountView(p))
	}
	// the notice confirmed for an older text
	o := s.oaiSt()
	ack := o.acks[model.ProviderCodexCompat]
	o.acks[model.ProviderCodexCompat] = settings.ExperimentalAck{At: ack.At, TextVersion: ack.TextVersion - 1}
	ex.CodexProviders["reack"] = s.loginProviderView(s.subView(s.providerView(views[oaiCodex]), now))
	reack := api.AuthCheck(views[oaiCodex].Name, model.Provider{ID: oaiCodex, Name: views[oaiCodex].Name, Type: model.ProviderCodexCompat}, false, notAckedAuth(views[oaiCodex]))
	o.acks[model.ProviderCodexCompat] = ack
	var all []resources.Provider
	all = s.oaiResourceRows(nil)
	for _, r := range all {
		if p, ok := views[r.ID]; ok && p.Type == model.ProviderCodexCompat {
			ex.CodexResources = append(ex.CodexResources, r)
		}
	}
	for _, u := range s.oaiUsageRows(nil) {
		if _, ok := views[u.ProviderID]; ok {
			ex.CodexUsageToday = append(ex.CodexUsageToday, u)
		}
	}
	ex.CodexFirstAccountRead = make(map[string]mockLoginAccount)
	for _, id := range []string{"codex-never", "codex-passive"} {
		p := views[id]
		s.readCodexUsage(p, now, false)
		ex.CodexFirstAccountRead[id] = s.loginAccountView(p, s.accountView(p))
	}
	for _, c := range s.oaiAuthChecks(nil) {
		if strings.HasPrefix(c.Name, "auth:Codex") {
			ex.CodexChecks = append(ex.CodexChecks, c)
		}
	}
	ex.CodexChecks = append(ex.CodexChecks, reack)
	// the credits
	ex.ResetCredits = map[string]api.ResetCreditsView{}
	for key, id := range map[string]string{"codex": oaiCodex, "none": "codex-unlimited", "list_only": "codex-no-balance"} {
		v := s.codexOf(id).view()
		v.AccountBinding = s.mockCreditBinding(views[id])
		ex.ResetCredits[key] = v
	}
	// using one: reset, the same id again, nothing to reset, none left
	ex.Consume = map[string]api.ResetCreditConsumeView{}
	consume := func(id, key, credit string) any {
		_, v, err := s.consumeCodex(views[id], key, credit, now)
		if err != nil {
			return errBody(err)
		}
		return v
	}
	ex.Consume["reset"] = consume(oaiCodex, exampleKeyReset, "mock-credit-soon").(api.ResetCreditConsumeView)
	ex.Consume["already_redeemed"] = consume(oaiCodex, exampleKeyReset, "mock-credit-soon").(api.ResetCreditConsumeView)
	ex.Consume["nothing_to_reset"] = consume(oaiCodex, exampleKeyNothing, creditNothing).(api.ResetCreditConsumeView)
	ex.Consume["no_credit"] = consume("codex-unlimited", exampleKeyNone, "").(api.ResetCreditConsumeView)
	ex.Errors["consume_unknown"] = consume(oaiCodex, exampleKeyNetwork, creditNetwork).(api.ErrorBody)
	// the refusals of the routes
	// Account, sign-in, model and resume routes share this refusal.
	ex.Errors["experimental_not_acked"] = errBody(notAckedErr())
	ex.Errors["sign_in_required"] = errBody(signInRequiredErr(views[oaiCodex], api.ProviderAuthView{State: api.AuthStateNone}))
	ex.Errors["redeem_request_id_invalid"] = errBody(codedErr(http.StatusBadRequest, "request.bad_param", map[string]any{"name": "redeem_request_id"}, "参数 redeem_request_id 无效"))
	ex.Errors["reset_credits_blocked"] = errBody(subHTTPErr(http.StatusBadGateway, &model.ErrorInfo{Code: "codexusage.blocked", Params: map[string]any{}}))
	ex.Errors["codex_no_registration"] = errBody(subHTTPErr(http.StatusConflict, subInfo(subauth.CodeErrNotSupported, oaiCodex, map[string]any{"type": model.ProviderCodexCompat})))
	ex.Errors["account_usage_unavailable"] = errBody(capabilityErr(api.ProviderView{Name: "ChatGPT"}, "account_usage"))
}

// notAckedAuth is the account of a provider whose experimental type is not
// confirmed here (the real server's notAckedAuthView).
func notAckedAuth(p api.ProviderView) api.ProviderAuthView {
	return api.ProviderAuthView{State: api.AuthStateError,
		Error: subInfo(subauth.CodeErrExperimentalNotAcked, p.ID, map[string]any{"type": p.Type})}
}

// resumeAwaitingSignIn ends the provider_auth wait of the providers of type
// ptype (the notice confirmed again; st.mu held).
func (st *store) resumeAwaitingSignIn(ptype string, now time.Time) {
	for _, p := range st.settings.Providers {
		if w := st.oaiSt().wait[p.ID]; w != nil && p.Type == ptype && w.reason == model.WaitProviderAuth && st.resume(p.ID, now) {
			st.notify(api.ChangedEvent{Kind: "system"})
		}
	}
}
