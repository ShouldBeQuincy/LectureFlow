// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/codexusage"
	"lectureflow/internal/model"
)

// The Codex dialect of the Responses wire ("Codex Compatibility
// (Experimental)", model.ProviderCodexCompat; oai-brief-4 T6b). It is the
// protocol of the open-source Codex client as codex-subscription-protocol
// describes it (upstream 06d76ee7; written from that description, no code
// copied; UPSTREAM.md lists the sources and the assumptions). It shares no
// identity with the official dialect: other endpoints, other headers, its
// own sign-in (a generation-bound reader on top of SubscriptionAuth), and none of
// its headers ever goes to api.openai.com nor any official header to
// chatgpt.com.
//
//   - POST https://chatgpt.com/backend-api/codex/responses, streamed (the
//     parser of responses_stream.go);
//   - GET https://chatgpt.com/backend-api/codex/models?client_version=<the
//     LectureFlow version as MAJOR.MINOR.PATCH> (the catalog);
//   - headers, each request: Authorization: Bearer <token>,
//     Chatgpt-Account-Id: <the sign-in's account id> (sensitive: never
//     logged — the debug log leaves it out — never in an error),
//     Originator: lectureflow, User-Agent: LectureFlow/<version> (<os>;
//     <arch>) (codexusage.UserAgent; never another client's name or
//     version); the POST adds Content-Type: application/json and Accept:
//     text/event-stream. Nothing else: no session or thread id, no version
//     header, no attestation, no x-openai-codex-luna-reserve, no cookie;
//   - body: model, instructions (the system prompt byte for byte), input
//     (one user message), stream: true, store: false, tools: [], and when
//     asked for: reasoning {effort} (the capability table says per_model;
//     the levels come from the cached catalog; "ultra" and "persistent",
//     which the open-source client maps to other values, are never sent),
//     text.format (off, as on the official dialect, until confirmed);
//   - failures: usage_limit_reached (and the other used-up quotas) is
//     respClassPlanLimit with the service's resets_at (an integral float
//     taken too) — sched.PlanLimit, not throttling; a quota without a reset
//     time has its own code (llm.codex.quota_exhausted); usage_not_included
//     and the workspace denials fail for good with codes of their own;
//     error.type classifies when error.code is one this dialect does not
//     know; HTTP 401 is renewed once; a Responses answer with
//     cf-mitigated: challenge (checked before reading the body, except that
//     a declared 200 event stream is an answer under R111; a 200 catalog
//     that parses is still the catalog) or a Cloudflare
//     block page (HTTP 403, no error
//     code) is respClassBlocked, permanent, with a text that says
//     LectureFlow does not get around it;
//   - eligible answers' x-codex-* headers go to a passive usage receiver
//     from SetPlanUsageLoginBinder. bindPlanUsage binds the admitted login
//     before the credential read and again at dispatch to stamp the attempt.
//     codexusage.FromHeaders supplies the model.PlanUsage. The request
//     continues if the receiver panics.

// SubscriptionAccount is the legacy account accessor. It is not sufficient
// to sign a request: the Codex wire requires codexRequestAuth instead.
type SubscriptionAccount interface {
	AccountID(ctx context.Context, providerID string) (string, error)
}

type codexRequestAuth interface {
	CodexLoginMarker(ctx context.Context, providerID string) (<-chan struct{}, error)
	CodexRequestCredentials(ctx context.Context, providerID string, login <-chan struct{}, rejected string) (codexauth.RequestCredentials, error)
}

// An immutable admission. Every queued attempt belongs to this login, never
// to the subsequently current login of the same provider (even same user).
type codexSession struct {
	source codexRequestAuth
	id     string
	login  <-chan struct{}
}

func admitCodex(ctx context.Context, source codexRequestAuth, id string) (*codexSession, error) {
	login, err := authCall(ctx, subAuthTimeout, func(ctx context.Context) (<-chan struct{}, error) {
		return source.CodexLoginMarker(ctx, id)
	})
	if err != nil {
		return nil, err
	}
	s := &codexSession{source: source, id: id, login: login}
	return s, s.check()
}

func (s *codexSession) check() error {
	if s.login != nil {
		select {
		case <-s.login:
		default:
			return nil
		}
	}
	return codexauth.ErrLoginChanged
}

