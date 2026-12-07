// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

// The subscription providers in the mock (oai-step5, .claude/oai-brief-3.md
// W5a): chatgpt_plan, codex_compat and claude_cli providers with their
// account, sign-in, scheduler wait, risk confirmation, usage and model
// catalog, and the routes of internal/api/handlers_subscription.go, by the
// real server's rules and codes. The views use the API's own types and
// helpers (api.CapsView, api.ProviderTypeViews, api.PublicPriceSources,
// resources.PlanUsageOf), so the shapes cannot drift.
//
// Scenarios (?mock=<name>; each is the default data plus subscription
// providers, in a store of its own):
//
//	oai                 every state at once: one chatgpt_plan provider per
//	                    state below, an acknowledged codex_compat provider and
//	                    a claude_cli provider; the summary role on the signed-in
//	                    ChatGPT provider, the chapters role on Codex (effort)
//	oai_none            ChatGPT not signed in
//	oai_waiting         a sign-in waiting for the browser (stays so until the
//	                    authorization link is opened)
//	oai_exchanging      the browser came back: the sign-in is being completed
//	oai_signed_in       signed in, with today's usage (API-equivalent cost)
//	oai_no_plan         signed in, but the plan usage was not allowed
//	oai_warning         signed in with a warning (renewed sign-in not saved),
//	                    a partial equivalent cost and requests without usage
//	oai_expired         the sign-in ended: sign in again
//	oai_undecryptable   the saved sign-in cannot be decrypted here
//	oai_unreadable      the saved sign-in cannot be read now (not signed out)
//	oai_login_failed    the last sign-in failed with "register again"
//	oai_plan_limit      signed in, waiting for the plan's usage limit; a
//	                    summary stage of CSC1002 waits for it
//	oai_auth_wait       the sign-in ended while jobs ran: waiting for
//	                    provider_auth; the same stage waits for it
//	oai_unacked         Codex Compatibility's notice not confirmed, with a
//	                    provider of it from an imported database
//	oai_codex           Codex Compatibility confirmed: one signed-in provider
//	                    per account usage state, reset credits, a cached
//	                    catalog with effort levels, waiting for a plan limit
//	                    with a reset time (oai-step7; oai_codex.go lists the
//	                    states, oai_codex_signin and oai_codex_reack)
//	oai_cli             a claude_cli provider (its account is the other
//	                    session's: a placeholder here)
//
// The sign-in is simulated: POST .../auth/login answers waiting with an
// authorization link to this server's GET /mock-oauth/authorize (opening it
// is "the browser came back"; ?deny=1 declines); without it the sign-in
// moves on by itself after oaiLoginWait (not in oai_waiting). A provider
// whose name contains "fail" is declined in the browser, and its sign-out
// is not confirmed by OpenAI. Changes are SSE "changed" provider_auth (the
// provider's id), provider_usage (oai_codex.go), settings and system, as
// the real server sends them. oai-step7: the Codex-compatible track signs
// in the same way (it has no "register again").

import (
	"fmt"
	"html"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"lectureflow/internal/api"
	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/resources"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
)

// How long the simulated sign-in takes without the link being opened, and
// how long the completion takes (tests set them).
var (
	oaiLoginWait     = newRaceConfig(4 * time.Second)
	oaiLoginExchange = newRaceConfig(1500 * time.Millisecond)
)

// oaiLoginRecent: a finished sign-in stays in the provider view this long
// after it started (api's loginRecentFor).
const oaiLoginRecent = 30 * time.Minute

// pidDeepSeekMock is the default data's DeepSeek provider (an API-key one).
const pidDeepSeekMock = "deepseek"

// oaiDefaultHost is the host of the authorization links the fixtures show.
const oaiDefaultHost = "127.0.0.1:8421"

// oaiLabel is the signed-in account's e-mail in the mock (an obviously fake one).
const oaiLabel = "you@example.com"

// The mock's provider ids.
const (
	oaiChatGPT = "chatgpt"
	oaiCodex   = "codex"
	oaiCLI     = "claude-cli"
)

// oaiCatalog is what "探测模型" of a signed-in chatgpt_plan provider lists
// (the official list documents id and display name only).
var oaiCatalog = []model.CatalogModel{
	{ID: "gpt-6.2-sol", DisplayName: "GPT-6.2 Sol", ServiceTiers: &[]model.ServiceTier{{ID: "priority", Name: "Fast", Description: "2x speed, increased usage"}}},
	{ID: "gpt-6.2-astra", DisplayName: "GPT-6.2 Astra", ServiceTiers: &[]model.ServiceTier{{ID: "priority", Name: "Fast", Description: "1.5x speed, increased usage"}}},
	{ID: "gpt-6.1-terra", DisplayName: "GPT-6.1 Terra", ServiceTiers: &[]model.ServiceTier{{ID: "priority", Name: "Fast", Description: "1.5x speed, increased usage"}}},
}

// codexCatalog is the cached catalog of the Codex provider in oai_codex and
// oai (the Codex list declares effort levels and context windows).
var codexCatalog = []model.CatalogModel{
	{ID: "gpt-6.2-sol", DisplayName: "GPT-6.2 Sol", EffortLevels: []string{"low", "medium", "high", "xhigh"}, DefaultEffort: "medium", ContextWindow: 272000, ServiceTiers: &[]model.ServiceTier{{ID: "priority", Name: "Fast", Description: "2x speed, increased usage"}}},
	{ID: "gpt-6.1-terra", DisplayName: "GPT-6.1 Terra", EffortLevels: []string{"low", "medium", "high"}, DefaultEffort: "low", ContextWindow: 128000, ServiceTiers: &[]model.ServiceTier{{ID: "priority", Name: "Fast", Description: "1.5x speed, increased usage"}}},
}

// ---------- state ----------

// oaiAccount is a sign-in provider's account.
type oaiAccount struct {
	loginBinding string // process-local reference to this particular login
	state        string // api.AuthState*
	label        string
	since        time.Time
	plan         bool   // the official track's plan usage scope
	planType     string // the experimental track's plan type (oai-step7)
	warning      *model.ErrorInfo
	err          *model.ErrorInfo
	stored       bool // a credential is stored (signed in, or one that cannot be read or used here)
}

// oaiLogin is a provider's sign-in.
type oaiLogin struct {
	state   string // api.LoginState*
	started time.Time
	url     string
	err     *model.ErrorInfo
	reset   bool
	forever bool             // waits until the authorization link is opened
	fail    *model.ErrorInfo // the browser declines (a name with "fail")
	gen     int              // the timers of an older sign-in do nothing
}

func (l *oaiLogin) active() bool {
	return l != nil && (l.state == api.LoginStateWaiting || l.state == api.LoginStateExchanging)
}

// oaiWait is a provider's wait in the scheduler.
type oaiWait struct {
	reason, detail string
	until, since   time.Time
}

func (w oaiWait) waitingFor() string {
	switch {
	case w.reason != model.WaitPlanLimit:
		return w.reason
	case w.detail != "":
		return model.WaitPlanLimitPrefix + w.detail
	case !w.until.IsZero():
		return model.WaitPlanLimitUntil(w.until)
	}
	return model.WaitPlanLimit
}

// oaiState is a store's subscription state.
type oaiState struct {
	acc   map[string]*oaiAccount
	login map[string]*oaiLogin
	wait  map[string]*oaiWait
	acks  map[string]settings.ExperimentalAck // by experimental type
	gen   int
	codex map[string]*codexMock // oai-step7: account usage and credits (oai_codex.go)
}

// oaiSt is the store's subscription state (s.mu held).
func (s *store) oaiSt() *oaiState {
	if s.oai == nil {
		s.oai = &oaiState{acc: map[string]*oaiAccount{}, login: map[string]*oaiLogin{}, wait: map[string]*oaiWait{},
			acks: map[string]settings.ExperimentalAck{}}
	}
	return s.oai
}

// account is a provider's account (none when nothing is known).
func (o *oaiState) account(id string) *oaiAccount {
	if a := o.acc[id]; a != nil {
		return a
	}
	return &oaiAccount{state: api.AuthStateNone}
}

// acked reports whether the current notice of an Experimental type is
// confirmed (every other type: true).
func (o *oaiState) acked(ptype string) bool {
	if !model.CapsFor(ptype).Experimental {
		return true
	}
	a, ok := o.acks[ptype]
	return ok && a.TextVersion >= settings.ExperimentalTextVersion
}

