// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/api"
	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/resources"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
)

// oai-step5: the subscription providers in the mock (oai.go).

// testdata/api/oai_examples.json is the oai scenario's views at the
// fixtures' epoch; regenerate it with
// go test ./internal/api/mockserve -run TestOAIExamples -update.
func TestOAIExamples(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "testdata", "api")
	s, err := loadStore(dir, epoch(), false)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(buildOAIExamples(s, epoch())); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "oai_examples.json")
	if *updateFixtures {
		if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	have, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update)", err)
	}
	if !bytes.Equal(bytes.ReplaceAll(have, []byte("\r\n"), []byte("\n")), buf.Bytes()) {
		t.Fatalf("oai_examples.json is out of date with oai.go (run: go test ./internal/api/mockserve -run TestOAIExamples -update)")
	}
	// strict: every key is a field of the API's types
	var ex oaiExamples
	dec := json.NewDecoder(bytes.NewReader(have))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ex); err != nil {
		t.Fatal(err)
	}
	// every state is there, with the fields the front end reads
	for _, state := range oaiStates {
		p, ok := ex.Providers[state]
		if !ok || p.Auth == nil || p.Capabilities == nil || p.Family != model.FamilyOpenAI || p.ManageUsageURL != resources.ChatGPTUsageURL {
			t.Errorf("provider %s: %+v", state, p)
		}
		if _, ok := ex.Accounts[state]; !ok {
			t.Errorf("no account example for %s", state)
		}
	}
	for state, want := range map[string]string{"none": api.AuthStateNone, "signed_in": api.AuthStateSignedIn, "warning": api.AuthStateSignedIn,
		"expired": api.AuthStateExpired, "undecryptable": api.AuthStateExpired, "unreadable": api.AuthStateError} {
		if got := ex.Providers[state].Auth.State; got != want {
			t.Errorf("%s: auth.state %s, want %s", state, got, want)
		}
	}
	if l := ex.Logins["waiting"]; l.State != api.LoginStateWaiting || !strings.Contains(l.AuthURL, "/mock-oauth/authorize?") {
		t.Errorf("waiting: %+v", l)
	}
	for state, l := range ex.Logins {
		if state != "waiting" && l.AuthURL != "" {
			t.Errorf("%s: auth_url outside waiting", state)
		}
	}
	if w := ex.Providers["plan_limit"].Wait; w == nil || w.WaitingFor != model.WaitPlanLimit || w.Until != "" {
		t.Errorf("plan_limit wait: %+v", w)
	}
	if w := ex.Providers["auth_wait"].Wait; w == nil || w.WaitingFor != model.WaitProviderAuth {
		t.Errorf("auth_wait wait: %+v", w)
	}
	// oai-step7: the Codex-compatible track signs in (its account shows the
	// plan type, never the official track's plan usage scope)
	if c := ex.Providers["codex"]; c.ExperimentalAcked == nil || !*c.ExperimentalAcked || c.AllowPaidOverage != nil || len(c.Catalog) == 0 ||
		c.Auth.State != api.AuthStateSignedIn || c.Auth.Error != nil || c.Auth.Plan != "plus" || c.Auth.PlanUsage != nil {
		t.Errorf("codex: %+v", c)
	}
	if c := ex.Providers["claude_cli"]; c.Auth.State != api.AuthStateSignedIn || c.Auth.CLIVersion == "" || c.Family != model.FamilyAnthropic ||
		c.ManageUsageURL != resources.ClaudeUsageURL { // ccli-step4: the CLI's account (claudecli.go)
		t.Errorf("claude_cli: %+v", c)
	}
	for _, u := range ex.UsageToday {
		if u.Cost != nil || u.Currency != nil || u.PlanUsage == nil || u.PlanUsage.Available || u.EquivPartial == nil {
			t.Errorf("usage row: %+v", u)
		}
	}
	if len(ex.UsageToday) == 0 || len(ex.Resources) == 0 || len(ex.Roles) != 2 || len(ex.ProviderTypes) != len(model.ProviderTypes) {
		t.Errorf("examples: %d usage rows, %d resource rows, %d roles, %d types", len(ex.UsageToday), len(ex.Resources), len(ex.Roles), len(ex.ProviderTypes))
	}
	// the codes are in the catalogs, with their params only
	codes := allCodes(t)
	check := func(what string, info *model.ErrorInfo) {
		if info == nil {
			return
		}
		ps, ok := codes[info.Code]
		if !ok {
			t.Errorf("%s: code %s is in no catalog", what, info.Code)
		}
		for k := range info.Params {
			if !slices.Contains(ps, k) {
				t.Errorf("%s: param %s not listed for %s", what, k, info.Code)
			}
		}
	}
	for k, p := range ex.Providers {
		check(k+" auth.error", p.Auth.Error)
		check(k+" auth.warning", p.Auth.Warning)
		if p.Login != nil {
			check(k+" login.error", p.Login.Error)
		}
	}
	for k, l := range ex.Logout {
		check("logout "+k, l.RevokeError)
	}
	for k, e := range ex.Errors {
		e := e
		check("error "+k, &e.Error)
	}
	// R110: the sign-out with a deletion
	if d := ex.Delete["api_key"]; d.SignOut != nil {
		t.Errorf("API-key delete: %+v", d)
	}
	if s := ex.Delete["signed_in"].SignOut; s == nil || !s.HadCredential || !s.Revoked || s.RevokeError != nil {
		t.Errorf("delete signed_in: %+v", s)
	}
	if s := ex.Delete["not_confirmed"].SignOut; s == nil || !s.HadCredential || s.Revoked || s.RevokeError == nil || s.RevokeError.Code != subauth.CodeErrTemporary {
		t.Errorf("delete not_confirmed: %+v", s)
	}
	if s := ex.Delete["unreadable"].SignOut; s == nil || !s.HadCredential || s.Revoked || s.RevokeError == nil || s.RevokeError.Code != subauth.CodeErrDataKeyUnavailable {
		t.Errorf("delete unreadable: %+v", s)
	}
	if r := ex.ExperimentalRevoke["codex"]; len(r.SignOuts) != 1 || r.SignOuts[0].Provider != "Codex" {
		t.Errorf("revoke: %+v", r)
	}
	for k, d := range ex.Delete {
		if d.SignOut != nil {
			check("delete "+k, d.SignOut.RevokeError)
		}
	}
	// no real e-mail, token or client id
	if strings.Contains(string(have), "oaiapp_") || strings.Contains(string(have), "eyJ") {
		t.Error("the examples contain a client id or a token shape")
	}
}

