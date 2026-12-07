// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/api"
	"lectureflow/internal/model"
)

// These tests dispatch to the mock mux in memory. No listener, HTTP client,
// login backend, credit consumer, CLI, or browser participates. Never print a
// response or binding, even when an assertion fails.
func bindingHandler(t *testing.T) *handler {
	t.Helper()
	root := filepath.Join("..", "..", "..")
	h := newHandler(filepath.Join(root, "web"), filepath.Join(root, "testdata", "api"), time.Second).(*handler)
	if h.m.loadErr != nil {
		t.Fatal("could not load the mock fixture")
	}
	return h
}

func bindingCall(t *testing.T, h *handler, method, path, body string, want int) []byte {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != want {
		t.Errorf("%s %s: status %d, want %d", method, path, w.Code, want)
	}
	return w.Body.Bytes()
}

func bindingBody(value string) string {
	b, _ := json.Marshal(map[string]string{"login_binding": value})
	return string(b)
}

// Count the actual wire keys as well as decoding: a future shared Go field
// and the mock projection must never produce two keys, not even equal ones.
func readBinding(t *testing.T, auth json.RawMessage, want bool) string {
	t.Helper()
	var v struct {
		Value string `json:"login_binding"`
	}
	count := bytes.Count(auth, []byte(`"login_binding"`))
	if len(auth) == 0 {
		if want {
			t.Fatal("missing signed-in auth view")
		}
		return ""
	}
	if json.Unmarshal(auth, &v) != nil || want && (count != 1 || v.Value == "") || !want && count != 0 {
		t.Fatalf("login_binding wire field count=%d; wanted a single nonempty field=%t", count, want)
	}
	return v.Value
}

func currentBinding(t *testing.T, h *handler, id, sc string, signed bool) string {
	t.Helper()
	body := bindingCall(t, h, "GET", "/api/providers/"+id+"/account?mock="+sc, "", 200)
	var account struct {
		Auth json.RawMessage `json:"auth"`
	}
	if json.Unmarshal(body, &account) != nil {
		t.Fatal("account is not JSON")
	}
	return readBinding(t, account.Auth, signed)
}

func checkBindingError(t *testing.T, body []byte, code string) {
	t.Helper()
	var e api.ErrorBody
	if json.Unmarshal(body, &e) != nil || e.Error.Code != code || len(e.Error.Params) != 0 {
		t.Errorf("expected error %s without parameters", code)
	}
}

func TestMockResponseDiagnostics(t *testing.T) {
	const sentinel = "example-only-body-sentinel"
	const auth = `{"state":"signed_in","login_binding":"` + sentinel + `"}`
	const provider = `{"id":"p","auth":` + auth + `}`
	var p api.ProviderView
	var ps []api.ProviderView
	var a api.ProviderAccountView
	var s api.Settings
	for _, tc := range []struct {
		body string
		out  any
	}{
		{provider, &p}, {`[` + provider + `]`, &ps},
		{`{"auth":` + auth + `}`, &a}, {`{"providers":[` + provider + `]}`, &s},
	} {
		if err := checkMockResponse(200, 200, []byte(tc.body), tc.out); err != nil {
			t.Fatalf("valid projected response: %v", err)
		}
	}
	if p.Auth == nil || p.Auth.State != api.AuthStateSignedIn || len(ps) != 1 || ps[0].ID != "p" || a.Auth.State != api.AuthStateSignedIn || len(s.Providers) != 1 || s.Providers[0].ID != "p" {
		t.Fatal("validated response did not reach the API test view")
	}
	for _, tc := range []struct {
		name, body, diagnostic string
		status                 int
		out                    any
	}{
		{"status", provider, "status 412, want 200", 412, &p},
		{"unknown top-level key", `{"auth":` + auth + `,"` + sentinel + `":true}`, "unknown field", 200, &a},
		{"unknown nested key", `{"providers":[{"auth":{"` + sentinel + `":true}}]}`, "unknown field", 200, &s},
		{"wrong binding type", `[{"auth":{"login_binding":["` + sentinel + `"]}}]`, "wrong field type", 200, &ps},
		{"malformed JSON", `{"auth":` + auth + `,]`, "invalid JSON", 200, &a},
		{"trailing data", provider + provider, "trailing data", 200, &p},
		{"ordinary strict response", `{"` + sentinel + `":true}`, "unknown field", 200, &api.ProviderLogoutResult{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkMockResponse(tc.status, 200, []byte(tc.body), tc.out)
			if err == nil || !strings.Contains(err.Error(), tc.diagnostic) || strings.Contains(err.Error(), sentinel) || strings.Contains(err.Error(), tc.body) {
				t.Fatal("expected a diagnostic with the error category and without the input")
			}
		})
	}
}

