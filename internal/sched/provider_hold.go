// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

// Providers that wait (oai-step4; .claude/oai-brief-2.md W3; shared
// contract §5; decisions D11, D23).
//
// A wire reports with a ProviderWaitError that its provider cannot take
// requests until something outside the request changes: the subscription's
// usage limit is reached (plan_limit) or the user has to sign in again
// (provider_auth). The scheduler then
//
//   - does not fail the job and does not retry it: the run that got the
//     signal goes back to queued (running → failed → queued in one
//     transaction, §4.7's pattern as for the power policy's requeues, with
//     its attempt unchanged and the coded error kept in job.error), and the
//     scan gives every queued job of that provider the waiting_for of the
//     hold (ProviderWaitState.WaitingFor) instead of starting it — as the
//     off-peak rule does (OffpeakWait). The stages of failsOnProviderWait
//     are the exception: they fail (see there);
//   - holds the provider in the API pool: a request of another job to it
//     gets the hold back from Acquire at once (nothing is sent), so that job
//     ends and is requeued the same way instead of trying for itself — also
//     a request that was already waiting for a concurrency slot when the
//     hold began; requests without a job (an interactive call the user waits
//     for) are not held, as for the off-peak rule;
//   - never lowers the API pool's concurrency (it is not a rate limit) and
//     never backs off.
//
// The hold is registered when the run that got the signal ends (finish),
// or earlier when the wire tells the pool at once (Pool.NoteProviderWait).
//
// A hold ends:
//
//   - plan_limit with a reset time: at that time, but never sooner than
//     ProviderWaitMinimum after the latest signal. If the trial after a near
//     reset gets another near reset, subsequent trials use the full probe
//     interval until the provider gives a different answer. The same signal
//     registered twice changes nothing;
//   - plan_limit without one: every PlanLimitProbeInterval one job may start
//     as a trial, and that job sends one request; once the provider answers
//     it, the hold ends; a new signal starts the next interval;
//   - plan_limit:overage and provider_auth: only through ResumeProvider (the
//     user signed in, chose "现在重试", turned allow_paid_overage on, …).
//
// A hold that ends without proof that the provider answers (a reset time
// passed, ResumeProvider) leaves the provider unverified, as every provider
// that can send such a signal (caps.Auth other than api_key) is when the
// program starts: until it answers once, one job at a time may start and
// that job sends one request at a time (its trial). So a restart, or a "现在
// 重试" that came too early, costs one request, not one per queued job:
// when the trial gets the signal again, the provider is held and the other
// jobs wait at once. Nothing of this is stored: after a restart the first
// trial request finds the state again.
//
// The wires' side of it (contract for every wire of a provider whose
// caps.Auth is not api_key):
//
//   - every request goes through the APIPool's Acquire, with the job's
//     context (sched.WithJob), and its slot is released when the request is
//     over;
//   - every attempt reports its RequestEnd (RequestSink, sched.ReportRequest)
//     with the provider's id in ProviderID, before the slot is released.
//     A RequestPhase or an ok, truncated or refused end normally verifies
//     the provider. A protected CLI trial at startup or after a paid-overage
//     pause waits for RequestBillingClear or NoteProviderWait even after
//     these events. RequestBackoff announces a retry of a failed attempt;
//   - the wait signal is a ProviderWaitError (PlanLimit, ProviderAuth), never
//     retried, never reported to RateFeedback.Throttled, and wrapped with %w
//     by everything between the wire and the scheduler.
//
// A wire that reports no request events leaves only one proof that the
// provider answers: its trial run ending done after sending a request
// (trialEnded). A CLI trial requiring billing clearance needs the wire's
// explicit disposition even if the job succeeded.

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/state"
)

// RequestBillingClear is a RequestEvent phase from the CLI wire. After the
// complete response is classified and before releasing the slot, report it on
// the job's context with the ProviderID, CallID and N of its RequestStart if
// more requests may run. An ordinary success can omit overage when no pause
// existed. With protection enabled, a recheck of a paid-overage pause needs
// an explicit report that overage is no longer in use. Otherwise the wire
// reinstates the hold through NoteProviderWait.
const RequestBillingClear = "billing_clear"

// PlanLimitProbeInterval is how long a provider whose plan limit came
// without a reset time waits before one request tries again.
const PlanLimitProbeInterval = 15 * time.Minute

// PlanLimitResetMargin treats a past or immediately due reset time as unusable.
const PlanLimitResetMargin = 5 * time.Second

// ProviderWaitMinimum is the shortest hold after a wait signal with a reset
// time. Repeated near reset signals use PlanLimitProbeInterval instead.
const ProviderWaitMinimum = time.Minute

