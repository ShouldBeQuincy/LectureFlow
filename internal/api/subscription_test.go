// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"lectureflow/internal/chatgptauth"
	"lectureflow/internal/db"
	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/oauthkit"
	"lectureflow/internal/resources"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
)

// oai-step5 (.claude/oai-brief-3.md W5a): the subscription providers'
// views and routes. The sign-in manager is faked (fakeSubs) except where a
// test says it uses the real one (whose HTTP transport then refuses every
// request: nothing leaves this computer).

// Obviously fake values; a test fails when one of them appears where it
// must not.
const (
	testLabel   = "student.oai-test@example.invalid"
	testAuthURL = "https://auth.example.invalid/authorize?state=tok_test_state_0001&client_id=oaiapp_test_0001"
)

// fakeSubs is a SubscriptionAuth with states set by the test.
type fakeSubs struct {
	mu        sync.Mutex
	accounts  map[string]subauth.Account
	logins    map[string]subauth.LoginStatus
	startErr  error
	logoutRes subauth.LogoutResult
	logoutErr error
	resetErr  error
	logouts   []string
	resets    []string
	pages     []oauthkit.PageText
}

func newFakeSubs() *fakeSubs {
	return &fakeSubs{accounts: map[string]subauth.Account{}, logins: map[string]subauth.LoginStatus{}}
}

func (f *fakeSubs) setAccount(a subauth.Account) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts[a.ProviderID] = a
}

func (f *fakeSubs) setLogin(st subauth.LoginStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logins[st.ProviderID] = st
}

func (f *fakeSubs) StartLogin(_ context.Context, id string, page oauthkit.PageText) (subauth.LoginStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pages = append(f.pages, page)
	if f.startErr != nil {
		return subauth.LoginStatus{ProviderID: id, State: subauth.LoginIdle}, f.startErr
	}
	st := subauth.LoginStatus{ProviderID: id, State: subauth.LoginWaiting, AuthURL: testAuthURL, StartedAt: time.Now()}
	f.logins[id] = st
	return st, nil
}

func (f *fakeSubs) LoginStatus(id string) subauth.LoginStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.logins[id]; ok {
		return st
	}
	return subauth.LoginStatus{ProviderID: id, State: subauth.LoginIdle}
}

func (f *fakeSubs) CancelLogin(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.logins[id]; ok && st.Active() {
		st.State, st.AuthURL = subauth.LoginCancelled, ""
		f.logins[id] = st
	}
}

func (f *fakeSubs) Logout(_ context.Context, id string) (subauth.LogoutResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logouts = append(f.logouts, id)
	return f.logoutRes, f.logoutErr
}

func (f *fakeSubs) Account(_ context.Context, id string) (subauth.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.accounts[id]; ok {
		return a, nil
	}
	return subauth.Account{ProviderID: id, State: subauth.AuthNone}, nil
}

func (f *fakeSubs) ResetRegistration(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resets = append(f.resets, id)
	return f.resetErr
}

func (f *fakeSubs) loggedOut() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.logouts...)
}

// newSubEnv is an env whose OAuth providers are served by fake.
func newSubEnv(t *testing.T, fake SubscriptionAuth, tweak ...func(*Server)) *env {
	return newEnvWith(t, envConfig{server: func(s *Server) {
		s.setupAuthBackends(Deps{Subs: fake})
		for _, f := range tweak {
			f(s)
		}
	}})
}

// logCapture sends the default logger to a buffer for the test.
func logCapture(t *testing.T) *syncBuf {
	t.Helper()
	buf := &syncBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

func (e *env) chatgptProvider(name string) ProviderView {
	e.t.Helper()
	var v ProviderView
	e.call("POST", "/api/providers", map[string]any{"name": name, "type": model.ProviderChatGPTPlan}, http.StatusCreated, &v)
	return v
}

func (e *env) codexProvider(name string) ProviderView {
	e.t.Helper()
	e.call("POST", "/api/experimental/codex_compat/ack", map[string]any{"text_version": settings.ExperimentalTextVersion}, http.StatusNoContent, nil)
	var v ProviderView
	e.call("POST", "/api/providers", map[string]any{"name": name, "type": model.ProviderCodexCompat}, http.StatusCreated, &v)
	return v
}

// apiKeyProvider is the env's imported API-key provider.
func (e *env) apiKeyProvider() model.Provider {
	e.t.Helper()
	for _, p := range e.set.Providers() {
		if p.Caps().Auth == model.AuthAPIKey {
			return p
		}
	}
	e.t.Fatal("no API-key provider")
	return model.Provider{}
}

func (e *env) provider(id string) ProviderView {
	e.t.Helper()
	var ps []ProviderView
	e.call("GET", "/api/providers", nil, http.StatusOK, &ps)
	for _, p := range ps {
		if p.ID == id {
			return p
		}
	}
	e.t.Fatalf("provider %s not listed", id)
	return ProviderView{}
}

// rawObjects decodes a JSON array of objects.
func rawObjects(t *testing.T, b []byte) []map[string]json.RawMessage {
	t.Helper()
	var out []map[string]json.RawMessage
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return out
}

// subscriptionKeys are every key oai-step5 added to the provider view.
var subscriptionKeys = []string{"family", "capabilities", "auth", "login", "allow_paid_overage", "wait", "manage_usage_url",
	"catalog", "experimental_acked"}

// The API-key types' views carry none of the new fields (their answers are
// byte for byte what they were), and neither do their roles and usage rows.
func TestSubscriptionFieldsAbsentForAPIKeyTypes(t *testing.T) {
	e := newSubEnv(t, newFakeSubs())
	e.call("POST", "/api/providers", map[string]any{"name": "Claude", "type": model.ProviderAnthropic,
		"base_url": "https://api.anthropic.com", "api_key": "sk-ant-test-0000000"}, http.StatusCreated, nil)
	_, b := e.do("GET", "/api/providers", nil)
	objs := rawObjects(t, b)
	if len(objs) < 2 {
		t.Fatalf("providers: %s", b)
	}
	for _, o := range objs {
		for _, k := range subscriptionKeys {
			if _, ok := o[k]; ok {
				t.Errorf("an API-key provider's view has %q: %s", k, b)
			}
		}
	}
	var settingsRaw map[string]json.RawMessage
	_, b = e.do("GET", "/api/settings", nil)
	if err := json.Unmarshal(b, &settingsRaw); err != nil {
		t.Fatal(err)
	}
	for _, o := range rawObjects(t, settingsRaw["roles"]) {
		for _, k := range []string{"effort", "effort_levels"} {
			if _, ok := o[k]; ok {
				t.Errorf("a role on an API-key provider has %q", k)
			}
		}
	}
	var d map[string]json.RawMessage
	_, b = e.do("GET", "/api/dashboard", nil)
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	for _, o := range rawObjects(t, d["usage_today"]) {
		for _, k := range []string{"equiv_cost_today", "equiv_currency", "equiv_partial", "usage_missing_requests", "plan_usage"} {
			if _, ok := o[k]; ok {
				t.Errorf("an API-key provider's usage row has %q", k)
			}
		}
	}
	// Settings: the new maps are there for every installation
	var s Settings
	e.call("GET", "/api/settings", nil, http.StatusOK, &s)
	var types map[string]ProviderTypeView
	e.call("GET", "/api/provider-types", nil, http.StatusOK, &types)
	if pt := types[model.ProviderOpenAI]; pt.Family != model.FamilyOpenAI || pt.Capabilities.Auth != model.AuthAPIKey || !pt.Capabilities.StartupPing {
		t.Errorf("provider-types openai: %+v", pt)
	}
	if pt := types[model.ProviderChatGPTPlan]; pt.Capabilities.Auth != model.AuthOAuthSIWC || pt.Capabilities.DailyBudget || !pt.Capabilities.EquivCost {
		t.Errorf("provider-types chatgpt_plan: %+v", pt)
	}
	if pt := types[model.ProviderClaudeCLI]; pt.Family != model.FamilyAnthropic || pt.Capabilities.Auth != model.AuthCLILogin {
		t.Errorf("provider-types claude_cli: %+v", pt)
	}
	if len(types) != len(model.ProviderTypes) {
		t.Errorf("provider-types: %d types, want %d", len(types), len(model.ProviderTypes))
	}
	if x := s.Experimental[model.ProviderCodexCompat]; x.Acked || x.TextVersion != settings.ExperimentalTextVersion || x.AckedVersion != 0 || x.At != "" {
		t.Errorf("experimental.codex_compat: %+v", x)
	}
	if len(s.Experimental) != 1 {
		t.Errorf("experimental: %+v", s.Experimental)
	}
	if p := s.PublicPrices[model.FamilyOpenAI]; !strings.HasPrefix(p.Source, "https://") || len(p.AsOf) != 10 {
		t.Errorf("public_prices.openai: %+v", p)
	}
	if _, ok := s.DefaultBaseURLs[model.ProviderChatGPTPlan]; ok || len(s.DefaultBaseURLs) != 2 {
		t.Errorf("default_base_urls: %+v", s.DefaultBaseURLs)
	}
}

// The view of a chatgpt_plan provider in each account state.
func TestChatGPTPlanProviderViewStates(t *testing.T) {
	fake := newFakeSubs()
	e := newSubEnv(t, fake)
	v := e.chatgptProvider("ChatGPT")
	if v.Family != model.FamilyOpenAI || v.Capabilities == nil || v.Capabilities.Auth != model.AuthOAuthSIWC ||
		v.Capabilities.StartupPing || v.Capabilities.DailyBudget || !v.Capabilities.EquivCost || v.Capabilities.Effort != model.EffortUnverified {
		t.Fatalf("view: %+v %+v", v, v.Capabilities)
	}
	if v.Auth == nil || v.Auth.State != AuthStateNone || v.Auth.AccountLabel != "" || v.Auth.Error != nil {
		t.Fatalf("auth: %+v", v.Auth)
	}
	if v.ManageUsageURL != resources.ChatGPTUsageURL || v.Login != nil || v.Wait != nil || v.AllowPaidOverage != nil ||
		v.ExperimentalAcked != nil || v.BaseURL != "" || v.KeyHint != "" {
		t.Fatalf("view: %+v", v)
	}

	since := time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC)
	fake.setAccount(subauth.Account{ProviderID: v.ID, State: subauth.AuthSignedIn, Label: testLabel, Since: since, PlanUsage: true,
		Warning: &subauth.Error{Kind: subauth.KindStorage, Code: chatgptauth.CodeRotatedUnsaved, ProviderID: v.ID}})
	a := e.provider(v.ID).Auth
	if a.State != AuthStateSignedIn || a.AccountLabel != testLabel || a.PlanUsage == nil || !*a.PlanUsage ||
		a.Since != "2026-11-20T09:30:00Z" || a.Warning == nil || a.Warning.Code != subauth.CodeErrRotatedUnsaved || a.Error != nil {
		t.Fatalf("signed in: %+v", a)
	}
	fake.setAccount(subauth.Account{ProviderID: v.ID, State: subauth.AuthSignedIn, Label: testLabel, Since: since})
	if a := e.provider(v.ID).Auth; a.PlanUsage == nil || *a.PlanUsage || a.Warning != nil {
		t.Fatalf("signed in without the plan scope: %+v", a)
	}
	for _, tc := range []struct {
		acc   subauth.Account
		state string
		code  string
		reset bool
	}{
		{subauth.Account{State: subauth.AuthExpired, Err: &subauth.Error{Kind: subauth.KindReauth, Code: "invalid_grant"}}, AuthStateExpired, subauth.CodeErrReauth, false},
		{subauth.Account{State: subauth.AuthExpired, Err: &subauth.Error{Kind: subauth.KindReauth, Code: subauth.CodeUndecryptable}}, AuthStateExpired, subauth.CodeErrUndecryptable, false},
		{subauth.Account{State: subauth.AuthError, Err: &subauth.Error{Kind: subauth.KindStorage, Code: subauth.CodeDataKeyUnavailable}}, AuthStateError, subauth.CodeErrDataKeyUnavailable, false},
		{subauth.Account{State: subauth.AuthError, Err: &subauth.Error{Kind: subauth.KindConfig, Code: "invalid_client"}}, AuthStateError, subauth.CodeErrConfig, true},
	} {
		tc.acc.ProviderID = v.ID
		tc.acc.Err.ProviderID = v.ID
		fake.setAccount(tc.acc)
		a := e.provider(v.ID).Auth
		if a.State != tc.state || a.Error == nil || a.Error.Code != tc.code || a.ResetSuggested != tc.reset || a.AccountLabel != "" || a.PlanUsage != nil {
			t.Errorf("%s: %+v %+v", tc.code, a, a.Error)
		}
		if a.Error != nil && a.Error.Params["provider"] != v.ID {
			t.Errorf("%s params: %+v", tc.code, a.Error.Params)
		}
	}
}

