// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/config"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// The Responses wire after review R105 and the alignment with the
// scheduler (W3).

// The text of a sign-in error never reaches the job's error, the call log or
// the service log — not even secrets this package never saw (a refresh
// token, an e-mail address); only its kind does, and errors.As still finds
// it.
func TestResponsesSignInErrorTextHidden(t *testing.T) {
	const (
		refresh = "rt_test_UNSEEN_refresh_55aa"
		email   = "someone.test@example.invalid"
	)
	logs := &lockedBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	e := newSubEnv(t)
	e.c.Backoff = nil
	var all strings.Builder
	for _, tc := range []struct {
		user bool
		code string
		kind string
	}{
		{true, CodeSubSignInNeeded, "需要用户操作"},
		{false, CodeSubTokenUnavailable, "暂时不可用"},
	} {
		e.auth.mu.Lock()
		e.auth.tokenErr = &subAuthErr{msg: "refresh with " + refresh + " for " + email + " failed", user: tc.user}
		e.auth.mu.Unlock()
		_, err := e.complete(context.Background(), false)
		info := infoOf(err)
		if info.Code != tc.code || !strings.Contains(info.Detail, tc.kind) {
			t.Errorf("err %v %+v", err, info)
		}
		var ae *subAuthErr
		if !errors.As(err, &ae) {
			t.Error("the sign-in's error is not in the chain")
		}
		fmt.Fprintf(&all, "%s\n%s\n%v\n", err.Error(), info.Detail, info.Params)
	}
	// The probes too.
	oldProbe := probeHTTP
	probeHTTP = &http.Client{Transport: e.srv.Transport()}
	t.Cleanup(func() { probeHTTP = oldProbe })
	p := model.Provider{ID: subProvider, Name: subName, Type: model.ProviderChatGPTPlan}
	r := TestConnection(context.Background(), p, "")
	if r.OK || testCode(r) != CodeSubTokenUnavailable {
		t.Errorf("test %+v", r)
	}
	fmt.Fprintf(&all, "%s\n%+v\n", r.Error, r.ErrorInfo)

	files, _ := filepath.Glob(filepath.Join(callLogDir(e.dataDir), "*.jsonl"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		all.Write(b)
	}
	all.WriteString(logs.String())
	for _, s := range []string{refresh, email, "refresh with"} {
		if strings.Contains(all.String(), s) {
			t.Errorf("%q leaked:\n%s", s, all.String())
		}
	}
	if n := len(e.srv.Hits()); n != 0 {
		t.Errorf("%d requests", n)
	}
}

// stuckAuth is a SubscriptionAuth that does not answer (and ignores its
// context) until release is closed.
type stuckAuth struct {
	release    chan struct{}
	stuckToken bool
}

func (a *stuckAuth) Token(ctx context.Context, providerID string) (string, error) {
	if a.stuckToken {
		<-a.release
		return "", errors.New("late")
	}
	return subTokA, nil
}

func (a *stuckAuth) Rejected(ctx context.Context, providerID, token string) (string, error) {
	<-a.release
	return subTokB, nil
}

// A sign-in that does not answer holds the request at most subAuthTimeout:
// the call then fails as temporary, never as a request without end.
func TestResponsesAuthCallsBounded(t *testing.T) {
	defer func(d time.Duration) { subAuthTimeout = d }(subAuthTimeout)
	subAuthTimeout = 50 * time.Millisecond
	for _, stuckToken := range []bool{false, true} {
		t.Run(fmt.Sprintf("token %v", stuckToken), func(t *testing.T) {
			e := newSubEnv(t)
			a := &stuckAuth{release: make(chan struct{}), stuckToken: stuckToken}
			t.Cleanup(func() { close(a.release) })
			e.c.SetSubscriptionAuth(a)
			e.c.Backoff = nil
			e.srv.RequireAuth("Bearer never") // a refused token: Rejected is called
			start := time.Now()
			_, err := e.complete(context.Background(), false)
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("took %s", d)
			}
			if _, wait := sched.AsProviderWait(err); wait || sched.IsPermanent(err) || !isCode(err, CodeSubTokenUnavailable) {
				t.Fatalf("err %v %+v", err, infoOf(err))
			}
			want := 1
			if stuckToken {
				want = 0
			}
			if n := len(e.posts()); n != want {
				t.Errorf("%d requests", n)
			}
			e.check()
		})
	}
}