// failsOnProviderWait are the stages a wait signal fails instead of putting
// them back in the queue (lead rulings after review R106). The provider is
// held all the same, so the other jobs wait; while it is held such a job is
// not kept in the queue by the hold either: it starts, gets the hold back
// from Acquire (nothing is sent) and fails the same way, and it is never
// the provider's probe. Nothing reruns it when the provider is usable
// again: the user retries it — as before providers could wait at all.
//
// Both stages are here because, waiting, they would stop every
// transcription of the course, while failed they stop none:
//
//   - glossary_review: a review that is pending, queued or running holds
//     the course's asr (state.reviewHoldsASR, SPEC-v2 G3.1); a failed one
//     does not (appendix D2). By the time the signal reaches the scheduler
//     the stage has already applied its D2 fallback (the janitor not
//     available), and it fails as D2 has it.
//   - material_terms: the review waits for the term extraction of every
//     material of the course, course-wide ones included, while it is queued
//     or running (state.reviewDeps), and a pending review holds the course's
//     asr; a failed extraction holds the review no more. (One bound to a
//     lecture or teaching week holds that lecture's asr either way, SPEC
//     §4.3.)
//
// glossary_seed is not here: until it is done the course's asr waits for it
// anyway (SPEC §4.3), so its waiting stops nothing that its failure would
// not.
var failsOnProviderWait = map[string]bool{model.StageGlossaryReview: true, model.StageMaterialTerms: true}

// trialSettle bounds how long a trial job's next request waits after its
// last one ended without an answer and without a retry being announced
// (RequestBackoff): long enough for the stage to end after a wait signal,
// short enough that a stage that does not stop its other requests on a
// fatal error is not held for good.
const trialSettle = 10 * time.Second

// ProviderWaitState is a provider's hold, for the resource bar and the
// settings page (Scheduler.ProviderWaits).
type ProviderWaitState struct {
	// Reason is model.WaitPlanLimit or model.WaitProviderAuth.
	Reason string
	// Until is the usable reset time the service gave. It is zero when no
	// time was given, it is stale, or repeated near resets require probing.
	Until time.Time
	// Detail is "" or DetailOverage (plan_limit only).
	Detail string
	// Since is when the provider started waiting for this reason (a new
	// signal of the same reason and detail keeps it).
	Since time.Time
}

// WaitingFor returns the waiting_for of a job held by w: provider_auth,
// plan_limit:overage, plan_limit:<unix seconds> or plan_limit.
func (w ProviderWaitState) WaitingFor() string {
	switch {
	case w.Reason != model.WaitPlanLimit:
		return w.Reason
	case w.Detail == DetailOverage:
		return model.WaitPlanLimitOverage
	case !w.Until.IsZero():
		return model.WaitPlanLimitUntil(w.Until)
	}
	return model.WaitPlanLimit
}

// probes reports whether the hold ends by trial requests.
func (w ProviderWaitState) probes() bool {
	return w.Reason == model.WaitPlanLimit && w.Detail == "" && w.Until.IsZero()
}

// expires reports whether the hold ends at Until.
func (w ProviderWaitState) expires() bool {
	return w.Reason == model.WaitPlanLimit && w.Detail == "" && !w.Until.IsZero()
}

// heldError is what Acquire returns for a job's request to a held provider:
// the hold's ProviderWaitError (so the job is requeued like the one that
// got the signal), marked as not coming from the service, so it does not
// renew the hold.
type heldError struct{ w *ProviderWaitError }

func (e *heldError) Error() string { return e.w.Error() }
func (e *heldError) Unwrap() error { return e.w }

func fromHold(err error) bool {
	var h *heldError
	if errors.As(err, &h) {
		return true
	}
	var n *wireNotedWait
	return errors.As(err, &n) && n.noted.Load()
}

// ProviderWaitAlreadyNoted marks the disposition already delivered to the
// pool. Stage completion requeues the job but must not deliver it again:
// an intervening recheck may already have cleared this very disposition.
func ProviderWaitAlreadyNoted(err error) error {
	if w, ok := AsProviderWait(err); ok {
		return &heldError{w}
	}
	return err
}

// wireNotedWait keeps the error passed to the pool identical to the error
// returned by the wire. The pool accepts its first notification only.
type wireNotedWait struct {
	w     *ProviderWaitError
	noted atomic.Bool
}

func (e *wireNotedWait) Error() string { return e.w.Error() }
func (e *wireNotedWait) Unwrap() error { return e.w }

// ProviderWaitForNote prepares a wire wait for notification before returning
// it to the scheduler. Wrapping the same wait again preserves its identity.
func ProviderWaitForNote(err error) error {
	var n *wireNotedWait
	if errors.As(err, &n) {
		return err
	}
	if fromHold(err) {
		return err
	}
	if w, ok := AsProviderWait(err); ok {
		return &wireNotedWait{w: w}
	}
	return err
}