// The login routes with the fake manager: each state, auth_url only while
// waiting, the language of the browser's page, the refusals.
func TestProviderLoginRoutes(t *testing.T) {
	fake := newFakeSubs()
	logs := logCapture(t)
	e := newSubEnv(t, fake)
	v := e.chatgptProvider("ChatGPT")
	other := e.chatgptProvider("ChatGPT 2")

	var l ProviderLoginView
	e.call("GET", "/api/providers/"+v.ID+"/auth/login", nil, http.StatusOK, &l)
	if l.State != LoginStateIdle || l.AuthURL != "" {
		t.Fatalf("idle: %+v", l)
	}
	e.call("POST", "/api/providers/"+v.ID+"/auth/login", map[string]any{"lang": "zh-CN"}, http.StatusAccepted, &l)
	if l.State != LoginStateWaiting || l.AuthURL != testAuthURL || l.StartedAt == "" {
		t.Fatalf("started: %+v", l)
	}
	// the page is in the language the request named, with the texts of
	// web/i18n, not the built-in English
	want, ok := e.srv.pageTextIn("zh-CN")
	if !ok || want.Lang != "zh-CN" || want == callbackFallback {
		t.Fatalf("web/i18n/zh-CN.json has no page texts: %+v", want)
	}
	if len(fake.pages) != 1 || fake.pages[0] != want {
		t.Fatalf("page: %+v", fake.pages)
	}
	if pv := e.provider(v.ID); pv.Login == nil || pv.Login.State != LoginStateWaiting || pv.Login.AuthURL != testAuthURL {
		t.Fatalf("view while waiting: %+v", pv.Login)
	}
	var acc ProviderAccountView
	e.call("GET", "/api/providers/"+v.ID+"/account", nil, http.StatusOK, &acc)
	if acc.Login == nil || acc.Login.AuthURL != testAuthURL {
		t.Fatalf("account while waiting: %+v", acc.Login)
	}

	// exchanging (a status that still carries the URL: never passed on)
	fake.setLogin(subauth.LoginStatus{ProviderID: v.ID, State: subauth.LoginExchanging, AuthURL: testAuthURL, StartedAt: time.Now()})
	l = ProviderLoginView{}
	e.call("GET", "/api/providers/"+v.ID+"/auth/login", nil, http.StatusOK, &l)
	if l.State != LoginStateExchanging || l.AuthURL != "" {
		t.Fatalf("exchanging: %+v", l)
	}
	if pv := e.provider(v.ID); pv.Login == nil || pv.Login.AuthURL != "" {
		t.Fatalf("view while exchanging: %+v", pv.Login)
	}
	fake.setLogin(subauth.LoginStatus{ProviderID: v.ID, State: subauth.LoginFailed, StartedAt: time.Now(), ResetSuggested: true,
		Err: &subauth.Error{Kind: subauth.KindConfig, Code: "invalid_client", ProviderID: v.ID}})
	l = ProviderLoginView{}
	e.call("GET", "/api/providers/"+v.ID+"/auth/login", nil, http.StatusOK, &l)
	if l.State != LoginStateFailed || !l.ResetSuggested || l.Error == nil || l.Error.Code != subauth.CodeErrConfig || l.AuthURL != "" {
		t.Fatalf("failed: %+v", l)
	}
	e.call("POST", "/api/providers/"+v.ID+"/auth/reset-registration", nil, http.StatusNoContent, nil)
	if len(fake.resets) != 1 || fake.resets[0] != v.ID {
		t.Fatalf("resets: %v", fake.resets)
	}
	// a finished sign-in long ago is no longer in the view
	fake.setLogin(subauth.LoginStatus{ProviderID: v.ID, State: subauth.LoginDone, StartedAt: time.Now().Add(-2 * loginRecentFor)})
	if pv := e.provider(v.ID); pv.Login != nil {
		t.Fatalf("an old sign-in in the view: %+v", pv.Login)
	}
	fake.setLogin(subauth.LoginStatus{ProviderID: v.ID, State: subauth.LoginDone, StartedAt: time.Now()})
	if pv := e.provider(v.ID); pv.Login == nil || pv.Login.State != LoginStateDone {
		t.Fatalf("a sign-in that just ended: %+v", pv.Login)
	}

	// cancel
	e.call("POST", "/api/providers/"+v.ID+"/auth/login", nil, http.StatusAccepted, &l)
	l = ProviderLoginView{}
	e.call("DELETE", "/api/providers/"+v.ID+"/auth/login", nil, http.StatusOK, &l)
	if l.State != LoginStateCancelled || l.AuthURL != "" {
		t.Fatalf("cancelled: %+v", l)
	}

	// another provider's sign-in runs: its name, not its id
	fake.startErr = &subauth.Error{Kind: subauth.KindLoginRunning, Code: subauth.CodeOtherProvider, ProviderID: other.ID, Running: v.ID}
	info := e.callErrInfo("POST", "/api/providers/"+other.ID+"/auth/login", nil, http.StatusConflict)
	if info.Code != subauth.CodeErrLoginRunning || info.Params["running"] != "ChatGPT" || info.Params["provider"] != other.ID {
		t.Fatalf("login running: %+v", info)
	}
	for _, tc := range []struct {
		err    *subauth.Error
		status int
		code   string
	}{
		{&subauth.Error{Kind: subauth.KindPortUnavailable}, http.StatusServiceUnavailable, subauth.CodeErrPortUnavailable},
		{&subauth.Error{Kind: subauth.KindStorage, Code: subauth.CodeDataKeyUnavailable}, http.StatusConflict, subauth.CodeErrDataKeyUnavailable},
		{&subauth.Error{Kind: subauth.KindUnavailable, ProviderType: model.ProviderCodexCompat}, http.StatusConflict, subauth.CodeErrUnavailable},
		{&subauth.Error{Kind: subauth.KindUnknownProvider}, http.StatusNotFound, "provider.not_found"},
	} {
		tc.err.ProviderID = other.ID
		fake.startErr = tc.err
		if info := e.callErrInfo("POST", "/api/providers/"+other.ID+"/auth/login", nil, tc.status); info.Code != tc.code {
			t.Errorf("%s: %+v", tc.code, info)
		}
	}

	// sign out
	fake.logoutRes = subauth.LogoutResult{HadCredential: true, RevokeErr: &subauth.Error{Kind: subauth.KindTemporary, Code: "network", ProviderID: v.ID}}
	var out ProviderLogoutResult
	e.call("DELETE", "/api/providers/"+v.ID+"/auth", nil, http.StatusOK, &out)
	if !out.HadCredential || out.Revoked || out.RevokeError == nil || out.RevokeError.Code != subauth.CodeErrTemporary {
		t.Fatalf("logout: %+v", out)
	}
	fake.logoutErr = &subauth.Error{Kind: subauth.KindStorage, Code: subauth.CodeDataKeyUnavailable, ProviderID: v.ID}
	if info := e.callErrInfo("DELETE", "/api/providers/"+v.ID+"/auth", nil, http.StatusConflict); info.Code != subauth.CodeErrDataKeyUnavailable {
		t.Fatalf("logout refused: %+v", info)
	}

	if strings.Contains(logs.String(), "auth.example.invalid") || strings.Contains(logs.String(), "tok_test_state") {
		t.Errorf("the authorization URL was logged:\n%s", logs.String())
	}
}