// The settings UI uses codex_accounts to display each stored snapshot, even
// before the first active query completes. Keep the completed answers separate.
func TestOAICodexAccountReadExamples(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "api", "oai_examples.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ex struct {
		Snapshots map[string]api.ProviderAccountView `json:"codex_accounts"`
		FirstRead map[string]api.ProviderAccountView `json:"codex_first_account_read"`
	}
	if json.Unmarshal(b, &ex) != nil {
		t.Fatal("invalid Codex account examples")
	}
	if u := ex.Snapshots["codex-never"].PlanUsage; u == nil || u.Available || u.Passive || u.FetchedAt != "" || len(u.Windows) != 0 || u.Error != nil {
		t.Error("the unqueried snapshot must still show unavailable usage")
	}
	if u := ex.Snapshots["codex-passive"].PlanUsage; u == nil || !u.Available || !u.Passive || len(u.Windows) != 2 || u.FetchedAt == "" || u.Error != nil {
		t.Error("the passive snapshot must preserve its reported windows")
	}
	for _, id := range []string{"codex-never", "codex-passive"} {
		if u := ex.FirstRead[id].PlanUsage; u == nil || !u.Available || u.Passive || u.Stale || u.FetchedAt == "" || len(u.Windows) != 3 || u.Error != nil {
			t.Errorf("%s: missing the first successful active answer", id)
		}
	}
}

