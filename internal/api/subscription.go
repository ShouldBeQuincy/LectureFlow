// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// The subscription providers in the views (oai-step5, .claude/oai-brief-3.md
// W5a). Everything follows the capability table (model.CapsFor), never a
// type's name: a provider whose capabilities.auth is not api_key gets the
// family, the capabilities, the account, the sign-in, the scheduler's wait,
// the usage page, the model catalog and its risk confirmation in its view;
// the API-key types' views are unchanged.
//
// The account comes from the auth backend registered for the provider's
// capabilities.auth (AuthBackend). New registers one over Deps.Subs (the
// sign-in manager, internal/subauth) for the two OAuth tracks; another
// sign-in kind (cli_login, the Claude Code CLI session's) registers its own
// with Deps.AuthBackends or SetAuthBackend. Until it does, its providers
// show {state: "error", error: llm.wire_unavailable}.

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/oauthkit"
	"lectureflow/internal/resources"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
	"lectureflow/internal/tariff"
)

// SubscriptionAuth is the sign-in manager of the OAuth tracks
// (*subauth.Manager; Deps.Subs). An interface so tests can fake it.
type SubscriptionAuth interface {
	StartLogin(ctx context.Context, providerID string, page oauthkit.PageText) (subauth.LoginStatus, error)
	LoginStatus(providerID string) subauth.LoginStatus
	CancelLogin(providerID string)
	Logout(ctx context.Context, providerID string) (subauth.LogoutResult, error)
	Account(ctx context.Context, providerID string) (subauth.Account, error)
	ResetRegistration(ctx context.Context, providerID string) error
}

var _ SubscriptionAuth = (*subauth.Manager)(nil)

// AuthBackend is the account side of the providers whose capabilities.auth
// is one value (a model.Auth* constant). AuthView never fails: a state that
// cannot be read is a state (error, with the reason). It must not block for
// long (the settings page lists every provider with it) and must never put
// a token, a client id or an account's subject in the view; the account's
// e-mail or name goes in AccountLabel only.
type AuthBackend interface {
	AuthView(ctx context.Context, p model.Provider) ProviderAuthView
}

// LoginBackend is an AuthBackend whose sign-in LectureFlow runs (the login
// routes; the OAuth tracks). Errors are what the routes answer: an
// *httpError, or an error classify maps.
type LoginBackend interface {
	AuthBackend
	StartLogin(ctx context.Context, p model.Provider, page oauthkit.PageText) (ProviderLoginView, error)
	LoginView(ctx context.Context, p model.Provider) (ProviderLoginView, error)
	CancelLogin(ctx context.Context, p model.Provider) (ProviderLoginView, error)
	Logout(ctx context.Context, p model.Provider) (ProviderLogoutResult, error)
	ResetRegistration(ctx context.Context, p model.Provider) error
}

// authBackends is the server's registry (by capabilities.auth).
type authBackends struct {
	mu sync.RWMutex
	m  map[string]AuthBackend
}

func (a *authBackends) get(auth string) AuthBackend {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.m[auth]
}

func (a *authBackends) set(auth string, b AuthBackend) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.m == nil {
		a.m = map[string]AuthBackend{}
	}
	if b == nil {
		delete(a.m, auth)
		return
	}
	a.m[auth] = b
}

// SetAuthBackend registers b for the providers whose capabilities.auth is
// auth (nil removes it). model.AuthAPIKey is ignored: those providers have
// no account. Safe for concurrent use.
func (s *Server) SetAuthBackend(auth string, b AuthBackend) {
	if auth == model.AuthAPIKey {
		return
	}
	s.auths.set(auth, b)
}

// setupAuthBackends registers the backends of the Deps: the sign-in
// manager for the two OAuth tracks, then Deps.AuthBackends (which win).
func (s *Server) setupAuthBackends(d Deps) {
	if d.Subs != nil {
		b := &subsBackend{m: d.Subs, name: s.providerDisplayName}
		s.SetAuthBackend(model.AuthOAuthSIWC, b)
		s.SetAuthBackend(model.AuthOAuthCodex, b)
	}
	for auth, b := range d.AuthBackends {
		s.SetAuthBackend(auth, b)
	}
}

// authBackend is the backend of p's sign-in kind (nil: none).
func (s *Server) authBackend(p model.Provider) AuthBackend {
	return s.auths.get(p.Caps().Auth)
}