func TestMockLoginBindingViews(t *testing.T) {
	h := bindingHandler(t)
	type row struct {
		ID, Type string
		Auth     json.RawMessage `json:"auth"`
	}
	var providers []row
	var settings struct {
		Providers []row `json:"providers"`
	}
	providerJSON := bindingCall(t, h, "GET", "/api/providers?mock=oai", "", 200)
	settingsJSON := bindingCall(t, h, "GET", "/api/settings?mock=oai", "", 200)
	if json.Unmarshal(providerJSON, &providers) != nil || json.Unmarshal(settingsJSON, &settings) != nil || len(providers) == 0 || len(providers) != len(settings.Providers) {
		t.Fatal("incomplete provider lists")
	}
	bindings := map[string]string{}
	n := 0
	for _, p := range providers {
		var a api.ProviderAuthView
		if len(p.Auth) != 0 && json.Unmarshal(p.Auth, &a) != nil {
			t.Fatal("invalid provider auth")
		}
		kind := model.CapsFor(p.Type).Auth
		want := a.State == api.AuthStateSignedIn && (kind == model.AuthOAuthSIWC || kind == model.AuthOAuthCodex)
		bindings[p.ID] = readBinding(t, p.Auth, want)
		if want {
			n++
		}
	}
	for _, raw := range [][]byte{providerJSON, settingsJSON} {
		if bytes.Count(raw, []byte(`"login_binding"`)) != n {
			t.Fatal("login_binding duplicated or present outside its auth object")
		}
	}
	for _, p := range settings.Providers {
		if got := readBinding(t, p.Auth, bindings[p.ID] != ""); got != bindings[p.ID] {
			t.Fatal("settings and providers reference different logins")
		}
	}
	for _, id := range []string{"chatgpt-signed-in", oaiCodex} {
		if got := currentBinding(t, h, id, "oai", true); got != bindings[id] {
			t.Fatal("account and provider reference different logins")
		}
	}
	if bindings["chatgpt-signed-in"] == bindings[oaiCodex] {
		t.Fatal("two providers shared one login reference")
	}
	for _, path := range []string{"/api/system", "/api/resources", "/api/dashboard", "/api/providers/codex/reset-credits", "/api/providers/chatgpt-signed-in/auth/login"} {
		raw := bindingCall(t, h, "GET", path+"?mock=oai", "", 200)
		if bytes.Contains(raw, []byte(`"login_binding"`)) || bytes.Contains(raw, []byte(bindings[oaiCodex])) || bytes.Contains(raw, []byte(bindings["chatgpt-signed-in"])) {
			t.Fatalf("login reference present outside auth in %s", path)
		}
	}
	var account, patched struct {
		Auth json.RawMessage `json:"auth"`
	}
	if json.Unmarshal(bindingCall(t, h, "POST", "/api/providers/codex/account/refresh?mock=oai", "", 200), &account) != nil ||
		json.Unmarshal(bindingCall(t, h, "PATCH", "/api/providers/codex?mock=oai", "{}", 200), &patched) != nil ||
		readBinding(t, account.Auth, true) != bindings[oaiCodex] || readBinding(t, patched.Auth, true) != bindings[oaiCodex] {
		t.Fatal("refreshed views reference a different login")
	}
}

