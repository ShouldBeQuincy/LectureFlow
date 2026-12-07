// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/sched"
)

// One HTTP attempt of the Responses wire: HTTPClient.attempt for the
// official dialect. What it keeps of attempt: the API pool slot for the
// whole attempt, the sent hook, the attempt timeout (call.timeout) and the
// idle timeout (call.idle, through newIdleTimer), the call log's start and
// end records, the request events (start, phase, activity, end), the debug
// log, the drain of a finished stream (SEC4 L5) and the mapping of transport
// failures (answer). What it adds: a settle hook that runs while the slot is
// still held (settleResponses: wait signals reach the API pool before the
// slot is free), and the dialect's observe hook on the answer's headers
// (the Codex dialect's x-codex-* usage). What it does not: the request's
// headers are the dialect's (official: Authorization from the sign-in,
// Content-Type, no Accept; Codex: responses_codex.go), the
// stream is read by readResponsesStream, an error status by
// responsesDialect.httpFailure (no byte of the server's body is kept), a 3xx
// is a bad response, and neither the answer nor the token goes to the debug
// log. A phase event comes only from reading a 200 event stream.

// responsesTry is what one attempt gave.
type responsesTry struct {
	res  Result
	aerr *attemptErr
	// fail: the class and identifiers of aerr when the answer itself failed
	// (an error status, a failed or malformed stream, truncation, refusal);
	// class respClassNone for a transport failure or success.
	fail responsesFailure
	// out: the stream's outcome (usage, usageInfo); zero without a stream.
	out responsesOutcome
	// start: when the request was sent; zero = it was not (the pool refused,
	// the sign-in gave no token).
	start time.Time
	// authErr: the sign-in gave no token; nothing was sent.
	authErr error
	// fatal: the request could not be made at all (permanent).
	fatal error

	// Set by settleResponses inside the slot:
	// wait: the attempt's wait signal (a *sched.ProviderWaitError), already
	// told to the API pool; nil = none.
	wait error
	// renewed: after a refused sign-in, Rejected gave the next request's
	// token; renewErr: it failed for a temporary reason instead.
	renewed  bool
	renewErr error
}

// countingReadCloser keeps the bytes consumed before a missing-type answer
// can be handed to the stream parser (or rejected during prefix inspection).
type countingReadCloser struct {
	io.ReadCloser
	n int
}

func (r *countingReadCloser) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.n += n
	return n, err
}