func (s *codexSession) read(ctx context.Context, timeout time.Duration, rejected string) (codexauth.RequestCredentials, error) {
	if err := s.check(); err != nil {
		return codexauth.RequestCredentials{}, err
	}
	g, err := authCall(ctx, timeout, func(ctx context.Context) (codexauth.RequestCredentials, error) {
		return s.source.CodexRequestCredentials(ctx, s.id, s.login, rejected)
	})
	if s.check() != nil { // retirement wins even over a temporary read failure
		return codexauth.RequestCredentials{}, codexauth.ErrLoginChanged
	}
	if err != nil {
		return codexauth.RequestCredentials{}, err
	}
	if g.Login == nil || g.Login.Done() != s.login {
		return codexauth.RequestCredentials{}, codexauth.ErrLoginChanged
	}
	return g, nil
}

// The Codex dialect's endpoints (codex-subscription-protocol 2.1, 3).
const (
	codexResponsesURL = "https://chatgpt.com/backend-api/codex/responses"
	codexModelsURL    = "https://chatgpt.com/backend-api/codex/models"
	// codexOriginator: the originator header — LectureFlow's own name.
	codexOriginator = "lectureflow"
	codexAccountHdr = "Chatgpt-Account-Id"
)

// codexEffortNotOnWire are the reasoning levels a Codex catalog may declare
// that are not sent as reasoning.effort (codex-subscription-protocol 4: the
// open-source client maps "ultra" to another level and "persistent" to
// "disabled").
var codexEffortNotOnWire = map[string]bool{"ultra": true, "persistent": true}

// codexCodes maps the Codex endpoint's error codes (error.code or
// error.type, codex-subscription-protocol 2.7) to their class. HTTP 401 is
// respClassReauth whatever the code; a code not listed falls back on the
// status (classify).
var codexCodes = map[string]responsesErrClass{
	// The plan's usage, or a quota, is used up: not retried, not throttling.
	"usage_limit_reached":               respClassPlanLimit,
	"insufficient_quota":                respClassPlanLimit,
	"credit_balance_exhausted":          respClassPlanLimit,
	"organization_usage_limit_exceeded": respClassPlanLimit,
	// The account may not use this here: the plan does not include it, or
	// the workspace does not allow it.
	"usage_not_included":            respClassNotEligible,
	"invalid_workspace_selected":    respClassNotEligible,
	"codex_workspace_access_denied": respClassNotEligible,
	// Throttling and temporary failures (_unavailable codes are temporary
	// by classify's suffix rule: policy_capacity_unavailable).
	"rate_limit_exceeded":  respClassRateLimited,
	"slow_down":            respClassRateLimited,
	"server_error":         respClassTransient,
	"server_is_overloaded": respClassTransient,
	// Not sent again.
	"context_length_exceeded":       respClassPermanent,
	"model_not_found":               respClassPermanent,
	"invalid_prompt":                respClassPermanent,
	"cyber_policy":                  respClassPermanent,
	"bio_policy":                    respClassPermanent,
	"content_policy_violation":      respClassPermanent,
	"misalignment_policy_violation": respClassPermanent,
}

// codexNotIncluded: the code of respClassNotEligible that is not a
// workspace's denial (codex_codes.go gives each its own error code).
const codexNotIncluded = "usage_not_included"

// The application version the Codex dialect sends (SetAppVersion).
var appVersion atomic.Pointer[string]

// SetAppVersion sets the LectureFlow version the Codex-compatible requests
// name: in the User-Agent (codexusage.UserAgent) and, as MAJOR.MINOR.PATCH,
// in the catalog's client_version. "" or a value that is not a plain
// version string is "dev" (client_version 0.0.0). The application calls it
// once at start-up; safe for concurrent use.
func SetAppVersion(v string) { appVersion.Store(&v) }

func currentAppVersion() string {
	if p := appVersion.Load(); p != nil {
		return *p
	}
	return ""
}

// codexUserAgent is the User-Agent of the Codex dialect.
func codexUserAgent() string { return codexusage.UserAgent(currentAppVersion()) }

var semverPrefix = regexp.MustCompile(`^v?(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})`)