func TestMockBoundLogout(t *testing.T) {
	const path = "/api/providers/codex/auth?mock=oai_codex"
	t.Run("unknown leaves account and usage untouched", func(t *testing.T) {
		h := bindingHandler(t)
		account := "/api/providers/codex/account?mock=oai_codex"
		credits := "/api/providers/codex/reset-credits?mock=oai_codex"
		st, _ := h.m.oaiStore(httptest.NewRequest("GET", account, nil))
		st.mu.Lock()
		p, _ := st.providerByID(oaiCodex)
		st.startLogin(p, "", time.Now()) // pending mock login; no timer, no browser
		st.mu.Unlock()
		before := bindingCall(t, h, "GET", account, "", 200)
		beforeCredits := bindingCall(t, h, "GET", credits, "", 200)
		events, unsub := st.subscribe()
		t.Cleanup(unsub)
		out := bindingCall(t, h, "DELETE", path, bindingBody("example-only-unknown"), 412)
		checkBindingError(t, out, "subauth.login_changed")
		if !bytes.Equal(before, bindingCall(t, h, "GET", account, "", 200)) || !bytes.Equal(beforeCredits, bindingCall(t, h, "GET", credits, "", 200)) {
			t.Error("rejected logout changed account, pending login, wait, usage or credits")
		}
		if len(events) != 0 {
			t.Error("rejected logout published a change")
		}
	})
	t.Run("matching then already signed out", func(t *testing.T) {
		h := bindingHandler(t)
		binding := currentBinding(t, h, oaiCodex, "oai_codex", true)
		out := bindingCall(t, h, "DELETE", path, bindingBody(binding), 200)
		var res api.ProviderLogoutResult
		if json.Unmarshal(out, &res) != nil || !res.HadCredential || !res.Revoked || bytes.Contains(out, []byte(binding)) {
			t.Fatal("unexpected simulated logout result")
		}
		currentBinding(t, h, oaiCodex, "oai_codex", false)
		out = bindingCall(t, h, "DELETE", path, bindingBody(binding), 412)
		checkBindingError(t, out, "subauth.login_changed")
		if bytes.Contains(out, []byte(binding)) {
			t.Fatal("logout error echoed the login reference")
		}
	})
	t.Run("official and compatible logins stay independent", func(t *testing.T) {
		h := bindingHandler(t)
		const id = "chatgpt-signed-in"
		const path = "/api/providers/" + id + "/auth?mock=oai"
		official := currentBinding(t, h, id, "oai", true)
		compatible := currentBinding(t, h, oaiCodex, "oai", true)
		checkBindingError(t, bindingCall(t, h, "DELETE", path, bindingBody(compatible), 412), "subauth.login_changed")
		var res api.ProviderLogoutResult
		if json.Unmarshal(bindingCall(t, h, "DELETE", path, bindingBody(official), 200), &res) != nil || !res.HadCredential || !res.Revoked {
			t.Fatal("matching official logout did not succeed")
		}
		currentBinding(t, h, id, "oai", false)
		if currentBinding(t, h, oaiCodex, "oai", true) != compatible {
			t.Fatal("official logout changed compatible login")
		}
	})
	t.Run("legacy without a body", func(t *testing.T) {
		h := bindingHandler(t)
		var res api.ProviderLogoutResult
		out := bindingCall(t, h, "DELETE", path, "", 200)
		if json.Unmarshal(out, &res) != nil || !res.HadCredential || !res.Revoked {
			t.Fatal("legacy logout did not end the simulated login")
		}
		out = bindingCall(t, h, "DELETE", path, "", 200)
		res = api.ProviderLogoutResult{}
		if json.Unmarshal(out, &res) != nil || res.HadCredential || res.Revoked {
			t.Fatal("repeated legacy logout was not a no-op")
		}
	})
	t.Run("body validation never signs out", func(t *testing.T) {
		h := bindingHandler(t)
		account := "/api/providers/codex/account?mock=oai_codex"
		before := bindingCall(t, h, "GET", account, "", 200)
		for _, body := range []string{" ", "null", "{}", "[]", "{", `{"login_binding":null}`, `{"login_binding":42}`, `{"other":true}`, `{"login_binding":"synthetic","extra":1}`, `{"login_binding":"synthetic"} {}`} {
			checkBindingError(t, bindingCall(t, h, "DELETE", path, body, 400), "request.bad_json")
		}
		for _, value := range []string{"", "  "} {
			checkBindingError(t, bindingCall(t, h, "DELETE", path, bindingBody(value), 412), "subauth.login_changed")
		}
		if !bytes.Equal(before, bindingCall(t, h, "GET", account, "", 200)) {
			t.Error("invalid input changed account, wait or usage")
		}
	})
	t.Run("new login at same timestamp and restart", func(t *testing.T) {
		h := bindingHandler(t)
		old := currentBinding(t, h, oaiCodex, "oai_codex", true)
		st, _ := h.m.oaiStore(httptest.NewRequest("GET", path, nil))
		st.mu.Lock()
		now := st.oaiSt().account(oaiCodex).since
		p, _ := st.providerByID(oaiCodex)
		l := st.startLogin(p, "", now)
		st.advanceLogin(p.ID, l.gen, false, now)
		st.advanceLogin(p.ID, l.gen, false, now)
		st.mu.Unlock()
		fresh := currentBinding(t, h, oaiCodex, "oai_codex", true)
		if fresh == old {
			t.Fatal("a new login with the same timestamp reused the previous reference")
		}
		other := bindingHandler(t)
		restarted := currentBinding(t, other, oaiCodex, "oai_codex", true)
		if restarted == fresh || restarted == old {
			t.Fatal("mock restart reused a login reference")
		}
		st.mu.Lock()
		st.startLogin(p, "", now)
		st.mu.Unlock()
		const account = "/api/providers/codex/account?mock=oai_codex"
		before := bindingCall(t, h, "GET", account, "", 200)
		var view api.ProviderAccountView
		if json.Unmarshal(before, &view) != nil || view.Login == nil || view.Login.State != api.LoginStateWaiting || view.PlanUsage == nil || !view.PlanUsage.Available {
			t.Fatal("expected a replacement account with usage and another pending login")
		}
		for _, stale := range []string{old, restarted, " " + fresh} {
			out := bindingCall(t, h, "DELETE", path, bindingBody(stale), 412)
			checkBindingError(t, out, "subauth.login_changed")
			if bytes.Contains(out, []byte(fresh)) || bytes.Contains(out, []byte(stale)) {
				t.Fatal("logout error exposed a login reference")
			}
		}
		if !bytes.Equal(before, bindingCall(t, h, "GET", account, "", 200)) || currentBinding(t, h, oaiCodex, "oai_codex", true) != fresh {
			t.Fatal("stale logout changed the replacement account, usage or pending login")
		}
	})
}

