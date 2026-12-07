// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// The account usage and the rate-limit reset credits of the subscription
// providers (oai-step7, task brief oai-brief-6 T7a; design 4.5):
//
//	GET  /api/providers/{id}/account                  (handlers_subscription.go) also asks for
//	                                                  the usage (planusage, without force)
//	POST /api/providers/{id}/account/refresh          "重新查询" → ProviderAccountView
//	GET  /api/providers/{id}/reset-credits            → ResetCreditsView
//	POST /api/providers/{id}/reset-credits/consume    ResetCreditConsumeRequest → ResetCreditConsumeView
//
// The usage comes from Deps.PlanUsage (internal/planusage: a snapshot per
// provider, read by the source its sign-in kind registers); the credits
// from Deps.CodexUsage (internal/codexusage, the Codex-compatible track).
// A type without the capability answers 409 provider.capability_unavailable
// (account_usage, reset_credits); an experimental type whose risk notice is
// not confirmed on this computer 409 settings.experimental_not_acked (also
// the sign-in, account, test and model routes: experimentalRefused); a
// provider that is not signed in 409 with why (its auth error, else
// provider.sign_in_required).
//
// Using a reset credit spends something of the user's: consumeResetCredit
// is the one place in LectureFlow that calls
// codexusage.(*Client).ConsumeResetCredit (TestConsumeResetCreditHasOneCaller
// keeps it so), only for the user's own POST, never by itself, never again
// after a failure (the page's "重试" is the user's next POST with the same
// redeem_request_id). A failure after the request may have reached the
// service (codexusage.Error.MaybeSent) is answered as unknown
// (codexusage.consume_unknown) and the usage is read again; a later refusal
// of the service (codexusage.KindRejected) for the same redeem_request_id is
// unknown too, never "refused" (R115: a refused token, a limit or the
// protection's page keep their own codes), until an answer settles that
// request: reset or already_redeemed, not nothing_to_reset or no_credit,
// which cannot say whether the earlier try used a credit. Consumes run one
// at a time, apart from the page's connection; one whose turn comes after
// the provider was signed out, deleted or its notice withdrawn sends
// nothing. Each outcome is logged with the provider's id and the code only.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/codexusage"
	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/resources"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
)

// PlanUsageService holds the subscription providers' account usage
// snapshots (*planusage.Service; Deps.PlanUsage). An interface so tests can
// fake it.
type PlanUsageService interface {
	Get(providerID string) (model.PlanUsage, bool)
	LastError(providerID string) *model.ErrorInfo
	Refresh(ctx context.Context, p model.Provider, force bool) (model.PlanUsage, error)
	Expire(providerID string)
	Forget(providerID string)
}

// Narrower interface for the follow-up to a local confirmation. A backend
// without a generation boundary cannot act on a possibly newer login.
type pinnedPlanUsage interface {
	Pin(context.Context, string) context.Context
	IfCurrent(context.Context, string, func()) bool
	ExpireCurrent(context.Context, string) bool
}

var _ PlanUsageService = (*planusage.Service)(nil)

// Capability names of codeCapabilityUnavailable (oai-step7).
const capAccountUsage = "account_usage" // capabilities.account_usage plan_windows: the usage can be read

// codeSignInRequired: the provider has no sign-in to read its account with
// (and its state carries no more specific error).
const codeSignInRequired = "provider.sign_in_required"

var codexAccountCodes = map[string]errDef{
	codeSignInRequired: {"提供商「{provider}」尚未登录：请先在设置页的“提供商”中登录", []string{"provider"}},
}

func init() {
	v3Routes = append(v3Routes, func(s *Server, h func(string, http.HandlerFunc)) {
		h("POST /api/providers/{id}/account/refresh", s.refreshProviderAccount)
	})
	for code, def := range codexAccountCodes {
		if _, dup := errorCatalog[code]; dup {
			panic("error code defined twice: " + code)
		}
		errorCatalog[code] = def
	}
}

// How long a route waits for the usage query it started (the query goes on
// after that and its answer reaches the page as SSE "changed"
// provider_usage): briefly for the page that opens, longer for "重新查询"
// and after a reset credit.
const (
	accountViewWait    = 4 * time.Second
	accountRefreshWait = 20 * time.Second
	// consumeTimeout bounds the consume request and the reading after it,
	// apart from the page's connection: a page closed meanwhile does not
	// cut the request short (its outcome would become unknown).
	consumeTimeout = 30 * time.Second
)