type loginChangedRequeue struct{ err error }

func (e *loginChangedRequeue) Error() string { return e.err.Error() }
func (e *loginChangedRequeue) Unwrap() error { return e.err }

// LoginChangedRequeue marks a cleared wait whose attempt belongs to an ended
// sign-in. The scheduler re-admits the stage through its normal queue.
func LoginChangedRequeue(err error) error {
	return &loginChangedRequeue{ProviderWaitAlreadyNoted(err)}
}

func IsLoginChangedRequeue(err error) bool {
	var changed *loginChangedRequeue
	return errors.As(err, &changed)
}

// provWait is the hold state of one provider (Pool.waits, guarded by
// Pool.hmu).
type provWait struct {
	held *ProviderWaitState
	err  error // the coded error of the signal (job.error of the jobs it holds)
	// heldAt: when the latest signal came (ProviderWaitMinimum).
	heldAt time.Time
	// sigUntil: the reset time of the signal the hold was set from, as the
	// service gave it (before the margin and the rules below); probed: a
	// trial request went out since. The same signal again — registered by
	// the wire and by the run's end, or the answer of another request sent
	// before the hold — finds the same reason, detail and sigUntil without a
	// probe in between, and changes nothing.
	sigUntil time.Time
	probed   bool
	// resetPassed marks a trial after a near reset or repeated near resets.
	// Another near reset then starts a full probe interval. A different
	// answer clears this marker.
	resetPassed bool
	// unverified: nothing has shown yet that the provider answers; one
	// trial at a time.
	unverified bool
	// checkBilling marks the CLI's initial trial or a paid-overage hold,
	// including a user recheck. While protection is on, only the wire's
	// billing verdict can authorize normal throughput in these cases.
	checkBilling bool
	// request owns the trial's granted slot until release, even after RequestEnd.
	request *trialGrant
	// nextProbe: a hold that probes allows its next trial from then on.
	nextProbe time.Time
	// The trial: the job that may send (trialJob), whether it sent a request
	// (trialSent), whether one is in flight (trialBusy), and when (real
	// time) its last request ended without an answer (trialFailed; zero
	// after a retry was announced).
	trialJob    string
	trialSent   bool
	trialBusy   bool
	trialFailed time.Time
	// trialGen numbers the trials, so a request of an earlier one does not
	// change the next.
	trialGen uint64
	// changed is closed (and replaced) on every change.
	changed chan struct{}
}

func (w *provWait) notifyLocked() {
	close(w.changed)
	w.changed = make(chan struct{})
}

func (w *provWait) resetTrialLocked() {
	w.trialJob, w.trialSent, w.trialBusy, w.trialFailed = "", false, false, time.Time{}
	w.request = nil
	w.trialGen++
}

// active reports whether anything holds or gates the provider.
func (w *provWait) active() bool { return w.held != nil || w.unverified }

// expireLocked ends a hold whose reset time has come, and at least
// ProviderWaitMinimum after its latest signal: the provider is then
// unverified (the first request after the reset is a trial).
func (w *provWait) expireLocked(now time.Time) bool {
	if w.held == nil || !w.held.expires() || now.Before(w.held.Until) || now.Before(w.heldAt.Add(ProviderWaitMinimum)) {
		return false
	}
	nearReset := w.held.Until.Before(w.heldAt.Add(PlanLimitProbeInterval))
	w.held, w.err, w.unverified, w.nextProbe = nil, nil, true, time.Time{}
	w.resetPassed = nearReset
	w.resetTrialLocked()
	w.notifyLocked()
	return true
}

// trialFreeLocked reports whether a job may become the trial now.
func (w *provWait) trialFreeLocked(now time.Time) bool {
	if w.trialJob != "" {
		return false
	}
	if w.held != nil {
		return w.held.probes() && !now.Before(w.nextProbe)
	}
	return w.unverified
}

// verifiedLocked: the provider answered; nothing holds or gates it any more.
func (w *provWait) verifiedLocked() {
	w.held, w.err, w.unverified, w.nextProbe = nil, nil, false, time.Time{}
	w.resetPassed, w.checkBilling = false, false
	w.resetTrialLocked()
	w.notifyLocked()
}

// provBlock counts a running job's requests waiting for another job's (or
// their own earlier) trial request, with the waiting_for they say.
type provBlock struct {
	n      int
	reason string
}