// A new login and a confirmed logout take turns on the same mock store.
// Either ordering is allowed, but neither may remove the replacement.
func TestMockBoundLogoutConcurrentLogin(t *testing.T) {
	h := bindingHandler(t)
	const path = "/api/providers/codex/auth?mock=oai_codex"
	st, _ := h.m.oaiStore(httptest.NewRequest("GET", path, nil))
	for range 8 {
		old := currentBinding(t, h, oaiCodex, "oai_codex", true)
		r := httptest.NewRequest("DELETE", path, strings.NewReader(bindingBody(old)))
		ready, result := make(chan struct{}), make(chan int, 1)
		go func() {
			w := httptest.NewRecorder()
			close(ready)
			h.ServeHTTP(w, r)
			result <- w.Code
		}()
		<-ready
		st.mu.Lock()
		p, _ := st.providerByID(oaiCodex)
		now := time.Now()
		l := st.startLogin(p, "", now)
		st.advanceLogin(p.ID, l.gen, false, now)
		st.advanceLogin(p.ID, l.gen, false, now)
		st.mu.Unlock()
		select {
		case status := <-result:
			if status != 200 && status != 412 {
				t.Fatalf("unexpected logout status %d", status)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("simulated logout did not finish")
		}
		if currentBinding(t, h, oaiCodex, "oai_codex", true) == old {
			t.Fatal("the replacement login was not preserved")
		}
	}
}

// Assert the checked-in, synthetic examples against actual in-memory HTTP
// responses. Normalize only the runtime random value; never write it out.
func TestMockLoginBindingExamples(t *testing.T) {
	h := bindingHandler(t)
	dir := filepath.Join("..", "..", "..", "testdata", "api")
	load := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("missing example %s", name)
		}
		return b
	}
	decode := func(b []byte, v any) {
		t.Helper()
		d := json.NewDecoder(bytes.NewReader(b))
		d.DisallowUnknownFields()
		if d.Decode(v) != nil || d.Decode(&struct{}{}) != io.EOF {
			t.Fatal("invalid example shape")
		}
	}
	var example struct {
		api.ProviderAuthView
		Binding string `json:"login_binding"`
	}
	decode(load("oauth_signed_in_auth.json"), &example)
	if example.State != api.AuthStateSignedIn || example.Binding != "example-only-login" {
		t.Fatal("expected an explicitly synthetic login example")
	}
	var live struct {
		Auth json.RawMessage `json:"auth"`
	}
	out := bindingCall(t, h, "GET", "/api/providers/codex/account?mock=oai_codex", "", 200)
	if json.Unmarshal(out, &live) != nil || readBinding(t, live.Auth, true) == example.Binding {
		t.Fatal("example must not be a live reference")
	}
	var got api.ProviderAuthView
	if json.Unmarshal(live.Auth, &got) != nil || example.Plan != got.Plan || example.AccountLabel != got.AccountLabel || example.Since == "" {
		t.Fatal("auth example does not match the simulated Codex view")
	}
	body := bindingCall(t, h, "DELETE", "/api/providers/codex/auth?mock=oai_codex", bindingBody(example.Binding), 412)
	for _, raw := range [][]byte{load("logout_login_changed_412.json"), body} {
		var compact bytes.Buffer
		if json.Compact(&compact, raw) != nil || compact.String() != `{"error":{"code":"subauth.login_changed"}}` {
			t.Fatal("the 412 response must contain only the frozen error code")
		}
	}
}
