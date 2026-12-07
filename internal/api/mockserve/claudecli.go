// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

// The Claude Code CLI providers in the mock (ccli-step4): their account in
// every state the real server shows, "重新检测" and the CLI's settings, by
// the real server's rules and codes (internal/api/claudecli.go). The
// account views come from the API's own api.ClaudeCLIAuthView over what a
// preflight would have found, so the shapes cannot drift. Nothing runs a
// CLI: the states are simulated.
//
// A provider's state comes from a word in its name (rename it, or add one,
// to see another state; Chinese or English, any case):
//
//	未安装 / missing         not_installed (no CLI found)
//	版本过旧 / too old        not_installed with llm.cli.too_old
//	未登录 / signed out       none
//	过期 / expired            expired
//	计费 / billing            wrong_billing (ANTHROPIC_API_KEY in the
//	                         environment; ready while ignore_env is on)
//	检测 / checking           the check has not finished ("正在检测…")
//	出错 / crash              error (llm.cli.crashed)
//	anything else            signed_in (plan "team")
//
// "重新检测" turns none, expired, checking and error into signed_in (the
// user signed in in a terminal, the check ended); not installed, too old and
// wrong billing stay until the user fixes them outside LectureFlow (or, for
// wrong billing, switches ignore_env on). A provider that becomes ready
// stops waiting in the scheduler, as ResumeProvider does.
//
// Scenarios: oai_cli (one provider "Claude CLI", ready) and oai_cli_all
// (one provider per state). The settings behave as in the desktop
// application, without its file dialog's grant: PUT refuses what
// settings.ClaudeCLIPathError refuses and a file name other than claude /
// claude.exe with the real server's one answer (400, no detail; the real
// server checks the file itself, the mock does not look at the disk), and
// a path containing "nogrant" as the real server refuses a path the file
// dialog did not grant (403); path_auto is a made-up install location.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"lectureflow/internal/api"
	"lectureflow/internal/claudecli"
	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

// The mock's states of a CLI provider.
const (
	cliMockSignedIn     = "signed_in"
	cliMockNone         = "none"
	cliMockExpired      = "expired"
	cliMockNotInstalled = "not_installed"
	cliMockTooOld       = "too_old"
	cliMockWrongBilling = "wrong_billing"
	cliMockChecking     = "checking"
	cliMockError        = "error"
)

// cliMockStates are the states in the order of scenario oai_cli_all.
var cliMockStates = []string{cliMockSignedIn, cliMockNotInstalled, cliMockTooOld, cliMockNone, cliMockExpired,
	cliMockWrongBilling, cliMockChecking, cliMockError}

// cliMockNames are the provider names of scenario oai_cli_all.
var cliMockNames = map[string]string{
	cliMockSignedIn: "Claude CLI", cliMockNotInstalled: "Claude CLI 未安装", cliMockTooOld: "Claude CLI 版本过旧",
	cliMockNone: "Claude CLI 未登录", cliMockExpired: "Claude CLI 登录过期", cliMockWrongBilling: "Claude CLI 计费方式不对",
	cliMockChecking: "Claude CLI 正在检测", cliMockError: "Claude CLI 出错",
}

// cliMockWords are the words of a provider's name that choose its state.
var cliMockWords = []struct {
	words []string
	state string
}{
	{[]string{"未安装", "missing"}, cliMockNotInstalled},
	{[]string{"版本过旧", "too old"}, cliMockTooOld},
	{[]string{"未登录", "signed out"}, cliMockNone},
	{[]string{"过期", "expired"}, cliMockExpired},
	{[]string{"计费", "billing"}, cliMockWrongBilling},
	{[]string{"检测", "checking"}, cliMockChecking},
	{[]string{"出错", "crash"}, cliMockError},
}

// The made-up CLI the mock reports.
const (
	cliMockAutoPath = `C:\Users\you\.local\bin\claude.exe`
	cliMockVersion  = "2.1.330"
	cliMockOld      = "2.1.100"
	cliMockPlan     = "team"
)

// cliMock is a store's CLI state (under the store's mu): the states
// "重新检测" changed (by cliKey: renaming the provider chooses by its name
// again), and the two settings.
type cliMock struct {
	state     map[string]string
	path      string
	ignoreEnv bool
}

var cliMocks sync.Map // *store → *cliMock

// cliSt is the store's CLI state (st.mu held).
func (st *store) cliSt() *cliMock {
	v, _ := cliMocks.LoadOrStore(st, &cliMock{state: map[string]string{}})
	return v.(*cliMock)
}

// cliKey is a provider's key in cliMock.state.
func cliKey(p api.ProviderView) string { return p.ID + "|" + p.Name }