// capsOf returns the capabilities of a provider of the settings; known is
// false in legacy mode and for a provider that is gone.
func (p *Pool) capsOf(provider string) (caps model.ProviderCaps, known bool) {
	if p.set == nil {
		return caps, false
	}
	pr, ok := p.set.Provider(provider)
	if !ok {
		return caps, false
	}
	return pr.Caps(), true
}

// waitCapableCaps reports whether a provider's wire can send a wait signal,
// by its capabilities: one the user signs in to rather than keys
// (subscription providers). Such a provider starts unverified.
func waitCapableCaps(caps model.ProviderCaps, known bool) bool {
	return known && caps.Auth != model.AuthAPIKey
}

// budgetCaps reports whether a provider's requests count toward the daily
// budget (caps.DailyBudget). Legacy providers and providers that are gone
// count, as before.
func budgetCaps(caps model.ProviderCaps, known bool) bool { return !known || caps.DailyBudget }

func (p *Pool) waitCapable(provider string) bool { return waitCapableCaps(p.capsOf(provider)) }

func (p *Pool) cliWire(provider string) bool {
	caps, known := p.capsOf(provider)
	return known && caps.Wire == model.WireCLIStream
}

func (p *Pool) needsBillingClearLocked(provider string, w *provWait) bool {
	if !w.checkBilling {
		return false
	}
	pr, ok := p.set.Provider(provider) // the user can change the setting during the trial
	return !ok || !pr.AllowOverage
}

// countsTowardBudget: budgetCaps of the provider.
func (p *Pool) countsTowardBudget(provider string) bool { return budgetCaps(p.capsOf(provider)) }

// waitEntry returns the hold state of provider, creating it (unverified when
// capable is true). Caller holds p.hmu.
func (p *Pool) waitEntryLocked(provider string, capable bool) *provWait {
	w := p.waits[provider]
	if w == nil {
		w = &provWait{unverified: capable, checkBilling: capable && p.cliWire(provider), changed: make(chan struct{})}
		p.waits[provider] = w
	}
	return w
}

// waitChanged tells the scheduler that a hold began or ended (it kicks a
// scan and announces it). Never called with a lock held.
func (p *Pool) waitChanged() {
	p.hmu.Lock()
	fn := p.onWait
	p.hmu.Unlock()
	if fn != nil {
		fn()
	}
}

// providerGate is the scan's view of a provider's hold for a queued job:
// reason is the job's waiting_for when it may not start ("" = nothing holds
// it); trial reports that it may start anyway as the provider's trial, if
// it then gets it (takeTrial) — only after every other check passed, so a
// trial is not taken by a job that does not start; held reports that the
// provider is held (not only unverified).
func (p *Pool) providerGate(provider string, now time.Time) (reason string, trial, held bool) {
	capable := p.waitCapable(provider)
	p.hmu.Lock()
	w := p.waits[provider]
	if w == nil && !capable {
		p.hmu.Unlock()
		return "", false, false
	}
	w = p.waitEntryLocked(provider, capable)
	expired := w.expireLocked(now)
	switch {
	case w.held != nil:
		reason, held = w.held.WaitingFor(), true
	case w.unverified:
		reason = model.WaitAPISlot
	}
	trial = reason != "" && w.trialFreeLocked(now)
	p.hmu.Unlock()
	if expired {
		slog.Info("LLM provider: its usage limit reset time has come; one request tries first", "provider", provider)
		p.waitChanged()
	}
	return reason, trial, held
}

// takeTrial makes jobID the provider's trial if the trial is free now.
func (p *Pool) takeTrial(provider, jobID string, now time.Time) bool {
	p.hmu.Lock()
	defer p.hmu.Unlock()
	w := p.waits[provider]
	if w == nil {
		return false
	}
	w.expireLocked(now)
	if !w.trialFreeLocked(now) {
		return false
	}
	w.resetTrialLocked()
	w.trialJob = jobID
	w.notifyLocked()
	return true
}

// trialGrant is a granted trial request (admitProvider).
type trialGrant struct {
	p        *Pool
	provider string
	w        *provWait
	gen      uint64
	// Bound by the synchronous RequestStart after Acquire (under p.hmu).
	callID string
	n      int
}

// mine reports whether the grant's trial is still the provider's. Caller
// holds p.hmu.
func (g *trialGrant) mineLocked() bool {
	return g.p.waits[g.provider] == g.w && g.w.trialGen == g.gen && g.w.trialJob != ""
}

// sent: the request got its slot and goes out.
func (g *trialGrant) sent() {
	g.p.hmu.Lock()
	if g.mineLocked() {
		g.w.trialSent = true
		if g.w.checkBilling {
			g.w.request = g
		}
		if g.w.held != nil {
			g.w.probed = true // its answer is news, even if it reads like the hold's signal
		}
	}
	g.p.hmu.Unlock()
}