// ---- the risk confirmation ----

// experimentalAcked reports whether p may be used here: always for a type
// that is not experimental; for an experimental one only while its current
// risk notice is confirmed on this computer.
func (s *Server) experimentalAcked(p model.Provider) bool {
	if !p.Caps().Experimental || s.set == nil {
		return true
	}
	ok, err := s.set.ExperimentalAcked(p.Type)
	return err == nil && ok
}

// experimentalRefused answers 409 settings.experimental_not_acked for a
// provider of an experimental type whose risk notice is not confirmed here
// (true: answered).
func (s *Server) experimentalRefused(w http.ResponseWriter, p model.Provider) bool {
	if s.experimentalAcked(p) {
		return false
	}
	writeError(w, http.StatusConflict, settings.CodeExperimentalNotAcked, nil)
	return true
}

// notAckedAuthView is the account of such a provider: "confirm the risk
// notice again" (subauth.experimental_not_acked), not "sign in again".
func notAckedAuthView(p model.Provider) ProviderAuthView {
	info := (&subauth.Error{Kind: subauth.KindNotAcked, ProviderID: p.ID, ProviderType: p.Type}).Info()
	return ProviderAuthView{State: AuthStateError, Error: &info}
}

// resumeAwaitingSignIn ends the provider_auth wait of the providers of type
// ptype (the risk notice was confirmed again: their requests may go on; the
// scheduler first lets one job try, D28).
func (s *Server) resumeAwaitingSignIn(ptype string) {
	if s.sc == nil || s.set == nil {
		return
	}
	waits := s.sc.ProviderWaits()
	for _, p := range s.set.Providers() {
		if w, ok := waits[p.ID]; ok && p.Type == ptype && w.Reason == model.WaitProviderAuth {
			s.sc.ResumeProvider(p.ID)
		}
	}
}

// ---- the usage snapshots ----

// usageGet is the snapshots' getter (nil without a PlanUsageService).
func (s *Server) usageGet() func(string) (model.PlanUsage, bool) {
	if s.usage == nil {
		return nil
	}
	return s.usage.Get
}

// planUsageView is p's plan usage from the snapshots (memory only; see
// resources.PlanUsageFrom), with the last query's failure when withError.
func (s *Server) planUsageView(p model.Provider, withError bool) *resources.PlanUsage {
	v := resources.PlanUsageFrom(p, s.usageGet())
	if v != nil && withError && s.usage != nil && p.Caps().AccountUsage == model.UsagePlanWindows {
		v.Error = s.usage.LastError(p.ID)
	}
	return v
}

// accountReadMaxAge: GET .../account does not ask for the usage while the
// provider's last active answer is at most this old (R115: otherwise a page
// that rereads the account on every SSE provider_usage of the passive
// values would turn the reads into a query every MinInterval while jobs
// run). "重新查询" (POST .../account/refresh) is not bound by it.
const accountReadMaxAge = 5 * time.Minute

// freshActiveUsage reports whether p's snapshot holds an active answer
// fetched at most accountReadMaxAge ago and not marked stale by a failed
// query since (memory only).
func (s *Server) freshActiveUsage(providerID string) bool {
	if s.usage == nil {
		return false
	}
	u, ok := s.usage.Get(providerID)
	if !ok || u.Passive || u.Stale || u.FetchedAt.IsZero() {
		// R115: after a failed query the read asks again (within
		// planusage's MinInterval), not only after five minutes
		return false
	}
	d := s.now().Sub(u.FetchedAt)
	return d >= 0 && d <= accountReadMaxAge
}

// forgetUsage drops p's snapshot (a sign-out, a deletion).
func (s *Server) forgetUsage(providerID string) {
	if s.usage != nil {
		s.usage.Forget(providerID)
	}
}

// signedIn reports whether auth is a sign-in the account can be read with.
func signedIn(auth ProviderAuthView) bool { return auth.State == AuthStateSignedIn }

