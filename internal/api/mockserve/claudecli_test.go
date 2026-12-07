// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"bytes"
	"encoding/json"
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
)

// ccli-step4: the Claude Code CLI providers in the mock (claudecli.go).

// claudeCLIExamples is testdata/api/claude_cli_examples.json: the views of
// scenario oai_cli_all for the front end, by state.
type claudeCLIExamples struct {
	// Providers: GET /api/providers' CLI provider in each state.
	Providers map[string]api.ProviderView `json:"providers"`
	// Accounts: GET /api/providers/{id}/account in each state.
	Accounts map[string]api.ProviderAccountView `json:"accounts"`
	// Recheck: POST /api/providers/{id}/cli/recheck answers: a signed-out
	// CLI found signed in (its wait ended), one still not installed.
	Recheck map[string]api.ProviderAccountView `json:"recheck"`
	// Settings: GET (and PUT) /api/settings/claude-cli: the defaults (the
	// path found by searching), a chosen path, the switch on.
	Settings map[string]api.ClaudeCLISettings `json:"settings"`
	// Errors: the routes' refusals.
	Errors map[string]api.ErrorBody `json:"errors"`
}

// cliMockChosenPath is the chosen path of the examples (set directly: the
// examples are the same on every system).
const cliMockChosenPath = `D:\Tools\claude\claude.exe`

func cliMockID(state string) string {
	if state == cliMockSignedIn {
		return oaiCLI
	}
	return oaiCLI + "-" + strings.ReplaceAll(state, "_", "-")
}

// buildClaudeCLIExamples computes the examples from scenario oai_cli_all.
func buildClaudeCLIExamples(s *store, now time.Time) claudeCLIExamples {
	setupClaudeCLIAll(s, now, "oai_cli_all")
	ex := claudeCLIExamples{Providers: map[string]api.ProviderView{}, Accounts: map[string]api.ProviderAccountView{},
		Recheck: map[string]api.ProviderAccountView{}, Settings: map[string]api.ClaudeCLISettings{}, Errors: map[string]api.ErrorBody{}}
	views := map[string]api.ProviderView{}
	for _, p := range s.settings.Providers {
		views[p.ID] = s.subView(s.providerView(p), now)
	}
	for _, state := range cliMockStates {
		v := views[cliMockID(state)]
		ex.Providers[state], ex.Accounts[state] = v, s.accountView(v)
	}
	s.oaiSt().wait[cliMockID(cliMockNone)] = &oaiWait{reason: model.WaitProviderAuth, since: now.Add(-10 * time.Minute).UTC().Truncate(time.Second)}
	ex.Accounts["waiting"] = s.accountView(views[cliMockID(cliMockNone)])
	ex.Recheck["signed_in"], _ = s.recheckCLI(views[cliMockID(cliMockNone)], now)
	ex.Recheck["not_installed"], _ = s.recheckCLI(views[cliMockID(cliMockNotInstalled)], now)
	ex.Settings["default"] = s.cliSettings()
	s.cliSt().path = cliMockChosenPath
	ex.Settings["path"] = s.cliSettings()
	s.cliSt().path, s.cliSt().ignoreEnv = "", true
	ex.Settings["ignore_env"] = s.cliSettings()
	errBody := func(err error) api.ErrorBody { return err.(*httpError).body.(api.ErrorBody) }
	ex.Errors["recheck_unavailable"] = errBody(capabilityErr(api.ProviderView{Name: "DeepSeek"}, "recheck"))
	_, err := s.putCLISettings(api.ClaudeCLISettingsInput{Path: ptr("claude")})
	ex.Errors["path_invalid"] = errBody(err)
	_, err = s.putCLISettings(api.ClaudeCLISettingsInput{Path: ptr(`D:\nogrant\claude.exe`)})
	ex.Errors["path_not_granted"] = errBody(err)
	ex.Errors["path_desktop_only"] = api.ErrorBody{Error: model.ErrorInfo{Code: api.CodeClaudeCLIPathDesktopOnly}}
	ex.Errors["no_backend"] = api.ErrorBody{Error: model.ErrorInfo{Code: "server.unavailable", Params: map[string]any{"service": "claude_cli"}}}
	return ex
}

