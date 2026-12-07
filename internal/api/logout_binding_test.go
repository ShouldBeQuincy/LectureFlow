// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/subauth"
)

type observedSignOut struct{ *fakeSubs }

func (f *observedSignOut) LogoutIfBinding(_ context.Context, id, binding string) (subauth.LogoutResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.accounts[id]
	if !a.SignedIn() || binding == "" || a.LoginBinding != binding {
		return subauth.LogoutResult{}, subauth.ErrLoginChanged
	}
	f.logouts = append(f.logouts, id)
	return f.logoutRes, f.logoutErr
}

type observedForget struct {
	*planusage.Service
	calls int
}

type forgetOnlyUsage struct {
	service *planusage.Service
	calls   int
}

func (f *forgetOnlyUsage) Get(id string) (model.PlanUsage, bool) { return f.service.Get(id) }
func (f *forgetOnlyUsage) LastError(id string) *model.ErrorInfo  { return f.service.LastError(id) }
func (f *forgetOnlyUsage) Refresh(ctx context.Context, p model.Provider, force bool) (model.PlanUsage, error) {
	return f.service.Refresh(ctx, p, force)
}
func (f *forgetOnlyUsage) Expire(id string) { f.service.Expire(id) }
func (f *forgetOnlyUsage) Forget(id string) { f.calls++; f.service.Forget(id) }

func TestBoundLogoutWithoutConditionalCacheDoesNotForget(t *testing.T) {
	service := planusage.New(planusage.Options{})
	t.Cleanup(service.Close)
	cache := &forgetOnlyUsage{service: service}
	fake := &observedSignOut{newFakeSubs()}
	e := newSubEnv(t, fake, func(s *Server) { s.usage = cache })
	v := e.chatgptProvider("fixture")
	fake.setAccount(subauth.Account{State: subauth.AuthSignedIn, ProviderID: v.ID, LoginBinding: "old"})
	service.Note(v.ID, model.PlanUsage{Available: true, Plan: "new login"})
	e.call("DELETE", "/api/providers/"+v.ID+"/auth", map[string]any{"login_binding": "old"}, http.StatusOK, nil)
	if cache.calls != 0 {
		t.Fatal("a cache without a conditional forget was called after bound logout")
	}
}

type loginDuringLogout struct {
	*fakeSubs
	cache *planusage.Service
	note  bool
}

func (f *loginDuringLogout) Logout(ctx context.Context, id string) (subauth.LogoutResult, error) {
	res, err := f.fakeSubs.Logout(ctx, id)
	f.cache.Reset(id)
	if f.note {
		f.cache.Note(id, model.PlanUsage{Available: true, Plan: "new login"})
	}
	return res, err
}

func TestUnboundLogoutDoesNotForgetNewLogin(t *testing.T) {
	for _, seed := range []bool{false, true} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			cache := planusage.New(planusage.Options{})
			t.Cleanup(cache.Close)
			fake := &loginDuringLogout{fakeSubs: newFakeSubs(), cache: cache, note: seed}
			e := newSubEnv(t, fake, func(s *Server) { s.usage = cache })
			v := e.chatgptProvider("fixture")
			if seed {
				cache.Note(v.ID, model.PlanUsage{Available: true, Plan: "old login"})
			}
			e.call("DELETE", "/api/providers/"+v.ID+"/auth", nil, http.StatusOK, nil)
			cache.Note(v.ID, model.PlanUsage{Available: true, Plan: "new login"})
			if got, ok := cache.Get(v.ID); !ok || got.Plan != "new login" {
				t.Fatalf("new login usage was forgotten: %+v, %v", got, ok)
			}
		})
	}
}

func (f *observedForget) Forget(id string) {
	f.calls++
	f.Service.Forget(id)
}

func (f *observedForget) BindForget(id string) func() {
	forget := f.Service.BindForget(id)
	return func() { f.calls++; forget() }
}

