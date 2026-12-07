// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// The subscription providers' routes (oai-step5, lead freeze in
// .claude/oai-brief-3.md W5a). A provider that is gone answers 404
// provider.not_found; one whose type lacks what a route needs answers 409
// provider.capability_unavailable {provider, capability}. The sign-in
// manager's own refusals keep their subauth.* codes (subauthHTTPError).
//
//	POST   /api/providers/{id}/auth/login              LoginRequest → 202 ProviderLoginView
//	GET    /api/providers/{id}/auth/login              → ProviderLoginView
//	DELETE /api/providers/{id}/auth/login              cancel → ProviderLoginView
//	DELETE /api/providers/{id}/auth                    sign out → ProviderLogoutResult
//	POST   /api/providers/{id}/auth/reset-registration → 204
//	GET    /api/providers/{id}/account                 → ProviderAccountView (oai-step7: asks for the
//	                                                    account usage of a plan_windows provider)
//	POST   /api/providers/{id}/resume                  "现在重试" → 204
//	POST   /api/experimental/{type}/ack                ExperimentalAckRequest → 204
//	DELETE /api/experimental/{type}/ack                sign out every provider of the type, delete them → ExperimentalRevokeResult
//	GET    /api/provider-types                         → {type: ProviderTypeView}
//	GET    /api/providers/{id}/reset-credits           → ResetCreditsView (oai-step7, codex_account.go)
//	POST   /api/providers/{id}/reset-credits/consume   → ResetCreditConsumeView (oai-step7, codex_account.go)
//	POST   /api/providers/{id}/reset-credits           405 (409 for a type without reset credits)
//
// oai-step7: a provider of an experimental type whose risk notice is not
// confirmed on this computer gets 409 settings.experimental_not_acked from
// the sign-in, account, reset credit, test and model routes (signing out
// and cancelling a sign-in stay possible), and its account says so.
//
// Nothing here logs a body, an authorization URL or an account label;
// changes reach the pages as SSE "changed" provider_auth (the sign-in
// manager), settings (the settings service) and system (the scheduler's
// waits).

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"lectureflow/internal/model"
)

// codeCapabilityUnavailable: the provider's type cannot do what the route
// does (its capabilities say so), or not in this version.
const codeCapabilityUnavailable = "provider.capability_unavailable"

// Capability names of codeCapabilityUnavailable's "capability" param.
const (
	capSignIn       = "auth"          // a sign-in LectureFlow runs (the login routes)
	capAccount      = "account"       // an account to show (capabilities.auth not api_key)
	capResume       = "resume"        // a provider that can wait in the scheduler
	capResetCredits = "reset_credits" // rate-limit reset credits
)

func init() {
	v3Routes = append(v3Routes, func(s *Server, h func(string, http.HandlerFunc)) {
		h("POST /api/providers/{id}/auth/login", s.startProviderLogin)
		h("GET /api/providers/{id}/auth/login", s.getProviderLogin)
		h("DELETE /api/providers/{id}/auth/login", s.cancelProviderLogin)
		h("DELETE /api/providers/{id}/auth", s.logoutProvider)
		h("POST /api/providers/{id}/auth/reset-registration", s.resetProviderRegistration)
		h("GET /api/providers/{id}/account", s.getProviderAccount)
		h("POST /api/providers/{id}/resume", s.resumeProvider)
		h("POST /api/experimental/{type}/ack", s.ackExperimental)
		h("DELETE /api/experimental/{type}/ack", s.revokeExperimental)
		h("GET /api/provider-types", s.getProviderTypes)
		h("GET /api/providers/{id}/reset-credits", s.listResetCredits) // oai-step7 (codex_account.go)
		h("POST /api/providers/{id}/reset-credits", s.resetCredits)
		h("POST /api/providers/{id}/reset-credits/consume", s.consumeResetCredit) // oai-step7 (codex_account.go)
	})
	for code, def := range subscriptionCodes {
		if _, dup := errorCatalog[code]; dup {
			panic("error code defined twice: " + code)
		}
		errorCatalog[code] = def
	}
}

// subscriptionCodes are this file's codes (the diagnostics' rows of the
// subscription providers have theirs in system_subscription.go).
const codeLoginChanged = "subauth.login_changed"

var subscriptionCodes = map[string]errDef{
	codeLoginChanged:          {"登录状态已更改。请核对当前账户后再退出。", nil},
	codeCapabilityUnavailable: {"提供商「{provider}」不支持这项操作（{capability}）", []string{"provider", "capability"}},
}

// capabilityUnavailable writes the 409 of a route p's type cannot serve.
func capabilityUnavailable(w http.ResponseWriter, p model.Provider, capability string) {
	writeError(w, http.StatusConflict, codeCapabilityUnavailable, map[string]any{"provider": p.Name, "capability": capability})
}