// A temporary class answered with a 4xx other than 429 is retried by its
// class; at the end its error does not point at an API key.
func TestResponsesTemporaryClassWith4xx(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		code      string
		throttled int
	}{
		{"rate limited", 400, `{"error":{"code":"rate_limit_exceeded"}}`, CodeRateLimited, len(DefaultBackoff) + 1},
		{"unavailable", 403, `{"error":{"code":"subscription_sharing_user_unavailable"}}`, CodeServerError, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSubEnv(t)
			e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: tc.status, Body: tc.body})
			_, err := e.complete(context.Background(), false)
			if sched.IsPermanent(err) || !isCode(err, tc.code, "retries", len(DefaultBackoff)) {
				t.Fatalf("err %v %+v", err, infoOf(err))
			}
			if d := infoOf(err).Detail; strings.Contains(d, "API key") {
				t.Errorf("detail %q", d)
			}
			if n := len(e.posts()); n != len(DefaultBackoff)+1 || len(e.rec.waits) != len(DefaultBackoff) {
				t.Errorf("%d requests, waits %v", n, e.rec.waits)
			}
			if e.throttles() != tc.throttled {
				t.Errorf("%d throttled", e.throttles())
			}
			e.check()
		})
	}
	t.Run("then answered", func(t *testing.T) {
		e := newSubEnv(t)
		e.srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 400, Body: `{"error":{"code":"slow_down"}}`})
		if _, err := e.complete(context.Background(), false); err != nil || len(e.posts()) != 2 {
			t.Fatalf("%v, %d requests", err, len(e.posts()))
		}
	})
}

// A stream that began and failed without usage is recorded as a request
// whose usage is missing; an error status (no stream) is not recorded.
func TestResponsesStartedStreamWithoutUsage(t *testing.T) {
	e := newSubEnv(t)
	e.c.Backoff = nil
	e.srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesNoEnding},
		llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 500, Body: `{}`})
	if _, err := e.complete(context.Background(), false); !isCode(err, CodeBadResponse) {
		t.Fatalf("err %v", err)
	}
	if _, err := e.complete(context.Background(), false); !isCode(err, CodeServerError) {
		t.Fatalf("err %v", err)
	}
	got := e.usage.all()
	if len(got) != 1 || !got[0].UsageMissing || got[0].PromptTokens != 0 || got[0].EquivCost != nil {
		t.Errorf("usage %+v", got)
	}
	ends := e.ends()
	if len(ends) != 2 || !ends[0].UsageMissing || ends[1].UsageMissing {
		t.Errorf("ends %+v", ends)
	}
	e.check()
}

// A request that cannot be sent as it is fails for good, coded, with
// nothing sent.
func TestResponsesInvalidRequest(t *testing.T) {
	e := newSubEnv(t)
	_, err := e.c.completeResponses(context.Background(), e.tg, model.RoleSummary, "bad \xff byte", subUser, false)
	if !sched.IsPermanent(err) || !isCode(err, CodeSubInvalidRequest, "provider", subName, "role", model.RoleSummary, "model", subModel) {
		t.Fatalf("err %v %+v", err, infoOf(err))
	}
	if n := len(e.srv.Hits()); n != 0 {
		t.Errorf("%d requests", n)
	}
}

// SetSubscriptionAuth(nil) removes only the client's own registration as
// the probes' source.
func TestResponsesProbeAuthRegistration(t *testing.T) {
	t.Cleanup(func() { probeAuth.Store(nil) })
	a1, a2, a3 := &fakeSubAuth{token: "tok_test_1"}, &fakeSubAuth{token: "tok_test_2"}, &fakeSubAuth{token: "tok_test_3"}
	c1 := New(config.Default(), nil, t.TempDir(), nil)
	c2 := New(config.Default(), nil, t.TempDir(), nil)
	c1.SetSubscriptionAuth(a1)
	c2.SetSubscriptionAuth(a2)
	if registeredProbeAuth() != a2 {
		t.Fatal("the last one set does not win")
	}
	c1.SetSubscriptionAuth(nil)
	if registeredProbeAuth() != a2 {
		t.Error("another client's nil removed the registration")
	}
	c2.SetSubscriptionAuth(nil)
	if registeredProbeAuth() != nil {
		t.Error("the owner's nil left it")
	}
	c1.SetSubscriptionAuth(a1)
	c1.SetSubscriptionAuth(a3)
	if registeredProbeAuth() != a3 {
		t.Error("a new source of the same client")
	}
	c1.SetSubscriptionAuth(nil)
	if registeredProbeAuth() != nil {
		t.Error("left after its replacement was removed")
	}
}

// A provider the API pool already holds waiting comes back as the pool's
// error itself: not retried, not coded again.
func TestResponsesPoolWaitPassedThrough(t *testing.T) {
	e := newSubEnv(t)
	werr := sched.PlanLimit(subProvider, time.Time{}, "", errors.New("already waiting"))
	e.pool.fakePool.err = werr
	_, err := e.complete(context.Background(), false)
	if err != werr {
		t.Fatalf("err %v", err)
	}
	if w, ok := sched.AsProviderWait(err); !ok || w.Reason != model.WaitPlanLimit || !sched.IsPermanent(err) {
		t.Errorf("err %v", err)
	}
	if n := len(e.srv.Hits()); n != 0 || len(e.rec.waits) != 0 {
		t.Errorf("%d requests, waits %v", n, e.rec.waits)
	}
}