// testdata/api/claude_cli_examples.json; regenerate it with
// go test ./internal/api/mockserve -run TestClaudeCLIExamples -update.
func TestClaudeCLIExamples(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "testdata", "api")
	s, err := loadStore(dir, epoch(), false)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(buildClaudeCLIExamples(s, epoch())); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "claude_cli_examples.json")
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
		t.Fatalf("claude_cli_examples.json is out of date with claudecli.go (run: go test ./internal/api/mockserve -run TestClaudeCLIExamples -update)")
	}
	var ex claudeCLIExamples
	dec := json.NewDecoder(bytes.NewReader(have))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ex); err != nil {
		t.Fatal(err)
	}
	for state, want := range map[string]string{cliMockSignedIn: api.AuthStateSignedIn, cliMockNotInstalled: api.AuthStateNotInstalled,
		cliMockTooOld: api.AuthStateNotInstalled, cliMockNone: api.AuthStateNone, cliMockExpired: api.AuthStateExpired,
		cliMockWrongBilling: api.AuthStateWrongBilling, cliMockChecking: api.AuthStateError, cliMockError: api.AuthStateError} {
		p := ex.Providers[state]
		if p.Auth == nil || p.Auth.State != want || p.Family != model.FamilyAnthropic || p.ManageUsageURL != resources.ClaudeUsageURL ||
			p.Capabilities == nil || p.Capabilities.Auth != model.AuthCLILogin || p.Login != nil {
			t.Errorf("%s: %+v %+v", state, p, p.Auth)
		}
		if a := ex.Accounts[state]; a.Auth.State != want || a.PlanUsage == nil || a.PlanUsage.ManageURL != resources.ClaudeUsageURL || a.Login != nil {
			t.Errorf("%s account: %+v", state, a)
		}
	}
	if a := ex.Providers[cliMockSignedIn].Auth; a.AccountLabel != cliMockPlan || a.CLIVersion != cliMockVersion || a.CLIPath != cliMockAutoPath || a.Error != nil {
		t.Errorf("signed in: %+v", a)
	}
	if a := ex.Providers[cliMockChecking].Auth; a.Error == nil || a.Error.Code != api.CodeCLIChecking || a.CLIPath != "" {
		t.Errorf("checking: %+v", a)
	}
	if a := ex.Providers[cliMockNotInstalled].Auth; a.CLIPath != "" || a.Error == nil || a.Error.Code != llm.CodeCLINotInstalled {
		t.Errorf("not installed: %+v", a)
	}
	if w := ex.Accounts["waiting"].Wait; w == nil || w.WaitingFor != model.WaitProviderAuth {
		t.Errorf("waiting: %+v", w)
	}
	if r := ex.Recheck["signed_in"]; r.Auth.State != api.AuthStateSignedIn || r.Wait != nil {
		t.Errorf("recheck: %+v", r)
	}
	if r := ex.Recheck["not_installed"]; r.Auth.State != api.AuthStateNotInstalled {
		t.Errorf("recheck not installed: %+v", r)
	}
	if s := ex.Settings["default"]; s.Path != "" || s.PathAuto != cliMockAutoPath || s.IgnoreEnv {
		t.Errorf("settings: %+v", s)
	}
	if s := ex.Settings["path"]; s.Path != cliMockChosenPath || s.PathAuto != "" {
		t.Errorf("settings with a path: %+v", s)
	}
	// every code and param is cataloged; the account views carry no detail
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
			if k != "extra" && !slices.Contains(ps, k) {
				t.Errorf("%s: param %s not listed for %s", what, k, info.Code)
			}
		}
	}
	for k, p := range ex.Providers {
		check(k, p.Auth.Error)
		if p.Auth.Error != nil && (p.Auth.Error.Detail != "" || p.Auth.Error.Params["provider"] != nil && p.Auth.Error.Params["provider"] != p.Name) {
			t.Errorf("%s: %+v", k, p.Auth.Error)
		}
	}
	for k, e := range ex.Errors {
		e := e
		check("error "+k, &e.Error)
	}
	for _, k := range []string{"path_invalid", "path_not_granted", "path_desktop_only"} {
		if e, ok := ex.Errors[k]; !ok || e.Error.Detail != "" || len(e.Error.Params) != 0 {
			t.Errorf("error %s: %+v", k, e)
		}
	}
}