// codexClientVersion is the catalog's client_version: the LectureFlow
// version's MAJOR.MINOR.PATCH (a pre-release or build suffix left out, as
// the open-source client does with its own); "0.0.0" when the version has
// none (a development build). Never another client's version.
func codexClientVersion() string {
	m := semverPrefix.FindStringSubmatch(codexusage.CleanVersion(currentAppVersion()))
	if m == nil {
		return "0.0.0"
	}
	return m[1] + "." + m[2] + "." + m[3]
}

// newCodexResponsesDialect returns the Codex dialect. header returns the
// Authorization and Chatgpt-Account-Id headers of one request (the caller's
// sign-in, codexHeader); fields switches on the optional body fields.
func newCodexResponsesDialect(header func(ctx context.Context) (http.Header, error), fields responsesFields) *responsesDialect {
	return &responsesDialect{
		name:      "codex",
		kind:      dialectCodex,
		url:       codexResponsesURL,
		modelsURL: codexModelsURL + "?client_version=" + url.QueryEscape(codexClientVersion()),
		fixedAll:  http.Header{"Originator": {codexOriginator}, "User-Agent": {codexUserAgent()}},
		fixed:     http.Header{"Content-Type": {"application/json"}, "Accept": {"text/event-stream"}},
		header:    header,
		// The two of the user's sign-in; any other from the caller fails.
		allowHeaders: []string{"Authorization", codexAccountHdr},
		fields:       fields,
		codes:        codexCodes,
	}
}

// errNoUsableAccount: the sign-in gave an empty or malformed account id.
// Only a new sign-in can change that.
var errNoUsableAccount error = noUsableAccountError{}

type noUsableAccountError struct{}

func (noUsableAccountError) Error() string   { return "the sign-in gave no usable account id" }
func (noUsableAccountError) NeedsUser() bool { return true }

// maxAccountIDLen bounds an account id (a UUID in practice).
const maxAccountIDLen = 256

// usableAccountID: 1..maxAccountIDLen visible ASCII characters, no space.
func usableAccountID(id string) bool {
	return id != "" && len(id) <= maxAccountIDLen && usableToken(id)
}

// The only source of both private headers is a single checked group.
func (t *subToken) codexHeader(ctx context.Context) (http.Header, error) {
	var g codexauth.RequestCredentials
	var err error
	if t.codexNext != nil {
		g, t.codexNext = *t.codexNext, nil
		err = t.codex.check() // it may have queued after the renewal
	} else {
		g, err = t.codex.read(ctx, t.timeout, "")
	}
	switch {
	case err != nil:
		t.err = t.redacted(err)
	case !usableToken(g.AccessToken):
		t.err = errNoUsableToken
	case !usableAccountID(g.AccountID):
		t.err = errNoUsableAccount
	default:
		t.err = nil
		t.sent = g.AccessToken
		t.remember(g.AccessToken)
		t.remember(g.AccountID)
		return http.Header{"Authorization": {"Bearer " + g.AccessToken}, codexAccountHdr: {g.AccountID}}, nil
	}
	return nil, t.err
}

// Check after request construction and local hooks, at the last handoff to
// the HTTP client. A request already handed off retains its original usage
// receiver; it is never re-signed for a later login.
func (d *responsesDialect) do(hc *http.Client, req *http.Request) (*http.Response, error) {
	if d.stampUsage != nil {
		d.stampUsage()
	}
	if d.session != nil {
		if err := d.session.check(); err != nil {
			return nil, err
		}
	}
	if d.siwc != nil {
		if err := d.siwc.check(); err != nil {
			return nil, err
		}
	}
	return hc.Do(req)
}

// challenged reports an answer of the Codex endpoint that carries
// cf-mitigated: challenge (codexusage.ChallengeHeader). The Responses POST
// callers retain R111's exception for a declared 200 event stream. A 200
// without Content-Type remains blocked before any body inspection. Catalog
// and usage endpoints apply their own parsing rules. Always false for the
// official dialect.
func (d *responsesDialect) challenged(h http.Header) bool {
	return d.kind == dialectCodex && codexusage.ChallengeHeader(h)
}

// blockedFailure is the attemptErr (permanent) and failure of an answer of
// the bot protection with status.
func blockedFailure(status int) (*attemptErr, responsesFailure) {
	f := responsesFailure{class: respClassBlocked, status: status}
	return &attemptErr{kind: failStatus, status: status, body: f.describe(), permanent: true,
		err: fmt.Errorf("responses: HTTP %d (%s)", status, f.class)}, f
}