// cliState is a CLI provider's state: set by "重新检测", else by its name.
func (st *store) cliState(p api.ProviderView) string {
	if s, ok := st.cliSt().state[cliKey(p)]; ok {
		return s
	}
	name := strings.ToLower(p.Name)
	for _, w := range cliMockWords {
		for _, word := range w.words {
			if strings.Contains(name, word) {
				return w.state
			}
		}
	}
	return cliMockSignedIn
}

// cliPath is the executable the mock's CLI is found at.
func (st *store) cliPath() string {
	if p := st.cliSt().path; p != "" {
		return p
	}
	return cliMockAutoPath
}

// cliInfo is what a preflight of a provider in its state would have found
// (ok false: the check has not finished).
func (st *store) cliInfo(p api.ProviderView) (llm.CLIAuthInfo, bool) {
	coded := func(code string, params map[string]any) error {
		params["provider"] = p.ID // the wire's param: the API puts the name there
		return model.Errorf(code, params, errors.New("mock"))
	}
	path, at := st.cliPath(), time.Now()
	switch st.cliState(p) {
	case cliMockChecking:
		return llm.CLIAuthInfo{}, false
	case cliMockNone, cliMockExpired:
		expired := st.cliState(p) == cliMockExpired
		state := llm.CLIAuthNone
		if expired {
			state = llm.CLIAuthExpired
		}
		return llm.CLIAuthInfo{State: state, Path: path, Version: cliMockVersion, CheckedAt: at,
			Err: coded(llm.CodeCLISignedOut, map[string]any{"expired": expired})}, true
	case cliMockNotInstalled:
		return llm.CLIAuthInfo{State: llm.CLIAuthNotInstalled, CheckedAt: at, Err: coded(llm.CodeCLINotInstalled, map[string]any{})}, true
	case cliMockTooOld:
		return llm.CLIAuthInfo{State: llm.CLIAuthNotInstalled, Path: path, Version: cliMockOld, CheckedAt: at,
			Err: coded(llm.CodeCLITooOld, map[string]any{"version": cliMockOld, "min_version": claudecli.MinVersion})}, true
	case cliMockWrongBilling:
		if st.cliSt().ignoreEnv {
			break // the variable is left out of the CLI's environment: ready
		}
		vars := []string{"ANTHROPIC_API_KEY"}
		return llm.CLIAuthInfo{State: llm.CLIAuthWrongBilling, Path: path, BillingVars: vars, CheckedAt: at,
			Err: coded(llm.CodeCLIWrongBilling, map[string]any{"auth_method": "unknown", "vars": vars,
				"extra": []model.ErrorInfo{{Code: llm.CodeCLIBillingVars, Params: map[string]any{"vars": vars}}}})}, true
	case cliMockError:
		return llm.CLIAuthInfo{State: llm.CLIAuthError, Path: path, CheckedAt: at,
			Err: coded(llm.CodeCLICrashed, map[string]any{"role": "", "retries": 0})}, true
	}
	return llm.CLIAuthInfo{State: llm.CLIAuthSignedIn, Path: path, Version: cliMockVersion, Plan: cliMockPlan, CheckedAt: at}, true
}

// cliAuthView is a CLI provider's account view, as the real server builds
// it (st.mu held). oai.go's authView serves it for cli_login.
func (st *store) cliAuthView(p api.ProviderView) api.ProviderAuthView {
	info, ok := st.cliInfo(p)
	if !ok {
		return api.ClaudeCLICheckingView()
	}
	return api.ClaudeCLIAuthView(info, p.Name)
}

// cliProviders are the store's CLI providers (st.mu held).
func (st *store) cliProviders() []api.ProviderView {
	var out []api.ProviderView
	for _, p := range st.settings.Providers {
		if model.CapsFor(p.Type).Auth == model.AuthCLILogin {
			out = append(out, p)
		}
	}
	return out
}

// cliSettings is GET /api/settings/claude-cli (st.mu held).
func (st *store) cliSettings() api.ClaudeCLISettings {
	c := st.cliSt()
	v := api.ClaudeCLISettings{Path: c.path, IgnoreEnv: c.ignoreEnv}
	if v.Path == "" {
		for _, p := range st.cliProviders() {
			if info, ok := st.cliInfo(p); ok && info.Path != "" {
				v.PathAuto = info.Path
				break
			}
		}
	}
	return v
}

// ---------- routes ----------

func init() {
	mockV3Routes = append(mockV3Routes, func(m *mock, mux *http.ServeMux) {
		a := m.api
		mux.HandleFunc("POST /api/providers/{id}/cli/recheck", a(m.cliRecheck))
		mux.HandleFunc("GET /api/settings/claude-cli", a(m.cliGetSettings))
		mux.HandleFunc("PUT /api/settings/claude-cli", a(m.cliPutSettings))
	})
	oaiScenarios["oai_cli_all"] = setupClaudeCLIAll
}