// responsesAttempt sends body once, holding an API pool slot. n is the
// attempt's index, reason why it is sent again, dropped the optional fields
// left out of body (for the end record). settle (nil = none) is called with
// the attempt's outcome while the slot is still held — after the call log's
// end record and the request's end event, right before the slot is released
// — on every path that got a slot; never when the pool refused.
func (c *HTTPClient) responsesAttempt(ctx context.Context, call callInfo, d *responsesDialect, hc *http.Client, tk *subToken,
	body []byte, n int, reason string, dropped []string, settle func(*responsesTry)) (a responsesTry) {
	queued := time.Now()
	if c.pool != nil {
		release, err := c.acquire(ctx, call)
		if err != nil {
			if ctx.Err() != nil {
				a.aerr = &attemptErr{kind: failNetwork, err: ctx.Err()}
				return a
			}
			if _, wait := sched.AsProviderWait(err); !wait {
				// A provider already waiting (its plan used up, its sign-in
				// gone) is the pool's answer as it is.
				err = fmt.Errorf("api pool: %w", err)
			}
			a.aerr = &attemptErr{kind: failPool, err: err}
			return a
		}
		defer release()
	}
	if settle != nil {
		// Deferred after release, so it runs before it, and after every
		// defer below.
		defer func() { settle(&a) }()
	}
	actx, cancel := context.WithTimeout(ctx, call.timeout)
	rctx := actx
	var idleCtx context.Context
	var idleCancel context.CancelCauseFunc
	endRequest := cancel
	draining := false
	defer func() {
		if !draining {
			endRequest()
		}
	}()
	if call.idle > 0 {
		idleCtx, idleCancel = context.WithCancelCause(actx)
		endRequest = func() { idleCancel(nil); cancel() }
		rctx = idleCtx
	}

	// The headers first: the sign-in's token (a refresh may take a moment;
	// the idle timeout is not running yet).
	hdr, err := d.requestHeaders(actx, true)
	if err != nil {
		if d.siwc != nil && d.siwc.check() != nil {
			a.fatal = errSIWCLoginChanged
			return a
		}
		if d.session != nil && d.session.check() != nil {
			a.fatal = codexauth.ErrLoginChanged
			return a
		}
		if tk.err != nil {
			a.authErr = tk.err
			return a
		}
		a.fatal = sched.Permanent(fmt.Errorf("responses: %w", err))
		return a
	}
	hreq, err := http.NewRequestWithContext(rctx, http.MethodPost, d.url, bytes.NewReader(body))
	if err != nil {
		a.fatal = sched.Permanent(fmt.Errorf("responses: %w", err))
		return a
	}
	hreq.Header = hdr
	if fn := sentHookFrom(ctx); fn != nil {
		fn()
	}
	if d.session != nil {
		if err := d.session.check(); err != nil {
			a.authErr = err
			return a
		}
	}
	if d.siwc != nil {
		if err := d.siwc.check(); err != nil {
			a.fatal = err
			return a
		}
	}

	start := time.Now()
	a.start = start
	c.calls.start(ctx, call, n, reason, len(body), start.Sub(queued))
	ended := false
	defer func() {
		if !ended {
			c.calls.abandon()
		}
	}()
	reportStart(ctx, call, n, start)
	var touch func()
	if idleCtx != nil {
		newTimer := c.newIdleTimer
		if newTimer == nil {
			newTimer = afterFunc
		}
		t := newTimer(call.idle, func() { idleCancel(errIdle) })
		defer t.Stop()
		touch = func() { t.Reset(call.idle) }
	}
	var out attemptOutcome
	var ro responsesOutcome
	resp, err := d.do(hc, hreq)
	if d.session != nil && authNeedsUser(err) {
		// A synchronous request-event listener can retire the admission after
		// the start record. Balance the record below, then settle as unsent.
		a.authErr = err
	}
	if err == nil {
		out.status, out.header, out.headersAt = resp.StatusCode, resp.Header, time.Since(start)
		if touch != nil {
			touch()
		}
		if d.challenged(resp.Header) && !(resp.StatusCode == http.StatusOK && isEventStream(resp.Header)) {
			ro.aerr, ro.fail = blockedFailure(resp.StatusCode)
		} else {
			var streamBody io.Reader = resp.Body
			var streamOK bool
			var sniffErr error
			readStart := time.Since(start)
			var sniffCount *countingReadCloser
			if resp.StatusCode == http.StatusOK {
				sniffCount = &countingReadCloser{ReadCloser: resp.Body}
				resp.Body = sniffCount
				streamBody, streamOK, sniffErr = responsesEventBody(resp, touch)
				if sniffCount.n > 0 && (!streamOK || sniffErr != nil) {
					// A rejected or interrupted prefix still counts as response
					// bytes, but no stream event or timing was observed.
					out.stream = &streamOutcome{bytes: sniffCount.n, firstToken: -1, firstText: -1,
						lastEvent: -1, maxGap: -1, maxContentGap: -1, firstEvent: -1, firstContent: -1}
				}
			}
			if sniffErr != nil {
				err = sniffErr
			} else if resp.StatusCode == http.StatusOK && !streamOK && rctx.Err() != nil {
				err = rctx.Err()
			}
			switch {
			case err != nil:
			case resp.StatusCode == http.StatusOK && streamOK:
				// An event stream is the endpoint's answer.
				d.observeEndpoint(resp.StatusCode, resp.Header, respClassNone, true)
				lastAlive := start
				alive := func() {
					if now := time.Now(); now.Sub(lastAlive) >= streamActivityEvery {
						lastAlive = now
						reportActivity(ctx, call, n, now)
					}
				}
				// No keep: the answer never goes to the debug log.
				hooks := streamHooks{since: func() time.Duration { return time.Since(start) }, readStart: readStart, readStartSet: true, touch: touch, alive: alive,
					phase: func(p string) { reportPhase(ctx, call, n, p) }, start: firstEventHookFrom(ctx)}
				ro, err = readResponsesStream(streamBody, d, hooks)
				out.stream = &ro.streamOutcome
				if err == nil && ro.end == "" && ro.fail.class == respClassBadResponse && rctx.Err() != nil {
					// The stream stopped without an ending event after the request
					// was cancelled or timed out: that, not a malformed answer.
					err = rctx.Err()
				}
				draining = err == nil
			case resp.StatusCode >= 300 && resp.StatusCode < 400:
				// A redirect is not followed (noRedirect): the answer is not the
				// endpoint's.
				ro.aerr = &attemptErr{kind: failEnvelope, body: fmt.Sprintf("redirect, HTTP %d (not followed)", resp.StatusCode),
					err: fmt.Errorf("responses: HTTP %d, a redirect", resp.StatusCode)}
				ro.fail = responsesFailure{class: respClassBadResponse, status: resp.StatusCode}
			case resp.StatusCode != http.StatusOK:
				var r io.Reader = io.LimitReader(resp.Body, maxErrorBody)
				if touch != nil {
					r = &touchReader{r: r, touch: touch}
				}
				b, rerr := io.ReadAll(r)
				if rerr == nil && rctx.Err() != nil {
					rerr = rctx.Err() // a body cut by the cancel is not the server's error
				}
				if rerr != nil {
					err = rerr
				} else {
					ro.aerr, ro.fail = d.httpFailure(resp.StatusCode, resp.Header, b)
					d.observeEndpoint(resp.StatusCode, resp.Header, ro.fail.class, false)
				}
			default:
				ro.aerr = &attemptErr{kind: failEnvelope, err: errors.New("the answer is not an event stream")}
				ro.fail = responsesFailure{class: respClassBadResponse, status: resp.StatusCode}
			}
		}
		if draining {
			go drainBody(resp.Body, endRequest, c.drained)
		} else {
			resp.Body.Close()
		}
	}
	out.duration = time.Since(start)
	if err != nil && idleCtx != nil && errors.Is(context.Cause(idleCtx), errIdle) {
		out.idle = true
	}
	if c.cfg != nil {
		dbgErr := err
		if dbgErr == nil && ro.aerr != nil {
			dbgErr = ro.aerr.err // class and cleaned identifiers only
		}
		c.debugLog(ctx, call, hreq.Header, body, n, out.status, nil, dbgErr, out.duration)
	}

	res, aerr, fail := c.responsesAnswer(ctx, call, out, ro, err)
	if aerr != nil && aerr.kind == failTimeout && ctx.Err() == nil && errors.Is(actx.Err(), context.DeadlineExceeded) {
		aerr.deadline = true
	}
	_, _, out.usageMissing = responsesUsageOf(aerr, res, ro)
	out.dropped = dropped
	rec := c.calls.end(ctx, call, n, out, aerr)
	ended = true
	reportEnd(ctx, call, n, start.Add(out.duration), rec, res, aerr)
	a.res, a.aerr, a.fail, a.out = res, aerr, fail, ro
	return a
}

