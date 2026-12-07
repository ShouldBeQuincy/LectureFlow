// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lectureflow/internal/claudecli"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/tariff"
)

// The model.WireCLIStream wire: a provider of type model.ProviderClaudeCLI
// answers through the user's own, signed-in Claude Code CLI
// (internal/claudecli). One request is one `claude -p` process with no
// tools, no MCP servers, no session and one turn; LectureFlow keeps no
// credential for it (design note .claude/claude-cli-provider-design.md,
// §1, §3–§5, §10). wire.go dispatches the three entries below.
//
// completeCLI, in order:
//
//  1. Paid overage: a provider paused because the CLI reported paid overage
//     in use (noteCLILimits; the API pool is told at once, ProviderWaitNoter)
//     is refused at once, as a plan limit with reason overage and the
//     binding limit's reset time, until InvalidateCLIStatus or a later rate
//     limit state without overage; CLIRuntime.AllowOverage lifts the pause.
//     Once the reset time has passed, or after AllowCLIOverageProbe (the
//     settings page's "重新检测"), exactly one request is let through to see
//     again (overageGate); the others wait for its answer — without an API
//     pool slot, bounded by their ctx — and then run, get the overage wait,
//     or become the next probe. The pause is checked again once an attempt
//     has its API pool slot and before every retry: no attempt runs the CLI
//     once it began. Only the answer of an attempt admitted under the pause
//     (the probe, or one sent while overage was allowed) may end or renew
//     it; a request that was already in flight when it began cannot
//     (noteCLIOverage).
//  2. The preflight (cli_runtime.go; CLIAuth shows its result): locate the
//     CLI; without IgnoreEnvAPIKey, refuse a billing / routing variable of
//     the environment, naming it; `claude --version`; `claude auth status`
//     (with the environment the run gets; requests that need the same probe
//     meanwhile share it). A usable result is cached per executable for
//     CLIStatusTTL. A CLI that is missing, too old, signed out, or not
//     signed in with a subscription (an API key, an OAuth token, a cloud
//     provider) is refused before any inference process starts.
//  3. Per attempt (cliAttempt), as the HTTP wires do it: an API pool slot
//     by provider id, the sent hook (WithSentHook) right before the process
//     starts, the call log's start and end records (cli_calllog.go), the
//     request events (RequestStart, RequestPhase once the answer began,
//     RequestEnd), one claudecli.Run; the first stream event of the run
//     also calls the hook of WithFirstEventHook. The slot is released only
//     once completeCLI has decided what follows: a retry is announced
//     (RequestBackoff, a zero wait for the truncation retry) before it, so
//     the scheduler's trial does not hold the retry back.
//  4. The answer: the structured output (compact JSON) when the CLI gave
//     one, else the result text. Usage is mapped as on the Anthropic wire
//     (PromptTokens = input + cache read + cache creation, CacheHitTokens =
//     cache read, CompletionTokens = output) and goes to the
//     SubscriptionRecorder with the API-equivalent cost (recordCLIUsage),
//     never to the daily budget's recorders; a request whose usage is not
//     known is recorded as such, never as zeros. Every rate limit state the
//     CLI reports is kept per provider (CLILimits). Then, before the slot
//     is given back, the answer's billing disposition: paid overage in use
//     → the API pool holds the provider (NoteProviderWait); an answer that
//     leaves no pause → sched.RequestBillingClear for this attempt (the
//     scheduler's protected trial of the provider — at start, after a pause
//     for paid overage — lets a second request run only on it). A
//     plan-limit rejection that also reported paid overage is the overage
//     wait, not an ordinary plan limit (cliRunErrorWithPause).
//  5. Failures (cliRunError, cli_errors.go): throttled, crashed, failed to
//     start, timed-out, idle and unreadable runs are retried with the HTTP
//     wires' Backoff (a throttled run also tells the API pool, a plan limit
//     never does; a billed unreadable answer at most twice; an answer still
//     coming at its timeout never, llm.time_limit); a truncated answer is
//     sent once more one effort level lower; a refusal is the permanent
//     ErrRefusal, a rejected request the permanent llm.rejected, a model
//     that needs paid usage credits on the plan the permanent
//     llm.cli.model_needs_credits; a reached
//     plan limit or paid overage is the scheduler's plan_limit wait
//     (cliPlanLimit), what the user or the organization must fix (sign-in,
//     billing, installation, hooks, a CLI that does not answer as expected)
//     its provider_auth wait (cliProviderAuth); the rest is permanent. A
//     cancelled ctx returns ctx.Err().
//
// Paid overage, the trade-off: the CLI says it drew on paid credits only in
// the answer of the request that did, so that answer is returned (it is
// made and paid for); only the requests after it are held back, and after
// the user's "现在重试" once the binding limit has reset one more may be
// paid before the pause comes back.

