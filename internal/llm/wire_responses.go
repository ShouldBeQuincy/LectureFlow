// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/tariff"
)

// The model.WireResponses wire: OpenAI's Responses API as the two ChatGPT
// integrations speak it (model.ProviderChatGPTPlan, model.ProviderCodexCompat;
// each with its own endpoint, headers and sign-in, never mixed). These three
// are the entries wire.go dispatches to.
//
// Both tracks are wired, each with its own dialect: the official one
// (model.TrackOf == model.TrackSIWC: "Use your ChatGPT plan", OpenAI's Sign
// in with ChatGPT; responses.go) and the Codex one (model.TrackCodex: "Codex
// Compatibility (Experimental)"; responses_codex.go has its rules — address,
// headers, body, error codes, the passive usage of its x-codex-* headers).
// Every request fails with CodeWireUnavailable while no SubscriptionAuth is
// set, and a Codex request also while the source lacks grouped reads bound
// to a login marker. A request never falls back from one track to the
// other.
//
// A request (runResponses, runResponsesWith, responses_attempt.go) does
// what Complete does for the two older wires, with the official dialect's
// rules where they differ (the Codex dialect's differences are listed in
// responses_codex.go; the rest below holds for both):
//
//   - the body is responsesDialect.buildBody's: the system prompt byte for
//     byte in instructions, the user part as the input, stream and store
//     false; reasoning only where the capability table says per_model, and
//     text.format not yet (responsesFields). An optional field the request
//     asks for that is not sent is listed in the call log's dropped; when it
//     is the role's reasoning effort the request fails for good instead
//     (CodeSubEffortUnsupported). In JSON mode without text.format the user
//     part ends with JSONInstruction, as on the Anthropic wire;
//   - the headers are Authorization (the sign-in's token, from
//     SubscriptionAuth, never provider.api_key) and Content-Type, nothing
//     else; no redirect is followed and no cookie jar is used (a 3xx is a
//     bad response); a call of SubscriptionAuth is bounded (subAuthTimeout)
//     and the text of its errors is never shown (authKind);
//   - every attempt holds an API pool slot, is logged in the call log, the
//     request events and (log_level debug) the debug log — never the token,
//     never the answer's body — and runs under the attempt timeout and the
//     idle timeout (at least MinIdleTimeout);
//   - a refused sign-in (respClassReauth) asks SubscriptionAuth.Rejected for
//     a new token — still holding the attempt's slot — announces the resend
//     as a retry with no wait (RequestBackoff, RetryIn 0) and sends the
//     request once more; a sign-in that needs the user is sched.ProviderAuth
//     (CodeSubSignInNeeded). One attempt thus holds its slot for at most the
//     attempt timeout plus min(subAuthTimeout = 60 s, the attempt timeout):
//     the token is fetched within the attempt timeout, the renewal after
//     the answer within its own bound (subToken.timeout);
//   - a used-up plan (respClassPlanLimit) is sched.PlanLimit
//     (CodeSubPlanLimit): not retried, not reported to the API pool as
//     throttling, never llm.rate_limited;
//   - both wait signals reach the API pool (ProviderWaitNoter) before the
//     attempt's slot is released (settleResponses) — a used-up plan whose
//     answer was read in full even when the request was cancelled meanwhile;
//   - an unsupported field and an account that may not use its plan fail for
//     good (CodeSubUnsupportedField, CodeSubNotEligible), so does any other
//     rejection (CodeSubRejected); temporary failures and ordinary
//     throttling take the transport retries of Complete (Backoff,
//     Retry-After);
//   - a truncated answer is sent once more one reasoning effort lower where
//     the model has a lower one (model.LowerEffort, the levels from the
//     provider's cached catalog), else it is llm.truncated; a refusal is
//     llm.refusal, a malformed answer llm.bad_response; an answer still
//     streaming when the attempt timeout runs out is llm.sub.time_limit
//     (CodeSubTimeLimit), permanent as llm.time_limit on the other wires;
//   - the usage goes to SubscriptionRecorder with the API-equivalent cost
//     (tariff.EquivCost), never to UsageRecorder or CostRecorder (which feed
//     the daily budget) nor straight to the job's stats (the recorder adds
//     it there); an answer — or any stream that began — without usage is
//     recorded as such (UsageMissing, the call log's usage_missing), never
//     as zero tokens;
//   - a used-up plan or a sign-in that needs the user never ends an attempt
//     as ok, truncated or refused, and gets no backoff event; a phase event
//     comes only from a 200 stream being read (the scheduler's probe reads
//     these events).

