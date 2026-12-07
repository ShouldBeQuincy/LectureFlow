// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

// Review P2-SIWC, phase 4 (rounds 5 and 6). The wire's waits are now
// prepared for one notification (sched.ProviderWaitForNote: the pool takes a
// prepared wait once, and the scheduler then sees it as delivered), and the
// login-change reads of changedSIWC / changedCodex no longer follow the
// call's own cancellation but keep subAuthTimeout.

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
)

// One notification per wait: a plan limit that comes after an ordinary 429 in
// the same call's retry loop is a new wait signal. The pool must register it
// and the call must return it as already delivered.
func TestP2SIWCRetryLoopPlanLimitAfterRateLimitIsNoted(t *testing.T) {
	e := newP2SEnvPool(t, 0, true) // the scheduler's own pool, as the application wires it
	e.signIn(p2sA)
	e.resp.Next(
		llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: http.StatusTooManyRequests,
			Body: `{"error":{"code":"rate_limit_exceeded","message":"p2s: slow down"}}`},
		p2sPlanLimit,
	)
	r := e.wait(e.goComplete(e.ctx))
	e.log(r)
	if n := len(e.posts()); n != 2 {
		t.Fatalf("precondition: want the rate-limited request and its retry, got %d POSTs", n)
	}
	hold := e.waitOf()
	w, marked := p2sMarked(e.st, e.set, r.err)
	if p2sReason(w) != model.WaitPlanLimit {
		t.Fatalf("precondition: the call did not end with the retry's plan limit: %v", r.err)
	}
	if hold != model.WaitPlanLimit {
		t.Errorf("DEFECT P2-SIWC(r6 note once): the plan limit after a rate-limited try was not registered (hold %q)", hold)
	}
	if !marked {
		t.Errorf("DEFECT P2-SIWC(r6 note once): the returned plan limit is not marked as delivered; the run's end would register it again")
	}
}

// p2sStuckMarker is a sign-in whose marker read never answers and ignores its
// context (a store or lock that hangs), until the test releases it.
type p2sStuckMarker struct{ release chan struct{} }

func (s p2sStuckMarker) SIWCLoginMarker(context.Context, string) (<-chan struct{}, error) {
	<-s.release
	return nil, errors.New("p2s: released")
}

func (s p2sStuckMarker) SIWCRequestToken(context.Context, string, <-chan struct{}, string) (string, error) {
	return "", errors.New("unexpected token read")
}

func (s p2sStuckMarker) CodexLoginMarker(context.Context, string) (<-chan struct{}, error) {
	<-s.release
	return nil, errors.New("p2s: released")
}

func (s p2sStuckMarker) CodexRequestCredentials(context.Context, string, <-chan struct{}, string) (codexauth.RequestCredentials, error) {
	return codexauth.RequestCredentials{}, errors.New("unexpected credential read")
}

// The upper bound of the login-change read of a cancelled call (shutdown,
// a cancelled job, a stage stopping its other requests): the read no longer
// follows the call's cancel, so a read that hangs holds the call for
// subAuthTimeout at most; the call then ends for its cancel and registers
// nothing.
func TestP2SIWCCancelledStuckMarkerReadIsBounded(t *testing.T) {
	old := subAuthTimeout
	subAuthTimeout = 100 * time.Millisecond
	defer func() { subAuthTimeout = old }()
	src := p2sStuckMarker{release: make(chan struct{})}
	defer close(src.release)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &HTTPClient{}
	tg := target{providerID: "p"}
	call := callInfo{provider: "p"}
	for _, tc := range []struct {
		name string
		run  func(ProviderWaitNoter) error
	}{
		{"official", func(n ProviderWaitNoter) error {
			return c.changedSIWC(ctx, tg, call, 0, &siwcSession{source: src, id: "p"}, n)
		}},
		{"codex", func(n ProviderWaitNoter) error {
			return c.changedCodex(ctx, tg, call, 0, &codexSession{source: src, id: "p"}, n)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := &p2sNoter{}
			start := time.Now()
			ch := make(chan error, 1)
			go func() { ch <- tc.run(n) }()
			var err error
			select {
			case err = <-ch:
			case <-time.After(5 * time.Second):
				t.Fatalf("the read of a cancelled call was not bounded: no answer after 5s (subAuthTimeout %s)", subAuthTimeout)
			}
			took := time.Since(start)
			t.Logf("returned after %s (subAuthTimeout %s): %v", took.Round(time.Millisecond), subAuthTimeout, err)
			if took > 2*time.Second {
				t.Errorf("the read of a cancelled call was not bounded by subAuthTimeout: %s", took)
			}
			if !errors.Is(err, context.Canceled) {
				t.Errorf("want the call's own cancel, got %v", err)
			}
			if len(n.waits) != 0 {
				t.Errorf("a cancelled call registered %d wait(s)", len(n.waits))
			}
		})
	}
}

