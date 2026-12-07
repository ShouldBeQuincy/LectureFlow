// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// The Claude Code CLI provider type in the API (ccli-step4; design note
// .claude/claude-cli-provider-design.md §4 and §6): the account of a
// provider whose capabilities.auth is cli_login (ClaudeCLIBackend, an
// AuthBackend), "重新检测", and the two settings of the CLI that belong to
// this computer (internal/settings/claudecli.go).
//
//	POST /api/providers/{id}/cli/recheck → 200 ProviderAccountView
//	GET  /api/settings/claude-cli        → ClaudeCLISettings
//	PUT  /api/settings/claude-cli        ClaudeCLISettingsInput → 200 ClaudeCLISettings
//
// The account is what the CLI's last preflight found (llm.CLIAuthCached):
// building a view never runs the CLI and never waits for it, however often
// the provider list or the settings page asks. Without findings for the
// current settings the view says "checking" (state error, code
// provider.cli_checking) while a check runs in the background; its result
// reaches the pages as SSE "changed" provider_auth with the provider's id
// (llm.OnCLIAuthChange). Nothing here reads the CLI's account (e-mail,
// organization; the wire never reads them either): account_label is the
// plan's name ("team", "pro"). The routes are /api/ routes like every other:
// the desktop token, the Host check and the cross-site checks apply
// (desktop.go).
//
// The path setting makes the application run a program, so a path the page
// sends is held to the path-grant rule of the files it copies (pathgrant.go,
// security audit FB1 L-7), and more strictly: only in desktop mode, only a
// file the desktop main process granted (the system file dialog,
// window.lectureflow.pickFiles), never one inside the data directory.
// Without a grant nothing touches the file system, and a refused path gets
// one answer whatever the reason (the reason goes to the service log), so
// the page cannot probe the disk with it.

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

// The codes of this file.
const (
	// CodeCLIChecking: the auth view of a provider whose CLI has not been
	// checked for the current settings yet (state error); the page shows
	// "正在检测…" and reads the account again on SSE provider_auth.
	CodeCLIChecking = "provider.cli_checking"
	// CodeClaudeCLIPathInvalid (400): PUT /api/settings/claude-cli with a
	// path that is not a native claude executable of this computer outside
	// the data directory. One answer for every reason (no detail).
	CodeClaudeCLIPathInvalid = "settings.claude_cli_path_invalid"
	// CodeClaudeCLIPathNotGranted (403): a path the desktop main process did
	// not grant (not picked in the file dialog, the pick used up or expired,
	// or the application restarted since).
	CodeClaudeCLIPathNotGranted = "settings.claude_cli_path_not_granted"
	// CodeClaudeCLIPathDesktopOnly (403): a path in web mode (no desktop
	// shell, so no file dialog and no grant); clearing it and ignore_env
	// still work.
	CodeClaudeCLIPathDesktopOnly = "settings.claude_cli_path_desktop_only"
)

// capRecheck is codeCapabilityUnavailable's capability of "重新检测".
const capRecheck = "recheck"

// changedKindProviderAuth is the SSE "changed" kind of a provider's account
// (id: the provider's id), as the sign-in manager sends it
// (cmd/lectureflow/subauth.go).
const changedKindProviderAuth = "provider_auth"

// cliRecheckTimeout bounds "重新检测": `claude --version` and `claude auth
// status` (10 s each at most, internal/claudecli), with room for starting
// them. When it passes, the route answers what is known then (most likely
// "checking": a check goes on in the background) instead of failing.
var cliRecheckTimeout = 25 * time.Second

// allowCLIOverageProbe lets a provider paused for paid overage send one
// trial request after "重新检测" found its CLI usable (the wire's gate:
// once the trial says overage is still used, the provider is paused again).
// A variable so that tests can watch when it is called.
var allowCLIOverageProbe = llm.AllowCLIOverageProbe