// responsesReasoningAllowance is the reasoning the attempt timeout of a
// Responses request leaves time for (its tokens at ThinkingTimeoutPerToken),
// on top of what the role's answer needs: the request sends no output limit,
// and a model may reason before it answers. Nothing of it is sent.
const responsesReasoningAllowance = ThinkingBudgetHigh

func (c *HTTPClient) completeResponses(ctx context.Context, tg target, role, system, user string, jsonMode bool) (Result, error) {
	auth := c.subscriptionAuth()
	switch model.TrackOf(tg.ptype) {
	case model.TrackSIWC:
		if auth == nil {
			return Result{}, wireUnavailable(tg.providerName)
		}
		if source, ok := auth.(siwcRequestAuth); ok {
			s, err := admitSIWC(ctx, source, tg.providerID)
			if err != nil {
				if ctx.Err() != nil {
					return Result{}, ctx.Err()
				}
				call := callInfo{provider: tg.providerID, providerName: tg.providerName, role: role, model: tg.model}
				if authNeedsUser(err) {
					wait := sched.ProviderAuth(tg.providerID, signInNeededError(call, 0, err, ""))
					waitErr := notedProviderWait(wait, c.pool)
					if noter, ok := c.pool.(ProviderWaitNoter); ok {
						noter.NoteProviderWait(waitErr)
					}
					return Result{}, waitErr
				}
				return Result{}, tokenUnavailableError(call, 0, err)
			}
			return c.runResponsesWith(ctx, tg, role, system, user, jsonMode, auth, c.responsesPlanFor(ctx, tg), func(tk *subToken, fields responsesFields) *responsesDialect {
				tk.siwc = s
				d := newOfficialResponsesDialect(tk.header, fields)
				d.siwc = s
				return d
			})
		}
		return c.runResponses(ctx, tg, role, system, user, jsonMode, auth, c.responsesPlanFor(ctx, tg))
	case model.TrackCodex:
		source, ok := auth.(codexRequestAuth)
		if !ok {
			return Result{}, wireUnavailable(tg.providerName)
		}
		s, err := admitCodex(ctx, source, tg.providerID)
		if err != nil {
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
			call := callInfo{provider: tg.providerID, providerName: tg.providerName, role: role, model: tg.model}
			if authNeedsUser(err) {
				wait := sched.ProviderAuth(tg.providerID, signInNeededError(call, 0, err, ""))
				waitErr := notedProviderWait(wait, c.pool)
				if noter, ok := c.pool.(ProviderWaitNoter); ok {
					noter.NoteProviderWait(waitErr)
				}
				return Result{}, waitErr
			}
			return Result{}, tokenUnavailableError(call, 0, err)
		}
		return c.runResponsesWith(ctx, tg, role, system, user, jsonMode, auth, c.responsesPlanFor(ctx, tg), c.codexDialect(tg, s))
	}
	return Result{}, wireUnavailable(tg.providerName)
}

// dialectFor builds the dialect of one call from its token source and the
// optional fields the plan switched on.
type dialectFor func(tk *subToken, fields responsesFields) *responsesDialect

// Prepare a wait that the pool can register once before the wire returns it.
func notedProviderWait(err error, pool any) error {
	if _, ok := pool.(ProviderWaitNoter); ok {
		return sched.ProviderWaitForNote(err)
	}
	return err
}

