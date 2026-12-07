// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
package llm

import (
	"context"
	"errors"
	"testing"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/sched"
)

func TestResponsesReturnsAlreadyNotedWait(t *testing.T) {
	wait := sched.ProviderAuth("p", errors.New("sign-in needed"))
	got := notedProviderWait(wait, &sched.Pool{})
	var inner *sched.ProviderWaitError
	if !errors.As(errors.Unwrap(got), &inner) || inner != wait {
		t.Fatalf("scheduler would register the wire's wait twice: %T", got)
	}
}

func TestLateBilledNonSuccessKeepsItsOutcome(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer llmtest.ResponsesAnswer
		code   string
	}{
		{"truncated", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete}, CodeTruncated},
		{"refused", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete, Reason: "content_filter"}, CodeRefusal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newP2SEnv(t, 0)
			e.signIn(p2sA)
			e.resp.Next(tc.answer)
			h := e.wire.hold(1)
			done := e.goComplete(e.ctx)
			h.await(t, "A's answer")
			e.switchToB(true)
			h.open()
			r := e.wait(done)
			if got := codeOf(r.err); got != tc.code {
				t.Fatalf("late answer code = %q, want %q", got, tc.code)
			}
			if len(e.rec.all()) != 1 || len(e.wire.all()) != 1 || e.waitOf() != "" {
				t.Fatalf("late answer resent, lost usage, or held B: records=%d requests=%d wait=%q", len(e.rec.all()), len(e.wire.all()), e.waitOf())
			}
		})
	}
}

func TestCatalogSwitchReportsLoginChanged(t *testing.T) {
	e := newP2SEnv(t, 0)
	e.signIn(p2sA)
	h := e.wire.hold(1)
	done := make(chan error, 1)
	go func() { _, err := ProbeCatalog(e.ctx, e.p); done <- err }()
	h.await(t, "A's catalog")
	e.switchToB(true)
	h.open()
	if got := codeOf(<-done); got != CodeProbeFailed {
		t.Fatalf("catalog after sign-in change: code %q, want a retryable probe failure", got)
	}
}

type wrappedWaitPool struct{ ProviderWaitNoter }

func TestResponsesMarksWrappedPoolWait(t *testing.T) {
	wait := sched.ProviderAuth("p", errors.New("sign-in needed"))
	got := notedProviderWait(wait, wrappedWaitPool{})
	var inner *sched.ProviderWaitError
	if !errors.As(errors.Unwrap(got), &inner) || inner != wait {
		t.Fatalf("wrapped pool returned an unmarked wait: %T", got)
	}
}

type delayedMarkerSource struct{}

type liveMarkerSource struct{ marker <-chan struct{} }

func (s liveMarkerSource) SIWCLoginMarker(context.Context, string) (<-chan struct{}, error) {
	return s.marker, nil
}
func (s liveMarkerSource) SIWCRequestToken(context.Context, string, <-chan struct{}, string) (string, error) {
	return "", errors.New("unexpected token read")
}

type liveCodexMarkerSource struct{ marker <-chan struct{} }

func (s liveCodexMarkerSource) CodexLoginMarker(context.Context, string) (<-chan struct{}, error) {
	return s.marker, nil
}

type delayedCodexMarkerSource struct{ liveCodexMarkerSource }

func (delayedCodexMarkerSource) CodexLoginMarker(context.Context, string) (<-chan struct{}, error) {
	time.Sleep(150 * time.Millisecond)
	return nil, nil
}

func TestChangedCodexMarkerReadIsBounded(t *testing.T) {
	old := subAuthTimeout
	subAuthTimeout = 20 * time.Millisecond
	defer func() { subAuthTimeout = old }()
	c := &HTTPClient{}
	s := &codexSession{source: delayedCodexMarkerSource{}, id: "p"}
	start := time.Now()
	err := c.changedCodex(context.Background(), target{providerID: "p"}, callInfo{provider: "p"}, 0, s, nil)
	if _, ok := sched.AsProviderWait(err); !ok || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("Codex marker read was not bounded: %v, %s", err, time.Since(start))
	}
}
func (s liveCodexMarkerSource) CodexRequestCredentials(context.Context, string, <-chan struct{}, string) (codexauth.RequestCredentials, error) {
	return codexauth.RequestCredentials{}, errors.New("unexpected credential read")
}

func TestChangedLoginSignalsStageRequeue(t *testing.T) {
	c := &HTTPClient{}
	live := make(chan struct{})
	tg := target{providerID: "p"}
	call := callInfo{provider: "p"}
	for _, err := range []error{
		c.changedSIWC(context.Background(), tg, call, 0, &siwcSession{source: liveMarkerSource{live}, id: "p"}, nil),
		c.changedCodex(context.Background(), tg, call, 0, &codexSession{source: liveCodexMarkerSource{live}, id: "p"}, nil),
	} {
		if !sched.IsLoginChangedRequeue(err) {
			t.Fatalf("current sign-in did not mark stage requeue: %v", err)
		}
	}
}

func (delayedMarkerSource) SIWCLoginMarker(ctx context.Context, _ string) (<-chan struct{}, error) {
	time.Sleep(150 * time.Millisecond)
	return nil, nil
}

func (delayedMarkerSource) SIWCRequestToken(context.Context, string, <-chan struct{}, string) (string, error) {
	return "", errors.New("unexpected token read")
}

func TestChangedSIWCMarkerReadIsBounded(t *testing.T) {
	old := subAuthTimeout
	subAuthTimeout = 20 * time.Millisecond
	defer func() { subAuthTimeout = old }()
	c := &HTTPClient{}
	s := &siwcSession{source: delayedMarkerSource{}, id: "p"}
	start := time.Now()
	err := c.changedSIWC(context.Background(), target{providerID: "p"}, callInfo{provider: "p"}, 0, s, nil)
	if _, ok := sched.AsProviderWait(err); !ok || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("marker read was not bounded: %v, %s", err, time.Since(start))
	}
}