// Over HTTP: scenario oai_cli_all lists every state; "重新检测" turns a
// signed-out CLI ready and ends its wait, leaves a missing one; the
// refusals have the real server's codes; the name chooses the state.
func TestClaudeCLIMockRecheck(t *testing.T) {
	noLatency(t)
	old := cliRecheckLatency.Load()
	cliRecheckLatency.Store(0)
	t.Cleanup(func() { cliRecheckLatency.Store(old) })
	srv := testServer(t)
	q := "?mock=oai_cli_all"
	ps := subProviders(t, srv.URL+"/api/providers"+q)
	if len(ps) != len(cliMockStates) {
		t.Fatalf("%d CLI providers: %+v", len(ps), ps)
	}
	for _, state := range cliMockStates {
		p, ok := ps[cliMockID(state)]
		if !ok || p.Auth == nil || p.Name != cliMockNames[state] {
			t.Fatalf("%s: %+v", state, p)
		}
	}
	none := cliMockID(cliMockNone)
	var acc api.ProviderAccountView
	doJSON(t, "POST", srv.URL+"/api/providers/"+none+"/cli/recheck"+q, nil, http.StatusOK, &acc)
	if acc.Auth.State != api.AuthStateSignedIn || acc.Auth.CLIVersion != cliMockVersion {
		t.Fatalf("recheck: %+v", acc.Auth)
	}
	if p := subProviders(t, srv.URL+"/api/providers"+q)[none]; p.Auth.State != api.AuthStateSignedIn {
		t.Fatalf("after the recheck: %+v", p.Auth)
	}
	missing := cliMockID(cliMockNotInstalled)
	doJSON(t, "POST", srv.URL+"/api/providers/"+missing+"/cli/recheck"+q, nil, http.StatusOK, &acc)
	if acc.Auth.State != api.AuthStateNotInstalled {
		t.Fatalf("recheck of a missing CLI: %+v", acc.Auth)
	}
	wantCode(t, "POST", srv.URL+"/api/providers/"+pidDeepSeek+"/cli/recheck"+q, nil, http.StatusConflict, "provider.capability_unavailable")
	wantCode(t, "POST", srv.URL+"/api/providers/nope/cli/recheck"+q, nil, http.StatusNotFound, "provider.not_found")

	// oai_cli: one ready provider; renamed with a word, another state
	q = "?mock=oai_cli"
	if p := subProviders(t, srv.URL+"/api/providers"+q)[oaiCLI]; p.Auth == nil || p.Auth.State != api.AuthStateSignedIn {
		t.Fatalf("oai_cli: %+v", p)
	}
	var pv api.ProviderView
	doJSON(t, "PATCH", srv.URL+"/api/providers/"+oaiCLI+q, map[string]any{"name": "Claude CLI checking"}, http.StatusOK, &pv)
	if p := subProviders(t, srv.URL+"/api/providers"+q)[oaiCLI]; p.Auth.Error == nil || p.Auth.Error.Code != api.CodeCLIChecking {
		t.Fatalf("renamed: %+v", p.Auth)
	}
}