// done: the request is over (its slot released, or never granted).
func (g *trialGrant) done() {
	g.p.hmu.Lock()
	if g.mineLocked() && g.w.trialBusy {
		g.w.trialBusy = false
		g.w.request = nil
		g.w.notifyLocked()
	}
	g.p.hmu.Unlock()
}

// A CLI request outside a job participates in the protected trial, without
// impersonating a database job or changing its budget, priority or usage.
// The identity is per Complete, so retries and billing events have one owner.
// Existing sinks still see exactly the same events and usage.
type cliInteractiveTrial struct {
	parent context.Context
	pool   *Pool
	id     string
}
type cliInteractiveKey struct{}

func (p *Pool) WithCLITrial(ctx context.Context, callID string) (context.Context, func()) {
	if _, ok := JobFrom(ctx); ok {
		return ctx, func() {}
	}
	t := &cliInteractiveTrial{ctx, p, "\x00cli:" + callID}
	return WithStatsSink(context.WithValue(ctx, cliInteractiveKey{}, t), t), func() { p.trialEnded(t.id, false) }
}
func (t *cliInteractiveTrial) ReportRequest(ev RequestEvent) {
	t.pool.trialEvent(t.id, ev)
	ReportRequest(t.parent, ev)
}
func (t *cliInteractiveTrial) AddUsage(p, c, h int64)          { ReportUsage(t.parent, p, c, h) }
func (t *cliInteractiveTrial) Update(fn func(*model.JobStats)) { UpdateStats(t.parent, fn) }

// admitProvider decides a job's request to provider against its hold:
// nothing holds it (nil, nil); it is the provider's trial request (a
// grant); it is refused with the hold (a heldError); or it waits (another
// job's trial on an unverified provider, its own trial's request in
// flight, or that request just ended without an answer) until something
// changes or ctx is done.
func (p *Pool) admitProvider(ctx context.Context, provider string, capable bool) (*trialGrant, error) {
	j, hasJob := JobFrom(ctx)
	interactive, _ := ctx.Value(cliInteractiveKey{}).(*cliInteractiveTrial)
	if !hasJob {
		if interactive == nil {
			return nil, nil
		}
		j.ID = interactive.id // a trial identity only, never sent to the database
	}
	blocked := false
	defer func() {
		if blocked {
			p.unblockProvider(j.ID)
		}
	}()
	for {
		now := p.o.Now()
		p.hmu.Lock()
		w := p.waits[provider]
		if w == nil && !capable {
			p.hmu.Unlock()
			return nil, nil
		}
		w = p.waitEntryLocked(provider, capable)
		expired := w.expireLocked(now)
		if !w.active() || !hasJob && !p.needsBillingClearLocked(provider, w) {
			p.hmu.Unlock()
			if expired {
				p.waitChanged()
			}
			return nil, nil
		}
		if w.trialJob == "" && w.trialFreeLocked(now) && !(w.held != nil && failsOnProviderWait[j.Stage]) {
			w.trialJob = j.ID // a running job takes the trial (never a probe of a stage that fails on the hold)
		}
		var wake <-chan time.Time
		reason := model.WaitAPISlot
		if w.held != nil {
			reason = w.held.WaitingFor()
		}
		if w.trialJob == j.ID {
			settled := w.trialFailed.IsZero() || time.Since(w.trialFailed) >= trialSettle
			if !w.trialBusy && settled && !(w.held != nil && !w.trialFailed.IsZero()) {
				w.trialBusy, w.trialFailed = true, time.Time{}
				g := &trialGrant{p: p, provider: provider, w: w, gen: w.trialGen}
				p.hmu.Unlock()
				if expired {
					p.waitChanged()
				}
				return g, nil
			}
			if !w.trialBusy && settled {
				// A probe whose request ended without an answer: the job
				// is not sent again, it waits like the others.
				err := &heldError{w: p.holdErrLocked(provider, w)}
				p.hmu.Unlock()
				return nil, err
			}
			if !w.trialFailed.IsZero() {
				wake = time.After(trialSettle - time.Since(w.trialFailed))
			}
		} else if w.held != nil {
			err := &heldError{w: p.holdErrLocked(provider, w)}
			p.hmu.Unlock()
			if expired {
				p.waitChanged()
			}
			return nil, err
		}
		ch := w.changed
		if !blocked {
			blocked = true
			p.blockProvider(j.ID, reason)
		} else {
			p.setBlockReason(j.ID, reason)
		}
		p.hmu.Unlock()
		if expired {
			p.waitChanged()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ch:
		case <-wake:
		}
	}
}