// What the real sign-in manager answers the read with once the provider is
// deleted or the manager is closed (the end of a graceful stop): at once,
// whatever the context.
func TestP2SIWCMarkerReadAfterDeleteOrCloseIsImmediate(t *testing.T) {
	for _, tc := range []string{"provider_deleted", "manager_closed"} {
		t.Run(tc, func(t *testing.T) {
			e := newP2SEnv(t, 0)
			e.signIn(p2sA)
			if tc == "provider_deleted" {
				if _, err := e.set.DeleteProvider(e.ctx, e.p.ID); err != nil {
					t.Fatal(err)
				}
				e.m.Prune()
			} else {
				e.m.Close()
			}
			start := time.Now()
			login, err := e.m.SIWCLoginMarker(context.WithoutCancel(e.ctx), e.p.ID)
			took := time.Since(start)
			t.Logf("read after %s: %s, login %v, err %v", tc, took.Round(time.Microsecond), login != nil, err)
			if err == nil || login != nil {
				t.Errorf("the read found a current sign-in after %s", tc)
			}
			if took > time.Second {
				t.Errorf("the read after %s took %s", tc, took)
			}
		})
	}
}

// p2sCodexSignOut ends the fake Codex login with no successor: the marker
// read then finds nobody signed in.
type p2sCodexSignOut struct {
	*fakeCodexAuth
	out atomic.Bool
}

func (s *p2sCodexSignOut) CodexLoginMarker(ctx context.Context, id string) (<-chan struct{}, error) {
	if s.out.Load() {
		return nil, errors.New("p2s: not signed in")
	}
	return s.fakeCodexAuth.CodexLoginMarker(ctx, id)
}

func (s *p2sCodexSignOut) signOut() {
	s.out.Store(true)
	s.amu.Lock()
	if s.endLogin != nil {
		s.endLogin()
	}
	s.amu.Unlock()
}

// codex_compat, nobody signed in after the call's login ended: a cancelled
// call registers nothing (the official track has the same check in
// TestP2SIWCCancelledCallDoesNotCreateWaitWithoutSuccessor); control: the
// same call, not cancelled, whose answer is an error, waits for the user.
func TestP2SIWCCodexCancelledCallWithoutSuccessorNotesNothing(t *testing.T) {
	for _, cancelled := range []bool{true, false} {
		name := "cancelled"
		if !cancelled {
			name = "control_not_cancelled"
		}
		t.Run(name, func(t *testing.T) {
			x := newP2SCodex(t)
			so := &p2sCodexSignOut{fakeCodexAuth: x.auth}
			x.c.SetSubscriptionAuth(so)
			x.cs.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: http.StatusInternalServerError,
				Body: `{"error":{"code":"server_error","message":"p2s"}}`})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := x.c.Complete(WithTarget(ctx, model.LLMSnapshot{ProviderID: x.p.ID, Model: subModel}), "summary", "SYSTEM", "USER", false)
				done <- err
			}()
			x.g.await(t, "the Codex call on the wire")
			so.signOut()
			if cancelled {
				cancel()
			} else {
				x.g.open()
			}
			var err error
			select {
			case err = <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("the call did not return")
			}
			time.Sleep(50 * time.Millisecond)
			t.Logf("call: %v; provider hold now: %q", err, x.hold())
			switch h := x.hold(); {
			case cancelled && h != "":
				t.Errorf("DEFECT P2-SIWC(r6 cancel, codex): a cancelled call registered %q", h)
			case !cancelled && h != model.WaitProviderAuth:
				t.Errorf("control: the call whose login ended with nobody signed in did not wait for the user (hold %q)", h)
			}
			// changedCodex's own wait (nobody signed in) is returned as
			// delivered, as the official track's is in
			// TestP2SIWCWireWaitsCarryNotedMark (added after the mutation run:
			// noting the plain wait there survived every test).
			if _, marked := p2sMarked(x.st, x.set, err); !cancelled && !marked {
				t.Errorf("DEFECT P2-SIWC(r6 note once, codex): the wait for the user is not returned as delivered; the run's end would hold the provider again")
			}
		})
	}
}