// signInRequired is the 409 of a route that needs p signed in: auth's own
// error when it has one (expired, unreadable, …), else
// provider.sign_in_required.
func signInRequired(p model.Provider, auth ProviderAuthView) error {
	if auth.Error != nil {
		return &httpError{status: http.StatusConflict, info: *auth.Error}
	}
	return apiErr(http.StatusConflict, codeSignInRequired, map[string]any{"provider": p.Name})
}

// refreshUsage asks for p's usage (only a provider whose usage has an
// active query, CanQueryPlanUsage, that is signed in and has a source) and
// waits at most wait for the answer; the query goes on after that. Its
// outcome is in the snapshot and LastError. It reports false when p has
// nothing to read (planusage.ErrNoSource; the Claude Code CLI's windows only
// come with its answers).
func (s *Server) refreshUsage(ctx context.Context, p model.Provider, force bool, wait time.Duration) bool {
	if s.usage == nil || !p.Caps().CanQueryPlanUsage() {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	_, err := s.usage.Refresh(ctx, p, force)
	return !errors.Is(err, planusage.ErrNoSource)
}

// accountViewOf is ProviderAccountView with p's account auth already read.
func (s *Server) accountViewOf(ctx context.Context, p model.Provider, auth ProviderAuthView) ProviderAccountView {
	v := ProviderAccountView{Auth: auth, PlanUsage: resources.PlanUsageOf(p), Wait: s.waitView(p.ID)}
	if signedIn(auth) {
		v.PlanUsage = s.planUsageView(p, true)
	}
	if v.PlanUsage == nil {
		v.PlanUsage = &resources.PlanUsage{}
	}
	if lb := s.loginBackend(p); lb != nil {
		if l, err := lb.LoginView(ctx, p); err == nil && l.State != LoginStateIdle {
			v.Login = &l
		}
	}
	return v
}

// Build from a fresh account read after a potentially blocking lookup, then
// revalidate the auth snapshot after copying the cache. Never return a view
// assembled across a replacement. Same-login detail changes can also cause
// a harmless retry by the page.
func (s *Server) writeAccountView(w http.ResponseWriter, r *http.Request, p model.Provider, initial ProviderAuthView) {
	if !p.Caps().CanQueryPlanUsage() {
		writeJSON(w, http.StatusOK, s.accountViewOf(r.Context(), p, initial))
		return
	}
	current := s.authView(r.Context(), p)
	view := s.accountViewOf(r.Context(), p, current)
	after := s.authView(r.Context(), p)
	if !reflect.DeepEqual(current, after) {
		writeError(w, http.StatusConflict, codeSignInRequired, map[string]any{"provider": p.Name})
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// POST /api/providers/{id}/account/refresh: "重新查询" — read the account
// usage now (force; not twice within planusage.ForceMinInterval) →
// ProviderAccountView. A failed query is 200 too: plan_usage.error says why,
// plan_usage.stale is set when an older answer is shown. 409
// provider.capability_unavailable {capability: account_usage} (no usage to
// query: also the Claude Code CLI, passive only, refused before its sign-in
// is read so that no CLI check starts), settings.experimental_not_acked, the
// sign-in's error or provider.sign_in_required; 503 server.unavailable
// {service: account_usage}.
func (s *Server) refreshProviderAccount(w http.ResponseWriter, r *http.Request) {
	if !s.requireSettings(w) {
		return
	}
	p, ok := s.providerOr404(w, r)
	if !ok {
		return
	}
	if !p.Caps().CanQueryPlanUsage() {
		capabilityUnavailable(w, p, capAccountUsage)
		return
	}
	if s.experimentalRefused(w, p) {
		return
	}
	if s.usage == nil {
		writeError(w, http.StatusServiceUnavailable, "server.unavailable", map[string]any{"service": capAccountUsage})
		return
	}
	auth := s.authView(r.Context(), p)
	if !signedIn(auth) {
		s.fail(w, r, signInRequired(p, auth))
		return
	}
	if !s.refreshUsage(r.Context(), p, true, accountRefreshWait) {
		capabilityUnavailable(w, p, capAccountUsage)
		return
	}
	if r.Context().Err() != nil {
		return
	}
	s.writeAccountView(w, r, p, auth)
}

// ---- reset credits ----

// One random handle per provider and live login, shared by every list from
// that login. No account identifiers or credentials are stored here.
type creditAccountBindings struct {
	mu         sync.Mutex
	byProvider map[string]listedCreditLogin
}

type listedCreditLogin struct {
	handle CreditAccountBinding
	login  <-chan struct{}
}

func creditLoginLive(login <-chan struct{}) bool {
	if login == nil {
		return false
	}
	select {
	case <-login:
		return false
	default:
		return true
	}
}

func (b *creditAccountBindings) issue(provider string, login <-chan struct{}) CreditAccountBinding {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !creditLoginLive(login) {
		return "" // an old list finished after a sign-out or a replacement
	}
	prev := b.byProvider[provider]
	if prev.login == login {
		return prev.handle
	}
	if creditLoginLive(prev.login) {
		return "" // never displace a live entry with a different list's login
	}
	if b.byProvider == nil {
		b.byProvider = make(map[string]listedCreditLogin)
	}
	for id, item := range b.byProvider {
		if !creditLoginLive(item.login) {
			delete(b.byProvider, id)
		}
	}
	var nonce [32]byte
	rand.Read(nonce[:])
	handle := CreditAccountBinding(hex.EncodeToString(nonce[:]))
	b.byProvider[provider] = listedCreditLogin{handle: handle, login: login}
	return handle
}

func (b *creditAccountBindings) resolve(provider string, handle CreditAccountBinding) <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	item := b.byProvider[provider]
	if item.handle != handle || !creditLoginLive(item.login) {
		return nil
	}
	return item.login
}

var errCreditPrecondition = apiErr(http.StatusPreconditionFailed, codexusage.CodeInvalidRequest, nil)

type creditConfirmation struct {
	ResetCreditConsumeRequest
	ctx    context.Context
	listed <-chan struct{}
}

// Capture the entry login before decoding. A list handle can narrow this
// confirmation to its issuing login, never widen it to a replacement.
func (p *creditConfirmation) read(w http.ResponseWriter, r *http.Request, id string, c *codexusage.Client, bindings *creditAccountBindings) error {
	ctx, pinErr := c.PinCreditLogin(r.Context())
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p.ResetCreditConsumeRequest); err != nil {
		if errors.Is(err, errCreditPrecondition) {
			return errCreditPrecondition
		}
		return apiErr(http.StatusBadRequest, "request.bad_json", nil)
	}
	if dec.Decode(&struct{}{}) != io.EOF {
		return apiErr(http.StatusBadRequest, "request.bad_json", nil)
	}
	if p.AccountBinding != "" {
		p.listed = bindings.resolve(id, p.AccountBinding)
		if p.listed == nil || errors.Is(pinErr, codexauth.ErrLoginChanged) {
			return errCreditPrecondition
		}
		if pinErr == nil {
			ctx = codexusage.WithCreditLogin(ctx, p.listed)
		}
	}
	p.ctx = ctx
	return codexHTTPError(pinErr)
}

// codexClient is the account client of p (nil: none).
func (s *Server) codexClient(p model.Provider) *codexusage.Client {
	if s.codex == nil {
		return nil
	}
	return s.codex(p)
}

// resetCreditsProvider is the provider of a reset credit route with its
// account client; it has answered when ok is false. A POST captures its login
// before either the account view or its request body can wait.
func (s *Server) resetCreditsProvider(w http.ResponseWriter, r *http.Request, post *creditConfirmation) (model.Provider, *codexusage.Client, bool) {
	if !s.requireSettings(w) {
		return model.Provider{}, nil, false
	}
	p, ok := s.providerOr404(w, r)
	if !ok {
		return p, nil, false
	}
	if !p.Caps().ResetCredits {
		capabilityUnavailable(w, p, capResetCredits)
		return p, nil, false
	}
	if s.experimentalRefused(w, p) {
		return p, nil, false
	}
	c := s.codexClient(p)
	if c == nil {
		writeError(w, http.StatusServiceUnavailable, "server.unavailable", map[string]any{"service": capResetCredits})
		return p, nil, false
	}
	var postErr error
	if post != nil {
		if cache, ok := s.usage.(pinnedPlanUsage); ok {
			r = r.WithContext(cache.Pin(r.Context(), p.ID))
		}
		postErr = post.read(w, r, p.ID, c, &s.creditBindings)
		if errors.Is(postErr, errCreditPrecondition) {
			s.fail(w, r, postErr)
			return p, nil, false
		}
	}
	if auth := s.authView(r.Context(), p); !signedIn(auth) {
		if post != nil && post.listed != nil && !creditLoginLive(post.listed) {
			s.fail(w, r, errCreditPrecondition)
			return p, nil, false
		}
		s.fail(w, r, signInRequired(p, auth))
		return p, nil, false
	}
	if postErr != nil {
		s.fail(w, r, postErr)
		return p, nil, false
	}
	return p, c, true
}

// codexHTTPError is an account client's error as the routes answer it, with
// its codexusage.* code: 409 sign in again or refused by the service, 503
// the service cannot be reached now, 502 its protection stopped the request
// or its answer cannot be read, 400 an argument that cannot be sent.
func codexHTTPError(err error) error {
	var ce *codexusage.Error
	if !errors.As(err, &ce) {
		return err
	}
	status := http.StatusBadGateway
	switch ce.Kind {
	case codexusage.KindSignIn, codexusage.KindRejected:
		status = http.StatusConflict
	case codexusage.KindTemporary:
		status = http.StatusServiceUnavailable
	case codexusage.KindInvalid:
		status = http.StatusBadRequest
	}
	return &httpError{status: status, info: ce.Info()}
}

// GET /api/providers/{id}/reset-credits → ResetCreditsView (as the service
// lists them; nothing is used).
func (s *Server) listResetCredits(w http.ResponseWriter, r *http.Request) {
	p, c, ok := s.resetCreditsProvider(w, r, nil)
	if !ok {
		return
	}
	rc, err := c.ResetCredits(r.Context())
	if err != nil {
		s.fail(w, r, codexHTTPError(err))
		return
	}
	v := resetCreditsView(rc)
	v.AccountBinding = s.creditBindings.issue(p.ID, rc.Login)
	if v.AccountBinding == "" {
		s.fail(w, r, errCreditPrecondition)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// resetCreditsView converts the service's list: the soonest to expire
// first, those without an expiry last (codexusage's order, kept stable).
func resetCreditsView(rc codexusage.ResetCredits) ResetCreditsView {
	v := ResetCreditsView{Available: rc.Available, AvailableExact: rc.AvailableExact, TotalEarnedKnown: rc.TotalEarnedKnown,
		Credits: make([]ResetCreditView, 0, len(rc.Credits))}
	if rc.TotalEarnedKnown {
		n := rc.TotalEarned
		v.TotalEarned = &n
	}
	credits := append([]codexusage.ResetCredit(nil), rc.Credits...)
	sort.SliceStable(credits, func(i, j int) bool {
		a, b := credits[i].ExpiresAt, credits[j].ExpiresAt
		switch {
		case a == nil:
			return false
		case b == nil:
			return true
		}
		return a.Before(*b)
	})
	for _, c := range credits {
		cv := ResetCreditView{ID: c.ID, Type: c.Type, Status: c.Status, Title: c.Title, Description: c.Description}
		if !c.GrantedAt.IsZero() {
			cv.GrantedAt = c.GrantedAt.UTC().Format(time.RFC3339)
		}
		if c.ExpiresAt != nil {
			cv.ExpiresAt = c.ExpiresAt.UTC().Format(time.RFC3339)
		}
		v.Credits = append(v.Credits, cv)
	}
	return v
}

// uuidShaped reports whether s looks like a UUID (8-4-4-4-12 hex digits).
func uuidShaped(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return false
			}
		}
	}
	return true
}

