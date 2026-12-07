// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
)

// Review of batch a1 (A06): confirmed, waiting, then the notice text changed.
// "现在重试" and the sign-in are refused and leave the wait; confirming the
// current notice again ends a provider_auth wait at once, and then "现在重试"
// and the sign-in work again.
func TestExperimentalReackUnsticksWaits(t *testing.T) {
	for _, kind := range []string{model.WaitProviderAuth, model.WaitPlanLimit} {
		t.Run(kind, func(t *testing.T) {
			e := newSubEnv(t, newFakeSubs())
			cx := e.codexProvider("Codex")
			var sig error
			if kind == model.WaitProviderAuth {
				sig = sched.ProviderAuth(cx.ID, errors.New("sign in required"))
			} else {
				sig = sched.PlanLimit(cx.ID, time.Time{}, "", errors.New("limit"))
			}
			if !e.sc.Pool().NoteProviderWait(sig) {
				t.Fatal("no wait registered")
			}
			// a confirmation of an older notice text
			if err := e.st.SetKV(context.Background(), "experimental.codex_compat.ack", `{"at":"2026-11-01T00:00:00Z","text_version":0}`); err != nil {
				t.Fatal(err)
			}
			if err := e.set.Load(context.Background()); err != nil {
				t.Fatal(err)
			}
			if info := e.callErrInfo("POST", "/api/providers/"+cx.ID+"/resume", nil, http.StatusConflict); info.Code != "settings.experimental_not_acked" {
				t.Fatalf("resume after the notice changed: %+v", info)
			}
			if w := e.provider(cx.ID).Wait; w == nil || w.Reason != kind {
				t.Fatalf("a refused resume changed the wait: %+v", w)
			}
			if info := e.callErrInfo("POST", "/api/providers/"+cx.ID+"/auth/login", nil, http.StatusConflict); info.Code != "settings.experimental_not_acked" {
				t.Fatalf("sign-in after the notice changed: %+v", info)
			}
			e.call("POST", "/api/experimental/codex_compat/ack", map[string]any{"text_version": settings.ExperimentalTextVersion}, http.StatusNoContent, nil)
			if w := e.provider(cx.ID).Wait; kind == model.WaitProviderAuth && w != nil {
				t.Fatalf("the confirmation did not end the provider_auth wait: %+v", w)
			}
			e.call("POST", "/api/providers/"+cx.ID+"/auth/login", map[string]any{"lang": "en"}, http.StatusAccepted, nil)
			e.call("POST", "/api/providers/"+cx.ID+"/resume", nil, http.StatusNoContent, nil)
			if w := e.provider(cx.ID).Wait; w != nil {
				t.Fatalf("still waiting after the confirmation and resume: %+v", w)
			}
		})
	}
}

// Review of batch a1 (A02): a sign-out without login_binding still forgets
// the signed-out account's usage and seals later passive values.
func TestUnboundLogoutForgetsSignedOutAccount(t *testing.T) {
	cache := planusage.New(planusage.Options{})
	t.Cleanup(cache.Close)
	e := newSubEnv(t, newFakeSubs(), func(s *Server) { s.usage = cache })
	v := e.codexProvider("Codex")
	cache.Note(v.ID, model.PlanUsage{Available: true, Plan: "account A"})
	e.call("DELETE", "/api/providers/"+v.ID+"/auth", nil, http.StatusOK, nil)
	if u, ok := cache.Get(v.ID); ok {
		t.Fatalf("the signed-out account's usage is visible: %+v", u)
	}
	cache.Note(v.ID, model.PlanUsage{Available: true, Plan: "late A"})
	if u, ok := cache.Get(v.ID); ok {
		t.Fatalf("a late passive value after the sign-out is visible: %+v", u)
	}
}

// signOutHook is fakeSubs whose Logout runs during (the sign-in manager's
// side effects while it signs out).
type signOutHook struct {
	*fakeSubs
	during func()
}

func (f *signOutHook) Logout(ctx context.Context, id string) (subauth.LogoutResult, error) {
	res, err := f.fakeSubs.Logout(ctx, id)
	if f.during != nil {
		f.during()
	}
	return res, err
}

// Review of batch a1 (A02), through the sign-in manager's path: the old
// login's lifetime ends in Logout and a new login is adopted (AdoptLogin)
// before the sign-out's forget runs. The new login keeps its own usage and
// its receiver; the old login's late values never show.
func TestAdoptedLoginDuringUnboundLogout(t *testing.T) {
	cache := planusage.New(planusage.Options{})
	t.Cleanup(cache.Close)
	fake := &signOutHook{fakeSubs: newFakeSubs()}
	e := newSubEnv(t, fake, func(s *Server) { s.usage = cache })
	v := e.codexProvider("Codex")
	first, second := make(chan struct{}), make(chan struct{})
	cache.AdoptLogin(v.ID, first)
	noteA, _ := cache.BindForLogin(v.ID, first)
	noteA(model.PlanUsage{Available: true, Plan: "account A"})
	if u, ok := cache.Get(v.ID); !ok || u.Plan != "account A" {
		t.Fatalf("control: %+v %v", u, ok)
	}
	fake.during = func() {
		close(first)
		cache.AdoptLogin(v.ID, second)
		noteB, _ := cache.BindForLogin(v.ID, second)
		noteB(model.PlanUsage{Available: true, Plan: "account B"})
	}
	e.call("DELETE", "/api/providers/"+v.ID+"/auth", nil, http.StatusOK, nil)
	noteA(model.PlanUsage{Available: true, Plan: "late A"})
	if u, ok := cache.Get(v.ID); !ok || u.Plan != "account B" {
		t.Fatalf("after the sign-out: %+v %v, want account B's usage only", u, ok)
	}
	if noteB, _ := cache.BindForLogin(v.ID, second); noteB == nil {
		t.Fatal("the new login's receiver is sealed by the earlier sign-out")
	}
}
