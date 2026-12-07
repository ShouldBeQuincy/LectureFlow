// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"lectureflow/internal/api"
	"lectureflow/internal/codexauth"
	"lectureflow/internal/config"
	"lectureflow/internal/llm"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
)

// One synthetic principal; the local context, not any header or value,
// distinguishes its two sign-in lifetimes. The fixture never performs I/O.
type slotSwitchLogin struct{ live context.Context }

func (*slotSwitchLogin) Token(context.Context, string) (string, error)     { return "fixture", nil }
func (*slotSwitchLogin) AccountID(context.Context, string) (string, error) { return "local", nil }
func (*slotSwitchLogin) Rejected(context.Context, string, string) (string, error) {
	return "", errors.New("unexpected renewal")
}
func (s *slotSwitchLogin) CodexLoginMarker(context.Context, string) (<-chan struct{}, error) {
	return s.live.Done(), nil
}
func (s *slotSwitchLogin) CodexRequestCredentials(_ context.Context, _ string, expected <-chan struct{}, _ string) (codexauth.RequestCredentials, error) {
	if expected != s.live.Done() || s.live.Err() != nil {
		return codexauth.RequestCredentials{}, codexauth.ErrLoginChanged
	}
	return codexauth.RequestCredentials{AccessToken: "fixture", AccountID: "local", Login: s.live}, nil
}

type slotSwitchTransport struct {
	calls          atomic.Int32
	first, release chan struct{}
	ctx            context.Context
}

func (s *slotSwitchTransport) RoundTrip(*http.Request) (*http.Response, error) {
	// Terminal stub: no headers inspected or recorded, no downstream call.
	percent := "73"
	if s.calls.Add(1) == 1 {
		percent = "17"
		close(s.first)
		select {
		case <-s.release:
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		}
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}, "X-Codex-Primary-Used-Percent": {percent}}, Body: io.NopCloser(strings.NewReader(llmtest.ResponsesSSE("ok", nil)))}, nil
}

func TestCodexPassiveUsageOnSessionSwitchInSlotQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer func() { cancel(); synctest.Wait() }()
		cfg := config.Default()
		cfg.DataDir = filepath.Join(t.TempDir(), "data")
		cfg.ASR.FakeResult = "unused-in-this-test"
		transport := &slotSwitchTransport{ctx: ctx, first: make(chan struct{}), release: make(chan struct{})}
		var signedIn func(string)
		app, err := buildApp(ctx, cfg, AppOptions{
			Desktop: &api.DesktopOptions{}, HTTPClient: &http.Client{Transport: transport},
			SubAuth: func(o *subauth.Options) {
				signedIn = o.OnSignedIn
				o.Codex = func(_ string, c *codexauth.Config) { c.Transport = noNetwork{} }
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer app.Close()
		if err := app.Settings.AckExperimental(ctx, model.ProviderCodexCompat, settings.ExperimentalTextVersion); err != nil {
			t.Fatal(err)
		}
		name, typ, slots, rpm := "Test provider", model.ProviderCodexCompat, 1, 0
		p, err := app.Settings.CreateProvider(ctx, settings.ProviderInput{Name: &name, Type: &typ, MaxConcurrency: &slots, RPM: &rpm})
		if err != nil {
			t.Fatal(err)
		}
		firstLogin, end := context.WithCancel(ctx)
		login := &slotSwitchLogin{live: firstLogin}
		app.llm.SetSubscriptionAuth(login)
		app.Settings.SetCredentialChecker(model.AuthOAuthCodex, func(context.Context, model.Provider) bool { return true })
		if err := app.Settings.SetRole(ctx, model.RoleSummary, p.ID, "gpt-test-codex", model.RoleParams{}); err != nil {
			t.Fatal(err)
		}
		signedIn(p.ID)
		request := func() <-chan error {
			done := make(chan error, 1)
			go func() { _, err := app.llm.Complete(ctx, model.RoleSummary, "system", "user", false); done <- err }()
			return done
		}
		first := request()
		select {
		case <-transport.first:
		case <-first:
			t.Fatal("first request did not reach its terminal")
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		queued := request()
		synctest.Wait()
		if in, limit, ok := app.Sched.Pool().ProviderStatus(p.ID); !ok || in != 1 || limit != 1 || transport.calls.Load() != 1 {
			t.Fatal("first request does not exclusively occupy the slot")
		}
		select {
		case <-queued:
			t.Fatal("second request did not queue")
		default:
		}
		end()
		login.live, end = context.WithCancel(ctx)
		defer end()
		signedIn(p.ID)
		if _, ok := app.PlanUsage.Get(p.ID); ok {
			t.Fatal("unexpected initial snapshot")
		}
		close(transport.release)
		if err := <-first; err != nil {
			t.Fatal("already-dispatched call did not finish")
		}
		err = <-queued
		w, ok := sched.AsProviderWait(err)
		var ce *model.CodedError
		if !ok || w.Reason != model.WaitProviderAuth || !errors.As(err, &ce) || ce.Info.Code != llm.CodeSubSignInNeeded || transport.calls.Load() != 1 {
			t.Fatalf("queued call: wait=%t subsequent_endpoints=%d; want provider_auth,0", ok, transport.calls.Load()-1)
		}
		if _, ok := app.PlanUsage.Get(p.ID); ok {
			t.Fatal("old observation changed the fresh snapshot")
		}
		app.Sched.ResumeProvider(p.ID)
		if err := <-request(); err != nil || transport.calls.Load() != 2 {
			t.Fatalf("fresh call: ok=%t subsequent_endpoints=%d; want true,1", err == nil, transport.calls.Load()-1)
		}
		u, ok := app.PlanUsage.Get(p.ID)
		if !ok || !u.Available || !u.Passive || len(u.Windows) != 1 || u.Windows[0].ID != "primary" || u.Windows[0].UsedPercent == nil || *u.Windows[0].UsedPercent != 73 {
			t.Fatal("new admission did not deliver its own 73% window")
		}
	})
}