// subInfo is a subauth error as Error.Info gives it: exactly the code's
// params; provider = the provider's id (running: the running sign-in's
// provider name, as the API writes it).
func subInfo(code, providerID string, vals map[string]any) *model.ErrorInfo {
	params := map[string]any{}
	for _, p := range subauth.ErrorParams[code] {
		switch p {
		case "provider":
			params[p] = providerID
		default:
			if v, ok := vals[p]; ok {
				params[p] = v
			} else {
				params[p] = ""
			}
		}
	}
	return &model.ErrorInfo{Code: code, Params: params}
}

// ---------- views ----------

// subView fills the subscription fields of a provider view (the real
// server's fillSubscription); the API-key types' views are left as they are.
func (st *store) subView(p api.ProviderView, now time.Time) api.ProviderView {
	caps := model.CapsFor(p.Type)
	p.AllowPaidOverage = nil
	if caps.Auth == model.AuthAPIKey {
		return p
	}
	o := st.oaiSt()
	p.Family = caps.Family
	cv := api.CapsView(caps)
	p.Capabilities = &cv
	a := st.authView(p)
	p.Auth = &a
	p.Login = nil
	if l := st.loginView(p); l != nil && recentLogin(*l, now) {
		p.Login = l
	}
	if caps.DetectsPaidOverage {
		on := st.overageAllowed(p.ID)
		p.AllowPaidOverage = &on
	}
	p.Wait = st.waitView(p.ID)
	p.ManageUsageURL = resources.ManageUsageURL(p.Type)
	if caps.ModelCatalog != model.CatalogServer || len(p.Catalog) == 0 {
		p.Catalog = nil
	}
	p.ExperimentalAcked = nil
	if caps.Experimental {
		acked := o.acked(p.Type)
		p.ExperimentalAcked = &acked
	}
	return p
}

// overageAllowed is the stored allow_paid_overage of a provider.
func (st *store) overageAllowed(id string) bool {
	if i := st.providerIndex(id); i >= 0 {
		if v := st.settings.Providers[i].AllowPaidOverage; v != nil {
			return *v
		}
	}
	return false
}

// recentLogin is the API's rule for ProviderView.login.
func recentLogin(l api.ProviderLoginView, now time.Time) bool {
	switch l.State {
	case api.LoginStateWaiting, api.LoginStateExchanging:
		return true
	case api.LoginStateIdle, "":
		return false
	}
	at, err := time.Parse(time.RFC3339, l.StartedAt)
	return err == nil && now.Sub(at) < oaiLoginRecent
}

// authView is a sign-in provider's account view.
func (st *store) authView(p api.ProviderView) api.ProviderAuthView {
	if !st.oaiSt().acked(p.Type) { // oai-step7: "confirm the risk notice again"
		return notAckedAuth(p)
	}
	switch model.CapsFor(p.Type).Auth {
	case model.AuthOAuthSIWC, model.AuthOAuthCodex:
	default: // cli_login (claudecli.go)
		return st.cliAuthView(p)
	}
	a := st.oaiSt().account(p.ID)
	v := api.ProviderAuthView{State: a.state}
	if a.state == api.AuthStateSignedIn {
		v.AccountLabel = a.label
		if model.TrackOf(p.Type) == model.TrackSIWC {
			plan := a.plan
			v.PlanUsage = &plan
		} else {
			v.Plan = a.planType
		}
		if !a.since.IsZero() {
			v.Since = a.since.UTC().Format(time.RFC3339)
		}
		v.Warning = a.warning
	}
	if a.err != nil {
		v.Error = a.err
		v.ResetSuggested = a.err.Code == subauth.CodeErrConfig
	}
	return v
}

// loginView is a provider's sign-in view (nil: no sign-in kind LectureFlow
// runs; idle when none ran).
func (st *store) loginView(p api.ProviderView) *api.ProviderLoginView {
	if model.TrackOf(p.Type) == "" {
		return nil
	}
	l := st.oaiSt().login[p.ID]
	if l == nil {
		return &api.ProviderLoginView{State: api.LoginStateIdle}
	}
	v := &api.ProviderLoginView{State: l.state, Error: l.err, ResetSuggested: l.reset}
	if l.state == api.LoginStateWaiting {
		v.AuthURL = l.url
	}
	if !l.started.IsZero() {
		v.StartedAt = l.started.UTC().Format(time.RFC3339)
	}
	return v
}

// waitView is a provider's wait (nil: none).
func (st *store) waitView(id string) *api.ProviderWaitView {
	w := st.oaiSt().wait[id]
	if w == nil {
		return nil
	}
	v := &api.ProviderWaitView{WaitingFor: w.waitingFor(), Reason: w.reason, Detail: w.detail, Since: w.since.UTC().Format(time.RFC3339)}
	if !w.until.IsZero() {
		v.Until = w.until.UTC().Format(time.RFC3339)
	}
	return v
}

// accountView is GET /api/providers/{id}/account.
func (st *store) accountView(p api.ProviderView) api.ProviderAccountView {
	v := api.ProviderAccountView{Auth: st.authView(p), PlanUsage: st.codexPlanUsage(p, true), Wait: st.waitView(p.ID)}
	if l := st.loginView(p); l != nil && l.State != api.LoginStateIdle {
		v.Login = l
	}
	return v
}

// experimentalViews is Settings.experimental.
func (st *store) experimentalViews() map[string]api.ExperimentalView {
	o := st.oaiSt()
	out := map[string]api.ExperimentalView{}
	for _, t := range model.ProviderTypes {
		if !model.CapsFor(t).Experimental {
			continue
		}
		v := api.ExperimentalView{Acked: o.acked(t), TextVersion: settings.ExperimentalTextVersion}
		if a, ok := o.acks[t]; ok {
			v.AckedVersion, v.At = a.TextVersion, a.At.UTC().Format(time.RFC3339)
		}
		out[t] = v
	}
	return out
}

// roleEffort sets a role's effort and its model's levels (only on a
// per_model provider; the real server's effortOf).
func (st *store) roleEffort(rv *api.RoleView) {
	rv.EffortLevels = nil
	if rv.ProviderID == nil || rv.Model == nil {
		rv.Effort = ""
		return
	}
	p, ok := st.providerByID(*rv.ProviderID)
	if !ok || model.CapsFor(p.Type).Effort != model.EffortPerModel {
		rv.Effort = ""
		return
	}
	rv.EffortLevels = model.EffortLevels(p.Type, *rv.Model, p.Catalog)
}

// credentialReady is settings.CredentialReady in the mock: an API-key
// provider with a key or a local address; an OAuth provider with a stored
// credential (and its notice confirmed); cli_login never (no checker yet).
func (st *store) credentialReady(p api.ProviderView) bool {
	caps := model.CapsFor(p.Type)
	if caps.Experimental && !st.oaiSt().acked(p.Type) {
		return false
	}
	switch caps.Auth {
	case model.AuthAPIKey:
		return p.KeyHint != "" || settings.IsLocal(p.BaseURL)
	case model.AuthOAuthSIWC, model.AuthOAuthCodex:
		return st.oaiSt().account(p.ID).stored
	}
	return false
}

// signedIn reports whether requests of a sign-in provider would be sent
// (the mock's "测试连接" and "探测模型").
func (st *store) signedIn(p api.ProviderView) bool {
	return model.TrackOf(p.Type) != "" && st.oaiSt().account(p.ID).state == api.AuthStateSignedIn
}

// ---------- the sign-in ----------

// startLogin starts a provider's sign-in (st.mu held).
func (st *store) startLogin(p api.ProviderView, authURL string, now time.Time) *oaiLogin {
	o := st.oaiSt()
	o.gen++
	l := &oaiLogin{state: api.LoginStateWaiting, started: now, url: authURL, gen: o.gen}
	if prev := o.login[p.ID]; prev != nil {
		l.forever = prev.forever
	}
	if simulatedFailure(p.Name) {
		l.fail = subInfo(subauth.CodeErrDenied, p.ID, nil)
	}
	o.login[p.ID] = l
	return l
}