// unknownKeys remembers the redeem request ids whose consume ended with an
// unknown outcome (per provider), so that a retry's 4xx is unknown too,
// until an answer settles the request (reset or already_redeemed).
type unknownKeys struct {
	mu sync.Mutex
	m  map[string]time.Time
}

// unknownKeysKeep bounds how long and how many ids are remembered.
const (
	unknownKeysKeep = 24 * time.Hour
	unknownKeysMax  = 256
)

func unknownKey(providerID, key string) string { return providerID + "\x00" + strings.ToLower(key) }

func (u *unknownKeys) mark(providerID, key string, now time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.m == nil {
		u.m = map[string]time.Time{}
	}
	for k, at := range u.m {
		if now.Sub(at) > unknownKeysKeep || len(u.m) >= unknownKeysMax {
			delete(u.m, k)
		}
	}
	u.m[unknownKey(providerID, key)] = now
}

func (u *unknownKeys) has(providerID, key string, now time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	at, ok := u.m[unknownKey(providerID, key)]
	return ok && now.Sub(at) <= unknownKeysKeep
}

func (u *unknownKeys) clear(providerID, key string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.m, unknownKey(providerID, key))
}

// POST /api/providers/{id}/reset-credits/consume {redeem_request_id,
// credit_id?, account_binding?}: use one reset credit — only because the user confirmed it on
// the page → ResetCreditConsumeView. After reset and already_redeemed the
// provider's wait ends (one job tries first), then the usage is read again
// with a time limit of its own; after nothing_to_reset the usage is read
// again; plan_usage_refreshed says whether that reading answered in time.
// 400 request.bad_param {name: redeem_request_id} (not a UUID),
// codexusage.invalid_request; 412 codexusage.invalid_request (the supplied
// account binding does not identify this login); 409 codexusage.sign_in_needed,
// codexusage.rejected; 502 codexusage.consume_unknown (whether a credit was
// used is not known: the usage is read again in the background; a retry
// with the same redeem_request_id should not use a second one),
// codexusage.blocked, codexusage.bad_answer; 503 codexusage.temporary
// (nothing was used). Never sent again by itself. The outcome is logged
// (the provider's id, the result code, windows_reset) without the credit,
// the redeem request id or the account.
func (s *Server) consumeResetCredit(w http.ResponseWriter, r *http.Request) {
	var in creditConfirmation
	p, c, ok := s.resetCreditsProvider(w, r, &in)
	if !ok {
		return
	}
	key, credit := strings.TrimSpace(in.RedeemRequestID), strings.TrimSpace(in.CreditID)
	if !uuidShaped(key) {
		writeError(w, http.StatusBadRequest, "request.bad_param", map[string]any{"name": "redeem_request_id"})
		return
	}
	// Keep the entry login while waiting, even if the page disconnects.
	s.consumeMu.Lock()
	defer s.consumeMu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(in.ctx), consumeTimeout)
	defer cancel()
	// R115: while this one waited for the one before, the provider may have
	// been deleted, signed out or its notice withdrawn: then nothing is sent
	allowedErr := s.consumeStillAllowed(ctx, p)
	if in.listed != nil && !creditLoginLive(in.listed) {
		s.fail(w, r, errCreditPrecondition)
		return
	}
	if allowedErr != nil {
		s.fail(w, r, allowedErr)
		return
	}
	afterUnknown := s.unknown.has(p.ID, key, s.now()) // a retry of an attempt whose outcome was unknown
	res, err := c.ConsumeResetCredit(ctx, key, credit)
	if err != nil {
		var ce *codexusage.Error
		// unknown: the request may have reached the service, or a retry of
		// an attempt whose outcome was unknown was refused by the service
		// (KindRejected only: a refused token, a limit or the protection's
		// page keep their own codes)
		if errors.As(err, &ce) && (ce.MaybeSent || ce.Kind == codexusage.KindRejected && afterUnknown) {
			s.unknown.mark(p.ID, key, s.now())
			slog.Warn("reset credit: outcome unknown", "provider_id", p.ID, "code", codexusage.CodeConsumeUnknown)
			s.rereadUsageLater(ctx, p)
			writeErrorInfo(w, http.StatusBadGateway, model.ErrorInfo{Code: codexusage.CodeConsumeUnknown, Params: map[string]any{}})
			return
		}
		if in.listed != nil && errors.Is(err, codexauth.ErrLoginChanged) {
			s.fail(w, r, errCreditPrecondition)
			return
		}
		herr := codexHTTPError(err)
		var he *httpError
		if errors.As(herr, &he) {
			if afterUnknown {
				// the attempt before may have used a credit: this one was
				// only not sent, or refused
				slog.Warn("reset credit: not sent or refused", "provider_id", p.ID, "code", he.info.Code, "after_unknown", true)
			} else {
				slog.Warn("reset credit: not used", "provider_id", p.ID, "code", he.info.Code)
			}
		}
		s.fail(w, r, herr)
		return
	}
	if res.Code == codexusage.ConsumeReset || res.Code == codexusage.ConsumeAlreadyRedeemed {
		// Only these settle the request (a credit used now, or before);
		// nothing_to_reset and no_credit cannot say whether an earlier try
		// with an unknown outcome used one (the dialog keeps it unknown
		// too), so a later refusal of the same id stays unknown.
		s.unknown.clear(p.ID, key)
	}
	slog.Info("reset credit: result", "provider_id", p.ID, "code", res.Code,
		"windows_reset_known", res.WindowsResetKnown, "windows_reset", res.WindowsReset)
	var resume func(string)
	if s.sc != nil {
		resume = s.sc.ResumeProvider
	}
	refreshed := s.afterCreditUsage(ctx, p, res.Code, resume)
	out := ResetCreditConsumeView{Code: res.Code, CreditID: res.CreditID, WindowsResetKnown: res.WindowsResetKnown,
		PlanUsage: s.planUsageView(p, true), PlanUsageRefreshed: refreshed}
	if cache, ok := s.usage.(pinnedPlanUsage); !ok || !cache.IfCurrent(ctx, p.ID, nil) {
		out.PlanUsage = resources.PlanUsageOf(p)
		out.PlanUsageRefreshed = false
	}
	if res.WindowsResetKnown {
		n := res.WindowsReset
		out.WindowsReset = &n
	}
	if out.PlanUsage == nil {
		out.PlanUsage = &resources.PlanUsage{}
	}
	writeJSON(w, http.StatusOK, out)
}