// stillAdmitted checks again, once a job's request got its concurrency slot,
// what admitProvider decided before it waited for it: the provider may have
// begun to wait meanwhile. The request goes on when nothing holds the
// provider or it is the provider's current trial request; it gets the hold
// (err) when the provider is held; again is true when the provider became
// unverified and another trial decides first (admitProvider waits for it).
func (p *Pool) stillAdmitted(ctx context.Context, provider string, trial *trialGrant) (again bool, err error) {
	_, hasJob := JobFrom(ctx)
	if !hasJob && ctx.Value(cliInteractiveKey{}) == nil {
		return false, nil
	}
	now := p.o.Now()
	p.hmu.Lock()
	w := p.waits[provider]
	if w == nil {
		p.hmu.Unlock()
		return false, nil
	}
	expired := w.expireLocked(now)
	switch {
	case !w.active() || !hasJob && !p.needsBillingClearLocked(provider, w):
	case trial != nil && trial.mineLocked():
	case w.held != nil:
		err = &heldError{w: p.holdErrLocked(provider, w)}
	default:
		again = true
	}
	p.hmu.Unlock()
	if expired {
		p.waitChanged()
	}
	return again, err
}

// holdErrLocked is the ProviderWaitError of w's hold. Caller holds p.hmu.
func (p *Pool) holdErrLocked(provider string, w *provWait) *ProviderWaitError {
	h := w.held
	err := w.err
	if err == nil {
		err = Permanent(errors.New("provider " + provider + " waits: " + h.Reason))
	}
	return &ProviderWaitError{Reason: h.Reason, ProviderID: provider, Until: h.Until, Detail: h.Detail, Err: err}
}

func (p *Pool) blockProvider(jobID, reason string) {
	p.mu.Lock()
	b := p.provBlocked[jobID]
	if b == nil {
		b = &provBlock{}
		p.provBlocked[jobID] = b
	}
	b.n++
	b.reason = reason
	p.mu.Unlock()
}

func (p *Pool) setBlockReason(jobID, reason string) {
	p.mu.Lock()
	if b := p.provBlocked[jobID]; b != nil {
		b.reason = reason
	}
	p.mu.Unlock()
}

func (p *Pool) unblockProvider(jobID string) {
	p.mu.Lock()
	if b := p.provBlocked[jobID]; b != nil {
		if b.n--; b.n <= 0 {
			delete(p.provBlocked, jobID)
		}
	}
	p.mu.Unlock()
}

// ProviderBlocked reports whether a running job has a request waiting in
// Acquire for a provider's trial (for waiting_for, like BudgetBlocked), and
// what it waits for.
func (p *Pool) ProviderBlocked(jobID string) (reason string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if b := p.provBlocked[jobID]; b != nil && b.n > 0 {
		return b.reason, true
	}
	return "", false
}

// holdProvider records a wait signal from the service (a run's error, or
// NoteProviderWait): the provider is held until the hold ends (see the file
// comment). The same signal again (the hold's reason, detail and reset time
// as the service gave it, no probe sent since) changes nothing. A reset time
// following an expired near reset counts as no usable time. A plan limit
// without a usable time allows its next trial PlanLimitProbeInterval later.
func (p *Pool) holdProvider(w *ProviderWaitError) {
	now := p.o.Now()
	raw := w.Until.Round(0) // no monotonic reading: compared with the pool's clock
	p.hmu.Lock()
	e := p.waitEntryLocked(w.ProviderID, false)
	// The wire can report paid overage before its stage returns an ordinary
	// plan-limit error for the same response. That error's automatic reset
	// must not replace the already registered manual hold.
	if e.held != nil && e.held.Detail == DetailOverage && w.Reason == model.WaitPlanLimit && w.Detail == "" && p.needsBillingClearLocked(w.ProviderID, e) {
		p.hmu.Unlock()
		return
	}
	if e.held != nil && e.held.Reason == w.Reason && e.held.Detail == w.Detail && e.sigUntil.Equal(raw) && !e.probed {
		p.hmu.Unlock()
		return
	}
	until, why := raw, ""
	nearAgain := e.resetPassed && w.Reason == model.WaitPlanLimit && w.Detail == "" &&
		until.After(now) && until.Before(now.Add(PlanLimitProbeInterval))
	switch {
	case until.IsZero():
	case !until.After(now.Add(PlanLimitResetMargin)):
		until, why = time.Time{}, "the reset time the service gave is not in the future"
	case nearAgain:
		until, why = time.Time{}, "the reset time came, and the service gave a near one again"
	}
	st := ProviderWaitState{Reason: w.Reason, Until: until, Detail: w.Detail, Since: now}
	if e.held != nil && e.held.Reason == st.Reason && e.held.Detail == st.Detail {
		st.Since = e.held.Since
	}
	e.held, e.err, e.unverified, e.heldAt = &st, w.Err, false, now
	e.checkBilling = (st.Reason == model.WaitProviderAuth || st.Detail == DetailOverage) && p.cliWire(w.ProviderID)
	e.sigUntil, e.probed, e.resetPassed = raw, false, nearAgain
	e.nextProbe = time.Time{}
	if st.probes() {
		e.nextProbe = now.Add(PlanLimitProbeInterval)
	}
	e.resetTrialLocked()
	e.notifyLocked()
	p.hmu.Unlock()
	if why != "" {
		slog.Info("LLM provider: "+why+"; tried again like a limit without one",
			"provider", w.ProviderID, "reset", w.Until.UTC().Format(time.RFC3339))
	}
	slog.Info("LLM provider cannot take requests for now; its jobs wait", "provider", w.ProviderID,
		"waiting_for", st.WaitingFor(), "code", codeOf(w.Err))
	p.waitChanged()
}