var claudeCLICodes = map[string]errDef{
	CodeCLIChecking:              {"正在检测 Claude Code CLI，请稍候", nil},
	CodeClaudeCLIPathInvalid:     {"这个路径不是可用的 Claude Code 可执行文件：请选择这台电脑上原生安装版的 claude 可执行文件，或留空让 LectureFlow 自动查找", nil},
	CodeClaudeCLIPathNotGranted:  {"出于安全考虑，Claude Code CLI 的位置要在文件选择框里选中才能使用（之前的选择可能已失效，或应用重启过），请重新选择 claude 可执行文件", nil},
	CodeClaudeCLIPathDesktopOnly: {"只有 LectureFlow 桌面版可以指定 Claude Code CLI 的位置；这里请留空，让 LectureFlow 自动查找", nil},
}

func init() {
	v3Routes = append(v3Routes, func(s *Server, h func(string, http.HandlerFunc)) {
		h("POST /api/providers/{id}/cli/recheck", s.recheckClaudeCLI)
		h("GET /api/settings/claude-cli", s.getClaudeCLISettings)
		h("PUT /api/settings/claude-cli", s.putClaudeCLISettings)
	})
	for code, def := range claudeCLICodes {
		if _, dup := errorCatalog[code]; dup {
			panic("error code defined twice: " + code)
		}
		errorCatalog[code] = def
	}
}

// ---- the account (AuthBackend) ----

// ClaudeCLIBackend is the AuthBackend of the providers that sign in with
// the Claude Code CLI (model.AuthCLILogin): register it with
// Deps.AuthBackends or Server.SetAuthBackend. It is no LoginBackend: the
// user signs in in a terminal (`claude auth login`), so the login routes
// answer 409 for these providers.
type ClaudeCLIBackend struct {
	// The wire's functions (tests replace them): the last findings
	// (llm.CLIAuthCached: never waits), a fresh preflight (llm.CLIAuth with
	// fresh), forgetting the findings without lifting a pause for paid
	// overage (llm.ForgetCLIStatus), and the background checks
	// (llm.WarmCLI).
	cached func(providerID string) (llm.CLIAuthInfo, bool)
	check  func(ctx context.Context, providerID string) llm.CLIAuthInfo
	forget func()
	warm   func(providerIDs ...string)
	// wait is the preflight that may wait for the CLI but reads the cache
	// (llm.CLIAuth without fresh): WaitAuthView.
	wait func(ctx context.Context, providerID string) llm.CLIAuthInfo

	// rechecks are the "重新检测" running, by provider id: a second one of
	// the same provider waits for the first one's result instead of
	// starting the CLI again.
	mu       sync.Mutex
	rechecks map[string]*cliRecheck
}

// cliRecheck is one running "重新检测" and, once done is closed, its result:
// what the CLI was found to be, whether it answered before the time limit,
// and whether its caller went away first (cancelled).
type cliRecheck struct {
	done      chan struct{}
	info      llm.CLIAuthInfo
	answered  bool
	cancelled bool
}

var (
	_ AuthBackend = (*ClaudeCLIBackend)(nil)
	_ AuthWaiter  = (*ClaudeCLIBackend)(nil)
)

// AuthWaiter is an AuthBackend that can also answer after waiting for what
// it reports from (ClaudeCLIBackend: the CLI). The views never wait
// (AuthView); a caller that may take seconds — the diagnostics, whose
// checks run in parallel and may run programs — can ask WaitAuthView, so
// that its row shows the state rather than "checking".
type AuthWaiter interface {
	WaitAuthView(ctx context.Context, p model.Provider) ProviderAuthView
}

// NewClaudeCLIBackend is the backend over the CLI wire (internal/llm, as
// llm.ConfigureCLI set it up). With hub, a change of what a provider's CLI
// was found to be reaches the pages as SSE "changed" provider_auth
// (llm.OnCLIAuthChange: process-wide, the last backend made wins).
func NewClaudeCLIBackend(hub *Hub) *ClaudeCLIBackend {
	if hub != nil {
		llm.OnCLIAuthChange(func(id string) { hub.Changed(changedKindProviderAuth, id) })
	}
	return &ClaudeCLIBackend{
		cached: llm.CLIAuthCached,
		check:  func(ctx context.Context, id string) llm.CLIAuthInfo { return llm.CLIAuth(ctx, id, true) },
		forget: llm.ForgetCLIStatus,
		warm:   llm.WarmCLI,
		wait:   func(ctx context.Context, id string) llm.CLIAuthInfo { return llm.CLIAuth(ctx, id, false) },
	}
}