// codexBlocked reports an HTTP failure of the Codex endpoint that is the
// page of the service's bot protection (codexusage.BlockedPage) and carries
// no error code of the endpoint.
func codexBlocked(status int, h http.Header, body []byte, ef responsesErrorFields) bool {
	return ef.code == "" && ef.detail == "" && codexusage.BlockedPage(status, h, body)
}

// codexCatalog is the Codex catalog as the settings keep it: the listed
// models by priority (the lowest first; those without one after, in the
// service's order), each with the reasoning levels that go on the wire.
func codexCatalog(models []responsesModel) []model.CatalogModel {
	ms := append([]responsesModel(nil), models...)
	sort.SliceStable(ms, func(i, j int) bool {
		ar, br := model.ModelRisk(ms[i].slug, ms[i].modelSpecialty) != "", model.ModelRisk(ms[j].slug, ms[j].modelSpecialty) != ""
		if ar != br {
			return !ar
		}
		a, b := ms[i].priority, ms[j].priority
		switch {
		case a == nil:
			return false
		case b == nil:
			return true
		}
		return *a < *b
	})
	out := make([]model.CatalogModel, 0, len(ms))
	for _, m := range ms {
		cm := catalogModel(m)
		cm.ServiceTiers = m.serviceTiers
		cm.EffortLevels = nil
		for _, l := range m.reasoningLevels {
			if !codexEffortNotOnWire[l] {
				cm.EffortLevels = append(cm.EffortLevels, l)
			}
		}
		out = append(out, cm)
	}
	return out
}

// Bind before reading credentials, so an unbound read can never publish to
// a new usage generation. At actual handoff stamp the outgoing observation
// order; do checks the original login again after binding. Expiring just the
// usage window never requires fetching a second group. An already handed-off
// answer keeps that receiver even if another request or login starts.
func (c *HTTPClient) bindPlanUsage(d *responsesDialect, providerID string) {
	b := &planUsageBinding{c: c, providerID: providerID}
	if d.session != nil {
		b.login = d.session.login // immutable for this admission, including all its attempts
	}
	read := d.header
	d.header = func(ctx context.Context) (http.Header, error) {
		b.bind()
		return read(ctx)
	}
	d.stampUsage = b.bind
	d.observe = b.observe
}

// An event stream or a classified endpoint error may carry a usage sample;
// redirect and challenge pages must never enter even the observer callback.
func (d *responsesDialect) observeEndpoint(status int, h http.Header, class responsesErrClass, streamOK bool) {
	if d.observe != nil && (status == http.StatusOK && streamOK || status >= 400 && class != respClassNone && class != respClassBlocked) {
		d.observe(status, h)
	}
}

// planUsageBinding is the receiver of one Codex request's current attempt.
type planUsageBinding struct {
	c          *HTTPClient
	providerID string
	login      <-chan struct{} // immutable, never read back from the current provider
	mu         sync.Mutex
	sink       func(model.PlanUsage) // bound for this attempt; nil = drop
}

func (b *planUsageBinding) recoverSink() {
	if recover() != nil {
		slog.Warn("llm: the plan usage sink panicked; the request goes on", "provider_id", b.providerID)
	}
}

// bind replaces the receiver without reading credentials. Its own generation
// check remains in effect if a response arrives after a reset.
func (b *planUsageBinding) bind() {
	b.c.subMu.RLock()
	binder := b.c.planBinder
	b.c.subMu.RUnlock()
	var sink func(model.PlanUsage)
	if binder != nil {
		func() {
			defer b.recoverSink()
			sink, _ = binder(b.providerID, b.login)
		}()
	}
	b.mu.Lock()
	b.sink = sink
	b.mu.Unlock()
}

// observe is the dialect's observe hook: the answer's usage to the receiver
// bound for the attempt that got it.
func (b *planUsageBinding) observe(_ int, h http.Header) {
	b.mu.Lock()
	sink := b.sink
	b.mu.Unlock()
	if sink == nil {
		return
	}
	if u, ok := codexusage.FromHeaders(h, time.Now()); ok {
		defer b.recoverSink()
		sink(u)
	}
}