// A retired sign-in with a current successor requeues its work immediately.
// With no current sign-in, the normal provider_auth hold waits for the user.
func (c *HTTPClient) changedSIWC(ctx context.Context, tg target, call callInfo, n int, s *siwcSession, noter ProviderWaitNoter) error {
	wait := sched.ProviderAuth(tg.providerID, signInNeededError(call, n, errSIWCLoginChanged, ""))
	login, err := authCall(context.WithoutCancel(ctx), subAuthTimeout, func(ctx context.Context) (<-chan struct{}, error) {
		return s.source.SIWCLoginMarker(ctx, s.id)
	})
	if err == nil && login != nil {
		select {
		case <-login:
		default:
			return sched.LoginChangedRequeue(wait)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if noter != nil {
		waitErr := notedProviderWait(wait, c.pool)
		noter.NoteProviderWait(waitErr)
		return waitErr
	}
	return wait
}

func (c *HTTPClient) changedCodex(ctx context.Context, tg target, call callInfo, n int, s *codexSession, noter ProviderWaitNoter) error {
	wait := sched.ProviderAuth(tg.providerID, signInNeededError(call, n, codexauth.ErrLoginChanged, ""))
	login, err := authCall(context.WithoutCancel(ctx), subAuthTimeout, func(ctx context.Context) (<-chan struct{}, error) {
		return s.source.CodexLoginMarker(ctx, s.id)
	})
	if err == nil && login != nil {
		select {
		case <-login:
		default:
			return sched.LoginChangedRequeue(wait)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if noter != nil {
		waitErr := notedProviderWait(wait, c.pool)
		noter.NoteProviderWait(waitErr)
		return waitErr
	}
	return wait
}

// officialDialect is the dialectFor of the official track.
func officialDialect(tk *subToken, fields responsesFields) *responsesDialect {
	return newOfficialResponsesDialect(tk.header, fields)
}

// codexDialect installs the admitted session and binds each attempt's usage.
func (c *HTTPClient) codexDialect(tg target, s *codexSession) dialectFor {
	return func(tk *subToken, fields responsesFields) *responsesDialect {
		tk.codex = s
		d := newCodexResponsesDialect(tk.codexHeader, fields)
		d.session = s
		c.bindPlanUsage(d, tg.providerID) // per attempt, where its credentials are fetched
		return d
	}
}

// responsesPlanFor is the plan of a request to tg by its type's capabilities
// (model.CapsFor): reasoning is sent only where the effort is per_model, and
// then the model's levels come from the provider's catalog
// (responsesCatalog).
func (c *HTTPClient) responsesPlanFor(ctx context.Context, tg target) responsesPlan {
	caps := model.CapsFor(tg.ptype)
	plan := responsesPlan{
		fields: responsesFields{reasoning: caps.Effort == model.EffortPerModel},
		family: caps.Family,
	}
	if plan.fields.reasoning {
		plan.levels = model.EffortLevels(tg.ptype, tg.model, c.responsesCatalog(ctx, tg.providerID))
	}
	return plan
}

// responsesPlan is what the capability table decides for a request.
type responsesPlan struct {
	// fields: the optional body fields sent.
	fields responsesFields
	// levels: the model's reasoning efforts, lowest first (the one retry of
	// a truncated answer); nil = none known.
	levels []string
	// family: the price table family of the API-equivalent cost.
	family string
}

// responsesCatalog returns the provider's model catalog as the settings
// keep it with the cached probe result ("探测模型", model.ProbedModels.Catalog),
// for model.EffortLevels (the effort one step lower after a truncated
// answer). Nil without settings (legacy mode), when the provider was never
// probed or its probe has no catalog, and when the cache cannot be read or
// is broken: the request then goes without the lower step, it does not fail
// for it. Only a type whose effort is model.EffortPerModel reads it.
func (c *HTTPClient) responsesCatalog(ctx context.Context, providerID string) []model.CatalogModel {
	if c.set == nil {
		return nil
	}
	pm, ok, err := c.set.ProbedModels(ctx, providerID)
	if err != nil || !ok {
		return nil
	}
	return pm.Catalog
}

// responsesTimeout is the timeout of one attempt, as for a streamed Claude
// request whose output limit is the role's answer (BaseMaxTokens) plus a
// thinking headroom of responsesReasoningAllowance: the base timeout and
// every token of that limit above TimeoutFreeTokens; a translate batch at
// least batchTimeout; at most MaxAttemptTimeout (capTimeout).
func (c *HTTPClient) responsesTimeout(tg target, role string) (time.Duration, bool) {
	d := max(attemptTimeout(c.baseTimeout(), BaseMaxTokens(role, tg.batch)+responsesReasoningAllowance, responsesReasoningAllowance, true),
		c.batchTimeout(tg, role, responsesReasoningAllowance))
	return c.capTimeout(tg, role, d)
}

// noRedirect is the redirect policy of the subscription wires: none is
// followed. Their requests go to the dialect's two fixed addresses only; a
// 3xx comes back as the answer (a bad response).
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// subscriptionHTTP is the client's HTTP client (its transport) without a
// cookie jar and following no redirect, whatever the caller's client had.
func (c *HTTPClient) subscriptionHTTP() *http.Client {
	return subscriptionClient(c.http)
}

// subscriptionClient is hc (nil = a default client) with no cookie jar and
// noRedirect.
func subscriptionClient(hc *http.Client) *http.Client {
	out := &http.Client{}
	if hc != nil {
		*out = *hc
	}
	out.Jar = nil
	out.CheckRedirect = noRedirect
	return out
}

// effortStep is the level of a truncation step ("default" = the model's
// own, nothing sent).
func effortStep(effort string) string {
	if effort == "" {
		return "default"
	}
	return effort
}

// responsesThrottled reports an attempt the API pool should count as
// throttling: ordinary throttling (whatever its status), and a temporary
// failure with an overload status (503, 529 as on the other wires) — never a
// used-up plan, a refused sign-in or anything else the class says is not the
// service being busy.
func responsesThrottled(e *attemptErr, f responsesFailure) bool {
	switch f.class {
	case respClassRateLimited:
		return e.kind == failStatus
	case respClassTransient:
		return e.throttled()
	}
	return false
}

// retriedByClass reports a failure the transport retries because of its
// class although its HTTP status alone would not be (a temporary failure or
// throttling answered with a 4xx other than 429).
func retriedByClass(e *attemptErr, f responsesFailure) bool {
	return e.kind == failStatus && !e.permanent && (f.class == respClassTransient || f.class == respClassRateLimited)
}

// runResponses sends one request of the official dialect (see the file's
// comment) and returns its Result or the error of Client's contract.
func (c *HTTPClient) runResponses(ctx context.Context, tg target, role, system, user string, jsonMode bool, auth SubscriptionAuth, plan responsesPlan) (Result, error) {
	return c.runResponsesWith(ctx, tg, role, system, user, jsonMode, auth, plan, officialDialect)
}

// runResponsesWith is runResponses with the dialect newDialect builds (the
// official or the Codex one); everything else is the same for both, except
// the coded errors that differ by dialect (codex_codes.go) and the Codex
// dialect's respClassBlocked.
func (c *HTTPClient) runResponsesWith(ctx context.Context, tg target, role, system, user string, jsonMode bool, auth SubscriptionAuth, plan responsesPlan, newDialect dialectFor) (Result, error) {
	tk := &subToken{auth: auth, providerID: tg.providerID}
	d := newDialect(tk, plan.fields)
	fastAllowed := model.SupportsFastResponse(tg.ptype, tg.model, c.responsesCatalog(ctx, tg.providerID))
	if tg.fastResponse && !fastAllowed {
		return Result{}, sched.Permanent(fastResponseUnavailableError(callInfo{role: role, providerName: tg.providerName, model: tg.model}))
	}
	req := responsesRequest{model: tg.model, instructions: system, input: user, effort: tg.effort, fastResponse: tg.fastResponse && fastAllowed}
	// noted: optional fields left out before buildBody sees them.
	var noted []string
	if jsonMode {
		schema := jsonSchemaFrom(ctx)
		if len(schema) > 0 && plan.fields.textFormat {
			req.format = &responsesFormat{schema: schema, strict: true}
		} else {
			if len(schema) > 0 {
				noted = append(noted, droppedTextFormat)
			}
			req.input += JSONInstruction
		}
	}
	call := callInfo{role: role, provider: tg.providerID, providerName: tg.providerName, api: tg.ptype, model: tg.model,
		url: d.url, id: newCallID(), jsonMode: jsonMode, stream: true, idle: c.idleTimeout()}
	if req.fastResponse {
		call.serviceTier = "priority"
	}
	call.timeout, call.long = c.responsesTimeout(tg, role)
	tk.timeout = subAuthTimeout
	if call.timeout > 0 {
		tk.timeout = min(tk.timeout, call.timeout)
	}
	build := func() ([]byte, []string, error) {
		body, dropped, err := d.buildBody(req)
		if err != nil {
			return nil, nil, sched.Permanent(invalidRequestError(call, err))
		}
		return body, append(dropped, noted...), nil
	}
	body, dropped, err := build()
	if err != nil {
		return Result{}, err
	}
	if slices.Contains(dropped, droppedReasoning) {
		// The role's own choice is not sent silently (the settings refuse
		// it for this type; a snapshot can still hold one).
		return Result{}, sched.Permanent(effortUnsupportedError(call, req.effort))
	}
	if len(dropped) > 0 {
		c.warnLimit("responses_dropped", tg, role, "llm: optional request fields this provider type does not send were left out",
			"fields", strings.Join(dropped, ","))
	}
	if plan.fields.reasoning {
		call.effort = req.effort
	}
	call.structured = req.format != nil
	call.try = traceFrom(ctx).begin(c.calls, call)

	hc := c.subscriptionHTTP()
	fb, _ := c.pool.(RateFeedback)
	noter, _ := c.pool.(ProviderWaitNoter)
	sleep := c.Sleep
	if sleep == nil {
		sleep = sleepCtx
	}
	// n: the index of the HTTP attempt (call log, request events); retries:
	// the transport retries, which use Backoff (a sign-in that failed for a
	// temporary reason counts as one).
	n, retries := 0, 0
	// steps: the effort of each attempt of the truncation retry.
	steps := []truncStep{{effortStep(call.effort), 0}}
	reauthed, lowered := false, false
	reason := ""
	backoff := func(wait time.Duration, sent bool) error {
		retries++
		if sent {
			reportBackoff(ctx, call, n, wait)
		}
		return sleep(ctx, wait)
	}
	for {
		giveUp := func(err error) (Result, error) {
			c.calls.failed(ctx, call, n, err)
			return Result{}, err
		}
		// settleResponses runs inside the attempt's slot, synchronously: it
		// sees n, reauthed and call as they are for this attempt.
		a := c.responsesAttempt(ctx, call, d, hc, tk, body, n, reason, dropped, func(a *responsesTry) {
			c.settleResponses(ctx, tg, call, d, tk, a, n, reauthed, noter)
		})
		// A sent request may have spent tokens even when its answer is
		// unusable or its login ended before the answer arrived.
		c.recordResponsesUsage(ctx, tg, role, plan.family, a)
		if a.fatal != nil {
			if d.siwc != nil && errors.Is(a.fatal, errSIWCLoginChanged) {
				return giveUp(c.changedSIWC(ctx, tg, call, n, d.siwc, noter))
			}
			if d.session != nil && errors.Is(a.fatal, codexauth.ErrLoginChanged) {
				return giveUp(c.changedCodex(ctx, tg, call, n, d.session, noter))
			}
			return giveUp(a.fatal)
		}
		if a.authErr != nil {
			// The sign-in gave no token: nothing was sent.
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
			if a.wait != nil {
				// It needs the user (settleResponses): provider_auth.
				return giveUp(notedProviderWait(a.wait, c.pool))
			}
			if retries >= len(c.Backoff) {
				return giveUp(tokenUnavailableError(call, retries, a.authErr))
			}
			wait := c.Backoff[retries]
			reason = "sign-in unavailable, waited " + wait.String()
			if err := backoff(wait, false); err != nil {
				if ctx.Err() != nil {
					return Result{}, ctx.Err()
				}
				return giveUp(err)
			}
			continue
		}
		aerr, fail := a.aerr, a.fail
		if fb != nil && !a.start.IsZero() {
			switch {
			case aerr == nil || aerr.kind == failTruncated || aerr.kind == failRefusal:
				fb.Succeeded(call.provider)
			case responsesThrottled(aerr, fail):
				fb.Throttled(call.provider, a.start)
			}
		}
		if aerr == nil {
			return a.res, nil
		}
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		if aerr.kind == failPool {
			return giveUp(aerr.err)
		}
		switch {
		case a.wait != nil:
			// A used-up plan (respClassPlanLimit) or a sign-in that needs the
			// user (respClassReauth after one renewal, or the renewal said
			// so), settled and told to the API pool inside the attempt's slot
			// (settleResponses). Not throttling: no retry, no backoff, no
			// lower concurrency.
			return giveUp(notedProviderWait(a.wait, c.pool))
		case fail.class == respClassReauth && !a.renewed:
			// The renewal (in the slot, bounded by tk.timeout) failed for a
			// temporary reason: a sign-in that does not answer is not a
			// request that never ends.
			if retries >= len(c.Backoff) {
				return giveUp(tokenUnavailableError(call, retries, a.renewErr))
			}
			wait := c.Backoff[retries]
			reason = fmt.Sprintf("http %d: the sign-in could not be renewed, waited %s", fail.status, wait)
			if err := backoff(wait, true); err != nil {
				if ctx.Err() != nil {
					return Result{}, ctx.Err()
				}
				return giveUp(err)
			}
			n++
			continue
		case fail.class == respClassReauth:
			// One more time with the renewed sign-in, at once (no backoff:
			// the service is fine; settleResponses has announced the retry
			// with no wait, still in the slot).
			reauthed = true
			reason = fmt.Sprintf("http %d: sent again with a renewed sign-in", fail.status)
			n++
			continue
		case fail.class == respClassUnsupported:
			return giveUp(sched.Permanent(unsupportedFieldError(call, n, fail)))
		case fail.class == respClassNotEligible:
			return giveUp(sched.Permanent(d.notEligibleError(call, n, fail)))
		case fail.class == respClassBlocked:
			// The service's bot protection (the Codex dialect only): nothing
			// gets around it, nothing sends it again.
			return giveUp(sched.Permanent(d.blockedError(call, n, fail)))
		case aerr.kind == failTruncated:
			if lower, ok := model.LowerEffort(plan.levels, req.effort); ok && plan.fields.reasoning && !lowered && !noTruncationRetry(ctx) {
				reason = fmt.Sprintf("truncated: reasoning effort %s -> %s", req.effort, lower)
				req.effort, lowered = lower, true
				if body, dropped, err = build(); err != nil {
					return giveUp(err)
				}
				call.effort = lower
				steps = append(steps, truncStep{lower, 0})
				n++
				continue
			}
			// No output limit is sent: the service's own limit was reached.
			return giveUp(sched.Permanent(truncatedError(call, 0, 0, len(steps)-1, n, steps)))
		case aerr.kind == failRefusal:
			return giveUp(sched.Permanent(refusalError(call, aerr.category, n)))
		case aerr.kind == failTimeLimit:
			// The answer was still streaming when the attempt timeout ran out:
			// not sent again (SEC4 M4), as on the other wires, but with this
			// wire's own code (no thinking level to lower here).
			return giveUp(sched.Permanent(subTimeLimitError(call, n, aerr)))
		case fail.class == respClassPermanent && aerr.kind == failStatus:
			return giveUp(sched.Permanent(d.rejectedError(call, n, aerr, fail)))
		}
		// A temporary failure, ordinary throttling, a malformed answer or a
		// failed transport: Complete's policy, except that a temporary class
		// is retried whatever its status (retriedByClass).
		if aerr.kind == failTimeout && aerr.deadline && noDeadlineRetry(ctx) {
			return giveUp(finalError(call, aerr, n))
		}
		if !aerr.retryable() && !retriedByClass(aerr, fail) {
			return giveUp(sched.Permanent(finalError(call, aerr, n)))
		}
		if retries >= len(c.Backoff) {
			return giveUp(responsesFinalError(call, aerr, fail, n))
		}
		wait := c.Backoff[retries]
		if aerr.hasRA && aerr.retryAfter >= 0 {
			// parseRetryAfter takes a Retry-After that is no delay (NaN, Inf,
			// negative, past the range of time.Duration) as none, so the
			// backoff stands; the sign check stays as a second line.
			wait = aerr.retryAfter
		}
		reason = retryReason(aerr, wait)
		if err := backoff(wait, true); err != nil {
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
			return giveUp(err)
		}
		n++
	}
}

// settleResponses decides what an attempt that ended means for its provider
// while the attempt still holds its API pool slot — after the call log's
// end record and the request's end event, before the slot is released — so
// that a wait signal reaches the pool before another job's request can take
// the slot and be sent (the wires' contract in sched/provider_hold.go). On a
// it sets:
//
//   - wait: the attempt's wait signal, and tells the pool at once
//     (ProviderWaitNoter, sched.Pool.NoteProviderWait): a sign-in that needs
//     the user — Token said so (authErr), the service still refused the
//     sign-in after one renewal (reauthed), or the renewal said so — is
//     sched.ProviderAuth (CodeSubSignInNeeded); a used-up plan is
//     sched.PlanLimit (CodeSubPlanLimit) with the reset time only when the
//     service gave one. The run's end registers the same signal again, which
//     changes nothing;
//   - renewed or renewErr: after a first refused sign-in (respClassReauth),
//     whether SubscriptionAuth.Rejected gave the token for the next request
//     or failed for a temporary reason. The renewal runs here, still holding
//     the slot, so that its answer can be a wait signal like the others. A
//     renewal that worked announces the resend as a retry with no wait
//     (RequestBackoff, RetryIn 0), here too, before the slot is free: the
//     refused attempt ended without an answer, and while this job is its
//     provider's trial (sched/provider_hold.go, trialEvent) the pool would
//     otherwise hold the job's next request — this resend, or another
//     request of the same job woken while the renewal ran — for
//     trialSettle, or hand it the hold. It follows no wait signal, as the
//     contract asks.
//
// When ctx is done only a used-up plan is still settled and told: its
// answer was read in full, it is the service's word, and it spares the next
// job a request that would get it again. No renewal is made then and no
// sign-in is judged to need the user (the caller returns ctx's error in
// every case). Nothing for any other outcome. The pool's own refusal
// (Acquire handing back a provider's hold) never gets here: it took no slot,
// and it is never told back to the pool.
func (c *HTTPClient) settleResponses(ctx context.Context, tg target, call callInfo, d *responsesDialect, tk *subToken, a *responsesTry, n int, reauthed bool, noter ProviderWaitNoter) {
	// A completed answer was sent under this admission. Keep its result and
	// provider-level usage even when that login has since ended. Only an
	// error or an unsent attempt may affect the current login's state.
	completedAnswer := a.aerr != nil && (a.aerr.kind == failTruncated || a.aerr.kind == failRefusal)
	if ((a.aerr != nil && !completedAnswer) || a.authErr != nil || a.fatal != nil) && d.siwc != nil && d.siwc.check() != nil {
		a.fatal = errSIWCLoginChanged
		return
	}
	if a.aerr != nil && !completedAnswer && d.session != nil && d.session.check() != nil {
		a.fatal = codexauth.ErrLoginChanged
		return
	}
	done := ctx.Err() != nil
	switch {
	case a.aerr != nil && a.fail.class == respClassPlanLimit:
		a.wait = sched.PlanLimit(tg.providerID, a.fail.resetsAt, "", d.planLimitError(call, n, a.fail))
	case done:
	case a.authErr != nil:
		if authNeedsUser(a.authErr) {
			a.wait = sched.ProviderAuth(tg.providerID, signInNeededError(call, n, a.authErr, ""))
		}
	case a.aerr == nil:
	case a.fail.class == respClassReauth && reauthed:
		a.wait = sched.ProviderAuth(tg.providerID, signInNeededError(call, n, nil, fmt.Sprintf("HTTP %d：%s", a.fail.status, a.fail.describe())))
	case a.fail.class == respClassReauth:
		// Bounded (tk.timeout): a sign-in that does not answer is a
		// temporary failure, not a request that never ends.
		err := tk.rejected(ctx)
		switch {
		case err == nil:
			a.renewed = true
			reportBackoff(ctx, call, n, 0)
		case d.siwc != nil && d.siwc.check() != nil:
			a.fatal = errSIWCLoginChanged
		case d.session != nil && d.session.check() != nil:
			a.fatal = codexauth.ErrLoginChanged
			a.wait = sched.ProviderAuth(tg.providerID, signInNeededError(call, n, a.fatal, ""))
		case ctx.Err() == nil && authNeedsUser(err):
			a.wait = sched.ProviderAuth(tg.providerID, signInNeededError(call, n, err, ""))
		default:
			a.renewErr = err
		}
	}
	if ((a.aerr != nil && !completedAnswer) || a.authErr != nil || a.fatal != nil) && d.siwc != nil && d.siwc.check() != nil {
		a.fatal, a.wait = errSIWCLoginChanged, nil
		return
	}
	if a.aerr != nil && !completedAnswer && d.session != nil && d.session.check() != nil {
		a.fatal = codexauth.ErrLoginChanged
		return
	}
	if a.wait != nil && noter != nil {
		a.wait = notedProviderWait(a.wait, c.pool)
		noter.NoteProviderWait(a.wait)
	}
}

// responsesUsageOf says whether an attempt counts as a request for the
// usage records — an answer, a truncated or declined one, any stream that
// began (its tokens were spent, reported or not); not an error status or a
// request that got no answer — with which tokens, and whether they are
// missing (then r is zero).
func responsesUsageOf(aerr *attemptErr, res Result, ro responsesOutcome) (counts bool, r Result, missing bool) {
	switch {
	case aerr == nil:
		r, missing = res, !ro.hasUsage
	case aerr.kind == failTruncated || aerr.kind == failRefusal:
		r, missing = aerr.res, !ro.hasUsage
	case aerr.usage:
		r = aerr.res // a stream that failed after reporting its usage
	case ro.started:
		// The stream began and failed before any usage came (a malformed
		// answer, a broken connection, a cancel): spent, not known.
		missing = true
	default:
		return false, Result{}, false
	}
	if missing {
		return true, Result{}, true
	}
	return true, Result{PromptTokens: r.PromptTokens, CacheHitTokens: r.CacheHitTokens, CompletionTokens: r.CompletionTokens}, false
}

// recordResponsesUsage records the usage of an attempt that counts as a
// request (responsesUsageOf). It goes to the SubscriptionRecorder (with the
// API-equivalent cost; the recorder also adds it to the job's stats) and the
// WithUsage totals — never to UsageRecorder or CostRecorder, never to the
// job's stats directly. Without usage the counts are 0 and UsageMissing is
// set; there is no cost.
func (c *HTTPClient) recordResponsesUsage(ctx context.Context, tg target, role, family string, a responsesTry) {
	counts, r, missing := responsesUsageOf(a.aerr, a.res, a.out)
	if a.start.IsZero() || !counts {
		return
	}
	u := SubscriptionUsage{ProviderID: tg.providerID, At: a.start, UsageMissing: missing}
	if !missing {
		u.PromptTokens, u.CacheHitTokens, u.CompletionTokens = r.PromptTokens, r.CacheHitTokens, r.CompletionTokens
		if cost, cur, ok := tariff.EquivCost(family, tg.model, tariff.Tokens{Prompt: r.PromptTokens, CacheHit: r.CacheHitTokens, Completion: r.CompletionTokens}); ok {
			u.EquivCost, u.EquivCurrency = &cost, cur
		}
		if a.out.usageInfo.inconsistent {
			c.warnLimit("responses_usage_inconsistent", tg, role, "llm: an answer reported more cached tokens than input tokens; the cached tokens were cut to the input")
		}
	}
	if rec := c.subscriptionRecorder(); rec != nil {
		// The request's context with its values (the job the scheduler adds
		// the tokens to), not its cancellation: spent tokens count even when
		// the job is cancelled right now.
		if err := rec.RecordSubscriptionRequest(context.WithoutCancel(ctx), u); err != nil {
			slog.Warn("llm: recording the usage of a subscription request failed", "provider", tg.providerName, "err", err)
		}
	}
	if acc := UsageFrom(ctx); acc != nil {
		acc.Add(r)
	}
}
