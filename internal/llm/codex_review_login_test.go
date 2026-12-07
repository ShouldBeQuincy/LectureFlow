// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/planusage"
)

// reviewBlockedLogin holds the first Token call until resume closes;
// entered closes when that call starts.
type reviewBlockedLogin struct {
	*fakeCodexAuth
	entered, resume chan struct{}
	once            sync.Once
}

func (a *reviewBlockedLogin) CodexRequestCredentials(ctx context.Context, id string, login <-chan struct{}, rejected string) (codexauth.RequestCredentials, error) {
	a.once.Do(func() { close(a.entered) })
	select {
	case <-a.resume:
	case <-ctx.Done():
		return codexauth.RequestCredentials{}, ctx.Err()
	}
	return a.fakeCodexAuth.CodexRequestCredentials(ctx, id, login, rejected)
}

// Review finding 3 (2026-11-28): the attempt holds its slot and asks the
// sign-in for its credentials; while the sign-in answers, A is replaced by B
// and the usage service is reset. Both credentials sent are B's (never a
// mixed pair; no traffic leaves the fixture), so B's answer is B's usage:
// the receiver belongs to the sign-in the credentials sent are from.
// (Wired as the application wires it: SetPlanUsageBinder with
// planusage.Service.Bind, whose check tells that the binding went stale. The
// review's reproducer wired SetPlanUsageSinkFactory(u.BindNote), a factory
// that cannot tell; the assertions are the reproducer's.)
func TestReviewUsageWhenLoginChangesDuringCredentialRead(t *testing.T) {
	e := newCodexEnv(t)
	u := planusage.New(planusage.Options{})
	defer u.Close()
	e.c.SetPlanUsageBinder(u.Bind)
	gate := &reviewBlockedLogin{fakeCodexAuth: e.cauth, entered: make(chan struct{}), resume: make(chan struct{})}
	e.c.SetSubscriptionAuth(gate)
	e.srv.Next(llmtest.ResponsesAnswer{Header: http.Header{"X-Codex-Primary-Used-Percent": {"73"}}})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := e.complete(ctx, false)
		done <- err
	}()
	select {
	case <-gate.entered:
	case err := <-done:
		t.Fatalf("request returned early: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	e.cauth.startNextLogin()
	e.cauth.mu.Lock()
	e.cauth.token = subTokB
	e.cauth.mu.Unlock()
	e.cauth.amu.Lock()
	e.cauth.account = "acct_test_codex_0002"
	e.cauth.amu.Unlock()
	u.Reset(codexProvider)
	close(gate.resume)
	select {
	case err := <-done:
		if err != nil {
			if len(e.posts()) == 0 {
				return
			}
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	hits := e.posts()
	if len(hits) != 1 || hits[0].Header.Get(codexAccountHdr) != "acct_test_codex_0002" || hits[0].Header.Get("Authorization") != "Bearer "+subTokB {
		t.Fatal("expected one exclusively B-bound fake request")
	}
	if got := usedPercent(t, u); got != 73 {
		t.Fatalf("B sent; B's response reported 73%%, but B's snapshot has %v (-1 means no window)", got)
	}
}

// The control: a binding that did not go stale while the credentials were
// read keeps them; they are read once (one token, one account id), and the
// answer is the sign-in's usage.
func TestCodexPlanUsageBindingReadsCredentialsOnce(t *testing.T) {
	e := newCodexEnv(t)
	u := planusage.New(planusage.Options{})
	defer u.Close()
	e.c.SetPlanUsageBinder(u.Bind)
	e.srv.Next(llmtest.ResponsesAnswer{Header: http.Header{"X-Codex-Primary-Used-Percent": {"35"}}})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := e.complete(ctx, false); err != nil {
		t.Fatal(err)
	}
	if calls, _, _ := e.auth.state(); calls != 1 {
		t.Errorf("%d token calls, want 1", calls)
	}
	if got := e.cauth.calls(); len(got) != 1 {
		t.Errorf("account ids asked for %v, want once", got)
	}
	if hits := e.posts(); len(hits) != 1 || hits[0].Header.Get("Authorization") != "Bearer "+subTokA || hits[0].Header.Get(codexAccountHdr) != codexAcct {
		t.Fatal("expected one request with the sign-in's credentials")
	}
	if got := usedPercent(t, u); got != 35 {
		t.Fatalf("the answer's usage: %v%%, want 35%%", got)
	}
}