// advanceLogin moves a sign-in one step (st.mu held): waiting → exchanging
// (or failed: declined), exchanging → done (signed in; a wait for
// provider_auth ends, as OnSignedIn → ResumeProvider). It reports whether
// anything changed and whether the provider's wait ended.
func (st *store) advanceLogin(id string, gen int, deny bool, now time.Time) (changed, resumed bool) {
	o := st.oaiSt()
	l := o.login[id]
	if l == nil || l.gen != gen {
		return false, false
	}
	switch l.state {
	case api.LoginStateWaiting:
		if deny || l.fail != nil {
			l.state, l.err = api.LoginStateFailed, l.fail
			if l.err == nil {
				l.err = subInfo(subauth.CodeErrDenied, id, nil)
			}
			return true, false
		}
		l.state = api.LoginStateExchanging
		return true, false
	case api.LoginStateExchanging:
		l.state = api.LoginStateDone
		a := &oaiAccount{state: api.AuthStateSignedIn, label: oaiLabel, since: now, plan: true, stored: true}
		if p, ok := st.providerByID(id); ok && model.TrackOf(p.Type) == model.TrackCodex {
			a.plan, a.planType = false, "plus"
		}
		o.acc[id] = a
		delete(o.codex, id) // oai-step7: a new sign-in may be another account
		return true, st.resume(id, now)
	}
	return false, false
}

// scheduleLogin moves a sign-in on by itself (not one that waits for its
// link): the SSE of each step.
func (st *store) scheduleLogin(id string, gen int, forever bool) {
	steps := []time.Duration{oaiLoginExchange.Load()}
	if !forever {
		steps = []time.Duration{oaiLoginWait.Load(), oaiLoginWait.Load() + oaiLoginExchange.Load()}
	}
	for _, d := range steps {
		time.AfterFunc(d, func() {
			st.mu.Lock()
			defer st.mu.Unlock()
			if changed, resumed := st.advanceLogin(id, gen, false, time.Now()); changed {
				st.notify(api.ChangedEvent{Kind: "provider_auth", ID: id})
				if resumed {
					st.notify(api.ChangedEvent{Kind: "system"})
				}
			}
		})
	}
}

// resume ends a provider's wait and lets its waiting stages go on (st.mu
// held); it reports whether there was a wait.
func (st *store) resume(id string, now time.Time) bool {
	o := st.oaiSt()
	if o.wait[id] == nil {
		return false
	}
	delete(o.wait, id)
	for i := range st.lectures {
		l := &st.lectures[i]
		touched := false
		for j := range l.Stages {
			sv := &l.Stages[j]
			if sv.Status != model.StatusQueued || sv.WaitingFor == nil || sv.Model == nil || sv.Model.ProviderID != id {
				continue
			}
			if w := *sv.WaitingFor; w == model.WaitProviderAuth || w == model.WaitPlanLimit || strings.HasPrefix(w, model.WaitPlanLimitPrefix) {
				slot := model.WaitAPISlot
				sv.WaitingFor = &slot
				touched = true
			}
		}
		if touched {
			st.changed(l)
		}
	}
	return true
}

// dropSub forgets a deleted provider's sign-in state (st.mu held).
func (st *store) dropSub(id string) {
	o := st.oaiSt()
	o.gen++
	delete(o.acc, id)
	delete(o.login, id)
	delete(o.wait, id)
	delete(o.codex, id)
}

// oaiAuthURL is the authorization link of a simulated sign-in.
func oaiAuthURL(host, sc, id string) string {
	q := url.Values{"mock": {sc}, "provider": {id}}
	return "http://" + host + "/mock-oauth/authorize?" + q.Encode()
}

// ---------- routes ----------

func init() {
	mockV3Routes = append(mockV3Routes, func(m *mock, mux *http.ServeMux) {
		a := m.api
		mux.HandleFunc("POST /api/providers/{id}/auth/login", a(m.oaiStartLogin))
		mux.HandleFunc("GET /api/providers/{id}/auth/login", a(m.oaiGetLogin))
		mux.HandleFunc("DELETE /api/providers/{id}/auth/login", a(m.oaiCancelLogin))
		mux.HandleFunc("DELETE /api/providers/{id}/auth", a(m.oaiLogout))
		mux.HandleFunc("POST /api/providers/{id}/auth/reset-registration", a(m.oaiResetRegistration))
		mux.HandleFunc("GET /api/providers/{id}/account", a(m.oaiAccount))
		mux.HandleFunc("POST /api/providers/{id}/resume", a(m.oaiResume))
		mux.HandleFunc("GET /api/provider-types", a(func(w http.ResponseWriter, r *http.Request, _ *store) {
			writeJSON(w, http.StatusOK, api.ProviderTypeViews())
		}))
		mux.HandleFunc("POST /api/experimental/{type}/ack", a(m.oaiAck))
		mux.HandleFunc("DELETE /api/experimental/{type}/ack", a(m.oaiRevoke))
		mux.HandleFunc("GET /api/providers/{id}/reset-credits", a(m.codexListCredits)) // oai-step7 (oai_codex.go)
		mux.HandleFunc("POST /api/providers/{id}/reset-credits", a(m.oaiResetCredits))
		mux.HandleFunc("POST /api/providers/{id}/reset-credits/consume", a(m.codexConsume)) // oai-step7 (oai_codex.go)
		mux.HandleFunc("GET /mock-oauth/authorize", a(m.oaiAuthorizePage))
	})
}

// capabilityErr is the API's 409 provider.capability_unavailable.
func capabilityErr(p api.ProviderView, capability string) error {
	return codedErr(http.StatusConflict, "provider.capability_unavailable", map[string]any{"provider": p.Name, "capability": capability},
		fmt.Sprintf("提供商「%s」不支持这项操作（%s）", p.Name, capability))
}

// subHTTPErr is a sign-in manager's refusal as the API answers it.
func subHTTPErr(status int, info *model.ErrorInfo) error {
	return &httpError{status: status, msg: info.Code, body: api.ErrorBody{Error: *info}}
}

// providerOrErr is the provider of the route (st.mu held).
func (st *store) providerOrErr(id string) (api.ProviderView, error) {
	p, ok := st.providerByID(id)
	if !ok {
		return p, codedErr(http.StatusNotFound, "provider.not_found", nil, mockProviderNotFound)
	}
	return p, nil
}

// loginProvider is the provider of a login route (st.mu held): 409 for a
// type without a sign-in LectureFlow runs; with gate (starting a sign-in,
// its status, "register again"), 409 settings.experimental_not_acked for an
// experimental type not confirmed here (oai-step7: cancelling and signing
// out stay possible).
func (st *store) loginProvider(id string, gate bool) (api.ProviderView, error) {
	p, err := st.providerOrErr(id)
	if err != nil {
		return p, err
	}
	switch model.CapsFor(p.Type).Auth {
	case model.AuthOAuthSIWC, model.AuthOAuthCodex:
		if gate && !st.oaiSt().acked(p.Type) {
			return p, notAckedErr()
		}
		return p, nil
	}
	return p, capabilityErr(p, "auth")
}

func (m *mock) oaiStartLogin(w http.ResponseWriter, r *http.Request, s *store) {
	var in api.LoginRequest
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, err)
		return
	}
	var gen int
	var forever bool
	m.withSettings(w, r, s, func(st *store) (int, any, error) {
		p, err := st.loginProvider(r.PathValue("id"), true)
		if err != nil {
			return 0, nil, err
		}
		o := st.oaiSt()
		if a := o.account(p.ID); a.err != nil && a.err.Code == subauth.CodeErrDataKeyUnavailable {
			return 0, nil, subHTTPErr(http.StatusConflict, subInfo(subauth.CodeErrDataKeyUnavailable, p.ID, nil))
		}
		for id, l := range o.login {
			if l.active() {
				running, _ := st.providerByID(id)
				return 0, nil, subHTTPErr(http.StatusConflict, subInfo(subauth.CodeErrLoginRunning, p.ID, map[string]any{"running": running.Name}))
			}
		}
		l := st.startLogin(p, oaiAuthURL(r.Host, scenario(r), p.ID), time.Now())
		gen, forever = l.gen, l.forever
		st.notify(api.ChangedEvent{Kind: "provider_auth", ID: p.ID})
		return http.StatusAccepted, st.loginView(p), nil
	})
	if gen > 0 && !forever {
		st, err := m.settingsStore(r, s)
		if err == nil {
			st.scheduleLogin(r.PathValue("id"), gen, false)
		}
	}
}