// Routes a provider's type cannot serve: 409 provider.capability_unavailable;
// a provider that is gone: 404.
func TestSubscriptionRoutesRefusals(t *testing.T) {
	e := newSubEnv(t, newFakeSubs())
	var api ProviderView
	e.call("POST", "/api/providers", map[string]any{"name": "Plain", "type": model.ProviderOpenAI,
		"base_url": "https://api.example.invalid/v1", "api_key": "sk-test-plain-00000"}, http.StatusCreated, &api)
	gpt := e.chatgptProvider("ChatGPT")
	for _, tc := range []struct {
		method, path, capability string
	}{
		{"POST", "/api/providers/" + api.ID + "/auth/login", capSignIn},
		{"GET", "/api/providers/" + api.ID + "/auth/login", capSignIn},
		{"DELETE", "/api/providers/" + api.ID + "/auth/login", capSignIn},
		{"DELETE", "/api/providers/" + api.ID + "/auth", capSignIn},
		{"POST", "/api/providers/" + api.ID + "/auth/reset-registration", capSignIn},
		{"GET", "/api/providers/" + api.ID + "/account", capAccount},
		{"POST", "/api/providers/" + api.ID + "/resume", capResume},
		{"GET", "/api/providers/" + gpt.ID + "/reset-credits", capResetCredits},
		{"POST", "/api/providers/" + gpt.ID + "/reset-credits", capResetCredits},
		{"POST", "/api/providers/" + gpt.ID + "/reset-credits/consume", capResetCredits},
	} {
		info := e.callErrInfo(tc.method, tc.path, nil, http.StatusConflict)
		if info.Code != codeCapabilityUnavailable || info.Params["capability"] != tc.capability || info.Params["provider"] == "" {
			t.Errorf("%s %s: %+v", tc.method, tc.path, info)
		}
	}
	for _, path := range []string{"/auth/login", "/account", "/resume", "/auth/reset-registration", "/reset-credits"} {
		method := "POST"
		if path == "/account" {
			method = "GET"
		}
		if info := e.callErrInfo(method, "/api/providers/nope"+path, nil, http.StatusNotFound); info.Code != "provider.not_found" {
			t.Errorf("%s: %+v", path, info)
		}
	}
	// without a sign-in manager the OAuth types have neither an account nor
	// the login routes
	bare := newEnv(t)
	v := bare.chatgptProvider("ChatGPT")
	if v.Auth == nil || v.Auth.State != AuthStateError || v.Auth.Error == nil || v.Auth.Error.Code != llm.CodeWireUnavailable {
		t.Fatalf("no manager: %+v", v.Auth)
	}
	if info := bare.callErrInfo("POST", "/api/providers/"+v.ID+"/auth/login", nil, http.StatusConflict); info.Code != codeCapabilityUnavailable {
		t.Fatalf("no manager: %+v", info)
	}
}

// failingTransport refuses every request: nothing leaves this computer.
type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("no network in tests")
}

