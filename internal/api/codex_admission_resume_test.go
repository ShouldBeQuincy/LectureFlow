// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/llm"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

type admissionResumeLogin struct {
	live context.Context
	end  context.CancelFunc
	next context.Context
}

func (s *admissionResumeLogin) retireOnce() {
	if s.end != nil {
		s.end()
		s.end = nil
		s.live = s.next
	}
}
func (s *admissionResumeLogin) Token(context.Context, string) (string, error) {
	s.retireOnce()
	return "fixture", nil
}
func (*admissionResumeLogin) AccountID(context.Context, string) (string, error) { return "local", nil }
func (*admissionResumeLogin) Rejected(context.Context, string, string) (string, error) {
	return "", errors.New("unexpected renewal")
}
func (s *admissionResumeLogin) CodexLoginMarker(context.Context, string) (<-chan struct{}, error) {
	if s.live == nil {
		return nil, nil
	}
	return s.live.Done(), nil
}
func (s *admissionResumeLogin) CodexRequestCredentials(_ context.Context, _ string, expected <-chan struct{}, _ string) (codexauth.RequestCredentials, error) {
	if expected != s.live.Done() {
		return codexauth.RequestCredentials{}, codexauth.ErrLoginChanged
	}
	group := codexauth.RequestCredentials{AccessToken: "fixture", AccountID: "local", Login: s.live}
	s.retireOnce()
	return group, nil
}

type resumeEndpoint struct{ calls int }

func (e *resumeEndpoint) RoundTrip(*http.Request) (*http.Response, error) {
	e.calls++ // no other transport, no access to request metadata
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(llmtest.ResponsesSSE("ok", nil)))}, nil
}

func TestCodexAdmissionRequeuesSuccessorOrWaitsForSignIn(t *testing.T) {
	for _, successor := range []bool{true, false} {
		t.Run(map[bool]string{true: "successor_signed_in", false: "nobody_signed_in"}[successor], func(t *testing.T) {
			e := newSubEnv(t, newFakeSubs())
			p := e.codexProvider("Local")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			first, end := context.WithCancel(ctx)
			defer end()
			next, endNext := context.WithCancel(ctx)
			defer endNext()
			a := &admissionResumeLogin{live: first, end: end, next: next}
			if !successor {
				a.next = nil
			}
			terminal := &resumeEndpoint{}
			client := llm.NewWithSettings(e.set, e.sc.Pool(), nil, t.TempDir(), &http.Client{Transport: terminal})
			client.Backoff = nil
			client.SetSubscriptionAuth(a)
			t.Cleanup(func() { client.SetSubscriptionAuth(nil) })
			ctx = sched.WithJob(ctx, model.Job{ID: "local-job"}) // holds govern scheduled calls
			ctx = llm.WithTarget(ctx, model.LLMSnapshot{ProviderID: p.ID, Model: "local-model"})
			call := func() error { _, err := client.Complete(ctx, "summary", "", "", false); return err }
			err := call()
			w, ok := sched.AsProviderWait(err)
			if !ok || w.Reason != model.WaitProviderAuth || w.ProviderID != p.ID || terminal.calls != 0 {
				t.Fatalf("retired: provider_wait=%t endpoints=%d, want provider_auth,0", ok, terminal.calls)
			}
			if successor {
				if v := e.provider(p.ID); v.Wait != nil {
					t.Fatal("a current sign-in left a provider auth wait")
				}
				if err := call(); err != nil || terminal.calls != 1 {
					t.Fatalf("successor admission: err=%v endpoints=%d, want nil,1", err, terminal.calls)
				}
				return
			}
			if v := e.provider(p.ID); v.Wait == nil || v.Wait.WaitingFor != model.WaitProviderAuth {
				t.Fatal("the provider view did not show its auth wait")
			}
			retryWait, ok := sched.AsProviderWait(call())
			if !ok || retryWait.Reason != model.WaitProviderAuth || retryWait.ProviderID != p.ID || terminal.calls != 0 {
				t.Fatalf("before resume: provider_wait=%t endpoints=%d; want provider_auth,0", ok, terminal.calls)
			}
			e.call(http.MethodPost, "/api/providers/"+p.ID+"/resume", nil, http.StatusNoContent, nil)
			a.live = next
			if err := call(); err != nil || terminal.calls != 1 {
				t.Fatalf("after one explicit resume: ok=%t endpoints=%d, want true,1", err == nil, terminal.calls)
			}
		})
	}
}