// responsesAnswer is answer for the Responses wire: the attempt's Result, or
// its failure and (when the answer itself failed) the failure's class.
func (c *HTTPClient) responsesAnswer(ctx context.Context, call callInfo, out attemptOutcome, ro responsesOutcome, err error) (Result, *attemptErr, responsesFailure) {
	if err != nil {
		so := out.stream // what a stream gave before the read failed; nil without one
		if ctx.Err() != nil {
			return Result{}, so.failWith(&attemptErr{kind: failNetwork, err: ctx.Err()}), responsesFailure{}
		}
		if out.idle {
			return Result{}, so.failWith(&attemptErr{kind: failIdle, err: fmt.Errorf("%w (%s)", errIdle, call.idle)}), responsesFailure{}
		}
		if errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
			if stillStreaming(call, out) {
				// Cut while the answer was still coming: longer than one
				// attempt may take; not sent again (SEC4 M4).
				return Result{}, so.failWith(&attemptErr{kind: failTimeLimit, permanent: true,
					err: fmt.Errorf("the attempt timeout of %s ran out while the answer was still streaming", call.timeout)}), responsesFailure{}
			}
			return Result{}, so.failWith(&attemptErr{kind: failTimeout, err: err}), responsesFailure{}
		}
		return Result{}, so.failWith(&attemptErr{kind: failNetwork, err: err}), responsesFailure{}
	}
	if ro.aerr != nil {
		return Result{}, ro.aerr, ro.fail
	}
	return ro.res, nil, responsesFailure{}
}