// loginProvider is the provider of a login route with its backend; it has
// answered when ok is false.
func (s *Server) loginProvider(w http.ResponseWriter, r *http.Request) (model.Provider, LoginBackend, bool) {
	if !s.requireSettings(w) {
		return model.Provider{}, nil, false
	}
	p, ok := s.providerOr404(w, r)
	if !ok {
		return p, nil, false
	}
	lb := s.loginBackend(p)
	if lb == nil {
		capabilityUnavailable(w, p, capSignIn)
		return p, nil, false
	}
	return p, lb, true
}

// POST /api/providers/{id}/auth/login {lang?}: start the sign-in → 202
// ProviderLoginView (waiting, with auth_url: the page opens it). 409
// subauth.login_running {provider, running: the name of the provider whose
// sign-in runs}, subauth.unavailable (a track this version cannot use),
// subauth.data_key_unavailable (the stored sign-in cannot be read now and
// is not replaced); 503 subauth.port_unavailable.
func (s *Server) startProviderLogin(w http.ResponseWriter, r *http.Request) {
	p, lb, ok := s.loginProvider(w, r)
	if !ok || s.experimentalRefused(w, p) {
		return
	}
	var in LoginRequest
	if err := decodeOptionalJSON(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	l, err := lb.StartLogin(r.Context(), p, s.callbackPage(r.Context(), in.Lang))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, l)
}

// GET /api/providers/{id}/auth/login → ProviderLoginView (idle when none
// ran since the start).
func (s *Server) getProviderLogin(w http.ResponseWriter, r *http.Request) {
	p, lb, ok := s.loginProvider(w, r)
	if !ok || s.experimentalRefused(w, p) {
		return
	}
	l, err := lb.LoginView(r.Context(), p)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, l)
}

// DELETE /api/providers/{id}/auth/login: cancel the sign-in in progress
// (waiting a few seconds for it to end) → ProviderLoginView (cancelled;
// unchanged when none ran).
func (s *Server) cancelProviderLogin(w http.ResponseWriter, r *http.Request) {
	p, lb, ok := s.loginProvider(w, r)
	if !ok {
		return
	}
	l, err := lb.CancelLogin(r.Context(), p)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, l)
}