// loginBackend is the backend of p's sign-in kind when LectureFlow runs
// that sign-in (nil otherwise: no login routes).
func (s *Server) loginBackend(p model.Provider) LoginBackend {
	if lb, ok := s.authBackend(p).(LoginBackend); ok {
		return lb
	}
	return nil
}

// providerDisplayName is a provider's name, its id when it is gone.
func (s *Server) providerDisplayName(id string) string {
	if s.set != nil {
		if p, ok := s.set.Provider(id); ok {
			return p.Name
		}
	}
	return id
}

// authView is p's account (p's capabilities.auth is not api_key): its
// backend's view, or the placeholder of a sign-in kind no backend serves
// in this build. oai-step7 (review R112): a provider of an experimental type
// whose risk notice is not confirmed here is "confirm the risk notice
// again" (subauth.experimental_not_acked), whatever its sign-in.
func (s *Server) authView(ctx context.Context, p model.Provider) ProviderAuthView {
	if !s.experimentalAcked(p) {
		return notAckedAuthView(p)
	}
	if b := s.authBackend(p); b != nil {
		return b.AuthView(ctx, p)
	}
	return ProviderAuthView{State: AuthStateError,
		Error: &model.ErrorInfo{Code: llm.CodeWireUnavailable, Params: map[string]any{"provider": p.Name}}}
}

// loginRecentFor is how long after it started a finished sign-in stays in
// ProviderView.login ("刚结束"): longer than the browser's sign-in may take
// (oauthkit's ten minutes), so its outcome is seen.
const loginRecentFor = 30 * time.Minute

// recentLogin reports whether a sign-in belongs in ProviderView.login: in
// progress, or finished and started within loginRecentFor.
func recentLogin(l ProviderLoginView, now time.Time) bool {
	switch l.State {
	case LoginStateWaiting, LoginStateExchanging:
		return true
	case LoginStateIdle, "":
		return false
	}
	at, err := time.Parse(time.RFC3339, l.StartedAt)
	return err == nil && now.Sub(at) < loginRecentFor
}

// waitView is the provider's wait in the scheduler (nil: none).
func (s *Server) waitView(providerID string) *ProviderWaitView {
	if s.sc == nil {
		return nil
	}
	w, ok := s.sc.ProviderWaits()[providerID]
	if !ok {
		return nil
	}
	v := &ProviderWaitView{WaitingFor: w.WaitingFor(), Reason: w.Reason, Detail: w.Detail}
	if !w.Until.IsZero() {
		v.Until = w.Until.UTC().Format(time.RFC3339)
	}
	if !w.Since.IsZero() {
		v.Since = w.Since.UTC().Format(time.RFC3339)
	}
	return v
}

// fillSubscription sets the subscription fields of p's view (p's
// capabilities.auth is not api_key). catalog is the cached probe's.
func (s *Server) fillSubscription(ctx context.Context, v *ProviderView, p model.Provider, catalog []model.CatalogModel) {
	caps := p.Caps()
	v.Family = caps.Family
	cv := CapsView(caps)
	v.Capabilities = &cv
	auth := s.authView(ctx, p)
	v.Auth = &auth
	if lb := s.loginBackend(p); lb != nil {
		if l, err := lb.LoginView(ctx, p); err == nil && recentLogin(l, s.now()) {
			v.Login = &l
		}
	}
	if caps.DetectsPaidOverage {
		on := p.AllowOverage
		v.AllowPaidOverage = &on
	}
	v.Wait = s.waitView(p.ID)
	v.ManageUsageURL = resources.ManageUsageURL(p.Type)
	if caps.ModelCatalog == model.CatalogServer && len(catalog) > 0 {
		v.Catalog = catalog
	}
	if caps.Experimental {
		acked, _ := s.set.ExperimentalAcked(p.Type)
		v.ExperimentalAcked = &acked
	}
}

// ---- Settings ----

// experimentalViews is Settings.experimental: every Experimental type.
func (s *Server) experimentalViews() map[string]ExperimentalView {
	out := map[string]ExperimentalView{}
	for _, t := range model.ProviderTypes {
		if !model.CapsFor(t).Experimental {
			continue
		}
		acked, _ := s.set.ExperimentalAcked(t)
		v := ExperimentalView{Acked: acked, TextVersion: settings.ExperimentalTextVersion}
		if a, ok := s.set.ExperimentalAckOf(t); ok {
			v.AckedVersion = a.TextVersion
			if !a.At.IsZero() {
				v.At = a.At.UTC().Format(time.RFC3339)
			}
		}
		out[t] = v
	}
	return out
}