func (m *mock) oaiGetLogin(w http.ResponseWriter, r *http.Request, s *store) {
	m.withSettings(w, r, s, func(st *store) (int, any, error) {
		p, err := st.loginProvider(r.PathValue("id"), true)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, st.loginView(p), nil
	})
}

func (m *mock) oaiCancelLogin(w http.ResponseWriter, r *http.Request, s *store) {
	m.withSettings(w, r, s, func(st *store) (int, any, error) {
		p, err := st.loginProvider(r.PathValue("id"), false)
		if err != nil {
			return 0, nil, err
		}
		if l := st.oaiSt().login[p.ID]; l.active() {
			l.state, l.gen = api.LoginStateCancelled, -1
			st.notify(api.ChangedEvent{Kind: "provider_auth", ID: p.ID})
		}
		return http.StatusOK, st.loginView(p), nil
	})
}

func (m *mock) oaiLogout(w http.ResponseWriter, r *http.Request, s *store) {
	binding, err := logoutBinding(w, r)
	if err != nil {
		writeErr(w, err)
		return
	}
	m.withSettings(w, r, s, func(st *store) (int, any, error) {
		p, err := st.loginProvider(r.PathValue("id"), false)
		if err != nil {
			return 0, nil, err
		}
		o := st.oaiSt()
		a := o.account(p.ID)
		// Same lock as advanceLogin: check the current account before
		// cancelling a login, touching its usage or publishing an event.
		if binding != nil && (a.state != api.AuthStateSignedIn || a.loginBinding == "" || *binding != a.loginBinding) {
			return 0, nil, codedErr(http.StatusPreconditionFailed, "subauth.login_changed", nil, "")
		}
		if a.err != nil && a.err.Code == subauth.CodeErrDataKeyUnavailable {
			return 0, nil, subHTTPErr(http.StatusConflict, subInfo(subauth.CodeErrDataKeyUnavailable, p.ID, nil))
		}
		if l := o.login[p.ID]; l.active() {
			l.state, l.gen = api.LoginStateCancelled, -1
		}
		out := st.logoutResult(p)
		o.acc[p.ID] = &oaiAccount{state: api.AuthStateNone}
		st.notify(api.ChangedEvent{Kind: "provider_auth", ID: p.ID})
		if o.codex[p.ID] != nil { // oai-step7: the account's usage goes
			delete(o.codex, p.ID)
			st.notify(api.ChangedEvent{Kind: "provider_usage", ID: p.ID})
		}
		return http.StatusOK, out, nil
	})
}

// logoutResult is the sign-out of a provider's stored credential (st.mu
// held): revoked when signed in (not for a name with "fail": OpenAI does
// not confirm), cleared without a revocation when it cannot be read or used
// here, nothing without one.
func (st *store) logoutResult(p api.ProviderView) api.ProviderLogoutResult {
	a := st.oaiSt().account(p.ID)
	out := api.ProviderLogoutResult{HadCredential: a.stored}
	switch {
	case !a.stored:
	case a.state != api.AuthStateSignedIn:
		out.RevokeError = a.err
	case simulatedFailure(p.Name):
		out.RevokeError = subInfo(subauth.CodeErrTemporary, p.ID, map[string]any{"reason": "network"})
	default:
		out.Revoked = true
	}
	return out
}

// signOutBeforeDelete is the real server's: nil for a type whose sign-in
// LectureFlow does not keep; a stored credential that cannot be read in
// this run is had_credential with the refusal (st.mu held). Both OAuth
// tracks (oai-step7).
func (st *store) signOutBeforeDelete(p api.ProviderView) *api.ProviderLogoutResult {
	if model.TrackOf(p.Type) == "" {
		return nil
	}
	a := st.oaiSt().account(p.ID)
	if !a.stored {
		return &api.ProviderLogoutResult{HadCredential: a.stored}
	}
	if a.err != nil && a.err.Code == subauth.CodeErrDataKeyUnavailable {
		return &api.ProviderLogoutResult{HadCredential: true, RevokeError: a.err}
	}
	out := st.logoutResult(p)
	return &out
}

func (m *mock) oaiResetRegistration(w http.ResponseWriter, r *http.Request, s *store) {
	m.withSettings(w, r, s, func(st *store) (int, any, error) {
		p, err := st.loginProvider(r.PathValue("id"), true)
		if err != nil {
			return 0, nil, err
		}
		if model.TrackOf(p.Type) == model.TrackCodex { // no registration on this track
			return 0, nil, subHTTPErr(http.StatusConflict, subInfo(subauth.CodeErrNotSupported, p.ID, map[string]any{"type": p.Type}))
		}
		return http.StatusNoContent, nil, nil
	})
}

func (m *mock) oaiAccount(w http.ResponseWriter, r *http.Request, s *store) {
	m.withSettings(w, r, s, func(st *store) (int, any, error) {
		p, err := st.providerOrErr(r.PathValue("id"))
		if err != nil {
			return 0, nil, err
		}
		if model.CapsFor(p.Type).Auth == model.AuthAPIKey {
			return 0, nil, capabilityErr(p, "account")
		}
		if !st.oaiSt().acked(p.Type) { // oai-step7
			return 0, nil, notAckedErr()
		}
		st.readCodexUsage(p, time.Now(), false)
		return http.StatusOK, st.accountView(p), nil
	})
}

func (m *mock) oaiResume(w http.ResponseWriter, r *http.Request, s *store) {
	m.withSettings(w, r, s, func(st *store) (int, any, error) {
		p, err := st.providerOrErr(r.PathValue("id"))
		if err != nil {
			return 0, nil, err
		}
		if model.CapsFor(p.Type).Auth == model.AuthAPIKey {
			return 0, nil, capabilityErr(p, "resume")
		}
		if !st.oaiSt().acked(p.Type) {
			return 0, nil, notAckedErr()
		}
		if st.resume(p.ID, time.Now()) {
			st.notify(api.ChangedEvent{Kind: "system"})
		}
		return http.StatusNoContent, nil, nil
	})
}

// experimentalTypeOf is the {type} of the experimental routes and its
// refusals (the settings service's codes).
func experimentalTypeOf(r *http.Request) (string, error) {
	t := strings.ReplaceAll(strings.TrimSpace(r.PathValue("type")), "-", "_")
	if !model.ValidProviderType(t) {
		return t, codedErr(http.StatusBadRequest, settings.CodeProviderTypeInvalid, nil, "提供商类型只能是 OpenAI 兼容（openai）或 Anthropic（anthropic）")
	}
	if !model.CapsFor(t).Experimental {
		return t, codedErr(http.StatusBadRequest, settings.CodeExperimentalTypeInvalid, nil, "这种提供商类型不是实验性接入，不需要确认风险告知")
	}
	return t, nil
}

func (m *mock) oaiAck(w http.ResponseWriter, r *http.Request, s *store) {
	var in api.ExperimentalAckRequest
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, err)
		return
	}
	m.withSettings(w, r, s, func(st *store) (int, any, error) {
		t, err := experimentalTypeOf(r)
		if err != nil {
			return 0, nil, err
		}
		if in.TextVersion != settings.ExperimentalTextVersion {
			return 0, nil, codedErr(http.StatusBadRequest, settings.CodeAckVersionInvalid, map[string]any{"version": settings.ExperimentalTextVersion},
				fmt.Sprintf("风险告知的文案已更新到第 %d 版，请刷新页面，重新阅读后再确认", settings.ExperimentalTextVersion))
		}
		st.oaiSt().acks[t] = settings.ExperimentalAck{At: time.Now().UTC().Truncate(time.Second), TextVersion: in.TextVersion}
		st.resumeAwaitingSignIn(t, time.Now()) // oai-step7: provider_auth waits end
		st.settingsChanged()
		return http.StatusNoContent, nil, nil
	})
}