// The same projection test continues to run once the shared type learns
// the field: then the inner value is also populated, but must never appear.
func TestMockLoginAuthProjection(t *testing.T) {
	var inner api.ProviderAuthView
	if json.Unmarshal([]byte(`{"state":"signed_in","login_binding":"inner-example"}`), &inner) != nil {
		t.Fatal("cannot decode the shared auth view")
	}
	v := mockLoginAuth{ProviderAuthView: inner, LoginBinding: "outer-example"}
	b, err := json.Marshal(v)
	if err != nil || readBinding(t, b, true) != v.LoginBinding || bytes.Contains(b, []byte("inner-example")) {
		t.Fatal("unexpected inner or duplicated login reference in JSON")
	}
	// Exercise a real pair of identically tagged fields even on a baseline
	// where ProviderAuthView has not gained its own field yet.
	for _, binding := range []string{"outer-example", ""} {
		projected := struct {
			mockLoginAuth
			LoginBinding string `json:"login_binding,omitempty"`
		}{mockLoginAuth{ProviderAuthView: inner, LoginBinding: "inner-example"}, binding}
		b, err := json.Marshal(projected)
		if err != nil || readBinding(t, b, binding != "") != binding || bytes.Contains(b, []byte("inner-example")) {
			t.Fatal("embedded login reference escaped its projection")
		}
	}
	for _, text := range []string{fmt.Sprint(v), fmt.Sprintf("%#v", v), slog.AnyValue(v).Resolve().String()} {
		if strings.Contains(text, "example") {
			t.Fatal("formatted auth view exposed a login reference")
		}
	}
}