// PublicPriceSources is Settings.public_prices: the families of the
// built-in public price table that list prices (nil when the table cannot
// be read: a broken build, refused at start-up).
func PublicPriceSources() map[string]PublicPriceSource {
	pp, err := tariff.BuiltinPublicPrices()
	if err != nil || pp == nil {
		return nil
	}
	out := map[string]PublicPriceSource{}
	for _, f := range pp.Families() {
		sec, ok := pp.Section(f)
		if !ok || len(sec.Models) == 0 {
			continue
		}
		out[f] = PublicPriceSource{Source: sec.Source, AsOf: sec.AsOf}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ProviderTypeViews is GET /api/provider-types.
func ProviderTypeViews() map[string]ProviderTypeView {
	out := make(map[string]ProviderTypeView, len(model.ProviderTypes))
	for _, t := range model.ProviderTypes {
		c := model.CapsFor(t)
		out[t] = ProviderTypeView{Family: c.Family, Capabilities: CapsView(c)}
	}
	return out
}

// effortOf is a role's effort and its model's levels: only for a provider
// whose capabilities.effort is per_model (the other providers ignore a
// stored effort, so their roles show none).
func (s *Server) effortOf(ctx context.Context, providerID, modelName, effort string) (string, []string) {
	p, ok := s.set.Provider(providerID)
	if !ok || p.Caps().Effort != model.EffortPerModel {
		return "", nil
	}
	var catalog []model.CatalogModel
	if p.Caps().ModelCatalog == model.CatalogServer {
		if pm, ok, err := s.set.ProbedModels(ctx, p.ID); err == nil && ok {
			catalog = pm.Catalog
		}
	}
	return effort, model.EffortLevels(p.Type, modelName, catalog)
}

// sendsTemperature reports whether the provider of a snapshot sends the
// temperature (a provider that is gone: as before, yes).
func (s *Server) sendsTemperature(providerID string) bool {
	if s.set == nil {
		return true
	}
	p, ok := s.set.Provider(providerID)
	return !ok || p.Caps().Temperature
}

// outsideBudget reports whether the provider an LLM job's snapshot names is
// outside the daily budget (capabilities.daily_budget false): its stage
// does not say the budget may be low.
func (s *Server) outsideBudget(rawSnapshot string) bool {
	if s.set == nil {
		return false
	}
	snap, ok := model.ParseLLMSnapshot(rawSnapshot)
	if !ok {
		return false
	}
	p, ok := s.set.Provider(snap.ProviderID)
	return ok && !p.Caps().DailyBudget
}

// ---- the sign-in manager as an AuthBackend ----

// subsBackend serves the OAuth tracks from the sign-in manager.
type subsBackend struct {
	m    SubscriptionAuth
	name func(id string) string // a provider's display name (login_running's "running")
}

var _ LoginBackend = (*subsBackend)(nil)

// AuthView is the manager's Account.
func (b *subsBackend) AuthView(ctx context.Context, p model.Provider) ProviderAuthView {
	a, _ := b.m.Account(ctx, p.ID) // a failure is in a.State / a.Err
	return accountAuthView(a, model.TrackOf(p.Type))
}

// accountAuthView converts an account of the sign-in track track. The plan
// usage scope (plan_usage) exists on the official track only; the
// experimental track gives the ID token's plan type instead (plan, as the
// service names it; oai-step7).
func accountAuthView(a subauth.Account, track string) ProviderAuthView {
	v := ProviderAuthView{State: string(a.State)}
	if v.State == "" {
		v.State = AuthStateError
	}
	if a.State == subauth.AuthSignedIn {
		v.AccountLabel = a.Label
		switch track {
		case model.TrackSIWC:
			v.LoginBinding = a.LoginBinding
			plan := a.PlanUsage
			v.PlanUsage = &plan
		case model.TrackCodex:
			v.LoginBinding = a.LoginBinding
			v.Plan = a.Plan
		}
		if !a.Since.IsZero() {
			v.Since = a.Since.UTC().Format(time.RFC3339)
		}
		v.Warning = subauthInfo(a.Warning, nil)
	}
	if a.Err != nil {
		v.Error = subauthInfo(a.Err, nil)
		v.ResetSuggested = a.Err.Kind == subauth.KindConfig
	}
	return v
}

// loginStatusView converts a sign-in status (auth_url only while waiting).
func (b *subsBackend) loginStatusView(st subauth.LoginStatus) ProviderLoginView {
	v := ProviderLoginView{State: string(st.State), ResetSuggested: st.ResetSuggested}
	if v.State == "" {
		v.State = LoginStateIdle
	}
	if st.State == subauth.LoginWaiting {
		v.AuthURL = st.AuthURL
	}
	if !st.StartedAt.IsZero() {
		v.StartedAt = st.StartedAt.UTC().Format(time.RFC3339)
	}
	if st.State == subauth.LoginFailed {
		v.Error = subauthInfo(st.Err, b.name)
	}
	return v
}

// trackUsable returns the manager's error for a provider its sign-in
// cannot serve (gone, without a sign-in, a login client that could not be
// set up): LoginStatus and CancelLogin do not say it themselves. The
// experimental track is served since oai-step6 (its risk confirmation is
// checked by the routes, experimentalRefused).
func (b *subsBackend) trackUsable(ctx context.Context, p model.Provider) error {
	if model.TrackOf(p.Type) == model.TrackSIWC {
		return nil
	}
	if _, err := b.m.Account(ctx, p.ID); err != nil {
		return subauthHTTPError(err, b.name)
	}
	return nil
}

func (b *subsBackend) StartLogin(ctx context.Context, p model.Provider, page oauthkit.PageText) (ProviderLoginView, error) {
	st, err := b.m.StartLogin(ctx, p.ID, page)
	if err != nil {
		return ProviderLoginView{}, subauthHTTPError(err, b.name)
	}
	return b.loginStatusView(st), nil
}

func (b *subsBackend) LoginView(ctx context.Context, p model.Provider) (ProviderLoginView, error) {
	if err := b.trackUsable(ctx, p); err != nil {
		return ProviderLoginView{}, err
	}
	return b.loginStatusView(b.m.LoginStatus(p.ID)), nil
}

func (b *subsBackend) CancelLogin(ctx context.Context, p model.Provider) (ProviderLoginView, error) {
	if err := b.trackUsable(ctx, p); err != nil {
		return ProviderLoginView{}, err
	}
	b.m.CancelLogin(p.ID)
	return b.loginStatusView(b.m.LoginStatus(p.ID)), nil
}

func (b *subsBackend) Logout(ctx context.Context, p model.Provider) (ProviderLogoutResult, error) {
	res, err := b.m.Logout(ctx, p.ID)
	return b.logoutResult(res, err)
}

func (b *subsBackend) logoutBound(ctx context.Context, p model.Provider, binding string) (ProviderLogoutResult, error) {
	manager, ok := b.m.(interface {
		LogoutIfBinding(context.Context, string, string) (subauth.LogoutResult, error)
	})
	if !ok || binding == "" {
		return ProviderLogoutResult{}, apiErr(http.StatusPreconditionFailed, codeLoginChanged, nil)
	}
	res, err := manager.LogoutIfBinding(ctx, p.ID, binding)
	if errors.Is(err, subauth.ErrLoginChanged) {
		return ProviderLogoutResult{}, apiErr(http.StatusPreconditionFailed, codeLoginChanged, nil)
	}
	return b.logoutResult(res, err)
}

func (b *subsBackend) logoutResult(res subauth.LogoutResult, err error) (ProviderLogoutResult, error) {
	if err != nil {
		return ProviderLogoutResult{}, subauthHTTPError(err, b.name)
	}
	out := ProviderLogoutResult{HadCredential: res.HadCredential, Revoked: res.Revoked}
	if res.RevokeErr != nil {
		out.RevokeError = subauthInfo(res.RevokeErr, b.name)
	}
	return out, nil
}

func (b *subsBackend) ResetRegistration(ctx context.Context, p model.Provider) error {
	return subauthHTTPError(b.m.ResetRegistration(ctx, p.ID), b.name)
}

// subauthInfo is a sign-in error as {code, params} (nil for nil): its code
// and exactly its params (subauth.ErrorParams), the running sign-in's
// provider by name instead of its id.
func subauthInfo(e *subauth.Error, name func(string) string) *model.ErrorInfo {
	if e == nil {
		return nil
	}
	info := e.Info()
	if r, ok := info.Params["running"].(string); ok && r != "" && name != nil {
		info.Params["running"] = name(r)
	}
	return &info
}

// subauthHTTPError is a sign-in manager's error as the routes answer it
// (nil for nil; an error of another kind as it is): 404 for a provider
// that is gone, 503 while the service or the port cannot be reached or
// LectureFlow quits, 502 for an answer that cannot be understood, else 409
// (a sign-in already running, a track this version cannot use, a stored
// sign-in that cannot be read now, …), each with its subauth.* code.
func subauthHTTPError(err error, name func(string) string) error {
	if err == nil {
		return nil
	}
	var e *subauth.Error
	if !errors.As(err, &e) {
		return err
	}
	status := http.StatusConflict
	switch e.Kind {
	case subauth.KindUnknownProvider:
		return apiErr(http.StatusNotFound, "provider.not_found", nil)
	case subauth.KindPortUnavailable, subauth.KindTemporary, subauth.KindClosed:
		status = http.StatusServiceUnavailable
	case subauth.KindProtocol, subauth.KindIDToken:
		status = http.StatusBadGateway
	}
	return &httpError{status: status, info: *subauthInfo(e, name)}
}

// ---- the page after the browser's sign-in ----

// callbackKeys are the i18n keys of oauthkit.PageText's four texts.
var callbackKeys = [4]string{
	"provider.openai.callback.success_title",
	"provider.openai.callback.success_body",
	"provider.openai.callback.failure_title",
	"provider.openai.callback.failure_body",
}

// callbackFallback is the page in English when no language file has the
// four texts (before the texts are merged into web/i18n). Like every
// version of it, it is shown before the sign-in is completed: it says the
// browser's part is over, never that the sign-in succeeded.
var callbackFallback = oauthkit.PageText{
	Lang:         "en",
	SuccessTitle: "Sign-in received",
	SuccessBody:  "Go back to LectureFlow to see the result. You can close this tab.",
	FailureTitle: "Sign-in not completed",
	FailureBody:  "Go back to LectureFlow to see what happened. You can close this tab.",
}

// callbackPage is the page text in lang (a language of web/i18n), else in
// the saved interface language, else in English, else callbackFallback. A
// language counts only when its file has all four texts.
func (s *Server) callbackPage(ctx context.Context, lang string) oauthkit.PageText {
	cands := []string{strings.TrimSpace(lang)}
	if s.set != nil {
		if loc, _, err := s.set.UISettings(ctx); err == nil {
			cands = append(cands, loc)
		}
	}
	cands = append(cands, "en")
	for _, l := range cands {
		if t, ok := s.pageTextIn(l); ok {
			return t
		}
	}
	return callbackFallback
}

// pageTextIn reads the four texts from web/i18n/<lang>.json (lang: a BCP 47
// looking tag, nothing else is opened).
func (s *Server) pageTextIn(lang string) (oauthkit.PageText, bool) {
	if !langTag(lang) || s.staticFS == nil {
		return oauthkit.PageText{}, false
	}
	b, err := fs.ReadFile(s.staticFS, "i18n/"+lang+".json")
	if err != nil {
		return oauthkit.PageText{}, false
	}
	var cat map[string]json.RawMessage
	if json.Unmarshal(b, &cat) != nil {
		return oauthkit.PageText{}, false
	}
	var v [4]string
	for i, k := range callbackKeys {
		if json.Unmarshal(cat[k], &v[i]) != nil || strings.TrimSpace(v[i]) == "" {
			return oauthkit.PageText{}, false
		}
	}
	return oauthkit.PageText{Lang: lang, SuccessTitle: v[0], SuccessBody: v[1], FailureTitle: v[2], FailureBody: v[3]}, true
}

// langTag: letters, digits and '-', starting with a letter, at most 35 bytes.
func langTag(s string) bool {
	if s == "" || len(s) > 35 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if !(letter || i > 0 && (c >= '0' && c <= '9' || c == '-')) {
			return false
		}
	}
	return true
}

// ---- the diagnostics' redaction ----

// accountLabels are the signed-in accounts' labels (e-mail or name) of the
// providers that sign in (any capabilities.auth but api_key, so also a
// label a cli_login backend reports), for the diagnostics' redaction.
func (s *Server) accountLabels(ctx context.Context) []string {
	if s.set == nil {
		return nil
	}
	var out []string
	for _, p := range s.set.Providers() {
		// a CLI sign-in's label is the plan's name ("team", "pro"), not
		// personal data: redacting it would blank that word everywhere
		if a := p.Caps().Auth; a == model.AuthAPIKey || a == model.AuthCLILogin {
			continue
		}
		if b := s.authBackend(p); b != nil {
			if l := strings.TrimSpace(b.AuthView(ctx, p).AccountLabel); l != "" {
				out = append(out, l)
			}
		}
	}
	sort.Strings(out)
	return out
}