func (m *mock) oaiRevoke(w http.ResponseWriter, r *http.Request, s *store) {
	m.withSettings(w, r, s, func(st *store) (int, any, error) {
		t, err := experimentalTypeOf(r)
		if err != nil {
			return 0, nil, err
		}
		used := map[string]bool{}
		for _, p := range st.settings.Providers {
			if p.Type != t {
				continue
			}
			for _, role := range st.providerView(p).UsedByRoles {
				used[role] = true
			}
		}
		if len(used) > 0 {
			var roles, labels []string
			for _, role := range model.Roles {
				if used[role] {
					roles = append(roles, role)
					labels = append(labels, "「"+settings.RoleLabel(role)+"」")
				}
			}
			return 0, nil, codedErr(http.StatusConflict, settings.CodeProviderInUse, map[string]any{"roles": roles},
				fmt.Sprintf("提供商正被%s使用，请先在角色分配中改用其他提供商", strings.Join(labels, "、")))
		}
		var out api.ExperimentalRevokeResult
		keep := st.settings.Providers[:0:0]
		for _, p := range st.settings.Providers {
			if p.Type == t {
				if res := st.signOutBeforeDelete(p); res != nil { // signed out, then deleted
					out.SignOuts = append(out.SignOuts, api.ProviderSignOut{Provider: p.Name, ProviderLogoutResult: *res})
				}
				st.dropSub(p.ID)
				st.notify(api.ChangedEvent{Kind: "provider_auth", ID: p.ID})
				continue
			}
			keep = append(keep, p)
		}
		st.settings.Providers = keep
		delete(st.oaiSt().acks, t)
		st.settingsChanged()
		return http.StatusOK, out, nil
	})
}

// oaiResetCredits is POST /api/providers/{id}/reset-credits: 409 for a type
// without reset credits, else 405 (the list is GET; using one is
// .../consume, oai_codex.go).
func (m *mock) oaiResetCredits(w http.ResponseWriter, r *http.Request, s *store) {
	m.withSettings(w, r, s, func(st *store) (int, any, error) {
		p, err := st.providerOrErr(r.PathValue("id"))
		if err != nil {
			return 0, nil, err
		}
		if model.CapsFor(p.Type).ResetCredits {
			return 0, nil, codedErr(http.StatusMethodNotAllowed, "request.method_not_allowed", nil, "只支持 GET")
		}
		return 0, nil, capabilityErr(p, "reset_credits")
	})
}