// AuthView is the provider's account as its CLI was last found (never
// waiting; "checking" while nothing is known for the current settings).
func (b *ClaudeCLIBackend) AuthView(_ context.Context, p model.Provider) ProviderAuthView {
	info, ok := b.cached(p.ID)
	if !ok {
		return ClaudeCLICheckingView()
	}
	return ClaudeCLIAuthView(info, p.Name)
}

// WaitAuthView is AuthView after the wire's preflight of the provider
// (llm.CLIAuth without fresh: a usable result younger than
// llm.CLIStatusTTL is used as it is, a probe already running is shared;
// `claude --version` and `claude auth status` take 10 s at most each, and
// nothing is sent to the model), bounded by ctx; when ctx ends first, what
// AuthView answers then.
func (b *ClaudeCLIBackend) WaitAuthView(ctx context.Context, p model.Provider) ProviderAuthView {
	info := b.wait(ctx, p.ID)
	if ctx.Err() != nil {
		return b.AuthView(ctx, p)
	}
	return ClaudeCLIAuthView(info, p.Name)
}

// ClaudeCLICheckingView is the account while the CLI is being checked
// (nothing known for the current settings yet; the mock serves it too).
func ClaudeCLICheckingView() ProviderAuthView {
	return ProviderAuthView{State: AuthStateError, Error: &model.ErrorInfo{Code: CodeCLIChecking}}
}

// ClaudeCLIAuthView is the account view of what a preflight of the Claude
// Code CLI found (llm.CLIAuth, llm.CLIAuthCached); name is the provider's
// display name.
//
//	state          signed_in | none | expired | not_installed | wrong_billing | error
//	cli_path       the executable found (every state that got that far)
//	cli_version    its version (every state that got that far; "too old"
//	               is not_installed with llm.cli.too_old)
//	account_label  signed_in: the plan's name as the CLI reports it ("team",
//	               "pro"; omitted when it reports none) — never an e-mail or
//	               an organization, which are never read
//	error          every other state: the wire's llm.cli.* code and params,
//	               the param provider = name
//
// since, plan_usage and warning are never set (the CLI reports neither when
// the user signed in nor a plan scope). The mock serves its views with it.
func ClaudeCLIAuthView(info llm.CLIAuthInfo, name string) ProviderAuthView {
	v := ProviderAuthView{CLIPath: info.Path, CLIVersion: info.Version}
	switch info.State {
	case llm.CLIAuthSignedIn:
		v.State = AuthStateSignedIn
		v.AccountLabel = info.Plan
		return v
	case llm.CLIAuthNone:
		v.State = AuthStateNone
	case llm.CLIAuthExpired:
		v.State = AuthStateExpired
	case llm.CLIAuthNotInstalled:
		v.State = AuthStateNotInstalled
	case llm.CLIAuthWrongBilling:
		v.State = AuthStateWrongBilling
	default:
		v.State = AuthStateError
	}
	v.Error = claudeCLIErrorInfo(info.Err, name)
	return v
}

// claudeCLIErrorInfo is the wire's coded error as {code, params} with the
// provider's name in the param provider (a copy: the wire's own params are
// shared). Never its detail (the wire's text quotes the CLI's output). An
// error without a code (not expected: the preflight codes every failure)
// is llm.cli.crashed.
func claudeCLIErrorInfo(err error, name string) *model.ErrorInfo {
	var ce *model.CodedError
	if !errors.As(err, &ce) {
		return &model.ErrorInfo{Code: llm.CodeCLICrashed, Params: map[string]any{"role": "", "retries": 0, "provider": name}}
	}
	params := make(map[string]any, len(ce.Info.Params))
	for k, v := range ce.Info.Params {
		params[k] = v
	}
	if _, ok := params["provider"]; ok {
		params["provider"] = name
	}
	return &model.ErrorInfo{Code: ce.Info.Code, Params: params}
}

// claudeCLIBackend is the registered backend of the cli_login providers
// (nil: none, or another kind of backend).
func (s *Server) claudeCLIBackend() *ClaudeCLIBackend {
	b, _ := s.auths.get(model.AuthCLILogin).(*ClaudeCLIBackend)
	return b
}