// holdReason is the waiting_for of provider's hold now ("" when it is not
// held).
func (p *Pool) holdReason(provider string) string {
	now := p.o.Now()
	p.hmu.Lock()
	w := p.waits[provider]
	reason, expired := "", false
	if w != nil {
		expired = w.expireLocked(now)
		if w.held != nil {
			reason = w.held.WaitingFor()
		}
	}
	p.hmu.Unlock()
	if expired {
		p.waitChanged()
	}
	return reason
}

// NoteProviderWait registers a wait signal the moment a wire classifies it,
// before its stage has returned: requests of other jobs made in between get
// the hold instead of being sent. A wire reaches it with a type assertion
// on its APIPool (as llm.RateFeedback) and calls it before it releases the
// request's slot; the end of the run registers the same signal again
// (finish), which changes nothing (holdProvider). It
// reports whether err is a wait signal (one the pool itself handed back
// does not count, nor one without a provider id).
func (p *Pool) NoteProviderWait(err error) bool {
	w, ok := AsProviderWait(err)
	if !ok || w.ProviderID == "" {
		return false
	}
	var n *wireNotedWait
	if errors.As(err, &n) {
		if !n.noted.CompareAndSwap(false, true) {
			return false
		}
	} else if fromHold(err) {
		return false
	}
	p.holdProvider(w)
	return true
}

// trialEnded is called when a run ends (finish), after holdProvider for a
// wait signal: if the job was a provider's trial, a run that ended done
// after sending a request proves the provider answers, except when the CLI
// wire must settle billing. Otherwise the trial is free again, and a probe
// that sent its request has used its interval.
func (p *Pool) trialEnded(jobID string, done bool) {
	now := p.o.Now()
	changed := false
	p.hmu.Lock()
	for provider, w := range p.waits {
		if w.trialJob != jobID {
			continue
		}
		changed = true
		switch {
		case done && w.trialSent && !p.needsBillingClearLocked(provider, w):
			w.verifiedLocked()
		case w.trialSent && w.held != nil && w.held.probes():
			w.nextProbe = now.Add(PlanLimitProbeInterval)
			fallthrough
		default:
			w.resetTrialLocked()
			w.notifyLocked()
		}
	}
	p.hmu.Unlock()
	if changed {
		p.waitChanged()
	}
}

// trialEvent takes a running job's request event (run.ReportRequest): an
// answer of the provider's trial job ends the hold; an attempt that ended
// without one keeps the trial's next request waiting (trialSettle) unless a
// retry is announced.
func (p *Pool) trialEvent(jobID string, ev RequestEvent) {
	if jobID == "" || ev.ProviderID == "" {
		return
	}
	verified := false
	p.hmu.Lock()
	w := p.waits[ev.ProviderID]
	if w == nil || w.trialJob != jobID {
		p.hmu.Unlock()
		return
	}
	needsBilling := p.needsBillingClearLocked(ev.ProviderID, w)
	switch ev.Phase {
	case RequestStart:
		if g := w.request; g != nil && g.callID == "" && ev.CallID != "" && ev.N > 0 {
			g.callID, g.n = ev.CallID, ev.N
		}
	case RequestBillingClear:
		g := w.request
		verified = g != nil && g.callID != "" && g.callID == ev.CallID && g.n == ev.N
	case RequestPhase:
		verified = !needsBilling
	case RequestEnd:
		switch ev.Outcome {
		case model.LLMOutcomeOK, model.LLMOutcomeTruncated, model.LLMOutcomeRefused:
			verified = !needsBilling
		case model.LLMOutcomeCanceled:
		default:
			w.trialFailed = time.Now()
		}
	case RequestBackoff:
		if !w.trialFailed.IsZero() {
			w.trialFailed = time.Time{}
			w.notifyLocked()
		}
	}
	if verified {
		w.verifiedLocked()
	}
	p.hmu.Unlock()
	if verified {
		slog.Info("LLM provider answers again; its jobs go on", "provider", ev.ProviderID)
		p.waitChanged()
	}
}