// oaiAuthorizePage is "the browser": opening the authorization link moves
// the sign-in on (?deny=1 declines) and shows the page the real loopback
// callback shows (in English: the mock has no interface language here).
func (m *mock) oaiAuthorizePage(w http.ResponseWriter, r *http.Request, s *store) {
	st, err := m.settingsStore(r, s)
	if err != nil {
		writeErr(w, err)
		return
	}
	id := r.URL.Query().Get("provider")
	deny := r.URL.Query().Get("deny") != ""
	st.mu.Lock()
	ok := false
	gen := 0
	if l := st.oaiSt().login[id]; l != nil && l.state == api.LoginStateWaiting {
		gen = l.gen
		changed, _ := st.advanceLogin(id, gen, deny, time.Now())
		ok = changed && st.oaiSt().login[id].state == api.LoginStateExchanging
		if changed {
			st.notify(api.ChangedEvent{Kind: "provider_auth", ID: id})
		}
	}
	st.mu.Unlock()
	if ok {
		st.scheduleLogin(id, gen, true) // the completion after the callback
	}
	title, body := "Sign-in not completed", "Go back to LectureFlow to see what happened. You can close this tab."
	if ok {
		title, body = "Sign-in received", "Go back to LectureFlow to see the result. You can close this tab."
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprintf(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>%s</title></head><body><main><h1>%s</h1><p>%s</p><p><small>LectureFlow mock (no request leaves this computer)</small></p></main></body></html>`,
		html.EscapeString(title), html.EscapeString(title), html.EscapeString(body))
}

// ---------- the provider dialog and the roles (settings.go calls these) ----------

// unsupportedField is the first field a sign-in provider must leave empty
// and has set (settings.unsupportedProviderField), "" when none.
func unsupportedField(p api.ProviderView) string {
	switch {
	case p.BaseURL != "":
		return "base_url"
	case p.KeyHint != "":
		return "api_key"
	case p.BalanceAPI != model.BalanceNone:
		return "balance_api"
	case p.PriceInput != nil:
		return "price_input"
	case p.PriceCacheHit != nil:
		return "price_cache_hit"
	case p.PriceOutput != nil:
		return "price_output"
	case p.Currency != nil:
		return "currency"
	case len(p.Tariff) > 0 && strings.TrimSpace(string(p.Tariff)) != "null":
		return "tariff"
	}
	return ""
}

// unsupportedFieldErr refuses a field a sign-in type does not take
// (settings.validateProvider checks it right after the type, before the
// concurrency and the prices; validateProviderView calls it there).
func unsupportedFieldErr(p api.ProviderView) error {
	if f := unsupportedField(p); f != "" {
		return codedErr(http.StatusBadRequest, settings.CodeProviderFieldUnsupported, map[string]any{"field": f},
			fmt.Sprintf("这种类型的提供商不使用 %s，请留空", f))
	}
	return nil
}

// overageErr mirrors the paid-overage check in settings.validateProvider.
func overageErr(p api.ProviderView) error {
	caps := model.CapsFor(p.Type)
	if p.AllowPaidOverage != nil && *p.AllowPaidOverage && !caps.DetectsPaidOverage {
		return codedErr(http.StatusBadRequest, settings.CodeProviderFieldUnsupported, map[string]any{"field": "allow_paid_overage"},
			fmt.Sprintf("这种类型的提供商不使用 %s，请留空", "allow_paid_overage"))
	}
	return nil
}

// checkProviderType refuses a type change to another sign-in kind and an
// Experimental type whose notice is not confirmed (st.mu held).
func (st *store) checkProviderType(old string, next *string) error {
	if next == nil {
		return nil
	}
	t := strings.TrimSpace(*next)
	if !model.ValidProviderType(t) {
		return nil // validateProviderView refuses it
	}
	if old != "" && t != old && model.CapsFor(t).Auth != model.CapsFor(old).Auth {
		return codedErr(http.StatusBadRequest, settings.CodeProviderTypeLocked, nil, "已有的提供商不能改成接入方式不同的类型（API key、登录或命令行），请新建一个提供商")
	}
	if !st.oaiSt().acked(t) {
		return experimentalNotAcked()
	}
	return nil
}

func experimentalNotAcked() error {
	return codedErr(http.StatusBadRequest, settings.CodeExperimentalNotAcked, nil, "使用这种实验性接入之前，请先阅读并确认风险告知")
}

// checkRoleSub applies a provider's capabilities to a role's params (the
// settings service's checkRoleCaps; st.mu held): a param the type does not
// send is refused, effort only for per_model and one of the model's levels.
// It returns the trimmed effort.
func (st *store) checkRoleSub(p api.ProviderView, modelName string, params model.RoleParams) (string, error) {
	caps := model.CapsFor(p.Type)
	if params.FastResponse && !model.SupportsFastResponse(p.Type, modelName, p.Catalog) {
		return "", codedErr(http.StatusBadRequest, settings.CodeFastResponseUnsupported, map[string]any{"model": modelName}, fmt.Sprintf("模型「%s」未声明快速回应，请更新模型列表或关闭开关", modelName))
	}
	if !st.oaiSt().acked(p.Type) {
		return "", experimentalNotAcked()
	}
	for _, f := range []struct {
		set, sent bool
		name      string
	}{
		{params.Temperature != nil, caps.Temperature, "temperature"},
		{params.MaxTokens != nil, caps.MaxOutputTokens, "max_tokens"},
		{params.Batch != nil, caps.Batch, "batch"},
	} {
		if f.set && !f.sent {
			return "", codedErr(http.StatusBadRequest, settings.CodeRoleParamUnsupported, map[string]any{"provider": p.Name, "field": f.name},
				fmt.Sprintf("提供商「%s」不使用 %s 设置，请留空", p.Name, f.name))
		}
	}
	effort := strings.TrimSpace(params.Effort)
	if effort == "" {
		return "", nil
	}
	if caps.Effort != model.EffortPerModel {
		return "", codedErr(http.StatusBadRequest, settings.CodeEffortUnsupported, map[string]any{"provider": p.Name},
			fmt.Sprintf("提供商「%s」不能单独选择推理努力程度，请使用模型默认", p.Name))
	}
	if !model.ValidEffort(p.Type, modelName, p.Catalog, effort) {
		return "", codedErr(http.StatusBadRequest, settings.CodeEffortInvalid, map[string]any{"value": effort, "model": modelName},
			fmt.Sprintf("推理努力程度「%s」不适用于模型「%s」，请从列表中选择", effort, modelName))
	}
	return effort, nil
}

// labelParams are the params a model label shows: no temperature for a
// provider that does not send one (the real server's snapshotLabel).
func labelParams(p api.ProviderView, params model.RoleParams) model.RoleParams {
	if p.Type != "" && !model.CapsFor(p.Type).Temperature {
		params.Temperature = nil
	}
	return params
}

// subTest is "测试连接" of a sign-in provider (ok false: answered).
func (st *store) subTest(p api.ProviderView, modelName string) (api.ProviderTest, bool) {
	switch {
	case model.CapsFor(p.Type).Auth == model.AuthAPIKey:
		return api.ProviderTest{}, false
	case model.CapsFor(p.Type).Auth == model.AuthCLILogin:
		// TestConnection for this wire is just a CLI preflight. Read only
		// the simulated CLI state, never run a process or an inference.
		if auth := st.cliAuthView(p); auth.Error != nil {
			info := *auth.Error
			info.Detail = "提供商「" + p.Name + "」的 Claude Code CLI 尚未就绪"
			return api.ProviderTest{Model: modelName, Error: info.Detail, ErrorInfo: &info}, true
		}
	case model.TrackOf(p.Type) == "":
		info := &model.ErrorInfo{Code: llm.CodeWireUnavailable, Params: map[string]any{"provider": p.Name}}
		return api.ProviderTest{Error: "提供商「" + p.Name + "」的接入方式在这个版本里还不能使用", Model: modelName, ErrorInfo: info}, true
	case !st.signedIn(p):
		info := &model.ErrorInfo{Code: llm.CodeSubSignInNeeded, Params: map[string]any{"provider": p.Name}}
		return api.ProviderTest{Error: "提供商「" + p.Name + "」需要重新登录 ChatGPT", Model: modelName, ErrorInfo: info}, true
	}
	return api.ProviderTest{OK: true, LatencyMS: int64(400 + hashOf(p.ID)%400), Model: modelName}, true
}

// subProbe is "探测模型" of a subscription provider's static or server catalog.
func (st *store) subProbe(p *api.ProviderView, now string) (api.ProviderModels, bool) {
	caps := model.CapsFor(p.Type)
	if caps.Auth == model.AuthCLILogin && caps.ModelCatalog == model.CatalogStatic {
		return api.ProviderModels{ProbedAt: now, Models: []string{"fable", "opus", "sonnet", "haiku"}}, true
	}
	if caps.ModelCatalog != model.CatalogServer {
		return api.ProviderModels{}, false
	}
	out := api.ProviderModels{ProbedAt: now}
	catalog := oaiCatalog
	if model.TrackOf(p.Type) == model.TrackCodex {
		catalog = codexCatalog
	}
	switch {
	case model.TrackOf(p.Type) == "":
		out.Error = "探测模型失败：提供商「" + p.Name + "」的接入方式在这个版本里还不能使用"
		out.ErrorInfo = &model.ErrorInfo{Code: llm.CodeWireUnavailable, Params: map[string]any{"provider": p.Name}, Detail: out.Error}
	case !st.signedIn(*p):
		out.Error = "探测模型失败：提供商「" + p.Name + "」需要重新登录 ChatGPT"
		out.ErrorInfo = &model.ErrorInfo{Code: llm.CodeSubSignInNeeded, Params: map[string]any{"provider": p.Name}, Detail: out.Error}
	default:
		p.Catalog = append([]model.CatalogModel(nil), catalog...)
		ids := make([]string, 0, len(catalog))
		for _, c := range catalog {
			ids = append(ids, c.ID)
		}
		sort.Strings(ids)
		out.Models = ids
	}
	if out.Error != "" {
		out.Models = append([]string{}, p.Models...)
	}
	return out, true
}

// ---------- scenarios ----------

// oaiWorlds are the scenarios' stores, by (mock, scenario).
var oaiWorlds sync.Map

type oaiKey struct {
	m  *mock
	sc string
}

// oaiStore is the store of an oai scenario (ok false: not one).
func (m *mock) oaiStore(r *http.Request) (*store, bool) {
	sc := scenario(r)
	setup, ok := oaiScenarios[sc]
	if !ok {
		return nil, false
	}
	v, _ := oaiWorlds.LoadOrStore(oaiKey{m, sc}, &lazyStore{})
	return v.(*lazyStore).get(m, func(s *store) { setup(s, time.Now(), sc) }), true
}

// oaiStates are the states of a chatgpt_plan provider the scenarios show,
// in the order of the oai scenario's providers.
var oaiStates = []string{"none", "waiting", "exchanging", "signed_in", "no_plan", "warning", "expired", "undecryptable", "unreadable",
	"login_failed", "plan_limit", "auth_wait"}

// oaiStateNames are the provider names of the oai scenario.
var oaiStateNames = map[string]string{
	"none": "未登录", "waiting": "登录等待中", "exchanging": "正在完成登录", "signed_in": "已登录", "no_plan": "缺套餐权限",
	"warning": "带警告", "expired": "需要重新登录", "undecryptable": "无法解密", "unreadable": "暂时读不出",
	"login_failed": "登录失败", "plan_limit": "用量上限", "auth_wait": "等待登录",
}

// oaiScenarios are the scenarios by name.
var oaiScenarios = func() map[string]func(*store, time.Time, string) {
	out := map[string]func(*store, time.Time, string){
		"oai": setupOAIAll,
		"oai_unacked": func(s *store, now time.Time, sc string) {
			p := newSubProvider(oaiCodex, "Codex", model.ProviderCodexCompat, now)
			s.settings.Providers = append(s.settings.Providers, p) // came with an imported database
		},
		"oai_codex":        setupCodexAll,    // oai-step7 (oai_codex.go)
		"oai_codex_signin": setupCodexSignIn, // oai-step7
		"oai_codex_reack":  setupCodexReack,  // oai-step7
		"oai_cli": func(s *store, now time.Time, sc string) {
			s.settings.Providers = append(s.settings.Providers, newSubProvider(oaiCLI, "Claude CLI", model.ProviderClaudeCLI, now))
		},
	}
	for _, state := range oaiStates {
		state := state
		out["oai_"+state] = func(s *store, now time.Time, sc string) {
			setupChatGPT(s, oaiChatGPT, "ChatGPT", state, now, sc, true)
		}
	}
	return out
}()

// newSubProvider is a provider of a sign-in type as the settings service
// creates it (no address, key or prices; the type's default concurrency).
func newSubProvider(id, name, ptype string, created time.Time) api.ProviderView {
	return api.ProviderView{ID: id, Name: name, Type: ptype, BalanceAPI: model.BalanceNone,
		MaxConcurrency: mockDefaultConcurrency(ptype), RPM: settings.DefaultRPM,
		CreatedAt: created.Add(-2 * time.Hour).UTC().Format(time.RFC3339), UsedByRoles: []string{}, Models: []string{}}
}

// setupChatGPT adds a chatgpt_plan provider in state (and, with
// lectureWait, lets a summary stage wait for it in plan_limit and
// auth_wait).
func setupChatGPT(s *store, id, name, state string, now time.Time, sc string, lectureWait bool) {
	p := newSubProvider(id, name, model.ProviderChatGPTPlan, now)
	o := s.oaiSt()
	since := now.Add(-26 * time.Hour).UTC().Truncate(time.Second)
	signedIn := &oaiAccount{state: api.AuthStateSignedIn, label: oaiLabel, since: since, plan: true, stored: true}
	usage := false
	switch state {
	case "none":
	case "waiting", "exchanging":
		l := &oaiLogin{state: api.LoginStateWaiting, started: now.Add(-40 * time.Second).UTC().Truncate(time.Second),
			url: oaiAuthURL(oaiDefaultHost, sc, id), forever: true, gen: 0}
		if state == "exchanging" {
			l.state, l.gen = api.LoginStateExchanging, -1 // stays so (no timer)
		}
		o.login[id] = l
	case "signed_in":
		o.acc[id], usage = signedIn, true
		p.Catalog, p.Models = append([]model.CatalogModel(nil), oaiCatalog...), []string{"gpt-6.1-terra", "gpt-6.2-astra", "gpt-6.2-sol"}
		at := since.Add(time.Hour).Format(time.RFC3339)
		p.ModelsProbedAt = &at
	case "no_plan":
		a := *signedIn
		a.plan = false
		o.acc[id] = &a
	case "warning":
		a := *signedIn
		a.warning = subInfo(subauth.CodeErrRotatedUnsaved, id, nil)
		o.acc[id], usage = &a, true
	case "expired":
		o.acc[id] = &oaiAccount{state: api.AuthStateExpired, err: subInfo(subauth.CodeErrReauth, id, map[string]any{"reason": "invalid_grant"})}
	case "undecryptable":
		o.acc[id] = &oaiAccount{state: api.AuthStateExpired, err: subInfo(subauth.CodeErrUndecryptable, id, nil), stored: true}
	case "unreadable":
		o.acc[id] = &oaiAccount{state: api.AuthStateError, err: subInfo(subauth.CodeErrDataKeyUnavailable, id, nil), stored: true}
	case "login_failed":
		o.login[id] = &oaiLogin{state: api.LoginStateFailed, started: now.Add(-3 * time.Minute).UTC().Truncate(time.Second),
			err: subInfo(subauth.CodeErrConfig, id, map[string]any{"reason": "invalid_client"}), reset: true, gen: -1}
	case "plan_limit":
		o.acc[id], usage = signedIn, true
		o.wait[id] = &oaiWait{reason: model.WaitPlanLimit, since: now.Add(-12 * time.Minute).UTC().Truncate(time.Second)}
	case "auth_wait":
		o.acc[id] = &oaiAccount{state: api.AuthStateExpired, err: subInfo(subauth.CodeErrReauth, id, map[string]any{"reason": "invalid_grant"})}
		o.wait[id] = &oaiWait{reason: model.WaitProviderAuth, since: now.Add(-7 * time.Minute).UTC().Truncate(time.Second)}
	}
	s.settings.Providers = append(s.settings.Providers, p)
	if usage {
		addSubUsage(s, p, state == "warning")
	}
	if lectureWait && (state == "plan_limit" || state == "auth_wait") {
		waitStage(s, p, o.wait[id].waitingFor())
	}
}

// setupCodex adds an acknowledged codex_compat provider, signed in, with
// its account usage and reset credits (oai-step7, state "codex" of
// oai_codex.go) and a cached catalog (and, with wait, a plan limit with a
// reset time).
func setupCodex(s *store, now time.Time, wait bool) {
	o := s.oaiSt()
	o.acks[model.ProviderCodexCompat] = settings.ExperimentalAck{At: now.Add(-48 * time.Hour).UTC().Truncate(time.Second), TextVersion: settings.ExperimentalTextVersion}
	p := newSubProvider(oaiCodex, "Codex", model.ProviderCodexCompat, now)
	p.Catalog = append([]model.CatalogModel(nil), codexCatalog...)
	p.Models = []string{"gpt-6.1-terra", "gpt-6.2-sol"}
	at := now.Add(-47 * time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339)
	p.ModelsProbedAt = &at
	s.settings.Providers = append(s.settings.Providers, p)
	setupCodexState(s, p.ID, "codex", now)
	if wait {
		o.wait[p.ID] = &oaiWait{reason: model.WaitPlanLimit, until: now.Add(3*time.Hour + 20*time.Minute).UTC().Truncate(time.Minute),
			since: now.Add(-25 * time.Minute).UTC().Truncate(time.Second)}
	}
}

// setupOAIAll is the oai scenario: every state at once.
func setupOAIAll(s *store, now time.Time, sc string) {
	for _, state := range oaiStates {
		setupChatGPT(s, "chatgpt-"+strings.ReplaceAll(state, "_", "-"), "ChatGPT · "+oaiStateNames[state], state, now, sc, state == "plan_limit")
	}
	setupCodex(s, now, false)
	s.settings.Providers = append(s.settings.Providers, newSubProvider(oaiCLI, "Claude CLI", model.ProviderClaudeCLI, now))
	signedIn := "chatgpt-signed-in"
	for i := range s.settings.Roles {
		rv := &s.settings.Roles[i]
		switch rv.Role {
		case model.RoleSummary:
			mdl := "gpt-6.2-sol"
			rv.ProviderID, rv.Model, rv.Thinking, rv.MaxTokens, rv.Default = &signedIn, &mdl, model.ThinkingOff, nil, false
		case model.RoleChapters:
			id, mdl := oaiCodex, "gpt-6.2-sol"
			rv.ProviderID, rv.Model, rv.Thinking, rv.MaxTokens, rv.Default, rv.Effort = &id, &mdl, model.ThinkingOff, nil, false, "high"
		}
	}
}

// addSubUsage adds today's usage of a subscription provider to the
// dashboard and the resource bar (partial: some requests had no
// equivalent cost and two had no usage).
func addSubUsage(s *store, p api.ProviderView, partial bool) {
	cost, missing := 0.8412, int64(0)
	prompt, hit, out, reqs := int64(182400), int64(61200), int64(24800), int64(48)
	if partial {
		cost, missing = 0.2133, 2
		prompt, hit, out, reqs = 51000, 9000, 7200, 14
	}
	rate := float64(hit) / float64(prompt)
	pu := resources.PlanUsageOf(model.Provider{Type: p.Type})
	c, part, miss := cost, partial, missing
	s.usage = append(s.usage, api.ProviderUsage{ProviderID: p.ID, Name: p.Name, Requests: reqs, PromptTokens: prompt, CacheHit: hit,
		Completion: out, CacheHitRate: &rate, EquivCostToday: &c, EquivCurrency: "USD", EquivPartial: &part, UsageMissingRequests: &miss,
		PlanUsage: pu})
	today := resources.Tokens{Requests: reqs, PromptTokens: prompt, CacheHitTokens: hit, CompletionTokens: out}
	total := resources.Tokens{Requests: reqs * 6, PromptTokens: prompt * 6, CacheHitTokens: hit * 6, CompletionTokens: out * 6}
	totalRate := float64(total.CacheHitTokens) / float64(total.PromptTokens)
	c2, part2, miss2 := cost, partial, missing
	s.res.Providers = append(s.res.Providers, resources.Provider{ID: p.ID, Name: p.Name, Today: today, Total: total,
		CacheHitRateToday: &rate, CacheHitRateTotal: &totalRate, Max: p.MaxConcurrency,
		EquivCostToday: &c2, EquivCurrency: "USD", EquivPartial: &part2, UsageMissingRequests: &miss2, PlanUsage: resources.PlanUsageOf(model.Provider{Type: p.Type})})
}

// waitStage lets CSC1002's queued summary stage wait for the provider (the
// real scheduler requeues a job that got the signal, with its coded error).
func waitStage(s *store, p api.ProviderView, waitingFor string) {
	code := llm.CodeSubPlanLimit
	if waitingFor == model.WaitProviderAuth {
		code = llm.CodeSubSignInNeeded
	}
	for i := range s.lectures {
		l := &s.lectures[i]
		for j := range l.Stages {
			sv := &l.Stages[j]
			if sv.Stage != model.StageSummary || sv.Status != model.StatusQueued {
				continue
			}
			w := waitingFor
			sv.WaitingFor = &w
			// the real scheduler requeues it with the signal's coded error:
			// its detail is the stage's error text (oai-step7)
			detail := "llm: provider " + p.Name + ": the plan's usage limit is reached"
			if code == llm.CodeSubSignInNeeded {
				detail = "llm: provider " + p.Name + ": sign in again"
			}
			sv.Error = &detail
			sv.ErrorInfo = &model.ErrorInfo{Code: code, Params: map[string]any{"provider": p.Name, "role": model.RoleSummary, "retries": 0}, Detail: detail}
			mdl := "gpt-6.2-sol"
			sv.Model = &api.StageModel{Label: p.Name + " / " + mdl, ProviderID: p.ID, ProviderName: p.Name, Model: mdl,
				Params: &model.RoleParams{}}
			s.changed(l)
			return
		}
	}
}

// ---------- fixtures ----------

// oaiExamples is testdata/api/oai_examples.json (oai_test.go): the views
// of scenario "oai" for the front end, by state.
type oaiExamples struct {
	// Providers: GET /api/providers' subscription providers, by state
	// (chatgpt_plan states, "codex", "claude_cli").
	Providers map[string]mockLoginProvider `json:"providers"`
	// Logins: the login view of each chatgpt_plan state (GET .../auth/login).
	Logins map[string]api.ProviderLoginView `json:"logins"`
	// Accounts: GET .../account of each state.
	Accounts map[string]mockLoginAccount `json:"accounts"`
	// Logout: DELETE .../auth answers: revoked, not confirmed, nothing to
	// sign out of, cleared without a revocation.
	Logout map[string]api.ProviderLogoutResult `json:"logout"`
	// Delete: DELETE /api/providers/{id} answers (R110: sign_out for a
	// provider whose sign-in LectureFlow keeps; none for an API-key one).
	Delete map[string]api.ProviderDeleteResult `json:"delete"`
	// ExperimentalRevoke: DELETE /api/experimental/{type}/ack answers.
	ExperimentalRevoke map[string]api.ExperimentalRevokeResult `json:"experimental_revoke"`
	// Roles: the summary role on ChatGPT, the chapters role on Codex.
	Roles []api.RoleView `json:"roles"`
	// Experimental, PublicPrices: the new keys of GET /api/settings.
	Experimental map[string]api.ExperimentalView  `json:"experimental"`
	PublicPrices map[string]api.PublicPriceSource `json:"public_prices"`
	// ProviderTypes: GET /api/provider-types.
	ProviderTypes map[string]api.ProviderTypeView `json:"provider_types"`
	// UsageToday and Resources: the dashboard's and the resource bar's
	// rows of the subscription providers.
	UsageToday []api.ProviderUsage      `json:"usage_today"`
	Resources  []resources.Provider     `json:"resources"`
	Errors     map[string]api.ErrorBody `json:"errors"`

	// oai-step7 (oai_codex.go): Codex Compatibility. CodexProviders and
	// CodexAccounts: the provider view and stored account snapshot of each
	// usage state of scenario oai_codex (by provider id), and "reack" (the
	// notice confirmed for an older text: the account says so; its
	// GET .../account is 409). ResetCredits: GET .../reset-credits ("codex":
	// four credits; "none"; "list_only": the service gave no counts).
	// Consume: POST .../reset-credits/consume, by result code.
	// CodexResources, CodexUsageToday: the resource bar's and the
	// dashboard's rows of the Codex providers (plan_usage from the
	// snapshots). CodexChecks: their diagnostics auth rows.
	CodexProviders  map[string]mockLoginProvider          `json:"codex_providers"`
	CodexAccounts   map[string]mockLoginAccount           `json:"codex_accounts"`
	ResetCredits    map[string]api.ResetCreditsView       `json:"reset_credits"`
	Consume         map[string]api.ResetCreditConsumeView `json:"consume"`
	CodexResources  []resources.Provider                  `json:"codex_resources"`
	CodexUsageToday []api.ProviderUsage                   `json:"codex_usage_today"`
	CodexChecks     []api.SystemCheck                     `json:"codex_checks"`
	// GET .../account after the first active query for an unqueried or passive snapshot.
	CodexFirstAccountRead map[string]mockLoginAccount `json:"codex_first_account_read"`
}

// Only the example generator uses these stable stand-ins. Never write a
// live mock binding to a fixture, or use a fixture binding in a live store.
func setExampleLoginBindings(s *store) {
	for i, p := range s.settings.Providers {
		if a := s.oaiSt().acc[p.ID]; a != nil && a.state == api.AuthStateSignedIn {
			a.loginBinding = fmt.Sprintf("example-only-login-%02d", i+1)
		}
	}
}

// buildOAIExamples computes the examples from scenario "oai" at now.
func buildOAIExamples(s *store, now time.Time) oaiExamples {
	setupOAIAll(s, now, "oai")
	setExampleLoginBindings(s)
	ex := oaiExamples{Providers: map[string]mockLoginProvider{}, Logins: map[string]api.ProviderLoginView{},
		Accounts: map[string]mockLoginAccount{}, Logout: map[string]api.ProviderLogoutResult{},
		Delete: map[string]api.ProviderDeleteResult{}, ExperimentalRevoke: map[string]api.ExperimentalRevokeResult{},
		ProviderTypes: api.ProviderTypeViews(), PublicPrices: api.PublicPriceSources(), Errors: map[string]api.ErrorBody{}}
	views := map[string]api.ProviderView{}
	for _, p := range s.settings.Providers {
		views[p.ID] = s.subView(s.providerView(p), now)
	}
	for _, state := range oaiStates {
		v := views["chatgpt-"+strings.ReplaceAll(state, "_", "-")]
		ex.Providers[state] = s.loginProviderView(v)
		ex.Logins[state] = *s.loginView(v)
		ex.Accounts[state] = s.loginAccountView(v, s.accountView(v))
	}
	for key, id := range map[string]string{"codex": oaiCodex, "claude_cli": oaiCLI} {
		v := views[id]
		ex.Providers[key], ex.Accounts[key] = s.loginProviderView(v), s.loginAccountView(v, s.accountView(v))
	}
	ex.Logout["revoked"] = api.ProviderLogoutResult{HadCredential: true, Revoked: true}
	ex.Logout["not_confirmed"] = api.ProviderLogoutResult{HadCredential: true,
		RevokeError: subInfo(subauth.CodeErrTemporary, "chatgpt-signed-in", map[string]any{"reason": "network"})}
	ex.Logout["nothing"] = api.ProviderLogoutResult{}
	ex.Logout["cleared_unreadable"] = api.ProviderLogoutResult{HadCredential: true, RevokeError: subInfo(subauth.CodeErrUndecryptable, "chatgpt-undecryptable", nil)}
	del := func(p api.ProviderView) api.ProviderDeleteResult {
		return api.ProviderDeleteResult{SignOut: s.signOutBeforeDelete(p)}
	}
	ex.Delete["api_key"] = del(api.ProviderView{ID: pidDeepSeekMock, Name: "DeepSeek", Type: model.ProviderOpenAI})
	ex.Delete["signed_in"] = del(views["chatgpt-signed-in"])
	failing := views["chatgpt-signed-in"]
	failing.Name = "ChatGPT fail"
	ex.Delete["not_confirmed"] = del(failing)
	ex.Delete["unreadable"] = del(views["chatgpt-unreadable"])
	ex.Delete["undecryptable"] = del(views["chatgpt-undecryptable"])
	ex.Delete["none"] = del(views["chatgpt-none"])
	ex.ExperimentalRevoke["codex"] = api.ExperimentalRevokeResult{SignOuts: []api.ProviderSignOut{
		{Provider: views[oaiCodex].Name, ProviderLogoutResult: *s.signOutBeforeDelete(views[oaiCodex])}}}
	ex.ExperimentalRevoke["no_provider"] = api.ExperimentalRevokeResult{}
	sv := s.settingsView()
	for _, r := range sv.Roles {
		if r.Role == model.RoleSummary || r.Role == model.RoleChapters {
			ex.Roles = append(ex.Roles, r)
		}
	}
	ex.Experimental = sv.Experimental
	for _, u := range s.usage {
		if u.EquivPartial != nil {
			ex.UsageToday = append(ex.UsageToday, u)
		}
	}
	for _, p := range s.res.Providers {
		if p.EquivPartial != nil {
			ex.Resources = append(ex.Resources, p)
		}
	}
	errBody := func(err error) api.ErrorBody {
		he := err.(*httpError)
		return he.body.(api.ErrorBody)
	}
	waiting := views["chatgpt-waiting"]
	ex.Errors["capability_unavailable"] = errBody(capabilityErr(api.ProviderView{Name: "DeepSeek"}, "auth"))
	ex.Errors["login_running"] = errBody(subHTTPErr(http.StatusConflict, subInfo(subauth.CodeErrLoginRunning, "chatgpt-none", map[string]any{"running": waiting.Name})))
	ex.Errors["data_key_unavailable"] = errBody(subHTTPErr(http.StatusConflict, subInfo(subauth.CodeErrDataKeyUnavailable, "chatgpt-unreadable", nil)))
	ex.Errors["port_unavailable"] = errBody(subHTTPErr(http.StatusServiceUnavailable, subInfo(subauth.CodeErrPortUnavailable, "chatgpt-none", nil)))
	ex.Errors["ack_version_invalid"] = api.ErrorBody{Error: model.ErrorInfo{Code: settings.CodeAckVersionInvalid,
		Params: map[string]any{"version": settings.ExperimentalTextVersion}, Detail: fmt.Sprintf("风险告知的文案已更新到第 %d 版，请刷新页面，重新阅读后再确认", settings.ExperimentalTextVersion)}}
	addCodexExamples(s, now, &ex, errBody) // oai-step7 (oai_codex.go)
	return ex
}
