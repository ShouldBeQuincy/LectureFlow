// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
)

// reviewSingleLogin uses one fixed synthetic identity for every request.
// When entered is set, its first credential lookup waits for release.
type reviewSingleLogin struct {
	*fakeCodexAuth
	login   context.Context
	paired  atomic.Int32
	waiting atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (s *reviewSingleLogin) wait(ctx context.Context) error {
	if s.entered == nil || !s.waiting.CompareAndSwap(false, true) {
		return nil
	}
	close(s.entered)
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *reviewSingleLogin) Token(ctx context.Context, id string) (string, error) {
	if err := s.wait(ctx); err != nil {
		return "", err
	}
	return s.fakeCodexAuth.Token(ctx, id)
}

func (s *reviewSingleLogin) CodexLoginMarker(context.Context, string) (<-chan struct{}, error) {
	return s.login.Done(), nil
}

func (s *reviewSingleLogin) CodexRequestCredentials(ctx context.Context, _ string, expected <-chan struct{}, rejected string) (codexauth.RequestCredentials, error) {
	if expected != nil && expected != s.login.Done() {
		return codexauth.RequestCredentials{}, codexauth.ErrLoginChanged
	}
	if rejected != "" {
		return codexauth.RequestCredentials{}, errors.New("unexpected renewal for the fixed test login")
	}
	if err := s.wait(ctx); err != nil {
		return codexauth.RequestCredentials{}, err
	}
	s.paired.Add(1)
	return codexauth.RequestCredentials{AccessToken: subTokA, AccountID: codexAcct, Login: s.login}, nil
}

func TestG3CodexUsesAtomicCredentialsForOrdinaryRequest(t *testing.T) {
	e := newCodexEnv(t)
	s := &reviewSingleLogin{fakeCodexAuth: e.cauth, login: t.Context()}
	e.c.SetSubscriptionAuth(s)
	e.srv.Next(llmtest.ResponsesAnswer{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := e.complete(ctx, false); err != nil {
		t.Fatal(err)
	}
	if len(e.posts()) != 1 || s.paired.Load() == 0 {
		t.Fatal("the ordinary request did not use the sign-in manager's atomic credential source")
	}
}

func TestG3CodexPassiveOrderAfterSlowCredentials(t *testing.T) {
	e := newCodexEnv(t)
	usage := planusage.New(planusage.Options{})
	t.Cleanup(usage.Close)
	e.c.SetPlanUsageSinkFactory(usage.BindNote)
	s := &reviewSingleLogin{fakeCodexAuth: e.cauth, login: t.Context(), entered: make(chan struct{}), release: make(chan struct{})}
	e.c.SetSubscriptionAuth(s)
	for _, pct := range []string{"24", "76"} {
		e.srv.Next(llmtest.ResponsesAnswer{Header: http.Header{"X-Codex-Primary-Used-Percent": {pct}}})
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	finished := make(chan struct{})
	var errFirst error
	go func() {
		defer close(finished)
		_, errFirst = e.complete(ctx, false)
	}()
	defer func() { cancel(); <-finished }()
	select {
	case <-s.entered:
	case <-ctx.Done():
		t.Fatal("the first credential read did not start")
	}
	if _, err := e.complete(ctx, false); err != nil || len(e.posts()) != 1 || usedPercent(t, usage) != 24 {
		t.Fatal("the other request did not send first and publish its 24% sample")
	}
	close(s.release)
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("the delayed request did not finish")
	}
	if errFirst != nil || len(e.posts()) != 2 {
		t.Fatal("the delayed request did not send second")
	}
	if got := usedPercent(t, usage); got != 76 {
		t.Fatalf("wire and response order were 24%% then 76%%, cache=%v%%", got)
	}
}

// Expiring a usage observation while reading within the same login does
// not require a second credential group. The dispatch receiver is newer.
func TestCodexUsageEpochDoesNotRepeatGroup(t *testing.T) {
	e := newCodexEnv(t)
	u := planusage.New(planusage.Options{})
	t.Cleanup(u.Close)
	e.c.SetPlanUsageBinder(u.Bind)
	old := u.BindNote(codexProvider)
	var reads, endpoints int
	a := &admissionEndpointLogin{fakeCodexAuth: e.cauth, afterRead: func() { reads++; u.Expire(codexProvider) }}
	e.c.SetSubscriptionAuth(a)
	e.c.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		endpoints++
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}, "X-Codex-Primary-Used-Percent": {"35"}}, Body: io.NopCloser(strings.NewReader(llmtest.ResponsesSSE("ok", nil)))}, nil
	})
	if _, err := e.complete(t.Context(), false); err != nil || reads != 1 || endpoints != 1 || usedPercent(t, u) != 35 {
		t.Fatalf("ok=%t reads=%d endpoints=%d usage=%g; want true,1,1,35", err == nil, reads, endpoints, usedPercent(t, u))
	}
	late := 17.0
	old(model.PlanUsage{Available: true, Windows: []model.PlanWindow{{ID: "primary", UsedPercent: &late}}})
	if got := usedPercent(t, u); got != 35 {
		t.Fatalf("older observation replaced the current epoch: %g", got)
	}
}

func TestG3CodexObserverRequiresEndpointAnswer(t *testing.T) {
	d := codexTestDialect(responsesFields{})
	calls := 0
	d.observe = func(int, http.Header) { calls++ }
	// The local transport returns a generic redirect with no account or
	// usage data. Check only admission to the endpoint-answer observer.
	hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusFound, Header: make(http.Header), Body: http.NoBody}, nil
	})}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out, err := d.send(ctx, hc, []byte("{}"), responsesSendOptions{})
	if err != nil || out.aerr == nil {
		t.Fatal("the synthetic redirect did not reach response classification")
	}
	if calls != 0 {
		t.Fatal("the endpoint-answer observer was called on a redirect")
	}
}

// Run the production attempt as well as the stand-alone reader above. Only
// measurements and canned response metadata leave this terminal stub.
func TestCodexPassiveEndpointAnswers(t *testing.T) {
	for _, tc := range []struct {
		name          string
		status        int
		content, body string
		challenge     bool
		want          int
	}{
		{"redirect", 302, "text/plain", "", false, 0},
		{"challenge", 403, "text/html", "", true, 0},
		{"block_page", 403, "text/html", "<html><title>Just a moment...</title>cloudflare</html>", false, 0},
		{"nonstream", 200, "text/html", "", false, 0},
		{"endpoint_error", 429, "application/json", `{"error":{"code":"usage_limit_reached"}}`, false, 1},
		{"endpoint_stream", 200, "text/event-stream", llmtest.ResponsesSSE("ok", nil), false, 1},
		{"endpoint_stream_missing_type", 200, "", llmtest.ResponsesSSE("ok", nil), false, 1},
		{"challenge_stream", 200, "text/event-stream", llmtest.ResponsesSSE("ok", nil), true, 1}, // R111 declared-stream exception.
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCodexEnv(t)
			e.c.Backoff = nil
			var deliveries int
			e.c.SetPlanUsageSink(func(_ string, _ model.PlanUsage) { deliveries++ })
			e.c.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				h := http.Header{"Content-Type": {tc.content}, "X-Codex-Primary-Used-Percent": {"73"}}
				if tc.challenge {
					h.Set("cf-mitigated", "challenge")
				}
				return &http.Response{StatusCode: tc.status, Header: h, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			_, _ = e.complete(t.Context(), false)
			if deliveries != tc.want {
				t.Fatalf("deliveries=%d, want %d", deliveries, tc.want)
			}
		})
	}
}