// allCodes reads both error catalogs: code → params.
func allCodes(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, f := range []string{"error_codes.json", "error_codes_backend.json"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "api", f))
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]struct {
			Params []string `json:"params"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		for k, v := range m {
			out[k] = v.Params
		}
	}
	return out
}

// subProviders are GET /api/providers' sign-in providers by id.
func subProviders(t *testing.T, url string) map[string]api.ProviderView {
	t.Helper()
	var ps []api.ProviderView
	doJSON(t, "GET", url, nil, http.StatusOK, &ps)
	out := map[string]api.ProviderView{}
	for _, p := range ps {
		if p.Capabilities != nil {
			out[p.ID] = p
		}
	}
	return out
}

// Every scenario serves its state; the API-key providers stay as they were.
func TestOAIScenarios(t *testing.T) {
	srv := testServer(t)
	for _, state := range oaiStates {
		q := "?mock=oai_" + state
		ps := subProviders(t, srv.URL+"/api/providers"+q)
		p, ok := ps[oaiChatGPT]
		if !ok || len(ps) != 1 {
			t.Fatalf("%s: %+v", state, ps)
		}
		var acc api.ProviderAccountView
		doJSON(t, "GET", srv.URL+"/api/providers/"+oaiChatGPT+"/account"+q, nil, http.StatusOK, &acc)
		if acc.Auth.State != p.Auth.State || acc.PlanUsage == nil || acc.PlanUsage.ManageURL != resources.ChatGPTUsageURL {
			t.Errorf("%s account: %+v", state, acc)
		}
	}
	all := subProviders(t, srv.URL+"/api/providers?mock=oai")
	if len(all) != len(oaiStates)+2 {
		t.Fatalf("oai: %d sign-in providers", len(all))
	}
	var ps []api.ProviderView
	doJSON(t, "GET", srv.URL+"/api/providers?mock=oai", nil, http.StatusOK, &ps)
	for _, p := range ps {
		if p.Capabilities == nil {
			b, _ := json.Marshal(p)
			for _, k := range []string{"family", "auth", "login", "wait", "manage_usage_url", "catalog", "experimental_acked", "allow_paid_overage"} {
				if strings.Contains(string(b), `"`+k+`"`) {
					t.Errorf("API-key provider %s has %s", p.ID, k)
				}
			}
		}
	}
	// the settings: the risk confirmation, the roles' effort
	var sv api.Settings
	doJSON(t, "GET", srv.URL+"/api/settings?mock=oai", nil, http.StatusOK, &sv)
	if x := sv.Experimental[model.ProviderCodexCompat]; !x.Acked || x.TextVersion != settings.ExperimentalTextVersion || x.At == "" {
		t.Errorf("experimental: %+v", x)
	}
	if sv.PublicPrices[model.FamilyOpenAI].Source == "" {
		t.Errorf("public_prices: %+v", sv.PublicPrices)
	}
	for _, r := range sv.Roles {
		if r.Role == model.RoleChapters && (r.Effort != "high" || !slices.Equal(r.EffortLevels, []string{"low", "medium", "high", "xhigh"})) {
			t.Errorf("chapters role: %+v", r)
		}
		if r.Role == model.RoleSummary && (r.Effort != "" || r.EffortLevels != nil) {
			t.Errorf("summary role: %+v", r)
		}
	}
	doJSON(t, "GET", srv.URL+"/api/settings?mock=oai_unacked", nil, http.StatusOK, &sv)
	if x := sv.Experimental[model.ProviderCodexCompat]; x.Acked || x.AckedVersion != 0 {
		t.Errorf("unacked: %+v", x)
	}
	if p := subProviders(t, srv.URL+"/api/providers?mock=oai_unacked")[oaiCodex]; p.ExperimentalAcked == nil || *p.ExperimentalAcked {
		t.Errorf("unacked codex: %+v", p)
	}
	// the dashboard, the resource bar and the waiting stage
	var d api.Dashboard
	doJSON(t, "GET", srv.URL+"/api/dashboard?mock=oai_plan_limit", nil, http.StatusOK, &d)
	found := false
	for _, u := range d.UsageToday {
		if u.ProviderID == oaiChatGPT {
			found = u.EquivCostToday != nil && u.Cost == nil && u.PlanUsage != nil
		}
	}
	if !found {
		t.Errorf("dashboard usage: %+v", d.UsageToday)
	}
	var res resources.Snapshot
	doJSON(t, "GET", srv.URL+"/api/resources?mock=oai_plan_limit", nil, http.StatusOK, &res)
	found = false
	for _, p := range res.Providers {
		found = found || p.ID == oaiChatGPT && p.EquivCostToday != nil && p.CostToday == nil
	}
	if !found {
		t.Errorf("resources: %+v", res.Providers)
	}
	var ls []api.Lecture
	doJSON(t, "GET", srv.URL+"/api/courses/"+courseID(c3121)+"/lectures?mock=oai_plan_limit", nil, http.StatusOK, &ls)
	waits := 0
	for _, l := range ls {
		for _, st := range l.Stages {
			if st.WaitingFor != nil && *st.WaitingFor == model.WaitPlanLimit {
				waits++
				if st.ErrorInfo == nil || st.ErrorInfo.Code != llm.CodeSubPlanLimit || st.Model == nil || st.Model.ProviderID != oaiChatGPT {
					t.Errorf("waiting stage: %+v", st)
				}
			}
		}
	}
	if waits != 1 {
		t.Errorf("%d stages wait for the plan limit", waits)
	}
	// "现在重试": the wait ends, the stage waits for a slot
	doJSON(t, "POST", srv.URL+"/api/providers/"+oaiChatGPT+"/resume?mock=oai_plan_limit", nil, http.StatusNoContent, nil)
	if p := subProviders(t, srv.URL+"/api/providers?mock=oai_plan_limit")[oaiChatGPT]; p.Wait != nil {
		t.Errorf("still waiting: %+v", p.Wait)
	}
	doJSON(t, "GET", srv.URL+"/api/courses/"+courseID(c3121)+"/lectures?mock=oai_plan_limit", nil, http.StatusOK, &ls)
	for _, l := range ls {
		for _, st := range l.Stages {
			if st.WaitingFor != nil && strings.HasPrefix(*st.WaitingFor, model.WaitPlanLimit) {
				t.Errorf("a stage still waits: %+v", st)
			}
		}
	}
}

// The simulated sign-in: start, the authorization link, done; the
// refusals.
func TestOAILoginFlow(t *testing.T) {
	oldWait, oldEx := oaiLoginWait.Load(), oaiLoginExchange.Load()
	oaiLoginWait.Store(time.Hour)
	oaiLoginExchange.Store(20 * time.Millisecond)
	t.Cleanup(func() { oaiLoginWait.Store(oldWait); oaiLoginExchange.Store(oldEx) })
	srv := testServer(t)
	q := "?mock=oai_none"
	base := srv.URL + "/api/providers/" + oaiChatGPT
	var l api.ProviderLoginView
	doJSON(t, "POST", base+"/auth/login"+q, map[string]any{"lang": "zh-CN"}, http.StatusAccepted, &l)
	if l.State != api.LoginStateWaiting || !strings.HasPrefix(l.AuthURL, srv.URL+"/mock-oauth/authorize?") {
		t.Fatalf("started: %+v", l)
	}
	// another sign-in while this one waits
	doJSON(t, "POST", srv.URL+"/api/experimental/codex_compat/ack"+q, map[string]any{"text_version": settings.ExperimentalTextVersion}, http.StatusNoContent, nil)
	var other api.ProviderView
	doJSON(t, "POST", srv.URL+"/api/providers"+q, map[string]any{"name": "ChatGPT 2", "type": model.ProviderChatGPTPlan}, http.StatusCreated, &other)
	info := wantCode(t, "POST", srv.URL+"/api/providers/"+other.ID+"/auth/login"+q, nil, http.StatusConflict, subauth.CodeErrLoginRunning)
	if info.Params["running"] != "ChatGPT" {
		t.Errorf("running: %+v", info)
	}
	// "the browser comes back"
	res, err := http.Get(l.AuthURL)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(page), "Sign-in received") {
		t.Fatalf("page: %s", page)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		l = api.ProviderLoginView{}
		doJSON(t, "GET", base+"/auth/login"+q, nil, http.StatusOK, &l)
		if l.State == api.LoginStateDone || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if l.State != api.LoginStateDone || l.AuthURL != "" {
		t.Fatalf("done: %+v", l)
	}
	p := subProviders(t, srv.URL+"/api/providers"+q)[oaiChatGPT]
	if p.Auth.State != api.AuthStateSignedIn || p.Auth.AccountLabel != oaiLabel || p.Login == nil || p.Login.State != api.LoginStateDone {
		t.Fatalf("signed in: %+v %+v", p.Auth, p.Login)
	}
	// probe and test now work
	var pm api.ProviderModels
	doJSON(t, "POST", base+"/models"+q, nil, http.StatusOK, &pm)
	if len(pm.Models) != 3 || pm.Error != "" {
		t.Fatalf("probe: %+v", pm)
	}
	var tst api.ProviderTest
	doJSON(t, "POST", base+"/test"+q, nil, http.StatusOK, &tst)
	if !tst.OK {
		t.Fatalf("test: %+v", tst)
	}
	// sign out
	var out api.ProviderLogoutResult
	doJSON(t, "DELETE", base+"/auth"+q, nil, http.StatusOK, &out)
	if !out.HadCredential || !out.Revoked {
		t.Fatalf("logout: %+v", out)
	}
	doJSON(t, "POST", base+"/test"+q, nil, http.StatusOK, &tst)
	if tst.OK || tst.ErrorInfo == nil || tst.ErrorInfo.Code != llm.CodeSubSignInNeeded {
		t.Fatalf("test after sign-out: %+v", tst)
	}
	// declined in the browser; cancelled
	l = api.ProviderLoginView{}
	doJSON(t, "POST", base+"/auth/login"+q, nil, http.StatusAccepted, &l)
	res, err = http.Get(l.AuthURL + "&deny=1")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	l = api.ProviderLoginView{}
	doJSON(t, "GET", base+"/auth/login"+q, nil, http.StatusOK, &l)
	if l.State != api.LoginStateFailed || l.Error == nil || l.Error.Code != subauth.CodeErrDenied {
		t.Fatalf("declined: %+v", l)
	}
	l = api.ProviderLoginView{}
	doJSON(t, "POST", base+"/auth/login"+q, nil, http.StatusAccepted, &l)
	l = api.ProviderLoginView{}
	doJSON(t, "DELETE", base+"/auth/login"+q, nil, http.StatusOK, &l)
	if l.State != api.LoginStateCancelled || l.AuthURL != "" {
		t.Fatalf("cancelled: %+v", l)
	}
	doJSON(t, "POST", base+"/auth/reset-registration"+q, nil, http.StatusNoContent, nil)
}

// The routes' refusals, with the real server's codes.
func TestOAIRefusals(t *testing.T) {
	noLatency(t)
	srv := testServer(t)
	u := func(path, q string) string { return srv.URL + path + "?mock=" + q }
	wantCode(t, "POST", u("/api/providers/"+pidDeepSeek+"/auth/login", "oai"), nil, http.StatusConflict, "provider.capability_unavailable")
	wantCode(t, "GET", u("/api/providers/"+pidDeepSeek+"/account", "oai"), nil, http.StatusConflict, "provider.capability_unavailable")
	wantCode(t, "POST", u("/api/providers/"+pidDeepSeek+"/resume", "oai"), nil, http.StatusConflict, "provider.capability_unavailable")
	wantCode(t, "GET", u("/api/providers/chatgpt-signed-in/reset-credits", "oai"), nil, http.StatusConflict, "provider.capability_unavailable")
	wantCode(t, "POST", u("/api/providers/nope/auth/login", "oai"), nil, http.StatusNotFound, "provider.not_found")
	// oai-step7: Codex signs in too, one sign-in at a time (chatgpt-waiting's runs)
	wantCode(t, "POST", u("/api/providers/"+oaiCodex+"/auth/login", "oai"), nil, http.StatusConflict, subauth.CodeErrLoginRunning)
	wantCode(t, "POST", u("/api/providers/"+oaiCLI+"/auth/login", "oai"), nil, http.StatusConflict, "provider.capability_unavailable")
	wantCode(t, "POST", u("/api/providers/"+oaiChatGPT+"/auth/login", "oai_unreadable"), nil, http.StatusConflict, subauth.CodeErrDataKeyUnavailable)
	wantCode(t, "DELETE", u("/api/providers/"+oaiChatGPT+"/auth", "oai_unreadable"), nil, http.StatusConflict, subauth.CodeErrDataKeyUnavailable)
	wantCode(t, "POST", u("/api/providers/chatgpt-none/auth/login", "oai"), nil, http.StatusConflict, subauth.CodeErrLoginRunning) // chatgpt-waiting's sign-in runs
	// the risk confirmation
	wantCode(t, "POST", u("/api/experimental/codex_compat/ack", "oai_none"), map[string]any{"text_version": settings.ExperimentalTextVersion - 1}, http.StatusBadRequest, settings.CodeAckVersionInvalid)
	wantCode(t, "POST", u("/api/experimental/codex_compat/ack", "oai_none"), map[string]any{"text_version": settings.ExperimentalTextVersion + 1}, http.StatusBadRequest, settings.CodeAckVersionInvalid)
	wantCode(t, "POST", u("/api/experimental/chatgpt_plan/ack", "oai_none"), map[string]any{"text_version": 1}, http.StatusBadRequest, settings.CodeExperimentalTypeInvalid)
	wantCode(t, "POST", u("/api/experimental/nope/ack", "oai_none"), map[string]any{"text_version": 1}, http.StatusBadRequest, settings.CodeProviderTypeInvalid)
	wantCode(t, "POST", u("/api/providers", "oai_none"), map[string]any{"name": "Codex", "type": model.ProviderCodexCompat}, http.StatusBadRequest, settings.CodeExperimentalNotAcked)
	wantCode(t, "DELETE", u("/api/experimental/codex_compat/ack", "oai"), nil, http.StatusConflict, settings.CodeProviderInUse) // the chapters role
	// the provider dialog
	wantCode(t, "POST", u("/api/providers", "oai_none"), map[string]any{"name": "X", "type": model.ProviderChatGPTPlan, "base_url": "https://x.example"},
		http.StatusBadRequest, settings.CodeProviderFieldUnsupported)
	wantCode(t, "PATCH", u("/api/providers/"+oaiChatGPT, "oai_none"), map[string]any{"allow_paid_overage": true}, http.StatusBadRequest, settings.CodeProviderFieldUnsupported)
	wantCode(t, "PATCH", u("/api/providers/"+oaiChatGPT, "oai_none"), map[string]any{"type": model.ProviderOpenAI}, http.StatusBadRequest, settings.CodeProviderTypeLocked)
	// the roles
	wantCode(t, "PUT", u("/api/settings/roles/summary", "oai_none"), map[string]any{"provider_id": oaiChatGPT, "model": "gpt-6.2-sol", "params": map[string]any{"temperature": 0.3}},
		http.StatusBadRequest, settings.CodeRoleParamUnsupported)
	wantCode(t, "PUT", u("/api/settings/roles/summary", "oai_none"), map[string]any{"provider_id": oaiChatGPT, "model": "gpt-6.2-sol", "params": map[string]any{"effort": "high"}},
		http.StatusBadRequest, settings.CodeEffortUnsupported)
	wantCode(t, "PUT", u("/api/settings/roles/chapters", "oai_codex"), map[string]any{"provider_id": oaiCodex, "model": "gpt-6.1-terra", "params": map[string]any{"effort": "xhigh"}},
		http.StatusBadRequest, settings.CodeEffortInvalid)
	var sv api.Settings
	doJSON(t, "PUT", u("/api/settings/roles/chapters", "oai_codex"), map[string]any{"provider_id": oaiCodex, "model": "gpt-6.1-terra", "params": map[string]any{"effort": "medium"}},
		http.StatusOK, &sv)
	for _, r := range sv.Roles {
		if r.Role == model.RoleChapters && (r.Effort != "medium" || !slices.Equal(r.EffortLevels, []string{"low", "medium", "high"})) {
			t.Errorf("chapters: %+v", r)
		}
	}
}

// Creating, switching off and deleting: the experimental type's ack and
// revoke, paid-overage opt-in by capability, deletion signing out.
func TestOAIProviderLifecycle(t *testing.T) {
	srv := testServer(t)
	q := "?mock=1"
	doJSON(t, "POST", srv.URL+"/api/experimental/codex-compat/ack"+q, map[string]any{"text_version": settings.ExperimentalTextVersion}, http.StatusNoContent, nil)
	var cx api.ProviderView
	doJSON(t, "POST", srv.URL+"/api/providers"+q, map[string]any{"name": "Codex", "type": model.ProviderCodexCompat}, http.StatusCreated, &cx)
	if cx.AllowPaidOverage != nil || cx.ExperimentalAcked == nil || !*cx.ExperimentalAcked || cx.BaseURL != "" || cx.MaxConcurrency != settings.DefaultMaxConcurrency {
		t.Fatalf("codex: %+v", cx)
	}
	wantCode(t, "PATCH", srv.URL+"/api/providers/"+cx.ID+q, map[string]any{"allow_paid_overage": true}, http.StatusBadRequest, settings.CodeProviderFieldUnsupported)
	var cli api.ProviderView
	doJSON(t, "POST", srv.URL+"/api/providers"+q, map[string]any{"name": "Claude", "type": model.ProviderClaudeCLI}, http.StatusCreated, &cli)
	if cli.AllowPaidOverage == nil || *cli.AllowPaidOverage {
		t.Fatalf("CLI default: %+v", cli.AllowPaidOverage)
	}
	doJSON(t, "PATCH", srv.URL+"/api/providers/"+cli.ID+q, map[string]any{"allow_paid_overage": true}, http.StatusOK, &cli)
	if cli.AllowPaidOverage == nil || !*cli.AllowPaidOverage {
		t.Fatalf("CLI opt-in: %+v", cli.AllowPaidOverage)
	}
	doJSON(t, "DELETE", srv.URL+"/api/providers/"+cli.ID+q, nil, http.StatusOK, nil)
	var gpt api.ProviderView
	doJSON(t, "POST", srv.URL+"/api/providers"+q, map[string]any{"name": "ChatGPT", "type": model.ProviderChatGPTPlan}, http.StatusCreated, &gpt)
	if gpt.Auth == nil || gpt.Auth.State != api.AuthStateNone || gpt.AllowPaidOverage != nil {
		t.Fatalf("chatgpt: %+v", gpt)
	}
	var del api.ProviderDeleteResult
	doJSON(t, "DELETE", srv.URL+"/api/providers/"+gpt.ID+q, nil, http.StatusOK, &del)
	if del.SignOut == nil || del.SignOut.HadCredential || del.SignOut.Revoked || del.SignOut.RevokeError != nil {
		t.Fatalf("delete sign_out: %+v", del.SignOut)
	}
	var rev api.ExperimentalRevokeResult
	doJSON(t, "DELETE", srv.URL+"/api/experimental/codex_compat/ack"+q, nil, http.StatusOK, &rev)
	if len(rev.SignOuts) != 1 || rev.SignOuts[0].Provider != "Codex" || rev.SignOuts[0].HadCredential {
		t.Fatalf("sign_outs: %+v", rev)
	}
	if ps := subProviders(t, srv.URL+"/api/providers"+q); len(ps) != 0 {
		t.Fatalf("left: %+v", ps)
	}
	var sv api.Settings
	doJSON(t, "GET", srv.URL+"/api/settings"+q, nil, http.StatusOK, &sv)
	if sv.Experimental[model.ProviderCodexCompat].Acked {
		t.Fatal("still acked")
	}
	var types map[string]api.ProviderTypeView
	doJSON(t, "GET", srv.URL+"/api/provider-types"+q, nil, http.StatusOK, &types)
	if len(types) != len(model.ProviderTypes) {
		t.Fatalf("types: %+v", types)
	}
}

// R110: deleting a signed-in provider reports its sign-out; a name with
// "fail" is not confirmed; a stored sign-in that cannot be read now is
// cleared with the refusal. The provider dialog refuses an unsupported
// field before the concurrency (the real order).
func TestOAIDeleteSignOut(t *testing.T) {
	noLatency(t)
	srv := testServer(t)
	u := func(path, q string) string { return srv.URL + path + "?mock=" + q }
	var del api.ProviderDeleteResult
	doJSON(t, "DELETE", u("/api/providers/"+oaiChatGPT, "oai_signed_in"), nil, http.StatusOK, &del)
	if s := del.SignOut; s == nil || !s.HadCredential || !s.Revoked {
		t.Fatalf("signed in: %+v", s)
	}
	doJSON(t, "PATCH", u("/api/providers/"+oaiChatGPT, "oai_warning"), map[string]any{"name": "ChatGPT fail"}, http.StatusOK, nil)
	del = api.ProviderDeleteResult{}
	doJSON(t, "DELETE", u("/api/providers/"+oaiChatGPT, "oai_warning"), nil, http.StatusOK, &del)
	if s := del.SignOut; s == nil || !s.HadCredential || s.Revoked || s.RevokeError == nil || s.RevokeError.Code != subauth.CodeErrTemporary {
		t.Fatalf("not confirmed: %+v", s)
	}
	del = api.ProviderDeleteResult{}
	doJSON(t, "DELETE", u("/api/providers/"+oaiChatGPT, "oai_unreadable"), nil, http.StatusOK, &del)
	if s := del.SignOut; s == nil || !s.HadCredential || s.Revoked || s.RevokeError == nil || s.RevokeError.Code != subauth.CodeErrDataKeyUnavailable {
		t.Fatalf("unreadable: %+v", s)
	}
	_, b := rawCall(t, "DELETE", u("/api/providers/"+pidOpenRouter, "oai"), nil)
	if strings.Contains(string(b), "sign_out") {
		t.Fatal("API-key provider deletion unexpectedly returned a sign_out field")
	}
	wantCode(t, "POST", u("/api/providers", "oai_none"), map[string]any{"name": "X", "type": model.ProviderChatGPTPlan,
		"base_url": "https://x.example", "max_concurrency": 0}, http.StatusBadRequest, settings.CodeProviderFieldUnsupported)
}