// resumeProvider ends a provider's hold (ResumeProvider): it is unverified
// then (one trial first). A provider that is not held is left as it is.
func (p *Pool) resumeProvider(provider string) bool {
	p.hmu.Lock()
	cli := p.cliWire(provider)
	w := p.waitEntryLocked(provider, cli)
	reason := ""
	if w.held != nil {
		reason = w.held.WaitingFor()
	} else if !cli || w.unverified && w.checkBilling {
		p.hmu.Unlock()
		return false // do not replace a protected trial already in progress
	}
	// Explicit recheck can follow a change of login or paid-credit settings.
	// Only automatic ordinary quota probes may reopen on the writing phase.
	w.checkBilling = cli
	w.held, w.err, w.unverified, w.nextProbe = nil, nil, true, time.Time{}
	w.resetPassed = false // the user's word: the next signal is taken as it comes
	w.resetTrialLocked()
	w.notifyLocked()
	p.hmu.Unlock()
	slog.Info("LLM provider's wait ended by the user; one request tries first", "provider", provider, "was", reason)
	p.waitChanged()
	return true
}

// ProviderWaits returns the providers that are held now, by id.
func (p *Pool) ProviderWaits() map[string]ProviderWaitState {
	now := p.o.Now()
	out := map[string]ProviderWaitState{}
	expired := false
	p.hmu.Lock()
	for id, w := range p.waits {
		if w.expireLocked(now) {
			expired = true
		}
		if w.held != nil {
			out[id] = *w.held
		}
	}
	p.hmu.Unlock()
	if expired {
		p.waitChanged()
	}
	return out
}

// dropWait forgets a deleted provider's hold (its waiting requests then
// find the provider gone).
func (p *Pool) dropWait(provider string) {
	p.hmu.Lock()
	if w := p.waits[provider]; w != nil {
		delete(p.waits, provider)
		w.notifyLocked()
	}
	p.hmu.Unlock()
}

// codeOf is the code of a coded error ("" when err has none), for logs.
func codeOf(err error) string {
	var ce *model.CodedError
	if errors.As(err, &ce) {
		return ce.Info.Code
	}
	return ""
}

// ---------- the scheduler's side ----------

// ResumeProvider ends a provider's wait now: the user signed in again,
// chose "现在重试", used a reset credit, or turned allow_paid_overage on.
// The next scan runs at once; it starts one job of the provider as its
// trial, and the others follow once the provider answered (a provider that
// is still not usable sends the signal again, and the jobs wait again after
// that one request). A provider that does not wait: only the scan.
func (s *Scheduler) ResumeProvider(providerID string) {
	if s.pool.resumeProvider(providerID) {
		s.ev.Changed("system", "")
	}
	s.Kick()
}

// ProviderWaits returns the providers waiting now, by id: their Reason,
// Until, Detail and Since (for the resource bar and the settings page).
func (s *Scheduler) ProviderWaits() map[string]ProviderWaitState { return s.pool.ProviderWaits() }

// providerWaitRequeue puts a run that ended with a wait signal back in the
// queue: running → failed → queued in one transaction through
// state.TransitionJob (§4.7's pattern, as state.PowerRequeue: "failed" is
// never committed on its own), job.error = the signal's coded error (the
// stage card says why it waits), the attempt unchanged (it did not fail;
// no try is used up, so model.CountedAttempts is not raised either).
func (s *Scheduler) providerWaitRequeue(ctx context.Context, jobID, errText string) error {
	zero := 0.0
	return s.st.Tx(ctx, func(tx db.Store) error {
		if err := state.TransitionJob(ctx, tx, jobID, model.StatusRunning, model.StatusFailed, db.JobFinish{Error: &errText}); err != nil {
			return err
		}
		return state.TransitionJob(ctx, tx, jobID, model.StatusFailed, model.StatusQueued, db.JobFinish{Progress: &zero})
	})
}

// providerWaitOf returns the wait signal a run ended with: the service's or
// the one the API pool handed back for a held provider (fromHold), with a
// provider id (the run's provider when the signal names none).
func providerWaitOf(r *run, runErr error) (*ProviderWaitError, bool) {
	w, ok := AsProviderWait(runErr)
	if !ok {
		return nil, false
	}
	if w.ProviderID == "" {
		if r.provider == "" {
			return nil, false
		}
		c := *w
		c.ProviderID = r.provider
		w = &c
	}
	return w, true
}