// A missing CLI fails the preflight for that reason, not for a missing
// key; the catalog is still available without a preflight.
func TestMockCLIUnavailablePreflightAndStaticModels(t *testing.T) {
	noLatency(t)
	base := testServer(t).URL + "/api/providers/" + cliMockID(cliMockNotInstalled)
	const q = "?mock=oai_cli_all"
	var pre api.ProviderTest
	doJSON(t, "POST", base+"/test"+q, nil, http.StatusOK, &pre)
	if pre.OK || pre.Error == "" || pre.ErrorInfo == nil || pre.ErrorInfo.Code != llm.CodeCLINotInstalled {
		t.Error("missing CLI should give its preflight error")
	}
	var models api.ProviderModels
	doJSON(t, "POST", base+"/models"+q, nil, http.StatusOK, &models)
	if models.ErrorInfo != nil || !slices.Equal(models.Models, []string{"fable", "opus", "sonnet", "haiku"}) {
		t.Error("the static CLI aliases must not require a preflight")
	}
}

// The settings in the mock: read, write each field alone, clear, refuse a
// bad path without writing; the switch makes a wrong-billing CLI ready.
func TestClaudeCLIMockSettings(t *testing.T) {
	noLatency(t)
	srv := testServer(t)
	q := "?mock=oai_cli_all"
	u := srv.URL + "/api/settings/claude-cli" + q
	get := func() api.ClaudeCLISettings {
		var s api.ClaudeCLISettings
		doJSON(t, "GET", u, nil, http.StatusOK, &s)
		return s
	}
	if s := get(); s.Path != "" || s.IgnoreEnv || s.PathAuto != cliMockAutoPath {
		t.Fatalf("defaults: %+v", s)
	}
	chosen := filepath.Join(string(filepath.Separator)+"tools", "claude")
	if filepath.VolumeName(os.TempDir()) != "" {
		chosen = filepath.VolumeName(os.TempDir()) + chosen + ".exe"
	}
	var s api.ClaudeCLISettings
	doJSON(t, "PUT", u, map[string]any{"path": chosen}, http.StatusOK, &s)
	if s.Path != chosen || s.IgnoreEnv || s.PathAuto != "" {
		t.Fatalf("path: %+v", s)
	}
	s = api.ClaudeCLISettings{}
	doJSON(t, "PUT", u, map[string]any{"ignore_env": true}, http.StatusOK, &s)
	if s.Path != chosen || !s.IgnoreEnv {
		t.Fatalf("switch: %+v", s)
	}
	if p := subProviders(t, srv.URL+"/api/providers"+q)[cliMockID(cliMockWrongBilling)]; p.Auth.State != api.AuthStateSignedIn || p.Auth.CLIPath != chosen {
		t.Fatalf("wrong billing with the switch on: %+v", p.Auth)
	}
	for _, bad := range []string{"claude", filepath.Join(filepath.Dir(chosen), "node.exe"), "https://example.invalid/claude"} {
		info := wantCode(t, "PUT", u, map[string]any{"path": bad, "ignore_env": false}, http.StatusBadRequest, api.CodeClaudeCLIPathInvalid)
		if info.Detail != "" || len(info.Params) != 0 {
			t.Errorf("%q: %+v (one answer, no detail)", bad, info)
		}
	}
	nogrant := filepath.Join(filepath.Dir(chosen), "nogrant", filepath.Base(chosen))
	if info := wantCode(t, "PUT", u, map[string]any{"path": nogrant}, http.StatusForbidden, api.CodeClaudeCLIPathNotGranted); info.Detail != "" {
		t.Errorf("not granted: %+v", info)
	}
	if s := get(); s.Path != chosen || !s.IgnoreEnv {
		t.Fatalf("a refused PUT wrote: %+v", s)
	}
	s = api.ClaudeCLISettings{}
	doJSON(t, "PUT", u, map[string]any{"path": ""}, http.StatusOK, &s)
	if s.Path != "" || !s.IgnoreEnv || s.PathAuto != cliMockAutoPath {
		t.Fatalf("cleared: %+v", s)
	}
}