// cliModels are the models the settings page offers for the wire, in this
// order: the CLI's aliases, which the CLI resolves to the current model of
// each family. The CLI has no non-interactive way to list the models of an
// account (design note §3), so the list is built in; a full model id typed
// by hand works too. On some plans fable is only available with paid usage
// credits: a request then fails with llm.cli.model_needs_credits (it stays
// in the list: other plans include it).
var cliModels = []string{"fable", "opus", "sonnet", "haiku"}

// reCLIModel is what may be passed as --model (claudecli refuses anything
// else before it starts the CLI).
var reCLIModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@/\[\]-]{0,127}$`)

// cliMaxSchemaBytes is the longest JSON Schema claudecli passes on the
// command line (compact JSON); a longer one is not sent, the request asks
// for JSON in words instead (JSONInstruction).
const cliMaxSchemaBytes = 16 << 10

// cliBilledBadOutputRetries bounds the retries of an unreadable answer that
// was billed (an output the schema check refused): each one costs again.
const cliBilledBadOutputRetries = 2

func (c *HTTPClient) completeCLI(ctx context.Context, tg target, role, system, user string, jsonMode bool) (Result, error) {
	// probe: this request holds the one attempt let through after the
	// overage pause's reset (overageGate); its answer says whether overage
	// is still used (noteCLILimits), and without one the pause stays.
	var probe uint64
	defer func() {
		if probe != 0 {
			cliRT.endOverageProbe(tg.providerID, probe)
		}
	}()
	if err := cliOverageWait(ctx, tg, &probe); err != nil {
		return Result{}, err // the overage wait, or ctx's error
	}
	ready, err := cliPreflight(ctx, tg.providerID, tg.providerName, role, false)
	if err != nil {
		return Result{}, err
	}
	call := callInfo{role: role, provider: tg.providerID, providerName: tg.providerName, api: model.ProviderClaudeCLI,
		model: tg.model, id: newCallID(), jsonMode: jsonMode, stream: true, idle: c.idleTimeout()}
	if pool, ok := c.pool.(interface {
		WithCLITrial(context.Context, string) (context.Context, func())
	}); ok {
		var done func()
		ctx, done = pool.WithCLITrial(ctx, call.id)
		defer done()
	}
	if !reCLIModel.MatchString(tg.model) {
		return Result{}, sched.Permanent(cliBadModelError(call, 0, "the model name is not one the CLI can be given"))
	}
	work, temp, err := cliRT.dirs()
	if err != nil {
		return Result{}, cliCrashedError(role, tg.providerName, 0)
	}
	var schema json.RawMessage
	if jsonMode {
		if sc, ok := cliSchema(jsonSchemaFrom(ctx)); ok {
			schema = sc
		} else {
			user += JSONInstruction // as on the Anthropic wire; the answer goes through ParseJSON
		}
	}
	effort := tg.effort
	call.structured, call.effortSent = len(schema) > 0, effort
	call.timeout, call.long = c.cliTimeout(tg, role, effort)
	call.try = traceFrom(ctx).begin(c.calls, call)

	fb, _ := c.pool.(RateFeedback)
	// retries counts the retries with Backoff (billedBad those of a billed
	// unreadable answer among them); efforts the effort of each attempt of
	// the truncation retry (one at most).
	retries, billedBad := 0, 0
	efforts := []string{effort}
	reason := ""
	for attempt := 0; ; attempt++ {
		// release gives the attempt's API pool slot back (after the
		// decision what follows, and a retry's announcement).
		release := func() {}
		giveUp := func(err error) (Result, error) {
			release()
			c.calls.failed(ctx, call, attempt, err)
			return Result{}, err
		}
		if attempt > 0 {
			// Paused for paid overage since (during the backoff, by another
			// request): no further attempt; another request's probe: its
			// answer first.
			if err := cliOverageWait(ctx, tg, &probe); err != nil {
				if ctx.Err() != nil {
					return Result{}, ctx.Err()
				}
				return giveUp(err)
			}
		}
		req := claudecli.Request{
			Path: ready.path, Model: tg.model, Effort: effort, System: system, User: user, Schema: schema,
			MaxTurns: 1, Timeout: call.timeout, IdleTimeout: call.idle, WorkDir: work, TempDir: temp,
			Env: ready.env, IgnoreEnvAPIKey: ready.ignoreAPIKey,
		}
		// admitted: the pause for paid overage this attempt was let run under
		// (0: none), read when it got its slot; whether its answer may end
		// or renew a pause depends on it (noteCLIOverage).
		var admitted uint64
		admit := func() (<-chan struct{}, error) { return cliOverageAdmitAs(tg, &probe, &admitted) }
		out := c.cliAttempt(ctx, call, ready, req, attempt, reason, len(system)+len(user), admit)
		release = sync.OnceFunc(out.release)
		defer release() // whatever happens below (a panic included)
		if out.pool {
			return giveUp(out.err)
		}
		var ce *claudecli.Error
		errors.As(out.err, &ce)
		var runErr error
		var retry, classified bool
		if ce != nil && cliSignInRefusal(ce.Kind) {
			// A refused sign-in invalidates its observation before any of
			// this response's limits can reach account or resource views.
			runErr, retry = cliRunError(call, ce, ready, attempt)
			classified = true
		}
		var verdict cliOverageVerdict
		var cc *claudecli.Canceled
		switch {
		case out.err == nil:
			verdict = ready.noteCLIOverage(tg.providerID, out.resp.Limits, admitted)
		case ce != nil && ce.Kind == claudecli.KindModelNeedsCredits:
			// Its rate limit event is about the model's credits (status
			// rejected, a reset a week away, no windows), not the plan's
			// windows: not kept as the provider's state, and it says nothing
			// about paid overage.
		case ce != nil:
			// A failure of any kind, a crash or an end without a result
			// included: the rate limit state read before it still counts.
			verdict = ready.noteCLIOverage(tg.providerID, ce.Limits, admitted)
		case errors.As(out.err, &cc):
			// Cancelled after the CLI reported its rate limit state: the
			// call ends as cancelled (ctx.Err() below), but paid overage it
			// already drew on pauses the provider as after any other end.
			verdict = ready.noteCLIOverage(tg.providerID, cc.Limits, admitted)
		}
		paused, until := verdict.paused, verdict.until
		// A recheck that started generating and then stalled has already
		// consumed its one opportunity, even without a terminal result.
		partialIdle := probe != 0 && ce != nil && ce.Kind == claudecli.KindIdleTimeout && out.answered
		if probe != 0 && !paused && !verdict.held && (cliProbeAnswered(out) || partialIdle) {
			// The request let through got an answer that said nothing of
			// overage: the pause stays, without another check.
			if u, ok := cliRT.concludeOverageProbe(tg.providerID, probe); ok {
				paused, until = true, u
			}
		}
		// The billing disposition of the complete answer, before the slot
		// is free (sched/provider_hold.go: a provider's protected trial —
		// at start, after a pause for paid overage — lets no second request
		// run before it): paid overage in use → the pool holds the provider
		// now, so that the requests waiting for a slot get the wait instead
		// of being sent (this request's own answer is returned: it is made
		// and paid for); an answer that leaves no pause → billing clear for
		// this very attempt (its call id and number). An attempt without an
		// answer (a crash, a cancel, a sign-in failure) clears nothing; one
		// whose rate limit state said paid overage is in use still pauses.
		noted := false
		if paused {
			if noter, ok := c.pool.(ProviderWaitNoter); ok {
				noted = noter.NoteProviderWait(cliOverageError(tg, until))
			}
		} else if !verdict.stale && !verdict.held && cliProbeAnswered(out) && !CLIOveragePaused(tg.providerID) {
			cliReportBillingClear(ctx, call, attempt)
		}
		if ce != nil && !classified {
			// With this attempt's own overage decision: a plan-limit
			// rejection whose rate limit state also said paid overage is in
			// use is the overage wait (it does not end by itself at the
			// reset time), never an ordinary plan limit.
			runErr, retry = cliRunErrorWithPause(call, ce, ready, attempt, paused || verdict.held, until)
		}
		if ce != nil && ce.Kind == claudecli.KindPlanLimit && (noted || verdict.stale) {
			runErr = sched.ProviderWaitAlreadyNoted(runErr)
		}
		if fb != nil && !out.start.IsZero() {
			switch {
			case out.err == nil, ce != nil && (ce.Kind == claudecli.KindTruncated || ce.Kind == claudecli.KindRefusal):
				fb.Succeeded(call.provider)
			case ce != nil && ce.Kind == claudecli.KindThrottled:
				fb.Throttled(call.provider, out.start)
			}
		}
		c.recordCLIUsage(ctx, tg, role, out)
		if out.err == nil {
			release()
			return cliResult(out.resp), nil
		}
		if ctx.Err() != nil {
			release()
			return Result{}, ctx.Err()
		}
		if partialIdle {
			if paused || verdict.held {
				err := cliOverageError(tg, until)
				if noted {
					err = sched.ProviderWaitAlreadyNoted(err)
				}
				return giveUp(err)
			}
			return giveUp(sched.Permanent(cliFinalError(call, ce, attempt)))
		}
		if ce == nil {
			// Nothing was run: a request claudecli refused as given, or the
			// system prompt's file could not be written.
			if errors.Is(out.err, claudecli.ErrInvalidRequest) {
				return giveUp(sched.Permanent(cliIncompatibleError(tg.providerName, ready.version, out.err.Error())))
			}
			return giveUp(cliCrashedError(role, tg.providerName, retries))
		}

		switch {
		case ce.Kind == claudecli.KindTruncated:
			// No output limit to raise: one effort level lower, once (shared
			// contract §2, decisions D9); without a level below (the lowest,
			// the model's default) or when the caller asks for less itself
			// (WithNoTruncationRetry), the error at once.
			lower, ok := "", false
			if len(efforts) == 1 && !noTruncationRetry(ctx) {
				lower, ok = model.LowerEffort(model.EffortLevels(model.ProviderClaudeCLI, tg.model, nil), effort)
			}
			if !ok {
				return giveUp(sched.Permanent(cliTruncatedError(call, efforts, attempt)))
			}
			if _, err := cliOverageAdmit(tg, &probe); err != nil {
				return giveUp(err) // this answer drew on paid overage: no retry
			}
			// Sent again at once: announced as a retry without a wait
			// before the slot is given back, as every retry is.
			reportBackoff(ctx, call, attempt, 0)
			release()
			reason = fmt.Sprintf("truncated: effort %s -> %s", effort, lower)
			effort = lower
			efforts = append(efforts, lower)
			call.effortSent = effort
			call.timeout, call.long = c.cliTimeout(tg, role, effort)
			continue
		case ce.Kind == claudecli.KindTimeout && cliStillAnswering(call, ce):
			// The answer was still coming when the time ran out: longer than
			// one attempt may take, and sent again it would be cut (and
			// billed) again — not retried (the HTTP wires' rule, stream.go).
			return giveUp(sched.Permanent(finalError(call, &attemptErr{kind: failTimeLimit, permanent: true, err: ce}, attempt)))
		case ce.Kind == claudecli.KindTimeout && noDeadlineRetry(ctx):
			// The caller asks for less instead (the translate stage splits
			// the batch): llm.timeout at once, not permanent.
			return giveUp(cliFinalError(call, ce, attempt))
		}
		if !retry {
			return giveUp(runErr)
		}

		// The retryable kinds, with the HTTP wires' backoff; an unreadable
		// answer that was billed at most cliBilledBadOutputRetries times.
		billed := ce.Kind == claudecli.KindBadOutput && cliBilled(ce)
		if retries >= len(c.Backoff) || billed && billedBad >= cliBilledBadOutputRetries {
			return giveUp(cliFinalError(call, ce, attempt))
		}
		if _, err := cliOverageAdmit(tg, &probe); err != nil {
			return giveUp(err)
		}
		if billed {
			billedBad++
		}
		wait := c.Backoff[retries]
		retries++
		reason = cliRetryReason(ce, wait)
		reportBackoff(ctx, call, attempt, wait)
		release()
		if err := c.Sleep(ctx, wait); err != nil {
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
			return giveUp(err)
		}
	}
}

// cliAttemptOutcome is what one attempt gave.
type cliAttemptOutcome struct {
	resp claudecli.Response
	// err: claudecli's error, ctx.Err() (bare, or in a *claudecli.Canceled
	// with the rate limit state read before the cancellation), or (pool)
	// the API pool's error.
	err error
	// pool: nothing was run — the API pool refused the slot, or the
	// provider was paused for paid overage once the attempt had one (admit).
	pool bool
	// start: when the run was started (zero when nothing was run): the
	// moment of the usage record (usage_daily's day) and of the throttle
	// (RateFeedback).
	start time.Time
	// answered: the CLI's answer began (its first stream event came; the
	// RequestPhase event was sent).
	answered bool
	// release gives the API pool slot back (never nil; a no-op when no
	// slot was taken). completeCLI calls it once it has decided what
	// follows the attempt.
	release func()
}

// cliOverageWait waits until a request may run its next attempt while the
// provider is paused for paid overage (overageGate) — while another request
// is the probe, for its answer — and returns nil, the plan-limit error
// (reason overage), or ctx's error. The caller holds no API pool slot.
// probe is the request's hold of the attempt let through.
func cliOverageWait(ctx context.Context, tg target, probe *uint64) error {
	for {
		wait, err := cliOverageAdmit(tg, probe)
		if err != nil || wait == nil {
			return err
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// cliOverageAdmit is overageGate without waiting: the plan-limit error
// (reason overage) of a paused provider; wait (non-nil) while another
// request is the probe, closed at the next change; neither when the attempt
// may run.
func cliOverageAdmit(tg target, probe *uint64) (wait <-chan struct{}, err error) {
	paused, until, p, wait, _ := cliRT.overageCheck(tg.providerID, *probe, false)
	*probe = p
	if paused {
		return nil, cliOverageError(tg, until)
	}
	return wait, nil
}

// cliOverageAdmitAs is cliOverageAdmit that also keeps, when the attempt
// may run, the pause it is admitted under (overageAdmission; 0: none).
func cliOverageAdmitAs(tg target, probe, admitted *uint64) (wait <-chan struct{}, err error) {
	paused, until, p, w, a := cliRT.overageAdmission(tg.providerID, *probe)
	*probe = p
	if paused {
		return nil, cliOverageError(tg, until)
	}
	if w == nil {
		*admitted = a
	}
	return w, nil
}

// cliProbeAnswered: the attempt got an answer — one, a failure whose
// tokens were billed, or the model's refusal or truncation whatever its
// usage says — so that a probe's attempt has a word on the pause even
// without a rate limit event (concludeOverageProbe), and the answer's
// billing can be settled (sched.RequestBillingClear).
func cliProbeAnswered(out cliAttemptOutcome) bool {
	if out.err == nil {
		return true
	}
	var ce *claudecli.Error
	return errors.As(out.err, &ce) && !cliSignInRefusal(ce.Kind) && (cliBilled(ce) || cliModelAnswered(ce))
}

// cliModelAnswered reports a failure that is the model's own terminal
// answer — a refusal or a truncation (the result's stop_reason) — whatever
// its usage reports: the request reached the model and was answered.
func cliModelAnswered(ce *claudecli.Error) bool {
	return ce.Kind == claudecli.KindRefusal || ce.Kind == claudecli.KindTruncated
}

// cliOverageError is the plan-limit error (reason overage) of a provider
// paused for paid overage until until (zero: no reset time).
func cliOverageError(tg target, until time.Time) error {
	var at *time.Time
	if !until.IsZero() {
		at = &until
	}
	return cliPlanLimitError(tg.providerID, tg.providerName, at, cliReasonOverage,
		"the CLI reported paid overage in use; this provider does not allow it")
}

// cliAttempt runs attempt n of call holding an API pool slot (attempt in
// http.go for the HTTP wires); the slot is still held when it returns
// (cliAttemptOutcome.release). The CLI's first stream event — the answer
// has begun — sends the RequestPhase event (the scheduler's probe reads it:
// the provider answers) and then calls the hook of WithFirstEventHook, on
// claudecli's reading goroutine. A run that never got that far (a plan
// limit, a sign-in problem, a model that needs usage credits, an error
// before the answer) sends none. RequestEnd is reported before it returns,
// so before the slot is released. admit is asked once the slot is granted:
// its error (the provider was paused for paid overage while this one
// waited) gives the slot back and is the outcome (pool true), and nothing
// is run; its wait (another request is the probe) gives the slot back too,
// waits for that request's answer (or ctx) and asks for a slot again.
// Nothing is reported while it waits.
func (c *HTTPClient) cliAttempt(ctx context.Context, call callInfo, ready cliReady, req claudecli.Request, n int, reason string, reqBytes int, admit func() (<-chan struct{}, error)) cliAttemptOutcome {
	queued := time.Now()
	release := func() {}
	// The slot goes to the caller with the outcome; it is given back here
	// only when the attempt does not return normally (a panic).
	handed := false
	defer func() {
		if !handed {
			release()
		}
	}()
	for {
		if c.pool != nil {
			rel, err := c.acquire(ctx, call)
			if err != nil {
				if ctx.Err() != nil {
					return cliAttemptOutcome{err: ctx.Err(), release: func() {}}
				}
				return cliAttemptOutcome{err: fmt.Errorf("api pool: %w", err), pool: true, release: func() {}}
			}
			release = rel
		}
		if admit == nil {
			break
		}
		wait, err := admit()
		if err != nil {
			return cliAttemptOutcome{err: err, pool: true, release: func() {}}
		}
		if wait == nil {
			break
		}
		// Another request is the provider's probe: its answer first, without
		// holding a slot.
		release()
		release = func() {}
		select {
		case <-wait:
		case <-ctx.Done():
			return cliAttemptOutcome{err: ctx.Err(), release: func() {}}
		}
	}
	// An attempt starts when its creator is admitted, even if the OS refuses
	// to start the child. A fast child may already have output at this point.
	var start time.Time
	published := make(chan struct{})
	var logged, ended, refused bool
	defer func() {
		if logged && !ended {
			c.calls.abandon()
		}
	}()
	req.StartProcess = func(create func() error) error {
		defer close(published)
		at := time.Now()
		ok, err := cliRT.startCurrent(ctx, ready, call, create)
		if !ok {
			refused = true
			return err
		}
		start = at
		if fn := sentHookFrom(ctx); fn != nil {
			fn()
		}
		c.calls.start(ctx, call, n, reason, reqBytes, start.Sub(queued))
		logged = true
		reportStart(ctx, call, n, start)
		return err
	}
	var answered atomic.Bool
	hook := firstEventHookFrom(ctx)
	req.OnFirstEvent = func() {
		<-published
		answered.Store(true)
		reportPhase(ctx, call, n, model.LLMPhaseWriting)
		if hook != nil {
			hook()
		}
	}
	resp, err := claudecli.Run(ctx, req)
	if start.IsZero() {
		handed = true
		return cliAttemptOutcome{err: err, pool: refused, release: release}
	}
	d := time.Since(start)
	rec := c.cliEnd(ctx, call, n, d, resp, err)
	ended = true
	out := cliAttemptOutcome{resp: resp, err: err, start: start, answered: answered.Load(), release: release}
	_, usage, _ := cliUsageOf(out)
	cliReportEnd(ctx, call, n, start.Add(d), rec, usage)
	handed = true
	return out
}

// cliUsageOf says whether an attempt counts as a request for the usage
// records, with which tokens and whether they are missing: an answer (its
// usage, or missing when the result did not report both counts — explicit
// zeros are known zeros), a billed failure (a refusal, a truncation, an
// output the schema check refused, any failure whose result reported
// tokens), the model's refusal or truncation whose usage is incomplete or
// empty (missing), and a run whose answer had begun but ended
// without usage (a time-out, a crash, a cancel: spent, not known). Not a
// run that never got an answer (a plan limit, a sign-in problem, an error
// before the answer, nothing run). The model is the one the CLI resolved
// the request's to ("" = not known).
func cliUsageOf(out cliAttemptOutcome) (counts bool, r Result, missing bool) {
	u, _, counts := cliUsageAndModel(out)
	if !counts {
		return false, Result{}, false
	}
	if !u.Present {
		return true, Result{}, true
	}
	return true, cliUsageResult(u), false
}

// cliUsageAndModel is the usage and model of an attempt that counts
// (cliUsageOf).
func cliUsageAndModel(out cliAttemptOutcome) (u claudecli.Usage, mdl string, counts bool) {
	if out.start.IsZero() {
		return claudecli.Usage{}, "", false
	}
	var ce *claudecli.Error
	errors.As(out.err, &ce)
	switch {
	case out.err == nil:
		return out.resp.Usage, out.resp.Model, true
	case ce != nil && ce.Kind == claudecli.KindWrongBilling:
		return claudecli.Usage{}, "", false // never charge a different billing path to this subscription
	case ce != nil && cliBilled(ce):
		return ce.Usage, ce.Model, true
	case ce != nil && cliModelAnswered(ce):
		// The model's own terminal answer (its result's stop_reason: a
		// refusal, a truncation) whose usage does not report both counts:
		// a request whose usage is missing — not zeros, no API-equivalent
		// cost. Only a result line gives these kinds (claudecli's parser),
		// so a failure before inference — a local hook, a CLI that ended
		// before any answer, nothing run — never lands here.
		return claudecli.Usage{}, "", true
	case out.answered:
		// Spent, not known: a usage of all zeros after the answer began is
		// no better than none.
		if ce != nil && ce.Usage.Present && cliUsageTokens(ce.Usage) > 0 {
			return ce.Usage, ce.Model, true
		}
		return claudecli.Usage{}, "", true
	}
	return claudecli.Usage{}, "", false
}

// cliUsageTokens is the sum of a usage's token counts.
func cliUsageTokens(u claudecli.Usage) int64 {
	return u.InputTokens + u.OutputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
}

// cliMultiModel: the attempt's result named more than one model in its
// modelUsage; its tokens cannot be priced by one model.
func cliMultiModel(out cliAttemptOutcome) bool {
	if out.err == nil {
		return out.resp.MultiModel
	}
	var ce *claudecli.Error
	return errors.As(out.err, &ce) && ce.MultiModel
}

// recordCLIUsage records the usage of an attempt that counts as a request
// (cliUsageOf): to the SubscriptionRecorder, with the API-equivalent cost
// (cliEquivCost; not available when the result named more than one model;
// the recorder also adds the tokens to the job's stats), and
// to the WithUsage totals — never to UsageRecorder or CostRecorder (the
// daily budget) nor to the job's stats directly. A request without usage
// is recorded as such (UsageMissing, no tokens, no cost), never as zero
// tokens. The request's context goes along with its values (the job), not
// its cancellation: spent tokens count even when the job is cancelled now.
// The CLI's own total_cost_usd only goes to the call log.
func (c *HTTPClient) recordCLIUsage(ctx context.Context, tg target, role string, out cliAttemptOutcome) {
	u, mdl, counts := cliUsageAndModel(out)
	if !counts {
		return
	}
	su := SubscriptionUsage{ProviderID: tg.providerID, At: out.start, UsageMissing: !u.Present}
	var r Result
	if u.Present {
		r = cliUsageResult(u)
		su.PromptTokens, su.CacheHitTokens, su.CompletionTokens = r.PromptTokens, r.CacheHitTokens, r.CompletionTokens
		if !cliMultiModel(out) { // several models: the cost is not available
			su.EquivCost, su.EquivCurrency = cliEquivCost(mdl, u)
		}
	}
	if rec := c.subscriptionRecorder(); rec != nil {
		if err := rec.RecordSubscriptionRequest(context.WithoutCancel(ctx), su); err != nil {
			slog.Warn("llm: recording the usage of a subscription request failed", "provider", tg.providerName, "role", role, "err", err)
		}
	}
	if acc := UsageFrom(ctx); acc != nil {
		acc.Add(r)
	}
	if fn := cliUsageObserver; fn != nil {
		fn(su, mdl)
	}
}

// cliUsageObserver, when set (the real-CLI test only; nil otherwise), sees
// every usage record with the model it was priced by.
var cliUsageObserver func(su SubscriptionUsage, model string)

// cliEquivCost is what a run's tokens would cost at Anthropic's public API
// prices (tariff.EquivCost, shared decision D7), by the full model ID the
// CLI resolved the request's alias to: cache reads at their price, cache
// writes at the 5-minute or 1-hour price, Claude Haiku 5.5's dearer prices
// for a prompt (input, cache reads and writes) over 100,000 tokens (the
// table's long_context). nil when the model is not known or not in the
// table, or when the usage does not split its cache writes by lifetime
// (their price depends on it): the cost is unavailable, never guessed.
func cliEquivCost(mdl string, u claudecli.Usage) (*float64, string) {
	if mdl == "" || !u.Present || u.CacheCreationInputTokens > u.CacheWrite5mTokens+u.CacheWrite1hTokens {
		return nil, ""
	}
	r := cliUsageResult(u)
	cost, cur, ok := tariff.EquivCost(model.FamilyAnthropic, mdl, tariff.Tokens{
		Prompt: r.PromptTokens, CacheHit: r.CacheHitTokens, Completion: r.CompletionTokens,
		CacheWrite5m: u.CacheWrite5mTokens, CacheWrite1h: u.CacheWrite1hTokens,
	})
	if !ok {
		return nil, ""
	}
	return &cost, cur
}

// cliStillAnswering reports a run that timed out while its answer was still
// coming: the answer had begun and its last line of output came within
// stillStreamingWindow of the timeout (the HTTP wires' rule, stream.go). A
// run that stalled before that window is an ordinary time-out, retried.
func cliStillAnswering(call callInfo, ce *claudecli.Error) bool {
	return ce.Answering && ce.SinceOutput >= 0 && ce.SinceOutput < stillStreamingWindow(call)
}

// cliResult is the Result of an answer.
func cliResult(resp claudecli.Response) Result {
	res := cliUsageResult(resp.Usage)
	res.Text = cliResultText(resp)
	return res
}

// cliResultText is the answer's text: the structured output as compact JSON
// when the CLI gave one (--json-schema), else the result text.
func cliResultText(resp claudecli.Response) string {
	if len(resp.Structured) > 0 {
		var b bytes.Buffer
		if json.Compact(&b, resp.Structured) == nil {
			return b.String()
		}
	}
	return resp.Text
}

// cliUsageResult maps the CLI's usage as the Anthropic wire maps the
// Messages API's (anthropic.go, parseAnthropic). A usage that is not
// Present maps to zeros, which are never reported (completeCLI).
func cliUsageResult(u claudecli.Usage) Result {
	if !u.Present {
		return Result{}
	}
	return Result{
		PromptTokens:     u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens,
		CacheHitTokens:   u.CacheReadInputTokens,
		CompletionTokens: u.OutputTokens,
	}
}

// cliBilled reports a failed run whose tokens count: a refusal or a
// truncation with its usage, or any other failure whose result reported
// tokens (an error result with zeros, the usual case, counts nothing).
func cliBilled(ce *claudecli.Error) bool {
	u := ce.Usage
	// A positive count is evidence of inference even when the other
	// count is missing. Completeness is a separate question for pricing.
	return cliUsageTokens(u) > 0 || u.Present && cliModelAnswered(ce)
}

// cliSchema returns a JSON Schema the CLI can be given (a JSON object of at
// most cliMaxSchemaBytes, compact); ok false for none or one that is not.
func cliSchema(sc json.RawMessage) (json.RawMessage, bool) {
	if len(bytes.TrimSpace(sc)) == 0 {
		return nil, false
	}
	var b bytes.Buffer
	if json.Compact(&b, sc) != nil || b.Len() == 0 || b.Bytes()[0] != '{' || b.Len() > cliMaxSchemaBytes {
		return nil, false
	}
	return b.Bytes(), true
}

// cliTimeout is the timeout of one run with effort: the base timeout plus
// the thinking time of the HTTP wires' level of about the same weight (low
// → the low level's, medium and high → the high level's, xhigh and max →
// the max level's; the model's default counts as high), at least a
// translate batch's (batchTimeout), at most MaxAttemptTimeout.
func (c *HTTPClient) cliTimeout(tg target, role, effort string) (time.Duration, bool) {
	budget := ThinkingBudgetHigh
	switch effort {
	case "low":
		budget = ThinkingBudgetLow
	case "xhigh", "max":
		budget = ThinkingBudgetMax
	}
	return c.capTimeout(tg, role, max(thinkingTimeout(c.baseTimeout(), budget), c.batchTimeout(tg, role, budget)))
}

// cliRetryReason is the reason of the next attempt's start record.
func cliRetryReason(ce *claudecli.Error, wait time.Duration) string {
	what := ce.Kind.String()
	if ce.Kind == claudecli.KindThrottled {
		what = fmt.Sprintf("throttled (http %d)", cliThrottleStatus(ce))
	}
	return what + ", waited " + wait.String()
}

// cliVersionOf is the CLI's version for an error: the one the run reported,
// else the preflight's.
func cliVersionOf(ce *claudecli.Error, ready cliReady) string {
	if ce.CLIVersion != "" {
		return ce.CLIVersion
	}
	return ready.version
}

// cliPlanLimit is the error of a request the plan's limit stops (err coded
// CodeCLIPlanLimit): the scheduler's plan_limit wait (sched.PlanLimit,
// decisions D23) until until — the reset time the CLI gave; zero = none —
// or, with detail sched.DetailOverage, until the user allows paid overage
// or checks again. Until the scheduler acts on the wait, sched.IsPermanent
// is true for it and the job fails with our code.
func cliPlanLimit(providerID string, until time.Time, detail string, err error) error {
	return sched.PlanLimit(providerID, until, detail, err)
}

// cliProviderAuth is the error of a request the user (or the organization)
// must act for outside LectureFlow, after which the same request works (err
// coded CodeCLISignedOut, CodeCLIWrongBilling, CodeCLINotInstalled,
// CodeCLITooOld, CodeCLIHooksActive or CodeCLIIncompatible): sign in again,
// switch the CLI's billing, install or update it, remove a hook — the
// scheduler's provider_auth wait (sched.ProviderAuth, decisions D23). Until
// the scheduler acts on the wait, sched.IsPermanent is true for it and the
// job fails with our code.
func cliProviderAuth(providerID string, err error) error {
	return sched.ProviderAuth(providerID, err)
}

// testConnectionCLI is the wire's "测试连接": the preflight only (locate the
// CLI, its version, its sign-in), read afresh; no inference request is
// sent and nothing of the plan is used. OK means installed, new enough and
// signed in with a subscription; Latency is how long the checks took.
func testConnectionCLI(ctx context.Context, p model.Provider, modelName string) TestResult {
	start := time.Now()
	_, err := cliPreflight(ctx, p.ID, p.Name, "", true)
	latency := max(time.Since(start), time.Microsecond)
	if err == nil {
		return TestResult{OK: true, Latency: latency}
	}
	var ce *model.CodedError
	switch {
	case errors.As(err, &ce):
		// The probe form of the code: its text is the Chinese message alone.
		msg := ce.Info.Code
		if ce.Err != nil {
			msg = ce.Err.Error()
		}
		err = probeErr(ce.Info.Code, ce.Info.Params, msg)
	case errors.Is(err, context.DeadlineExceeded):
		err = probeErr(CodeProbeTimeout, map[string]any{"seconds": ProbeTimeout.Seconds()},
			fmt.Sprintf("请求超时（超过 %s）：Claude Code CLI 没有及时回应", ProbeTimeout))
	default:
		err = probeErr(CodeProbeFailed, nil, strings.TrimSpace(err.Error()))
	}
	r := failedTest(err)
	r.Latency = latency
	return r
}

// probeModelsCLI is the wire's "探测模型": the built-in list (cliModels).
func probeModelsCLI(ctx context.Context, p model.Provider) ([]string, error) {
	return append([]string(nil), cliModels...), nil
}