// DELETE /api/providers/{id}/auth: sign out (revoke at OpenAI, clear the
// local credential whatever the revocation's outcome) →
// ProviderLogoutResult. 409 subauth.data_key_unavailable (nothing deleted
// or sent), subauth.storage (the local credential could not be cleared).
func (s *Server) logoutProvider(w http.ResponseWriter, r *http.Request) {
	p, lb, ok := s.loginProvider(w, r)
	if !ok {
		return
	}
	binding, err := readLogoutBinding(w, r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var res ProviderLogoutResult
	var forget func()
	if cache, ok := s.usage.(interface{ BindForget(string) func() }); ok {
		forget = cache.BindForget(p.ID)
	} else if binding == nil {
		forget = func() { s.forgetUsage(p.ID) }
	}
	if binding == nil {
		res, err = lb.Logout(r.Context(), p)
		if err == nil {
			forget()
		}
	} else {
		bound, ok := lb.(interface {
			logoutBound(context.Context, model.Provider, string) (ProviderLogoutResult, error)
		})
		if !ok {
			writeError(w, http.StatusPreconditionFailed, codeLoginChanged, nil)
			return
		}
		res, err = bound.logoutBound(r.Context(), p, *binding)
		if err == nil && forget != nil {
			forget()
		}
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// readLogoutBinding preserves the old operation only for a truly empty body.
// A confirmation is exactly one string member, including its original whitespace.
func readLogoutBinding(w http.ResponseWriter, r *http.Request) (*string, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}
	bad := apiErr(http.StatusBadRequest, "request.bad_json", nil)
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		return nil, bad
	}
	if len(raw) == 0 {
		return nil, nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return nil, bad
	}
	if key, err := d.Token(); err != nil || key != "login_binding" {
		return nil, bad
	}
	value, err := d.Token()
	binding, ok := value.(string)
	if err != nil || !ok {
		return nil, bad
	}
	if token, err := d.Token(); err != nil || token != json.Delim('}') {
		return nil, bad
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, bad
	}
	return &binding, nil
}

// POST /api/providers/{id}/auth/reset-registration: forget the
// installation's client registration (after a sign-in with
// reset_suggested) → 204; the page then starts a sign-in.
func (s *Server) resetProviderRegistration(w http.ResponseWriter, r *http.Request) {
	p, lb, ok := s.loginProvider(w, r)
	if !ok || s.experimentalRefused(w, p) {
		return
	}
	if err := lb.ResetRegistration(r.Context(), p); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// GET /api/providers/{id}/account → ProviderAccountView (a type whose
// capabilities.auth is not api_key). oai-step7: for a plan_windows provider
// that is signed in it asks for the account usage (planusage, without
// force: not again within its MinInterval, nor while an active answer is
// at most accountReadMaxAge old), waiting a few seconds for the answer;
// plan_usage is the snapshot with the last query's error. 409
// settings.experimental_not_acked for an experimental type not confirmed
// here.
func (s *Server) getProviderAccount(w http.ResponseWriter, r *http.Request) {
	if !s.requireSettings(w) {
		return
	}
	p, ok := s.providerOr404(w, r)
	if !ok {
		return
	}
	if p.Caps().Auth == model.AuthAPIKey {
		capabilityUnavailable(w, p, capAccount)
		return
	}
	if s.experimentalRefused(w, p) {
		return
	}
	auth := s.authView(r.Context(), p)
	if signedIn(auth) && !s.freshActiveUsage(p.ID) { // R115: not again while an active answer is recent
		s.refreshUsage(r.Context(), p, false, accountViewWait)
	}
	if r.Context().Err() != nil {
		return
	}
	s.writeAccountView(w, r, p, auth)
}

// POST /api/providers/{id}/resume: "现在重试" — the provider's wait ends
// and one job tries (sched.Scheduler.ResumeProvider) → 204. Only a type
// that can wait (capabilities.auth not api_key). An unconfirmed experimental
// type receives 409 settings.experimental_not_acked.
func (s *Server) resumeProvider(w http.ResponseWriter, r *http.Request) {
	if !s.requireSettings(w) {
		return
	}
	p, ok := s.providerOr404(w, r)
	if !ok {
		return
	}
	if p.Caps().Auth == model.AuthAPIKey {
		capabilityUnavailable(w, p, capResume)
		return
	}
	if s.experimentalRefused(w, p) {
		return
	}
	if s.sc == nil {
		writeError(w, http.StatusServiceUnavailable, "server.unavailable", map[string]any{"service": "scheduler"})
		return
	}
	s.sc.ResumeProvider(p.ID)
	w.WriteHeader(http.StatusNoContent)
}

// experimentalType is the {type} of the experimental routes (a provider
// type; "codex-compat" is read as codex_compat).
func experimentalType(r *http.Request) string {
	return strings.ReplaceAll(strings.TrimSpace(r.PathValue("type")), "-", "_")
}

// POST /api/experimental/{type}/ack {text_version}: the user confirmed the
// type's risk notice (settings.AckExperimental) → 204. 400
// settings.ack_version_invalid {version} when the page showed another text,
// settings.experimental_type_invalid, settings.provider_type_invalid.
func (s *Server) ackExperimental(w http.ResponseWriter, r *http.Request) {
	if !s.requireSettings(w) {
		return
	}
	var in ExperimentalAckRequest
	if err := decodeJSON(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.set.AckExperimental(r.Context(), experimentalType(r), in.TextVersion); err != nil {
		s.fail(w, r, err)
		return
	}
	// oai-step7 (review R112): providers of the type that stopped for want of
	// the confirmation (provider_auth) go on
	s.resumeAwaitingSignIn(experimentalType(r))
	w.WriteHeader(http.StatusNoContent)
}

// DELETE /api/experimental/{type}/ack: switch the type off — every
// provider of it is signed out (as far as that goes), then the
// confirmation and the providers are deleted (settings.RevokeExperimental)
// → 200 ExperimentalRevokeResult: each provider's sign-out (R110), {} when
// none was signed out. 409 settings.provider_in_use while a role uses one
// of them (nothing is signed out or deleted then).
func (s *Server) revokeExperimental(w http.ResponseWriter, r *http.Request) {
	if !s.requireSettings(w) {
		return
	}
	ptype := experimentalType(r)
	var out ExperimentalRevokeResult
	if model.ValidProviderType(ptype) && model.CapsFor(ptype).Experimental && !s.typeInUse(ptype) {
		for _, p := range s.set.Providers() {
			if p.Type != ptype {
				continue
			}
			if res := s.signOutBeforeDelete(r.Context(), p); res != nil {
				out.SignOuts = append(out.SignOuts, ProviderSignOut{Provider: p.Name, ProviderLogoutResult: *res})
			}
		}
	}
	// settings refuses an invalid type and a type in use with its own codes
	if err := s.set.RevokeExperimental(r.Context(), ptype); err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// typeInUse reports whether a role uses a provider of type ptype.
func (s *Server) typeInUse(ptype string) bool {
	for _, p := range s.set.Providers() {
		if p.Type == ptype && len(s.set.UsedByRoles(p.ID)) > 0 {
			return true
		}
	}
	return false
}

// GET /api/provider-types → {type: {family, capabilities}} for every
// provider type of the capability table (the provider dialog's options;
// the API-key types' rows, whose views carry neither). Static.
func (s *Server) getProviderTypes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, ProviderTypeViews())
}

// POST /api/providers/{id}/reset-credits: no such action — 409
// provider.capability_unavailable for a type without reset credits (as
// before), else 405 request.method_not_allowed (the list is GET; using one
// is POST .../reset-credits/consume, codex_account.go).
func (s *Server) resetCredits(w http.ResponseWriter, r *http.Request) {
	if !s.requireSettings(w) {
		return
	}
	p, ok := s.providerOr404(w, r)
	if !ok {
		return
	}
	if !p.Caps().ResetCredits {
		capabilityUnavailable(w, p, capResetCredits)
		return
	}
	w.Header().Set("Allow", http.MethodGet)
	writeError(w, http.StatusMethodNotAllowed, "request.method_not_allowed", nil)
}