// afterCreditUsage makes only the local follow-up decision. The consume
// request is neither run nor repeated here.
func (s *Server) afterCreditUsage(ctx context.Context, p model.Provider, code string, resume func(string)) bool {
	switch code {
	case codexusage.ConsumeReset, codexusage.ConsumeAlreadyRedeemed:
		if resume != nil {
			if cache, ok := s.usage.(pinnedPlanUsage); ok {
				cache.IfCurrent(ctx, p.ID, func() { resume(p.ID) })
			}
		}
		fallthrough
	case codexusage.ConsumeNothingToReset:
		return s.rereadUsage(ctx, p)
	}
	return false
}

// consumeStillAllowed checks p again once the consume's turn came: it
// still exists, its notice is confirmed here, it is signed in.
func (s *Server) consumeStillAllowed(ctx context.Context, p model.Provider) error {
	cur, ok := s.set.Provider(p.ID)
	if !ok {
		return apiErr(http.StatusNotFound, "provider.not_found", nil)
	}
	if cur.Type != p.Type || !cur.Caps().ResetCredits {
		return apiErr(http.StatusConflict, codeCapabilityUnavailable, map[string]any{"provider": cur.Name, "capability": capResetCredits})
	}
	if !s.experimentalAcked(cur) {
		return apiErr(http.StatusConflict, settings.CodeExperimentalNotAcked, nil)
	}
	if auth := s.authView(ctx, cur); !signedIn(auth) {
		return signInRequired(cur, auth)
	}
	return nil
}

// rereadUsage reads p's usage again after a reset credit (whatever the
// intervals: planusage Expire), with its own time limit
// (accountRefreshWait), apart from the consume's. It reports whether the
// reading answered in time (false: plan_usage is what was known before,
// stale with the reason when the reading failed).
func (s *Server) rereadUsage(parent context.Context, p model.Provider) bool {
	cache, ok := s.usage.(pinnedPlanUsage)
	if !ok || p.Caps().AccountUsage != model.UsagePlanWindows || !cache.ExpireCurrent(parent, p.ID) {
		return false
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), accountRefreshWait)
	defer cancel()
	u, err := s.usage.Refresh(ctx, p, true)
	return err == nil && u.Available && cache.IfCurrent(ctx, p.ID, nil) // R115: an answer that brought no usage is no refresh
}

// rereadUsageLater is rereadUsage in the background (the answer of an
// unknown outcome does not wait for it; the page learns of the new usage by
// SSE "changed" provider_usage).
func (s *Server) rereadUsageLater(ctx context.Context, p model.Provider) {
	if s.usage == nil {
		return
	}
	go s.rereadUsage(ctx, p)
}