// setupClaudeCLIAll is scenario oai_cli_all: one CLI provider per state.
func setupClaudeCLIAll(s *store, now time.Time, _ string) {
	for _, state := range cliMockStates {
		id := oaiCLI
		if state != cliMockSignedIn {
			id += "-" + strings.ReplaceAll(state, "_", "-")
		}
		s.settings.Providers = append(s.settings.Providers, newSubProvider(id, cliMockNames[state], model.ProviderClaudeCLI, now))
	}
}

// cliRecheckLatency is how long "重新检测" takes in the mock (the real one
// runs the CLI twice; tests set it).
var cliRecheckLatency = newRaceConfig(800 * time.Millisecond)

// cliRecheck is POST /api/providers/{id}/cli/recheck.
func (m *mock) cliRecheck(w http.ResponseWriter, r *http.Request, s *store) {
	if !sleepCtx(r, cliRecheckLatency.Load()) {
		return
	}
	m.withSettings(w, r, s, func(st *store) (int, any, error) {
		p, err := st.providerOrErr(r.PathValue("id"))
		if err != nil {
			return 0, nil, err
		}
		if model.CapsFor(p.Type).Auth != model.AuthCLILogin {
			return 0, nil, capabilityErr(p, "recheck")
		}
		acc, resumed := st.recheckCLI(p, time.Now())
		if resumed {
			st.notify(api.ChangedEvent{Kind: "system"})
		}
		for _, q := range st.cliProviders() {
			st.notify(api.ChangedEvent{Kind: "provider_auth", ID: q.ID})
		}
		return http.StatusOK, acc, nil
	})
}

// recheckCLI is "重新检测" of a CLI provider (st.mu held): its new state,
// the end of its wait when it is ready (resumed: there was one), and its
// account view.
func (st *store) recheckCLI(p api.ProviderView, now time.Time) (acc api.ProviderAccountView, resumed bool) {
	switch st.cliState(p) {
	case cliMockNone, cliMockExpired, cliMockChecking, cliMockError:
		st.cliSt().state[cliKey(p)] = cliMockSignedIn
	}
	if info, ok := st.cliInfo(p); ok && info.State == llm.CLIAuthSignedIn {
		resumed = st.resume(p.ID, now)
	}
	return st.accountView(p), resumed
}

func (m *mock) cliGetSettings(w http.ResponseWriter, r *http.Request, s *store) {
	m.withSettings(w, r, s, func(st *store) (int, any, error) {
		return http.StatusOK, st.cliSettings(), nil
	})
}

// cliPutSettings is PUT /api/settings/claude-cli {path?, ignore_env?}.
func (m *mock) cliPutSettings(w http.ResponseWriter, r *http.Request, s *store) {
	var in api.ClaudeCLISettingsInput
	// Like the real putClaudeCLISettings/decodeJSON: one value is
	// required, but an empty object is a valid no-op.
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeErr(w, codedErr(http.StatusBadRequest, "request.bad_json", nil, ""))
		return
	}
	m.withSettings(w, r, s, func(st *store) (int, any, error) {
		changed, err := st.putCLISettings(in)
		if err != nil {
			return 0, nil, err
		}
		if changed {
			st.settingsChanged()
			for _, p := range st.cliProviders() {
				st.notify(api.ChangedEvent{Kind: "provider_auth", ID: p.ID})
			}
		}
		return http.StatusOK, st.cliSettings(), nil
	})
}

// putCLISettings writes the fields given (st.mu held): nothing when the
// path is refused (400 settings.claude_cli_path_invalid, 403
// settings.claude_cli_path_not_granted); a path equal to the stored one is
// not checked.
func (st *store) putCLISettings(in api.ClaudeCLISettingsInput) (changed bool, err error) {
	c := st.cliSt()
	path := c.path
	if in.Path != nil {
		path = strings.TrimSpace(*in.Path)
		if path != "" && filepath.Clean(path) != c.path {
			if strings.Contains(strings.ToLower(path), "nogrant") {
				return false, codedErr(http.StatusForbidden, api.CodeClaudeCLIPathNotGranted, nil, "")
			}
			if cliMockPathError(path) != nil {
				return false, codedErr(http.StatusBadRequest, api.CodeClaudeCLIPathInvalid, nil, "")
			}
		}
		if path != "" {
			path = filepath.Clean(path)
		}
	}
	changed = path != c.path
	c.path = path
	if in.IgnoreEnv != nil && *in.IgnoreEnv != c.ignoreEnv {
		c.ignoreEnv, changed = *in.IgnoreEnv, true
	}
	return changed, nil
}

// cliMockPathError is the real server's check without the disk: the
// settings' own check, then the file name of a native CLI.
func cliMockPathError(p string) error {
	if err := settings.ClaudeCLIPathError(p); err != nil {
		return err
	}
	base := strings.ToLower(p[strings.LastIndexAny(p, `/\`)+1:])
	if base != "claude" && base != "claude.exe" {
		return errors.New("claudecli: not_installed: the configured CLI path is not the claude executable (mock)")
	}
	return nil
}