// The real sign-in manager behind the routes: an account without a sign-in,
// a sign-in that starts (its authorization URL points at OpenAI and the
// loopback redirect; no request is made) and is cancelled, a sign-out
// without a credential; the experimental track this version cannot use.
func TestProviderRoutesWithRealManager(t *testing.T) {
	var m *subauth.Manager
	logs := logCapture(t)
	e := newEnvWith(t, envConfig{server: func(s *Server) {
		m = subauth.New(subauth.Options{Store: s.st, Settings: s.set,
			ChatGPT: func(_ string, cfg *chatgptauth.Config) { cfg.Transport = failingTransport{} }})
		s.setupAuthBackends(Deps{Subs: m})
	}})
	t.Cleanup(m.Close)
	v := e.chatgptProvider("ChatGPT")
	var acc ProviderAccountView
	e.call("GET", "/api/providers/"+v.ID+"/account", nil, http.StatusOK, &acc)
	if acc.Auth.State != AuthStateNone || acc.Login != nil || acc.Wait != nil || acc.PlanUsage == nil || acc.PlanUsage.Available ||
		acc.PlanUsage.ManageURL != resources.ChatGPTUsageURL || acc.PlanUsage.FetchedAt != "" {
		t.Fatalf("account: %+v %+v", acc, acc.PlanUsage)
	}
	var l ProviderLoginView
	e.call("POST", "/api/providers/"+v.ID+"/auth/login", map[string]any{"lang": "en"}, http.StatusAccepted, &l)
	u, err := url.Parse(l.AuthURL)
	if l.State != LoginStateWaiting || err != nil || u.Scheme != "https" || u.Host != "auth.openai.com" ||
		!strings.HasPrefix(u.Query().Get("redirect_uri"), "http://127.0.0.1:") {
		t.Fatalf("started: %+v", l)
	}
	e.call("GET", "/api/providers/"+v.ID+"/auth/login", nil, http.StatusOK, &l)
	if l.State != LoginStateWaiting || l.AuthURL == "" {
		t.Fatalf("waiting: %+v", l)
	}
	l = ProviderLoginView{}
	e.call("DELETE", "/api/providers/"+v.ID+"/auth/login", nil, http.StatusOK, &l)
	if l.State != LoginStateCancelled || l.AuthURL != "" {
		t.Fatalf("cancelled: %+v", l)
	}
	var out ProviderLogoutResult
	e.call("DELETE", "/api/providers/"+v.ID+"/auth", nil, http.StatusOK, &out)
	if out.HadCredential || out.Revoked || out.RevokeError != nil {
		t.Fatalf("logout without a credential: %+v", out)
	}
	if strings.Contains(logs.String(), "auth.openai.com") || strings.Contains(logs.String(), "code_challenge") {
		t.Errorf("the authorization URL was logged:\n%s", logs.String())
	}

	// the experimental track (oai-step6): its sign-in exists now. Without a
	// sign-in its account is "none"; this manager was given no way to ask
	// whether the risk notice is confirmed, so it refuses to start a sign-in
	// (nothing is sent), and it has no registration to reset.
	cx := e.codexProvider("Codex")
	if cx.Auth == nil || cx.Auth.State != AuthStateNone || cx.Auth.Error != nil {
		t.Fatalf("codex auth: %+v", cx.Auth)
	}
	if cx.ExperimentalAcked == nil || !*cx.ExperimentalAcked || cx.AllowPaidOverage != nil || cx.Capabilities.DetectsPaidOverage || cx.ManageUsageURL != resources.ChatGPTUsageURL /* R115: ChatGPT's usage page for Codex too */ {
		t.Fatalf("codex view: %+v", cx)
	}
	for _, r := range []struct{ method, path, code string }{
		{"POST", "/auth/login", subauth.CodeErrExperimentalNotAcked},
		{"POST", "/auth/reset-registration", subauth.CodeErrNotSupported},
	} {
		info := e.callErrInfo(r.method, "/api/providers/"+cx.ID+r.path, nil, http.StatusConflict)
		if info.Code != r.code || info.Params["type"] != model.ProviderCodexCompat {
			t.Errorf("codex %s %s: %+v", r.method, r.path, info)
		}
	}
	e.call("GET", "/api/providers/"+cx.ID+"/auth/login", nil, http.StatusOK, &l)
	if l.State != LoginStateIdle || l.AuthURL != "" {
		t.Fatalf("codex login status: %+v", l)
	}
	e.call("DELETE", "/api/providers/"+cx.ID+"/auth", nil, http.StatusOK, &out)
	if out.HadCredential || out.Revoked || out.RevokeError != nil {
		t.Fatalf("codex logout without a credential: %+v", out)
	}
	// oai-step7: its account route has no usage to show yet (no snapshot
	// service in this env), and is no 409
	var cacc ProviderAccountView
	e.call("GET", "/api/providers/"+cx.ID+"/account", nil, http.StatusOK, &cacc)
	if cacc.Auth.State != AuthStateNone || cacc.PlanUsage == nil || cacc.PlanUsage.Available || cacc.PlanUsage.Error != nil {
		t.Fatalf("codex account: %+v %+v", cacc.Auth, cacc.PlanUsage)
	}
	// the notice no longer confirmed here: the routes refuse before the
	// manager is asked, the account says "confirm again", signing out works
	if err := e.st.SetKV(context.Background(), "experimental.codex_compat.ack", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.set.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if info := e.callErrInfo("POST", "/api/providers/"+cx.ID+"/auth/login", nil, http.StatusConflict); info.Code != "settings.experimental_not_acked" {
		t.Fatalf("codex login while not acked: %+v", info)
	}
	e.sc.Pool().NoteProviderWait(sched.ProviderAuth(cx.ID, errors.New("sign in required")))
	if info := e.callErrInfo("POST", "/api/providers/"+cx.ID+"/resume", nil, http.StatusConflict); info.Code != "settings.experimental_not_acked" {
		t.Fatalf("codex resume while not acked: %+v", info)
	}
	if w := e.provider(cx.ID).Wait; w == nil || w.WaitingFor != model.WaitProviderAuth {
		t.Fatalf("unconfirmed resume cleared wait: %+v", w)
	}
	if a := e.provider(cx.ID).Auth; a.State != AuthStateError || a.Error == nil || a.Error.Code != subauth.CodeErrExperimentalNotAcked {
		t.Fatalf("codex auth while not acked: %+v", a)
	}
	e.call("DELETE", "/api/providers/"+cx.ID+"/auth", nil, http.StatusOK, &out)
}

// The account route, the scheduler's wait in the views and "现在重试".
func TestProviderWaitAndResume(t *testing.T) {
	e := newSubEnv(t, newFakeSubs())
	v := e.chatgptProvider("ChatGPT")
	if !e.sc.Pool().NoteProviderWait(sched.PlanLimit(v.ID, time.Time{}, "", errors.New("limit"))) {
		t.Fatal("no wait registered")
	}
	var acc ProviderAccountView
	e.call("GET", "/api/providers/"+v.ID+"/account", nil, http.StatusOK, &acc)
	if acc.Wait == nil || acc.Wait.WaitingFor != model.WaitPlanLimit || acc.Wait.Reason != model.WaitPlanLimit ||
		acc.Wait.Until != "" || acc.Wait.Detail != "" || acc.Wait.Since == "" {
		t.Fatalf("wait: %+v", acc.Wait)
	}
	if pv := e.provider(v.ID); pv.Wait == nil || pv.Wait.WaitingFor != model.WaitPlanLimit {
		t.Fatalf("view wait: %+v", pv.Wait)
	}
	e.call("POST", "/api/providers/"+v.ID+"/resume", nil, http.StatusNoContent, nil)
	if pv := e.provider(v.ID); pv.Wait != nil {
		t.Fatalf("still waiting after resume: %+v", pv.Wait)
	}

	// A type that can detect paid overage may opt in and end that wait.
	if info := e.callErrInfo("PATCH", "/api/providers/"+v.ID, map[string]any{"allow_paid_overage": true}, http.StatusBadRequest); info.Code != "settings.provider_field_unsupported" || info.Params["field"] != "allow_paid_overage" {
		t.Fatalf("chatgpt_plan overage: %+v", info)
	}
	cx := e.codexProvider("Codex")
	until := time.Now().Add(3 * time.Hour).Truncate(time.Second)
	e.sc.Pool().NoteProviderWait(sched.PlanLimit(cx.ID, until, "", errors.New("limit")))
	if w := e.provider(cx.ID).Wait; w == nil || w.Until != until.UTC().Format(time.RFC3339) || w.WaitingFor != model.WaitPlanLimitUntil(until) {
		t.Fatalf("codex wait with a reset time: %+v", w)
	}
	if info := e.callErrInfo("PATCH", "/api/providers/"+cx.ID, map[string]any{"allow_paid_overage": true}, http.StatusBadRequest); info.Code != "settings.provider_field_unsupported" || info.Params["field"] != "allow_paid_overage" {
		t.Fatalf("codex overage: %+v", info)
	}
	if w := e.provider(cx.ID).Wait; w == nil || w.WaitingFor != model.WaitPlanLimitUntil(until) {
		t.Fatalf("rejected opt-in changed codex wait: %+v", w)
	}
	var cli ProviderView
	e.call("POST", "/api/providers", map[string]any{"name": "Claude", "type": model.ProviderClaudeCLI}, http.StatusCreated, &cli)
	e.sc.Pool().NoteProviderWait(sched.PlanLimit(cli.ID, time.Time{}, sched.DetailOverage, errors.New("overage")))
	if w := e.provider(cli.ID).Wait; w == nil || w.Detail != sched.DetailOverage || w.WaitingFor != model.WaitPlanLimitOverage {
		t.Fatalf("overage wait: %+v", w)
	}
	var pv ProviderView
	e.call("PATCH", "/api/providers/"+cli.ID, map[string]any{"allow_paid_overage": true}, http.StatusOK, &pv)
	if pv.AllowPaidOverage == nil || !*pv.AllowPaidOverage || pv.Wait != nil {
		t.Fatalf("overage allowed: %+v %+v", pv.AllowPaidOverage, pv.Wait)
	}
}

// Older builds allowed Codex to store this bit. An ordinary edit still works.
func TestCodexLegacyPaidOverage(t *testing.T) {
	e := newSubEnv(t, newFakeSubs())
	cx := e.codexProvider("Codex")
	ctx := t.Context()
	p, err := e.st.GetProvider(ctx, cx.ID)
	if err != nil {
		t.Fatal(err)
	}
	p.AllowOverage = true
	if err := e.st.UpdateProvider(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := e.set.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if v := e.provider(cx.ID); v.AllowPaidOverage != nil {
		t.Fatalf("exposed legacy value: %v", *v.AllowPaidOverage)
	}

	info := e.callErrInfo("POST", "/api/providers", map[string]any{"name": "Codex 2", "type": cx.Type, "allow_paid_overage": true}, http.StatusBadRequest)
	if info.Code != "settings.provider_field_unsupported" || info.Params["field"] != "allow_paid_overage" {
		t.Fatalf("codex opt-in: %+v", info)
	}
	for _, patch := range []map[string]any{{"rpm": 12}, {"allow_paid_overage": false}} {
		var view map[string]json.RawMessage
		e.call("PATCH", "/api/providers/"+cx.ID, patch, http.StatusOK, &view)
		if _, offered := view["allow_paid_overage"]; offered {
			t.Fatal("codex patch offered paid overage")
		}
		p, err := e.st.GetProvider(ctx, cx.ID)
		if err != nil || p.RPM != 12 || p.AllowOverage {
			t.Fatalf("stored rpm=%d, overage=%t, err=%v", p.RPM, p.AllowOverage, err)
		}
	}
}

// The risk confirmation: the version check, Settings.experimental, and
// switching the type off (sign-out first; refused while a role uses one).
func TestExperimentalAckRoutes(t *testing.T) {
	fake := newFakeSubs()
	e := newSubEnv(t, fake)
	if info := e.callErrInfo("POST", "/api/experimental/codex_compat/ack", map[string]any{"text_version": 99}, http.StatusBadRequest); info.Code != "settings.ack_version_invalid" || info.Params["version"] != float64(settings.ExperimentalTextVersion) {
		t.Fatalf("version: %+v", info)
	}
	if info := e.callErrInfo("POST", "/api/experimental/chatgpt_plan/ack", map[string]any{"text_version": 1}, http.StatusBadRequest); info.Code != "settings.experimental_type_invalid" {
		t.Fatalf("not experimental: %+v", info)
	}
	if info := e.callErrInfo("POST", "/api/experimental/nope/ack", map[string]any{"text_version": 1}, http.StatusBadRequest); info.Code != "settings.provider_type_invalid" {
		t.Fatalf("unknown type: %+v", info)
	}
	if info := e.callErrInfo("POST", "/api/providers", map[string]any{"name": "Codex", "type": model.ProviderCodexCompat}, http.StatusBadRequest); info.Code != "settings.experimental_not_acked" {
		t.Fatalf("create before the ack: %+v", info)
	}
	e.call("POST", "/api/experimental/codex-compat/ack", map[string]any{"text_version": settings.ExperimentalTextVersion}, http.StatusNoContent, nil)
	var s Settings
	e.call("GET", "/api/settings", nil, http.StatusOK, &s)
	if x := s.Experimental[model.ProviderCodexCompat]; !x.Acked || x.AckedVersion != settings.ExperimentalTextVersion || x.At == "" {
		t.Fatalf("acked: %+v", x)
	}
	var cx ProviderView
	e.call("POST", "/api/providers", map[string]any{"name": "Codex", "type": model.ProviderCodexCompat}, http.StatusCreated, &cx)
	e.call("PUT", "/api/settings/roles/summary", map[string]any{"provider_id": cx.ID, "model": "gpt-test-codex", "params": map[string]any{}}, http.StatusOK, nil)
	if info := e.callErrInfo("DELETE", "/api/experimental/codex_compat/ack", nil, http.StatusConflict); info.Code != "settings.provider_in_use" {
		t.Fatalf("in use: %+v", info)
	}
	if got := fake.loggedOut(); len(got) != 0 {
		t.Fatalf("signed out although nothing was deleted: %v", got)
	}
	// the role moves back to the API-key provider
	other := e.apiKeyProvider()
	e.call("PUT", "/api/settings/roles/summary", map[string]any{"provider_id": other.ID, "model": "deepseek-chat", "params": map[string]any{}}, http.StatusOK, nil)
	var rev ExperimentalRevokeResult
	e.call("DELETE", "/api/experimental/codex_compat/ack", nil, http.StatusOK, &rev)
	if got := fake.loggedOut(); !slices.Equal(got, []string{cx.ID}) {
		t.Fatalf("signed out: %v", got)
	}
	// R110: each provider's sign-out (nothing was stored for it)
	if len(rev.SignOuts) != 1 || rev.SignOuts[0].Provider != "Codex" || rev.SignOuts[0].HadCredential || rev.SignOuts[0].RevokeError != nil {
		t.Fatalf("sign_outs: %+v", rev)
	}
	// with no provider of the type: {}
	e.call("POST", "/api/experimental/codex_compat/ack", map[string]any{"text_version": settings.ExperimentalTextVersion}, http.StatusNoContent, nil)
	if _, b := e.do("DELETE", "/api/experimental/codex_compat/ack", nil); strings.TrimSpace(string(b)) != "{}" {
		t.Fatalf("no provider: %s", b)
	}
	if _, ok := e.set.Provider(cx.ID); ok {
		t.Fatal("the provider is still there")
	}
	e.call("GET", "/api/settings", nil, http.StatusOK, &s)
	if x := s.Experimental[model.ProviderCodexCompat]; x.Acked || x.AckedVersion != 0 {
		t.Fatalf("after revoke: %+v", x)
	}
}

// Deleting a provider that signs in signs it out first; one a role uses is
// refused before anything is signed out.
func TestDeleteProviderSignsOutFirst(t *testing.T) {
	fake := newFakeSubs()
	fake.logoutErr = &subauth.Error{Kind: subauth.KindTemporary, Code: "network"}
	e := newSubEnv(t, fake)
	v := e.chatgptProvider("ChatGPT")
	e.call("PUT", "/api/settings/roles/summary", map[string]any{"provider_id": v.ID, "model": "gpt-test", "params": map[string]any{}}, http.StatusOK, nil)
	if info := e.callErrInfo("DELETE", "/api/providers/"+v.ID, nil, http.StatusConflict); info.Code != "settings.provider_in_use" {
		t.Fatalf("in use: %+v", info)
	}
	if got := fake.loggedOut(); len(got) != 0 {
		t.Fatalf("signed out a provider still in use: %v", got)
	}
	other := e.apiKeyProvider()
	e.call("PUT", "/api/settings/roles/summary", map[string]any{"provider_id": other.ID, "model": "deepseek-chat", "params": map[string]any{}}, http.StatusOK, nil)
	var del ProviderDeleteResult
	e.call("DELETE", "/api/providers/"+v.ID, nil, http.StatusOK, &del) // a failed revocation does not stop it
	if got := fake.loggedOut(); !slices.Equal(got, []string{v.ID}) {
		t.Fatalf("signed out: %v", got)
	}
	// R110: nothing was stored, so nothing was left at OpenAI
	if del.SignOut == nil || del.SignOut.HadCredential || del.SignOut.Revoked || del.SignOut.RevokeError != nil {
		t.Fatalf("sign_out without a credential: %+v", del.SignOut)
	}
	// a stored credential that cannot be read in this run: cleared with the
	// provider, the refusal reported
	oc := e.st.(db.OAuthCredentialStore)
	stored := func(id string) {
		t.Helper()
		if err := oc.PutOAuthCredential(context.Background(), db.OAuthCredential{ProviderID: id, Track: db.OAuthTrackSIWC, Secret: []byte(`{"v":1,"refresh_token":"tok_test_r110"}`)}); err != nil {
			t.Fatal(err)
		}
	}
	v2 := e.chatgptProvider("ChatGPT 2")
	stored(v2.ID)
	fake.logoutErr = &subauth.Error{Kind: subauth.KindStorage, Code: subauth.CodeDataKeyUnavailable, ProviderID: v2.ID}
	del = ProviderDeleteResult{}
	e.call("DELETE", "/api/providers/"+v2.ID, nil, http.StatusOK, &del)
	if s := del.SignOut; s == nil || !s.HadCredential || s.Revoked || s.RevokeError == nil || s.RevokeError.Code != subauth.CodeErrDataKeyUnavailable {
		t.Fatalf("data key unavailable: %+v", s)
	}
	if has, err := oc.HasOAuthCredential(context.Background(), v2.ID); err != nil || has {
		t.Fatalf("the credential stayed: %v %v", has, err)
	}
	// signed out, but OpenAI did not confirm the revocation
	v3 := e.chatgptProvider("ChatGPT 3")
	stored(v3.ID)
	fake.logoutErr = nil
	fake.logoutRes = subauth.LogoutResult{HadCredential: true, RevokeErr: &subauth.Error{Kind: subauth.KindTemporary, Code: "network", ProviderID: v3.ID}}
	del = ProviderDeleteResult{}
	e.call("DELETE", "/api/providers/"+v3.ID, nil, http.StatusOK, &del)
	if s := del.SignOut; s == nil || !s.HadCredential || s.Revoked || s.RevokeError == nil || s.RevokeError.Code != subauth.CodeErrTemporary {
		t.Fatalf("not confirmed: %+v", s)
	}
	// revoked
	v4 := e.chatgptProvider("ChatGPT 4")
	fake.logoutRes = subauth.LogoutResult{HadCredential: true, Revoked: true}
	del = ProviderDeleteResult{}
	e.call("DELETE", "/api/providers/"+v4.ID, nil, http.StatusOK, &del)
	if s := del.SignOut; s == nil || !s.HadCredential || !s.Revoked || s.RevokeError != nil {
		t.Fatalf("revoked: %+v", s)
	}
	// an API-key provider's answer is unchanged: no sign_out
	var ak ProviderView
	e.call("POST", "/api/providers", map[string]any{"name": "Plain", "type": model.ProviderOpenAI,
		"base_url": "https://api.example.invalid/v1", "api_key": "sk-test-plain-00000"}, http.StatusCreated, &ak)
	if _, b := e.do("DELETE", "/api/providers/"+ak.ID, nil); strings.Contains(string(b), "sign_out") {
		t.Fatalf("API-key delete: %s", b)
	}
}

// "探测模型" of a server-catalog type stores the service's list; the roles
// of a per_model provider get the model's effort levels.
func TestProbeCatalogAndRoleEffort(t *testing.T) {
	catalog := []model.CatalogModel{
		{ID: "gpt-test-b", DisplayName: "GPT Test B", EffortLevels: []string{"low", "medium", "high", "ultra"}, DefaultEffort: "medium", ContextWindow: 272000},
		{ID: "gpt-test-a", DisplayName: "GPT Test A"},
	}
	var fail bool
	e := newSubEnv(t, newFakeSubs(), func(s *Server) {
		s.probeCatalog = func(context.Context, model.Provider) ([]model.CatalogModel, error) {
			if fail {
				return nil, &model.CodedError{Info: model.ErrorInfo{Code: llm.CodeProbeNetwork, Params: map[string]any{"provider": "Codex"}}, Err: errors.New("down")}
			}
			return catalog, nil
		}
		s.probe = func(context.Context, model.Provider) ([]string, error) {
			return nil, errors.New("the probe of the other types")
		}
	})
	cx := e.codexProvider("Codex")
	var pm ProviderModels
	e.call("POST", "/api/providers/"+cx.ID+"/models", nil, http.StatusOK, &pm)
	if !slices.Equal(pm.Models, []string{"gpt-test-a", "gpt-test-b"}) || pm.Error != "" {
		t.Fatalf("probe: %+v", pm)
	}
	pv := e.provider(cx.ID)
	if len(pv.Catalog) != 2 || pv.Catalog[0].ID != "gpt-test-b" || pv.Catalog[0].ContextWindow != 272000 {
		t.Fatalf("catalog: %+v", pv.Catalog)
	}
	e.call("PUT", "/api/settings/roles/translate", map[string]any{"provider_id": cx.ID, "model": "gpt-test-b", "params": map[string]any{"effort": "high"}}, http.StatusOK, nil)
	var s Settings
	e.call("GET", "/api/settings", nil, http.StatusOK, &s)
	for _, r := range s.Roles {
		if r.Role != model.RoleTranslate {
			continue
		}
		if r.Effort != "high" || !slices.Equal(r.EffortLevels, []string{"low", "medium", "high"}) {
			t.Fatalf("role: effort %q levels %v", r.Effort, r.EffortLevels)
		}
	}
	// a failed probe keeps the catalog with the models
	fail = true
	e.call("POST", "/api/providers/"+cx.ID+"/models", nil, http.StatusOK, &pm)
	if pm.Error == "" || len(pm.Models) != 2 {
		t.Fatalf("failed probe: %+v", pm)
	}
	if pv := e.provider(cx.ID); len(pv.Catalog) != 2 {
		t.Fatalf("catalog lost: %+v", pv.Catalog)
	}
}

// "今日用量" of a subscription provider: the API-equivalent cost, partial
// when some requests had none, the requests without usage, the plan usage;
// no cost and no unpriced count (outside the daily budget).
func TestDashboardUsageOfSubscriptionProvider(t *testing.T) {
	e := newSubEnv(t, newFakeSubs())
	v := e.chatgptProvider("ChatGPT")
	su, ok := e.st.(db.SubscriptionUsageStore)
	if !ok {
		t.Fatal("the store keeps no subscription usage")
	}
	day := time.Now().Format("2006-01-02")
	cost := 0.25
	for _, u := range []model.UsageDaily{
		{ProviderID: v.ID, Day: day, Requests: 1, PromptTokens: 1000, CacheHitTokens: 200, CompletionTokens: 300, EquivCost: &cost, EquivCurrency: "USD"},
		{ProviderID: v.ID, Day: day, Requests: 1, PromptTokens: 1000, CompletionTokens: 100, EquivCost: &cost, EquivCurrency: "USD"},
		{ProviderID: v.ID, Day: day, Requests: 1, UsageMissingRequests: 1},
		{ProviderID: v.ID, Day: day, Requests: 1, PromptTokens: 10, CompletionTokens: 1, EquivUnpricedRequests: 1},
	} {
		if _, err := su.AddSubscriptionUsage(context.Background(), u); err != nil {
			t.Fatal(err)
		}
	}
	var d Dashboard
	e.call("GET", "/api/dashboard", nil, http.StatusOK, &d)
	var row *ProviderUsage
	for i := range d.UsageToday {
		if d.UsageToday[i].ProviderID == v.ID {
			row = &d.UsageToday[i]
		}
	}
	if row == nil {
		t.Fatalf("no row: %+v", d.UsageToday)
	}
	if row.Requests != 4 || row.PromptTokens != 2010 || row.Cost != nil || row.Currency != nil || row.CostUnpricedRequests != 0 {
		t.Fatalf("row: %+v", row)
	}
	if row.EquivCostToday == nil || *row.EquivCostToday != 0.5 || row.EquivCurrency != "USD" || row.EquivPartial == nil || !*row.EquivPartial ||
		row.UsageMissingRequests == nil || *row.UsageMissingRequests != 1 {
		t.Fatalf("equivalent: %+v", row)
	}
	if row.PlanUsage == nil || row.PlanUsage.Available || row.PlanUsage.ManageURL != resources.ChatGPTUsageURL {
		t.Fatalf("plan usage: %+v", row.PlanUsage)
	}
	// a provider without requests today: the fields are there, zero
	v2 := e.chatgptProvider("ChatGPT 2")
	e.call("GET", "/api/dashboard", nil, http.StatusOK, &d)
	for _, r := range d.UsageToday {
		if r.ProviderID == v2.ID && (r.EquivCostToday != nil || r.EquivPartial == nil || *r.EquivPartial || r.UsageMissingRequests == nil || r.PlanUsage == nil) {
			t.Fatalf("idle row: %+v", r)
		}
	}
	if _, err := e.set.DeleteProvider(context.Background(), v.ID); err != nil {
		t.Fatal(err)
	}
	var archived Dashboard
	e.call("GET", "/api/dashboard", nil, http.StatusOK, &archived)
	found := false
	for _, u := range archived.UsageToday {
		if u.ProviderID != v.ID {
			continue
		}
		found = true
		if u.Requests != 4 || u.PromptTokens != 2010 || u.CacheHit != 200 || u.Completion != 401 || u.Cost != nil || len(u.CostByCurrency) != 0 || u.CostUnpricedRequests != 0 || u.PlanUsage != nil ||
			u.EquivCostToday == nil || *u.EquivCostToday != 0.5 || u.EquivCurrency != "USD" || u.EquivPartial == nil || !*u.EquivPartial || u.UsageMissingRequests == nil || *u.UsageMissingRequests != 1 {
			t.Fatalf("deleted subscription row: %+v", u)
		}
	}
	if !found {
		t.Fatal("deleted subscription usage missing")
	}

}

// The diagnostics: an auth row instead of the key row, no connectivity
// request on the user's plan, never the account's e-mail.
func TestDiagnosticsOfSubscriptionProvider(t *testing.T) {
	fake := newFakeSubs()
	var tested []string
	var mu sync.Mutex
	e := newSubEnv(t, fake, func(s *Server) {
		s.testConn = func(_ context.Context, p model.Provider, _ string, _ llm.ProbeBudget) llm.TestResult {
			mu.Lock()
			tested = append(tested, p.Name)
			mu.Unlock()
			return llm.TestResult{OK: true, Latency: time.Millisecond}
		}
	})
	e.srv.diag.waitStartup()
	v := e.chatgptProvider("ChatGPT")
	none := e.chatgptProvider("ChatGPT none")
	gone := e.chatgptProvider("ChatGPT unreadable")
	noPlan := e.chatgptProvider("ChatGPT no plan")
	expired := e.chatgptProvider("ChatGPT expired")
	undecryptable := e.chatgptProvider("ChatGPT undecryptable")
	fake.setAccount(subauth.Account{ProviderID: v.ID, State: subauth.AuthSignedIn, Label: testLabel, PlanUsage: true,
		Warning: &subauth.Error{Kind: subauth.KindProtocol, Code: "no_expires_in", ProviderID: v.ID}})
	// R110: signed in without the plan usage scope; an ended sign-in and one
	// this computer cannot decrypt are told apart
	fake.setAccount(subauth.Account{ProviderID: noPlan.ID, State: subauth.AuthSignedIn, Label: testLabel, PlanUsage: false})
	fake.setAccount(subauth.Account{ProviderID: expired.ID, State: subauth.AuthExpired,
		Err: &subauth.Error{Kind: subauth.KindReauth, Code: "invalid_grant", ProviderID: expired.ID}})
	fake.setAccount(subauth.Account{ProviderID: undecryptable.ID, State: subauth.AuthExpired,
		Err: &subauth.Error{Kind: subauth.KindReauth, Code: subauth.CodeUndecryptable, ProviderID: undecryptable.ID}})
	fake.setAccount(subauth.Account{ProviderID: gone.ID, State: subauth.AuthError,
		Err: &subauth.Error{Kind: subauth.KindStorage, Code: subauth.CodeDataKeyUnavailable, ProviderID: gone.ID}})
	e.call("POST", "/api/experimental/codex_compat/ack", map[string]any{"text_version": settings.ExperimentalTextVersion}, http.StatusNoContent, nil)
	var cx ProviderView
	e.call("POST", "/api/providers", map[string]any{"name": "Codex", "type": model.ProviderCodexCompat}, http.StatusCreated, &cx)
	var sys System
	e.call("POST", "/api/system/recheck", nil, http.StatusOK, &sys)
	for _, tc := range []struct {
		name, status, detail, hint string
	}{
		{v.Name, statusWarn, codeAuthSignedIn, codeHintAuthWarning},
		{none.Name, statusError, codeAuthNotSignedIn, codeHintAuthSettings},
		{gone.Name, statusWarn, codeAuthUnreadable, codeHintAuthRestart},
		{noPlan.Name, statusWarn, codeAuthNoPlan, codeHintAuthNoPlan},
		{expired.Name, statusError, codeAuthExpired, codeHintAuthSettings},
		{undecryptable.Name, statusError, codeAuthUndecryptable, codeHintAuthSettings},
		{cx.Name, statusWarn, codeAuthUnknown, ""},
	} {
		c, i := rowNamed(sys.Checks, checkAuthPrefix+tc.name)
		if i < 0 {
			t.Fatalf("no auth row for %s: %+v", tc.name, sys.Checks)
		}
		if tc.name == cx.Name { // the fake serves codex too: none
			continue
		}
		if c.Status != tc.status {
			t.Errorf("%s: status %s, want %s", tc.name, c.Status, tc.status)
		}
		wantCheck(t, c, tc.detail, tc.hint)
		if _, j := rowNamed(sys.Checks, "api_key:"+tc.name); j >= 0 {
			t.Errorf("%s has a key row", tc.name)
		}
		if _, j := rowNamed(sys.Checks, "api:"+tc.name); j >= 0 {
			t.Errorf("%s has a connectivity row", tc.name)
		}
	}
	b, _ := json.Marshal(sys)
	if strings.Contains(string(b), testLabel) {
		t.Errorf("the diagnostics show the account's e-mail")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, n := range tested {
		if strings.HasPrefix(n, "ChatGPT") || n == "Codex" {
			t.Errorf("a connectivity request was sent to %s", n)
		}
	}
	if len(tested) == 0 {
		t.Error("the API-key provider's row did not run")
	}
}

// The experimental type before its notice is confirmed (an imported
// database): the auth row says so.
func TestDiagnosticsUnackedExperimental(t *testing.T) {
	e := newSubEnv(t, newFakeSubs())
	e.srv.diag.waitStartup()
	cx := e.codexProvider("Codex")
	// withdraw the confirmation behind the API's back (as an imported
	// database without it)
	if err := e.st.SetKV(context.Background(), "experimental.codex_compat.ack", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.set.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	var sys System
	e.call("POST", "/api/system/recheck", nil, http.StatusOK, &sys)
	c, i := rowNamed(sys.Checks, checkAuthPrefix+cx.Name)
	if i < 0 || c.Status != statusWarn {
		t.Fatalf("row: %+v", c)
	}
	wantCheck(t, c, codeAuthNotAcked, "")
	if pv := e.provider(cx.ID); pv.ExperimentalAcked == nil || *pv.ExperimentalAcked {
		t.Fatalf("view: %+v", pv.ExperimentalAcked)
	}
}

// The diagnostics zip: neither the account's e-mail nor the authorization
// URL; the redaction rules for JWTs, registered client ids and e-mail
// fields.
func TestDiagnosticsZipSubscriptionPrivacy(t *testing.T) {
	fake := newFakeSubs()
	e := newSubEnv(t, fake)
	e.srv.diag.waitStartup()
	v := e.chatgptProvider("ChatGPT")
	fake.setAccount(subauth.Account{ProviderID: v.ID, State: subauth.AuthSignedIn, Label: testLabel, PlanUsage: true})
	e.call("POST", "/api/providers/"+v.ID+"/auth/login", nil, http.StatusAccepted, nil)
	res, body := e.do("POST", "/api/app/diagnostics", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("diagnostics: %d %s", res.StatusCode, body)
	}
	for name, content := range unzipAll(t, body) {
		for _, bad := range []string{testLabel, "auth.example.invalid", "tok_test_state", "oaiapp_test_0001"} {
			if strings.Contains(content, bad) {
				t.Errorf("%s contains %q", name, bad)
			}
		}
	}
	r := e.srv.redactor(context.Background())
	for in, want := range map[string]string{
		`id_token=eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ0ZXN0In0.c2lnbmF0dXJlX3Rlc3Q end`: `id_token=<redacted> end`,
		`token eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ0ZXN0In0.c2lnbmF0dXJlX3Rlc3Q`:        `token <redacted>`,
		`client oaiapp_AbC123_test-9 registered`:                                    `client oaiapp_<redacted> registered`,
		`{"email": "someone@example.invalid", "n": 1}`:                              `{"email": "<redacted>", "n": 1}`,
		`account_label=someone@example.invalid next`:                                `account_label=<redacted> next`,
		`signed in as ` + testLabel:                                                 `signed in as <redacted>`,
		`contact judy@mail.example`:                                                 `contact judy@mail.example`,
	} {
		if got := string(r.applyAs([]byte(in), false)); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
	// R110: a label without "@" (a name) is replaced as a whole word only
	fake.setAccount(subauth.Account{ProviderID: v.ID, State: subauth.AuthSignedIn, Label: "Sam", PlanUsage: true})
	r = e.srv.redactor(context.Background())
	for in, want := range map[string]string{
		`signed in as Sam.`:                  `signed in as <redacted>.`,
		`{"label": "sam"}`:                   `{"label": "<redacted>"}`,
		`the same sample; Samba and Samsung`: `the same sample; Samba and Samsung`,
	} {
		if got := string(r.applyAs([]byte(in), false)); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

// R110: a row put before the provider rows stays before them when the
// first provider signs in (its row is auth:…, not api_key:…).
func TestInsertBeforeAuthRow(t *testing.T) {
	rows := []SystemCheck{{Name: "data_dir"}, {Name: "ffmpeg"}, {Name: checkAuthPrefix + "ChatGPT"}, {Name: "api_key:DeepSeek"},
		{Name: "api:DeepSeek"}, {Name: "disk"}}
	got := insertBeforeProviders(rows, SystemCheck{Name: "browser_ext"})
	var names []string
	for _, r := range got {
		names = append(names, r.Name)
	}
	want := []string{"data_dir", "ffmpeg", "browser_ext", checkAuthPrefix + "ChatGPT", "api_key:DeepSeek", "api:DeepSeek", "disk"}
	if !slices.Equal(names, want) {
		t.Fatalf("%v, want %v", names, want)
	}
}

// The browser's page after the sign-in: the request's language, else the
// saved interface language, else English, else the built-in English; a
// language counts only with all four texts; nothing but a language tag
// is opened.
func TestCallbackPageLanguage(t *testing.T) {
	e := newSubEnv(t, newFakeSubs())
	cat := func(prefix string) string {
		m := map[string]string{}
		for _, k := range callbackKeys {
			m[k] = prefix + " " + k[strings.LastIndex(k, ".")+1:]
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	e.srv.staticFS = fstest.MapFS{
		"i18n/zh-CN.json": {Data: []byte(cat("ZH"))},
		"i18n/en.json":    {Data: []byte(cat("EN"))},
		"i18n/ru.json":    {Data: []byte(`{"provider.openai.callback.success_title": "RU"}`)},
	}
	ctx := context.Background()
	if p := e.srv.callbackPage(ctx, "zh-CN"); p.Lang != "zh-CN" || p.SuccessTitle != "ZH success_title" || p.FailureBody != "ZH failure_body" {
		t.Errorf("zh-CN: %+v", p)
	}
	if p := e.srv.callbackPage(ctx, "ru"); p.Lang != "en" || p.SuccessTitle != "EN success_title" {
		t.Errorf("incomplete ru: %+v", p)
	}
	for _, bad := range []string{"../en", "en/../zh-CN", "en.json", "-en", ""} {
		if p := e.srv.callbackPage(ctx, bad); p.Lang != "en" {
			t.Errorf("%q: %+v", bad, p)
		}
	}
	if err := e.set.SetUISettings(ctx, "zh-CN", ""); err != nil {
		t.Fatal(err)
	}
	if p := e.srv.callbackPage(ctx, ""); p.Lang != "zh-CN" {
		t.Errorf("saved language: %+v", p)
	}
	e.srv.staticFS = fstest.MapFS{}
	if p := e.srv.callbackPage(ctx, "zh-CN"); p != callbackFallback {
		t.Errorf("no files: %+v", p)
	}
}

// A snapshot of a provider that sends no temperature has none in its label.
func TestSnapshotLabelFollowsTemperatureCapability(t *testing.T) {
	e := newSubEnv(t, newFakeSubs())
	v := e.chatgptProvider("ChatGPT")
	temp := 0.3
	snap := model.LLMSnapshot{ProviderID: v.ID, ProviderName: v.Name, Model: "gpt-test", Params: model.RoleParams{Temperature: &temp}}
	if l := e.srv.snapshotLabel(v.Name, snap); l != "ChatGPT / gpt-test" {
		t.Errorf("subscription label: %q", l)
	}
	other := e.apiKeyProvider()
	snap.ProviderID = other.ID
	if l := e.srv.snapshotLabel(other.Name, snap); !strings.Contains(l, "温度 0.3") {
		t.Errorf("API-key label: %q", l)
	}
	if !e.srv.outsideBudget(`{"provider_id":"` + v.ID + `","model":"m"}`) {
		t.Error("a subscription provider counts toward the budget")
	}
	if e.srv.outsideBudget(`{"provider_id":"` + other.ID + `","model":"m"}`) {
		t.Error("an API-key provider is outside the budget")
	}
}

// The credentials row does not count the sign-in's client registration.
func TestUnreadableCountSkipsClientID(t *testing.T) {
	if n := countedUnreadableKV([]string{"colab.credential", subauth.KVSIWCClientID}); n != 1 {
		t.Fatalf("counted %d", n)
	}
}

// Logging a view never shows the authorization URL or the account label.
func TestSubscriptionViewsLogSafely(t *testing.T) {
	l := ProviderLoginView{State: LoginStateWaiting, AuthURL: testAuthURL}
	a := ProviderAuthView{State: AuthStateSignedIn, AccountLabel: testLabel}
	pv := ProviderView{Name: "x", Login: &l, Auth: &a}
	buf := &syncBuf{}
	slog.New(slog.NewTextHandler(buf, nil)).Info("views", "login", l, "auth", a)
	for _, s := range []string{buf.String(), l.String(), a.String(), fmtV(l), fmtV(a), fmtV(pv.Login), fmtV(*pv.Auth)} {
		if strings.Contains(s, "auth.example.invalid") || strings.Contains(s, testLabel) {
			t.Errorf("leak: %s", s)
		}
	}
}

func fmtV(v any) string { return fmt.Sprintf("%v %+v %#v", v, v, v) }

// claude_cli (the Claude Code CLI session's type) fits the views by its
// capabilities: an account placeholder until that session registers its
// AuthBackend (cli_login), no login routes, the account route, Claude's
// usage page (ccli-step4); a registered backend replaces the placeholder.
func TestClaudeCLIProviderView(t *testing.T) {
	e := newSubEnv(t, newFakeSubs())
	var v ProviderView
	e.call("POST", "/api/providers", map[string]any{"name": "Claude CLI", "type": model.ProviderClaudeCLI}, http.StatusCreated, &v)
	if v.Family != model.FamilyAnthropic || v.Capabilities == nil || v.Capabilities.Auth != model.AuthCLILogin || v.Capabilities.ModelCatalog != model.CatalogStatic {
		t.Fatalf("view: %+v %+v", v, v.Capabilities)
	}
	if v.Auth == nil || v.Auth.State != AuthStateError || v.Auth.Error == nil || v.Auth.Error.Code != llm.CodeWireUnavailable ||
		v.Auth.Error.Params["provider"] != "Claude CLI" {
		t.Fatalf("placeholder: %+v", v.Auth)
	}
	if v.Login != nil || v.ManageUsageURL != resources.ClaudeUsageURL || v.ExperimentalAcked != nil || v.Catalog != nil {
		t.Fatalf("view: %+v", v)
	}
	// the CLI reports the plan's windows and whether paid overage is in
	// use, so the provider has the switch, off by default
	if v.Capabilities.AccountUsage != model.UsagePlanWindows || !v.Capabilities.DetectsPaidOverage || v.AllowPaidOverage == nil || *v.AllowPaidOverage {
		t.Fatalf("paid overage: %+v %+v", v.Capabilities, v.AllowPaidOverage)
	}
	if info := e.callErrInfo("POST", "/api/providers/"+v.ID+"/auth/login", nil, http.StatusConflict); info.Code != codeCapabilityUnavailable {
		t.Fatalf("login: %+v", info)
	}
	var acc ProviderAccountView
	e.call("GET", "/api/providers/"+v.ID+"/account", nil, http.StatusOK, &acc)
	if acc.Auth.State != AuthStateError || acc.PlanUsage == nil || acc.PlanUsage.Available || acc.Login != nil {
		t.Fatalf("account: %+v", acc)
	}
	// the role's effort levels come from the built-in list (no catalog)
	e.call("PUT", "/api/settings/roles/chapters", map[string]any{"provider_id": v.ID, "model": "claude-test", "params": map[string]any{"effort": "high"}}, http.StatusOK, nil)
	var s Settings
	e.call("GET", "/api/settings", nil, http.StatusOK, &s)
	for _, r := range s.Roles {
		if r.Role == model.RoleChapters && (r.Effort != "high" || len(r.EffortLevels) == 0) {
			t.Fatalf("role: %+v", r)
		}
	}
	// the other session's backend
	e.srv.SetAuthBackend(model.AuthCLILogin, cliBackend{})
	if a := e.provider(v.ID).Auth; a.State != AuthStateNotInstalled || a.CLIPath != "" || a.Error != nil {
		t.Fatalf("backend: %+v", a)
	}
}

type cliBackend struct{}

func (cliBackend) AuthView(context.Context, model.Provider) ProviderAuthView {
	return ProviderAuthView{State: AuthStateNotInstalled}
}