// Only the display and decision boundaries exist in this fixture. Both logins
// have the same identity, time and plan; no credential or transport exists.
func TestOAuthLogoutBinding(t *testing.T) {
	for _, track := range []string{model.ProviderChatGPTPlan, model.ProviderCodexCompat} {
		t.Run(track, func(t *testing.T) {
			fake := &observedSignOut{newFakeSubs()}
			cache := &observedForget{Service: planusage.New(planusage.Options{})}
			t.Cleanup(cache.Close)
			e := newSubEnv(t, fake, func(s *Server) { s.usage = cache })
			var v ProviderView
			if track == model.ProviderChatGPTPlan {
				v = e.chatgptProvider("fixture")
			} else {
				v = e.codexProvider("fixture")
			}
			p, _ := e.set.Provider(v.ID)
			const first, second = "orchard-initial-generation", "orchard-next-generation"
			signIn := func(binding string) {
				fake.setAccount(subauth.Account{State: subauth.AuthSignedIn, Label: "fixture", ProviderID: p.ID, LoginBinding: binding})
			}
			signIn(first)
			logs := logCapture(t)
			binding := func() string {
				a := e.srv.authView(t.Context(), p)
				raw, err := json.Marshal(a)
				if err != nil {
					t.Fatal(err)
				}
				var row map[string]json.RawMessage
				if json.Unmarshal(raw, &row) != nil {
					t.Fatal("invalid auth view")
				}
				var b string
				_ = json.Unmarshal(row["login_binding"], &b)
				slog.Info("view", "auth", a)
				if strings.Contains(fmt.Sprintf("%s %#v", a, a), first) || strings.Contains(logs.String(), first) {
					t.Fatal("display binding appeared in a log")
				}
				return b
			}
			if binding() != first {
				t.Error("signed-in OAuth view lacks the current login binding")
			}
			send := func(body string) (int, string) {
				w := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodDelete, "/api/providers/"+v.ID+"/auth", strings.NewReader(body))
				e.srv.Handler().ServeHTTP(w, r)
				var out ErrorBody
				_ = json.Unmarshal(w.Body.Bytes(), &out)
				return w.Code, out.Error.Code
			}
			cache.Note(p.ID, model.PlanUsage{Available: true, Plan: "fixture"})
			signIn(second)
			for _, c := range []struct {
				body   string
				status int
				code   string
			}{
				{`{"login_binding":"` + first + `"}`, 412, codeLoginChanged},
				{`{"login_binding":"unknown"}`, 412, codeLoginChanged},
				{`{"login_binding":""}`, 412, codeLoginChanged},
				{`{"login_binding":"  "}`, 412, codeLoginChanged},
				{`{}`, 400, "request.bad_json"}, {`null`, 400, "request.bad_json"},
				{" \t\n", 400, "request.bad_json"}, {`{"login_binding":1}`, 400, "request.bad_json"},
				{`{"login_binding":null}`, 400, "request.bad_json"}, {`{`, 400, "request.bad_json"},
				{`{"other":1}`, 400, "request.bad_json"}, {`{"login_binding":"x"}{}`, 400, "request.bad_json"},
				{`{"login_binding":"x","other":""}`, 400, "request.bad_json"},
				{`{"login_binding":"x","login_binding":"x"}`, 400, "request.bad_json"},
			} {
				if st, code := send(c.body); st != c.status || code != c.code {
					t.Errorf("unexpected refusal: %d %s; want %d %s", st, code, c.status, c.code)
				}
			}
			if n := len(fake.loggedOut()); n != 0 || cache.calls != 0 {
				t.Fatalf("refused confirmations: logout=%d forget=%d, want 0,0", n, cache.calls)
			}
			if u, ok := cache.Get(p.ID); !ok || u.Plan != "fixture" {
				t.Fatal("refused confirmations forgot usage")
			}
			if st, _ := send(`{"login_binding":"` + second + `"}`); st != 200 || len(fake.loggedOut()) != 1 || cache.calls != 1 {
				t.Fatal("current confirmation did not reach the local success observer once")
			}
			if _, ok := cache.Get(p.ID); ok {
				t.Fatal("matched sign-out did not forget usage")
			}
			fake.setAccount(subauth.Account{ProviderID: p.ID, State: subauth.AuthNone})
			if binding() != "" {
				t.Fatal("signed-out OAuth view includes a binding")
			}
			if st, code := send(`{"login_binding":"` + second + `"}`); st != 412 || code != "subauth.login_changed" || len(fake.loggedOut()) != 1 || cache.calls != 1 {
				t.Fatal("signed-out confirmation changed state")
			}
			if st, _ := send(""); st != 200 || len(fake.loggedOut()) != 2 || cache.calls != 2 {
				t.Fatal("legacy request did not reach the local success observer")
			}
			if strings.Contains(logs.String(), first) || strings.Contains(logs.String(), second) {
				t.Fatal("sign-out log includes a binding")
			}
		})
	}
}

func TestLogoutBindingOnlyForSignedInOAuth(t *testing.T) {
	for _, state := range []subauth.AuthState{subauth.AuthNone, subauth.AuthExpired, subauth.AuthError, subauth.AuthSignedIn} {
		for _, track := range []string{model.TrackSIWC, model.TrackCodex, "other"} {
			a := subauth.Account{State: state, LoginBinding: "fixture-display"}
			v := accountAuthView(a, track)
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			want := state == subauth.AuthSignedIn && track != "other"
			if strings.Contains(string(raw), `"login_binding"`) != want {
				t.Errorf("binding presence for state %s and track %s, want %t", state, track, want)
			}
		}
	}
}