// claudeCLIProviders are the providers that sign in with the CLI, in the
// settings' order.
func (s *Server) claudeCLIProviders() []model.Provider {
	var out []model.Provider
	for _, p := range s.set.Providers() {
		if p.Caps().Auth == model.AuthCLILogin {
			out = append(out, p)
		}
	}
	return out
}

// ---- 重新检测 ----

// POST /api/providers/{id}/cli/recheck: "重新检测" after the user signed in
// in a terminal, updated or reinstalled the CLI, or changed its billing.
// The wire forgets what it found (llm.ForgetCLIStatus: a pause for paid
// overage stays) and asks the CLI again (`claude --version`, `claude auth
// status`; nothing is sent to the model). Only when the CLI is usable: a
// provider paused for paid overage may send one trial request
// (allowCLIOverageProbe), and the provider's wait in the scheduler ends
// (ResumeProvider: one job tries; skipped without a scheduler). → 200
// ProviderAccountView, the same as GET /api/providers/{id}/account. While a
// recheck of the provider runs, another one waits for its result and only
// answers the view (one CLI run, one resume). When the CLI does not answer
// within cliRecheckTimeout the account is what is known then (most likely
// "checking"). 404 provider.not_found; 409 provider.capability_unavailable
// {capability: "recheck"} for a type that does not sign in with the CLI;
// 503 server.unavailable {service: "claude_cli"} when this build serves no
// CLI backend.
func (s *Server) recheckClaudeCLI(w http.ResponseWriter, r *http.Request) {
	if !s.requireSettings(w) {
		return
	}
	p, ok := s.providerOr404(w, r)
	if !ok {
		return
	}
	if p.Caps().Auth != model.AuthCLILogin {
		capabilityUnavailable(w, p, capRecheck)
		return
	}
	b := s.claudeCLIBackend()
	if b == nil {
		writeError(w, http.StatusServiceUnavailable, "server.unavailable", map[string]any{"service": "claude_cli"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), cliRecheckTimeout)
	info, answered, led := b.recheck(ctx, p.ID)
	cancel()
	if led {
		if answered && info.State == llm.CLIAuthSignedIn {
			allowCLIOverageProbe(p.ID)
			if s.sc != nil {
				s.sc.ResumeProvider(p.ID)
			}
		}
		// the findings of every CLI provider were forgotten: their pages
		// read them again (the others show "checking" until their next check)
		for _, q := range s.claudeCLIProviders() {
			s.hub.Changed(changedKindProviderAuth, q.ID)
		}
	}
	if r.Context().Err() != nil {
		return // the page went away
	}
	writeJSON(w, http.StatusOK, s.accountViewOf(r.Context(), p, s.authView(r.Context(), p)))
}

// recheck forgets the wire's findings and asks the provider's CLI again
// within ctx, or — while a recheck of the provider runs — waits for that
// one's result (led false). answered: the CLI answered before ctx ended. A
// recheck whose caller went away is not taken over: a waiter whose own ctx
// is alive runs its own.
func (b *ClaudeCLIBackend) recheck(ctx context.Context, id string) (info llm.CLIAuthInfo, answered, led bool) {
	for {
		b.mu.Lock()
		if f := b.rechecks[id]; f != nil {
			b.mu.Unlock()
			select {
			case <-f.done:
			case <-ctx.Done():
				return llm.CLIAuthInfo{}, false, false
			}
			if f.cancelled && ctx.Err() == nil {
				continue
			}
			return f.info, f.answered, false
		}
		f := &cliRecheck{done: make(chan struct{})}
		if b.rechecks == nil {
			b.rechecks = map[string]*cliRecheck{}
		}
		b.rechecks[id] = f
		b.mu.Unlock()
		b.runRecheck(ctx, id, f)
		return f.info, f.answered, true
	}
}

// runRecheck runs recheck f and, however it ends, removes it and wakes the
// callers waiting for it.
func (b *ClaudeCLIBackend) runRecheck(ctx context.Context, id string, f *cliRecheck) {
	defer func() {
		b.mu.Lock()
		delete(b.rechecks, id)
		b.mu.Unlock()
		close(f.done)
	}()
	b.forget()
	f.info = b.check(ctx, id)
	f.answered = ctx.Err() == nil
	f.cancelled = errors.Is(ctx.Err(), context.Canceled)
}

// ---- the settings ----

// ClaudeCLISettings is GET (and the answer of PUT) /api/settings/claude-cli:
// the settings of the Claude Code CLI that belong to this computer, for
// every provider that uses it.
//
//	path        the executable the user chose; "" = LectureFlow searches
//	            for it (PATH, then the official install location)
//	ignore_env  the CLI processes run without the environment's billing /
//	            routing variables (ANTHROPIC_API_KEY and the like)
//	path_auto   with path "": the executable the last check found by
//	            searching; omitted while none was found or checked (no CLI
//	            provider yet, or "checking")
type ClaudeCLISettings struct {
	Path      string `json:"path"`
	IgnoreEnv bool   `json:"ignore_env"`
	PathAuto  string `json:"path_auto,omitempty"`
}

// ClaudeCLISettingsInput is the body of PUT /api/settings/claude-cli: a
// field left out stays as it is; path "" (or blanks) clears the choice; a
// new path must be the file dialog's pick in the desktop application
// (window.lectureflow.pickFiles grants it).
type ClaudeCLISettingsInput struct {
	Path      *string `json:"path,omitempty"`
	IgnoreEnv *bool   `json:"ignore_env,omitempty"`
}

// GET /api/settings/claude-cli → ClaudeCLISettings.
func (s *Server) getClaudeCLISettings(w http.ResponseWriter, r *http.Request) {
	if !s.requireSettings(w) {
		return
	}
	writeJSON(w, http.StatusOK, s.claudeCLISettings())
}

// claudeCLISettings is the settings' view (cache reads only; path_auto from
// the CLI providers' last findings, which never waits).
func (s *Server) claudeCLISettings() ClaudeCLISettings {
	v := ClaudeCLISettings{Path: s.set.ClaudeCLIPath(), IgnoreEnv: s.set.ClaudeCLIIgnoreEnv()}
	if v.Path != "" {
		return v
	}
	if b := s.claudeCLIBackend(); b != nil {
		for _, p := range s.claudeCLIProviders() {
			if info, ok := b.cached(p.ID); ok && info.Path != "" {
				v.PathAuto = info.Path
				break
			}
		}
	}
	return v
}

// PUT /api/settings/claude-cli {path?, ignore_env?} → 200 ClaudeCLISettings.
// A field left out stays; path "" (or blanks) clears the choice, and a path
// equal to the stored one changes nothing (neither is checked). A new path
// (claudeCLIPathCheck) is accepted in desktop mode only (403
// settings.claude_cli_path_desktop_only), when the desktop main process
// granted it (403 settings.claude_cli_path_not_granted: nothing touched the
// file system), and when it is a native claude executable outside the data
// directory (400 settings.claude_cli_path_invalid, one answer whatever the
// reason); nothing is written when any of it fails. 400 request.bad_json. A
// change makes the settings layer's hook forget the CLI's findings
// (cmd/lectureflow, llm.ForgetCLIStatus: the pauses for paid overage stay);
// every CLI provider is then checked again in the background and its page
// told (SSE provider_auth).
func (s *Server) putClaudeCLISettings(w http.ResponseWriter, r *http.Request) {
	if !s.requireSettings(w) {
		return
	}
	var in ClaudeCLISettingsInput
	if err := decodeJSON(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	path, setPath := "", false
	if in.Path != nil {
		path = strings.TrimSpace(*in.Path)
		if path != "" {
			if filepath.Clean(path) == s.set.ClaudeCLIPath() {
				path = s.set.ClaudeCLIPath()
			} else if err := s.claudeCLIPathCheck(r.Context(), path); err != nil {
				s.fail(w, r, err)
				return
			} else {
				path = filepath.Clean(path)
			}
		}
		setPath = path != s.set.ClaudeCLIPath()
	}
	changed := false
	if setPath {
		if err := s.set.SetClaudeCLIPath(r.Context(), path); err != nil {
			s.fail(w, r, err)
			return
		}
		changed = true
	}
	if in.IgnoreEnv != nil && *in.IgnoreEnv != s.set.ClaudeCLIIgnoreEnv() {
		if err := s.set.SetClaudeCLIIgnoreEnv(r.Context(), *in.IgnoreEnv); err != nil {
			s.fail(w, r, err)
			return
		}
		changed = true
	}
	if changed {
		s.claudeCLISettingsChanged()
	}
	writeJSON(w, http.StatusOK, s.claudeCLISettings())
}

// claudeCLIPathCheck checks a new CLI path the page sent (blanks trimmed,
// not ""), in this order:
//
//  1. desktop mode only (web mode has no file dialog to grant a path);
//  2. lexical checks, nothing on disk: the settings' own
//     (settings.ClaudeCLIPathError: absolute, on a drive of this computer,
//     no URL, no NUL, not too long), no device or extended-length prefix;
//  3. the executable grant of the desktop main process (pathgrant.go; the
//     single-file program dialog's pick), used up here, without waiting or
//     renewing any grant; given back with the same deadline if the request
//     fails (grantScope). Without it nothing is touched on disk;
//  4. not inside the data directory, as written and after its links;
//  5. an existing regular, native executable (a .exe on Windows, not npm's
//     launcher; executable mode elsewhere; nothing is run).
//
// Every refusal of 2, 4 and 5 is the same answer. The service log records
// only the event and a fixed reason, never the path or an OS error.
func (s *Server) claudeCLIPathCheck(ctx context.Context, p string) error {
	if s.desktop == nil {
		return apiErr(http.StatusForbidden, CodeClaudeCLIPathDesktopOnly, nil)
	}
	invalid := func(why string) error {
		slog.Warn("claude cli settings: refused the chosen CLI path", "why", why)
		return apiErr(http.StatusBadRequest, CodeClaudeCLIPathInvalid, nil)
	}
	if settings.ClaudeCLIPathError(p) != nil {
		return invalid("not a valid local path")
	}
	if networkPath(p) {
		return invalid("a network, device or extended-length path")
	}
	if !s.useExecutableGrant(ctx, p) {
		slog.Warn("claude cli settings: refused a CLI path the file dialog did not grant")
		return apiErr(http.StatusForbidden, CodeClaudeCLIPathNotGranted, nil)
	}
	clean := filepath.Clean(p)
	if s.underDataDir(clean) {
		return invalid("inside the data directory")
	}
	resolved, err := s.evalSymlinks(clean)
	if err != nil {
		return invalid("could not resolve the selected path")
	}
	if settings.ClaudeCLIPathError(resolved) != nil || networkPath(resolved) {
		return invalid("the target is not a local absolute path")
	}
	if s.underDataDir(resolved) {
		return invalid("leads into the data directory")
	}
	if runtime.GOOS == "windows" && (!strings.EqualFold(filepath.Ext(clean), ".exe") || !strings.EqualFold(filepath.Ext(resolved), ".exe")) {
		return invalid("not a native executable")
	}
	info, err := s.statSource(resolved)
	if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0) {
		return invalid("not a regular executable file")
	}
	return nil
}

// useExecutableGrant consumes a single executable pick, without waiting for
// other purposes or renewing uploads. Failed requests restore the same pick
// with its original deadline (grantScope).
func (s *Server) useExecutableGrant(ctx context.Context, p string) bool {
	if s.grants == nil {
		return false
	}
	restore, ok := s.grants.takeKey(ctx, executableGrantKey(p), 0)
	return keepRestore(ctx, nil, restore, ok)
}

// claudeCLISettingsChanged queues a background check of every CLI provider
// (with the registered backend only: without one nothing is wired to run
// the CLI) and tells their pages.
func (s *Server) claudeCLISettingsChanged() {
	ps := s.claudeCLIProviders()
	if len(ps) == 0 {
		return
	}
	ids := make([]string, len(ps))
	for i, p := range ps {
		ids[i] = p.ID
	}
	if b := s.claudeCLIBackend(); b != nil {
		b.warm(ids...)
	}
	for _, id := range ids {
		s.hub.Changed(changedKindProviderAuth, id)
	}
}
