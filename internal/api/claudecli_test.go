// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/claudecli"
	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/resources"
	"lectureflow/internal/sched"
)

// ccli-step4: the Claude Code CLI providers' account (ClaudeCLIBackend),
// "重新检测" and the CLI's settings. No CLI runs here: the backend's wire
// functions are a fake (fakeCLIWire); cmd/lectureflow's tests run the real
// wiring against a fake CLI.

// fakeCLIWire stands in for the wire's functions of ClaudeCLIBackend: what
// CLIAuthCached knows per provider (absent: not known), what a fresh check
// finds, and how long it takes.
type fakeCLIWire struct {
	t          *testing.T
	mu         sync.Mutex
	known      map[string]llm.CLIAuthInfo
	next       llm.CLIAuthInfo
	slow       bool          // a fresh check waits for its context
	gate       chan struct{} // a fresh check waits for it (or its context) before it answers
	cachedN    int
	checks     []string
	forgetN    int
	warmed     []string
	waits      []string
	checkPanic bool // a fresh check fails the test (AuthView must never run one)
}

func newFakeCLIWire(t *testing.T) *fakeCLIWire {
	return &fakeCLIWire{t: t, known: map[string]llm.CLIAuthInfo{}}
}

func (f *fakeCLIWire) backend() *ClaudeCLIBackend {
	return &ClaudeCLIBackend{
		cached: func(id string) (llm.CLIAuthInfo, bool) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.cachedN++
			i, ok := f.known[id]
			return i, ok
		},
		check: func(ctx context.Context, id string) llm.CLIAuthInfo {
			f.mu.Lock()
			f.checks = append(f.checks, id)
			if f.checkPanic {
				f.mu.Unlock()
				f.t.Error("a fresh check ran")
				return llm.CLIAuthInfo{}
			}
			slow, next, gate := f.slow, f.next, f.gate
			f.mu.Unlock()
			if slow {
				<-ctx.Done() // as the wire: a cancelled preflight leaves nothing
				return llm.CLIAuthInfo{State: llm.CLIAuthError, Err: ctx.Err()}
			}
			if gate != nil {
				select {
				case <-gate:
				case <-ctx.Done():
					return llm.CLIAuthInfo{State: llm.CLIAuthError, Err: ctx.Err()}
				}
			}
			f.mu.Lock()
			f.known[id] = next
			f.mu.Unlock()
			return next
		},
		forget: func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.forgetN++
			f.known = map[string]llm.CLIAuthInfo{}
		},
		warm: func(ids ...string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.warmed = append(f.warmed, ids...)
		},
		wait: func(ctx context.Context, id string) llm.CLIAuthInfo {
			f.mu.Lock()
			f.waits = append(f.waits, id)
			slow, next := f.slow, f.next
			f.mu.Unlock()
			if slow {
				<-ctx.Done()
				return llm.CLIAuthInfo{State: llm.CLIAuthError, Err: ctx.Err()}
			}
			f.mu.Lock()
			f.known[id] = next
			f.mu.Unlock()
			return next
		},
	}
}

func (f *fakeCLIWire) set(id string, i llm.CLIAuthInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.known[id] = i
}

func (f *fakeCLIWire) forget(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.known, id)
}

func (f *fakeCLIWire) counts() (cached, checks, forgets int, warmed []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cachedN, len(f.checks), f.forgetN, append([]string(nil), f.warmed...)
}

// newCLIEnv is an env with the fake wire's backend registered for cli_login.
func newCLIEnv(t *testing.T, tweak ...func(*Server)) (*env, *fakeCLIWire) {
	t.Helper()
	f := newFakeCLIWire(t)
	e := newSubEnv(t, newFakeSubs(), tweak...)
	e.srv.SetAuthBackend(model.AuthCLILogin, f.backend())
	return e, f
}

func (e *env) cliProvider(name string) ProviderView {
	e.t.Helper()
	var v ProviderView
	e.call("POST", "/api/providers", map[string]any{"name": name, "type": model.ProviderClaudeCLI}, http.StatusCreated, &v)
	return v
}

// rawAuth is the raw auth object of a provider in GET /api/providers.
func (e *env) rawAuth(id string) map[string]json.RawMessage {
	e.t.Helper()
	_, b := e.do("GET", "/api/providers", nil)
	for _, p := range rawObjects(e.t, b) {
		var pid string
		if json.Unmarshal(p["id"], &pid) == nil && pid == id {
			var a map[string]json.RawMessage
			if err := json.Unmarshal(p["auth"], &a); err != nil {
				e.t.Fatalf("auth of %s: %v", id, err)
			}
			return a
		}
	}
	e.t.Fatalf("provider %s not listed", id)
	return nil
}

// Paths and versions of the fake findings.
const (
	testCLIVersion = "2.1.330"
	testCLITooOld  = "2.1.100"
)

var testCLIPath = filepath.Join(string(filepath.Separator)+"opt", "claude-test", "bin", "claude")

func codedCLI(code string, params map[string]any) error {
	return model.Errorf(code, params, errors.New("wire text that quotes the CLI: student.cli-test@example.invalid"))
}

// The account view in every state the wire reports: the fields the page
// reads, nothing more; the error's provider is the provider's name; the
// wire's params are left as they were; every code and param is cataloged.
func TestClaudeCLIAuthViewStates(t *testing.T) {
	e, f := newCLIEnv(t)
	v := e.cliProvider("Claude CLI")
	signedOut := map[string]any{"provider": v.ID, "expired": false}
	for _, c := range []struct {
		name      string
		info      llm.CLIAuthInfo
		known     bool
		state     string
		code      string
		keys      []string // every key of the auth object
		wantParam map[string]any
	}{
		{"signed in", llm.CLIAuthInfo{State: llm.CLIAuthSignedIn, Path: testCLIPath, Version: testCLIVersion, Plan: "team", CheckedAt: time.Now()}, true,
			AuthStateSignedIn, "", []string{"state", "account_label", "cli_path", "cli_version"}, nil},
		{"signed in without a plan", llm.CLIAuthInfo{State: llm.CLIAuthSignedIn, Path: testCLIPath, Version: testCLIVersion}, true,
			AuthStateSignedIn, "", []string{"state", "cli_path", "cli_version"}, nil},
		{"signed out", llm.CLIAuthInfo{State: llm.CLIAuthNone, Path: testCLIPath, Version: testCLIVersion, Err: codedCLI(llm.CodeCLISignedOut, signedOut)}, true,
			AuthStateNone, llm.CodeCLISignedOut, []string{"state", "error", "cli_path", "cli_version"}, map[string]any{"expired": false}},
		{"expired", llm.CLIAuthInfo{State: llm.CLIAuthExpired, Path: testCLIPath, Version: testCLIVersion,
			Err: codedCLI(llm.CodeCLISignedOut, map[string]any{"provider": v.ID, "expired": true})}, true,
			AuthStateExpired, llm.CodeCLISignedOut, []string{"state", "error", "cli_path", "cli_version"}, map[string]any{"expired": true}},
		{"not installed", llm.CLIAuthInfo{State: llm.CLIAuthNotInstalled,
			Err: codedCLI(llm.CodeCLINotInstalled, map[string]any{"provider": v.ID, "extra": []model.ErrorInfo{{Code: llm.CodeCLINpmShim}}})}, true,
			AuthStateNotInstalled, llm.CodeCLINotInstalled, []string{"state", "error"}, nil},
		{"too old", llm.CLIAuthInfo{State: llm.CLIAuthNotInstalled, Path: testCLIPath, Version: testCLITooOld,
			Err: codedCLI(llm.CodeCLITooOld, map[string]any{"provider": v.ID, "version": testCLITooOld, "min_version": claudecli.MinVersion})}, true,
			AuthStateNotInstalled, llm.CodeCLITooOld, []string{"state", "error", "cli_path", "cli_version"}, map[string]any{"version": testCLITooOld}},
		{"wrong billing", llm.CLIAuthInfo{State: llm.CLIAuthWrongBilling, Path: testCLIPath, BillingVars: []string{"ANTHROPIC_API_KEY"},
			Err: codedCLI(llm.CodeCLIWrongBilling, map[string]any{"provider": v.ID, "auth_method": "unknown", "vars": []string{"ANTHROPIC_API_KEY"},
				"extra": []model.ErrorInfo{{Code: llm.CodeCLIBillingVars, Params: map[string]any{"vars": []string{"ANTHROPIC_API_KEY"}}}}})}, true,
			AuthStateWrongBilling, llm.CodeCLIWrongBilling, []string{"state", "error", "cli_path"}, map[string]any{"auth_method": "unknown"}},
		{"crashed", llm.CLIAuthInfo{State: llm.CLIAuthError, Path: testCLIPath,
			Err: codedCLI(llm.CodeCLICrashed, map[string]any{"role": "", "retries": 0, "provider": v.ID})}, true,
			AuthStateError, llm.CodeCLICrashed, []string{"state", "error", "cli_path"}, nil},
		{"incompatible", llm.CLIAuthInfo{State: llm.CLIAuthError, Path: testCLIPath, Version: testCLIVersion,
			Err: codedCLI(llm.CodeCLIIncompatible, map[string]any{"provider": v.ID, "version": testCLIVersion})}, true,
			AuthStateError, llm.CodeCLIIncompatible, []string{"state", "error", "cli_path", "cli_version"}, nil},
		{"uncoded", llm.CLIAuthInfo{State: llm.CLIAuthError, Err: errors.New("x")}, true,
			AuthStateError, llm.CodeCLICrashed, []string{"state", "error"}, nil},
		{"not known", llm.CLIAuthInfo{}, false, AuthStateError, CodeCLIChecking, []string{"state", "error"}, nil},
	} {
		if c.known {
			f.set(v.ID, c.info)
		} else {
			f.forget(v.ID)
		}
		raw := e.rawAuth(v.ID)
		var keys []string
		for k := range raw {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		want := slices.Clone(c.keys)
		slices.Sort(want)
		if !slices.Equal(keys, want) {
			t.Errorf("%s: keys %v, want %v", c.name, keys, want)
		}
		a := e.provider(v.ID).Auth
		var acc ProviderAccountView
		e.call("GET", "/api/providers/"+v.ID+"/account", nil, http.StatusOK, &acc)
		for _, got := range []ProviderAuthView{*a, acc.Auth} {
			if got.State != c.state {
				t.Errorf("%s: state %s, want %s", c.name, got.State, c.state)
			}
			if c.state == AuthStateSignedIn {
				if got.Error != nil || got.AccountLabel != c.info.Plan || got.CLIPath != testCLIPath || got.CLIVersion != testCLIVersion {
					t.Errorf("%s: %+v", c.name, got)
				}
				continue
			}
			if got.Error == nil || got.Error.Code != c.code || got.AccountLabel != "" || got.Since != "" || got.PlanUsage != nil {
				t.Errorf("%s: %+v (error %+v)", c.name, got, got.Error)
				continue
			}
			if got.CLIPath != c.info.Path || got.CLIVersion != c.info.Version {
				t.Errorf("%s: cli %q %q", c.name, got.CLIPath, got.CLIVersion)
			}
			if c.code == CodeCLIChecking {
				if len(got.Error.Params) != 0 {
					t.Errorf("checking with params: %+v", got.Error)
				}
			} else if got.Error.Params["provider"] != "Claude CLI" {
				t.Errorf("%s: provider param %v", c.name, got.Error.Params["provider"])
			}
			for k, want := range c.wantParam {
				if fmt.Sprint(got.Error.Params[k]) != fmt.Sprint(want) {
					t.Errorf("%s: param %s = %v, want %v", c.name, k, got.Error.Params[k], want)
				}
			}
			if got.Error.Detail != "" {
				t.Errorf("%s: the wire's text reached the view: %q", c.name, got.Error.Detail)
			}
			wantKnownCode(t, c.name, got.Error)
		}
		// the wire's params are not changed
		var ce *model.CodedError
		if errors.As(c.info.Err, &ce) && ce.Info.Params["provider"] != nil && ce.Info.Params["provider"] != v.ID {
			t.Errorf("%s: the wire's params were changed: %+v", c.name, ce.Info.Params)
		}
		// usage page, no login, no plan windows
		if acc.Login != nil || acc.PlanUsage == nil || acc.PlanUsage.Available || acc.PlanUsage.ManageURL != resources.ClaudeUsageURL || len(acc.PlanUsage.Windows) != 0 {
			t.Errorf("%s: account %+v %+v", c.name, acc, acc.PlanUsage)
		}
		_, b := e.do("GET", "/api/providers/"+v.ID+"/account", nil)
		if strings.Contains(string(b), "example.invalid") {
			t.Errorf("%s: the wire's text reached the account: %s", c.name, b)
		}
	}
	if pv := e.provider(v.ID); pv.ManageUsageURL != resources.ClaudeUsageURL {
		t.Errorf("manage_usage_url %q", pv.ManageUsageURL)
	}
}

// wantKnownCode fails when info's code is in neither catalog (the API's or
// the back end's, knownCodes), or a param is not one of the code's ("extra"
// lists the extra sentences).
func wantKnownCode(t *testing.T, what string, info *model.ErrorInfo) {
	t.Helper()
	params, ok := knownCodes()[info.Code]
	if !ok {
		t.Errorf("%s: code %s is in no catalog", what, info.Code)
		return
	}
	for k := range info.Params {
		if k != "extra" && !slices.Contains(params, k) {
			t.Errorf("%s: param %s is not one of %s's %v", what, k, info.Code, params)
		}
	}
}

// Building the views never runs a check and never waits: the provider list,
// the account route and the diagnostics' row only ask for the last
// findings, at once, however often.
func TestClaudeCLIAuthViewNeverWaits(t *testing.T) {
	e, f := newCLIEnv(t)
	e.srv.diag.waitStartup()
	f.checkPanic = true
	v := e.cliProvider("Claude CLI")
	start := time.Now()
	for range 20 {
		e.provider(v.ID)
		e.call("GET", "/api/providers/"+v.ID+"/account", nil, http.StatusOK, nil)
		e.call("GET", "/api/settings", nil, http.StatusOK, nil)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("60 reads took %s", took)
	}
	cached, checks, forgets, _ := f.counts()
	if checks != 0 || forgets != 0 || cached < 40 {
		t.Fatalf("cached %d, checks %d, forgets %d", cached, checks, forgets)
	}
}

// The diagnostics' auth row of a CLI provider follows the backend (no
// connectivity request: startup_ping is false for the type).
func TestClaudeCLIDiagnosticsRow(t *testing.T) {
	var mu sync.Mutex
	var tested []string
	e, f := newCLIEnv(t, func(s *Server) {
		s.testConn = func(_ context.Context, p model.Provider, _ string, _ llm.ProbeBudget) llm.TestResult {
			mu.Lock()
			tested = append(tested, p.Name)
			mu.Unlock()
			return llm.TestResult{OK: true, Latency: time.Millisecond}
		}
	})
	e.srv.diag.waitStartup()
	ready, missing, out, checking := e.cliProvider("CLI ready"), e.cliProvider("CLI missing"), e.cliProvider("CLI out"), e.cliProvider("CLI checking")
	f.set(ready.ID, llm.CLIAuthInfo{State: llm.CLIAuthSignedIn, Path: testCLIPath, Version: testCLIVersion, Plan: "team"})
	f.set(missing.ID, llm.CLIAuthInfo{State: llm.CLIAuthNotInstalled, Err: codedCLI(llm.CodeCLINotInstalled, map[string]any{"provider": missing.ID})})
	f.set(out.ID, llm.CLIAuthInfo{State: llm.CLIAuthNone, Path: testCLIPath, Err: codedCLI(llm.CodeCLISignedOut, map[string]any{"provider": out.ID, "expired": false})})
	var sys System
	e.call("POST", "/api/system/recheck", nil, http.StatusOK, &sys)
	for _, c := range []struct{ name, status, detail, hint string }{
		{ready.Name, statusOK, codeAuthSignedIn, ""},
		{missing.Name, statusError, codeAuthNotInstalled, ""},
		{out.Name, statusError, codeAuthNotSignedIn, codeHintAuthSettings},
		{checking.Name, statusWarn, codeAuthUnknown, ""},
	} {
		row, i := rowNamed(sys.Checks, checkAuthPrefix+c.name)
		if i < 0 {
			t.Fatalf("no auth row for %s", c.name)
		}
		if row.Status != c.status {
			t.Errorf("%s: status %s, want %s", c.name, row.Status, c.status)
		}
		wantCheck(t, row, c.detail, c.hint)
		if _, j := rowNamed(sys.Checks, "api:"+c.name); j >= 0 {
			t.Errorf("%s has a connectivity row", c.name)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for _, n := range tested {
		if strings.HasPrefix(n, "CLI ") {
			t.Errorf("a connectivity request was sent to %s", n)
		}
	}
}

// probeRecorder replaces allowCLIOverageProbe for a test: it records the
// providers let through, and whether each still waited in the scheduler at
// that moment (the trial is allowed before ResumeProvider).
type probeRecorder struct {
	mu      sync.Mutex
	ids     []string
	waiting []bool
}

func recordProbes(t *testing.T, e *env) *probeRecorder {
	t.Helper()
	pr := &probeRecorder{}
	old := allowCLIOverageProbe
	allowCLIOverageProbe = func(id string) bool {
		_, waiting := e.sc.Pool().ProviderWaits()[id]
		pr.mu.Lock()
		pr.ids = append(pr.ids, id)
		pr.waiting = append(pr.waiting, waiting)
		pr.mu.Unlock()
		return true
	}
	t.Cleanup(func() { allowCLIOverageProbe = old })
	return pr
}

func (pr *probeRecorder) calls() ([]string, []bool) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	return append([]string(nil), pr.ids...), append([]bool(nil), pr.waiting...)
}

// "重新检测": the findings are forgotten (llm.ForgetCLIStatus: the overage
// pauses stay), the CLI asked again within the time limit; only when it is
// usable is one trial request allowed and then the provider's wait ended;
// the pages are told; the answer is the account view.
func TestClaudeCLIRecheck(t *testing.T) {
	e, f := newCLIEnv(t)
	probes := recordProbes(t, e)
	v := e.cliProvider("Claude CLI")
	other := e.cliProvider("Claude CLI 2")
	f.set(v.ID, llm.CLIAuthInfo{State: llm.CLIAuthNone, Path: testCLIPath, Err: codedCLI(llm.CodeCLISignedOut, map[string]any{"provider": v.ID, "expired": false})})
	f.set(other.ID, llm.CLIAuthInfo{State: llm.CLIAuthSignedIn, Path: testCLIPath, Version: testCLIVersion})
	if !e.sc.Pool().NoteProviderWait(sched.ProviderAuth(v.ID, errors.New("signed out"))) {
		t.Fatal("no wait registered")
	}
	r := openSSE(t, e.ts.URL+"/api/events")
	waitClients(t, e.hub, 1)

	// still signed out: the wait stays, no trial
	f.mu.Lock()
	f.next = llm.CLIAuthInfo{State: llm.CLIAuthNone, Path: testCLIPath, Version: testCLIVersion,
		Err: codedCLI(llm.CodeCLISignedOut, map[string]any{"provider": v.ID, "expired": false})}
	f.mu.Unlock()
	var acc ProviderAccountView
	e.call("POST", "/api/providers/"+v.ID+"/cli/recheck", nil, http.StatusOK, &acc)
	if acc.Auth.State != AuthStateNone || acc.Auth.Error == nil || acc.Auth.Error.Params["provider"] != v.Name || acc.Wait == nil ||
		acc.Wait.WaitingFor != model.WaitProviderAuth || acc.PlanUsage == nil || acc.PlanUsage.ManageURL != resources.ClaudeUsageURL {
		t.Fatalf("still signed out: %+v %+v", acc.Auth, acc.Wait)
	}
	r.next(3*time.Second, changedProvider(v.ID))
	if _, checks, forgets, _ := f.counts(); checks != 1 || forgets != 1 {
		t.Fatalf("checks %d, forgets %d", checks, forgets)
	}
	if ids, _ := probes.calls(); len(ids) != 0 {
		t.Fatalf("a trial was allowed for an unusable CLI: %v", ids)
	}
	// the other provider's findings were forgotten too: "checking", told
	if a := e.provider(other.ID).Auth; a.Error == nil || a.Error.Code != CodeCLIChecking {
		t.Fatalf("other provider: %+v", a)
	}

	// signed in in a terminal: usable, one trial allowed while it still
	// waited, then the wait ends
	f.mu.Lock()
	f.next = llm.CLIAuthInfo{State: llm.CLIAuthSignedIn, Path: testCLIPath, Version: testCLIVersion, Plan: "team"}
	f.mu.Unlock()
	acc = ProviderAccountView{}
	e.call("POST", "/api/providers/"+v.ID+"/cli/recheck", nil, http.StatusOK, &acc)
	if acc.Auth.State != AuthStateSignedIn || acc.Auth.AccountLabel != "team" || acc.Auth.CLIVersion != testCLIVersion || acc.Wait != nil {
		t.Fatalf("signed in: %+v %+v", acc.Auth, acc.Wait)
	}
	if _, waiting := e.sc.Pool().ProviderWaits()[v.ID]; waiting {
		t.Fatal("the provider still waits after a usable recheck")
	}
	if ids, waiting := probes.calls(); !slices.Equal(ids, []string{v.ID}) || !slices.Equal(waiting, []bool{true}) {
		t.Fatalf("trials %v (waiting then: %v), want one for %s before the resume", ids, waiting, v.ID)
	}
	r.next(3*time.Second, changedProvider(v.ID))
	r.next(3*time.Second, changedProvider(other.ID))

	// the CLI does not answer in time: 200 with what is known (checking), no
	// trial, the wait stays
	old := cliRecheckTimeout
	cliRecheckTimeout = 200 * time.Millisecond
	t.Cleanup(func() { cliRecheckTimeout = old })
	e.sc.Pool().NoteProviderWait(sched.ProviderAuth(v.ID, errors.New("signed out")))
	f.mu.Lock()
	f.slow = true
	f.mu.Unlock()
	start := time.Now()
	acc = ProviderAccountView{}
	e.call("POST", "/api/providers/"+v.ID+"/cli/recheck", nil, http.StatusOK, &acc)
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("a recheck that timed out took %s", took)
	}
	if acc.Auth.State != AuthStateError || acc.Auth.Error == nil || acc.Auth.Error.Code != CodeCLIChecking || acc.Wait == nil {
		t.Fatalf("timed out: %+v %+v", acc.Auth, acc.Wait)
	}
	if ids, _ := probes.calls(); len(ids) != 1 {
		t.Fatalf("a trial was allowed after a timeout: %v", ids)
	}
}

// The recheck's time limit is 25 s (two probes of 10 s at most each, and
// their start).
func TestClaudeCLIRecheckTimeout(t *testing.T) {
	if cliRecheckTimeout != 25*time.Second {
		t.Fatalf("cliRecheckTimeout %s", cliRecheckTimeout)
	}
}

// Two rechecks of the same provider at once: the CLI is asked once, the
// second waits for the first one's result; one trial, one resume; both
// answer the account view.
func TestClaudeCLIRecheckSharesARunningOne(t *testing.T) {
	e, f := newCLIEnv(t)
	probes := recordProbes(t, e)
	v := e.cliProvider("Claude CLI")
	gate := make(chan struct{})
	f.mu.Lock()
	f.gate = gate
	f.next = llm.CLIAuthInfo{State: llm.CLIAuthSignedIn, Path: testCLIPath, Version: testCLIVersion}
	f.mu.Unlock()
	type result struct {
		status int
		acc    ProviderAccountView
	}
	results := make(chan result, 2)
	post := func() {
		res, b := e.do("POST", "/api/providers/"+v.ID+"/cli/recheck", nil)
		var acc ProviderAccountView
		_ = json.Unmarshal(b, &acc)
		results <- result{res.StatusCode, acc}
	}
	go post()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, checks, _, _ := f.counts(); checks == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first recheck did not reach the CLI")
		}
		time.Sleep(5 * time.Millisecond)
	}
	go post()
	time.Sleep(100 * time.Millisecond) // the second one waits for the first
	close(gate)
	for range 2 {
		select {
		case r := <-results:
			if r.status != http.StatusOK || r.acc.Auth.State != AuthStateSignedIn {
				t.Errorf("recheck: %d %+v", r.status, r.acc.Auth)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a recheck did not answer")
		}
	}
	if _, checks, forgets, _ := f.counts(); checks != 1 || forgets != 1 {
		t.Fatalf("checks %d, forgets %d: the second recheck ran the CLI again", checks, forgets)
	}
	if ids, _ := probes.calls(); len(ids) != 1 {
		t.Fatalf("trials %v, want one", ids)
	}
	// one that waits gives up with its own context, without an answer
	b := f.backend()
	b.rechecks = map[string]*cliRecheck{v.ID: {done: make(chan struct{})}}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, answered, led := b.recheck(ctx, v.ID); answered || led {
		t.Fatalf("a waiter that gave up: answered %v, led %v", answered, led)
	}
	// a running one whose caller went away is not taken over: the waiter
	// runs its own
	f2 := newFakeCLIWire(t)
	f2.next = llm.CLIAuthInfo{State: llm.CLIAuthSignedIn}
	b2 := f2.backend()
	gone := &cliRecheck{done: make(chan struct{}), cancelled: true}
	b2.rechecks = map[string]*cliRecheck{v.ID: gone}
	go func() {
		time.Sleep(20 * time.Millisecond)
		b2.mu.Lock()
		delete(b2.rechecks, v.ID)
		b2.mu.Unlock()
		close(gone.done)
	}()
	if info, answered, led := b2.recheck(context.Background(), v.ID); !answered || !led || info.State != llm.CLIAuthSignedIn {
		t.Fatalf("after a cancelled one: %+v answered %v led %v", info, answered, led)
	}
}

func changedProvider(id string) func(sseFrame) bool {
	return func(f sseFrame) bool {
		var ev ChangedEvent
		return f.event == "changed" && json.Unmarshal([]byte(f.data), &ev) == nil && ev.Kind == "provider_auth" && ev.ID == id
	}
}

// The refusals of "重新检测": a type that does not sign in with the CLI,
// a provider that is gone, a build without the backend; no scheduler is no
// error.
func TestClaudeCLIRecheckRefusals(t *testing.T) {
	e, f := newCLIEnv(t)
	f.checkPanic = true
	gpt := e.chatgptProvider("ChatGPT")
	for _, id := range []string{gpt.ID, e.apiKeyProvider().ID} {
		info := e.callErrInfo("POST", "/api/providers/"+id+"/cli/recheck", nil, http.StatusConflict)
		if info.Code != codeCapabilityUnavailable || info.Params["capability"] != capRecheck {
			t.Errorf("%s: %+v", id, info)
		}
	}
	if info := e.callErrInfo("POST", "/api/providers/nope/cli/recheck", nil, http.StatusNotFound); info.Code != "provider.not_found" {
		t.Errorf("gone: %+v", info)
	}
	for _, m := range []string{"GET", "PUT", "DELETE"} {
		if info := e.callErrInfo(m, "/api/providers/"+gpt.ID+"/cli/recheck", nil, http.StatusNotFound); info.Code != "api.not_found" {
			t.Errorf("%s: %+v", m, info)
		}
	}
	if _, checks, forgets, _ := f.counts(); checks != 0 || forgets != 0 {
		t.Fatalf("a refused recheck ran: checks %d, forgets %d", checks, forgets)
	}

	// no backend: 503, and the placeholder view
	bare := newSubEnv(t, newFakeSubs())
	v := bare.cliProvider("Claude CLI")
	if info := bare.callErrInfo("POST", "/api/providers/"+v.ID+"/cli/recheck", nil, http.StatusServiceUnavailable); info.Code != "server.unavailable" ||
		info.Params["service"] != "claude_cli" {
		t.Errorf("no backend: %+v", info)
	}

	// no scheduler: the recheck answers, nothing to resume
	nosched, f2 := newCLIEnv(t, func(s *Server) { s.sc = nil })
	w := nosched.cliProvider("Claude CLI")
	f2.next = llm.CLIAuthInfo{State: llm.CLIAuthSignedIn, Path: testCLIPath, Version: testCLIVersion}
	var acc ProviderAccountView
	nosched.call("POST", "/api/providers/"+w.ID+"/cli/recheck", nil, http.StatusOK, &acc)
	if acc.Auth.State != AuthStateSignedIn || acc.Wait != nil {
		t.Fatalf("no scheduler: %+v", acc)
	}
}

// testCLIExe is an existing executable file for the path setting (this
// test binary: a .exe on Windows); nothing runs it.
func testCLIExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(exe)
}

// cliDesk is a desktop-mode env with the fake wire's backend; its requests
// carry the access token, as the desktop shell adds it.
type cliDesk struct {
	*env
	f *fakeCLIWire
}

func newCLIDesktop(t *testing.T) *cliDesk {
	t.Helper()
	e := newDesktopEnv(t, &DesktopOptions{Token: testToken})
	f := newFakeCLIWire(t)
	e.srv.SetAuthBackend(model.AuthCLILogin, f.backend())
	return &cliDesk{env: e, f: f}
}

// send sends a JSON request with the token; it returns the status and body.
func (d *cliDesk) send(method, path string, body any) (int, []byte) {
	d.t.Helper()
	var b []byte
	if body != nil {
		var err error
		if b, err = json.Marshal(body); err != nil {
			d.t.Fatal(err)
		}
	}
	res, out := d.doHeaders(method, path, b, map[string]string{TokenHeader: testToken})
	return res.StatusCode, out
}

// put is PUT /api/settings/claude-cli: the status, the settings (2xx) and
// the raw body.
func (d *cliDesk) put(body any) (int, ClaudeCLISettings, []byte) {
	d.t.Helper()
	status, b := d.send("PUT", "/api/settings/claude-cli", body)
	var s ClaudeCLISettings
	if status < 300 {
		if err := json.Unmarshal(b, &s); err != nil {
			d.t.Fatalf("settings %s: %v", b, err)
		}
	}
	return status, s, b
}

// grant registers executable picks as the desktop main process does after the
// single-file program dialog (POST /api/app/path-grants with the grant header).
func (d *cliDesk) grant(paths ...string) {
	d.t.Helper()
	b, _ := json.Marshal(map[string]any{"paths": paths, "kind": "executable"})
	res, out := d.doHeaders("POST", "/api/app/path-grants", b, map[string]string{TokenHeader: testToken, PathGrantHeader: pathGrantSecret(testToken)})
	if res.StatusCode != http.StatusNoContent {
		d.t.Fatalf("grant: %d %s", res.StatusCode, out)
	}
}

// granted reports whether p has an unused executable pick.
func (d *cliDesk) granted(p string) bool {
	g := d.srv.grants
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.m[executableGrantKey(p)] != nil
}

func (d *cliDesk) cliProvider(name string) ProviderView {
	d.t.Helper()
	status, b := d.send("POST", "/api/providers", map[string]any{"name": name, "type": model.ProviderClaudeCLI})
	var v ProviderView
	if status != http.StatusCreated || json.Unmarshal(b, &v) != nil {
		d.t.Fatalf("create: %d %s", status, b)
	}
	return v
}

// wantErr checks a refusal's status and code, and that it carries no
// params and no detail (one answer whatever the reason).
func wantErr(t *testing.T, what string, status int, b []byte, wantStatus int, code string) {
	t.Helper()
	var eb ErrorBody
	if status != wantStatus || json.Unmarshal(b, &eb) != nil || eb.Error.Code != code || len(eb.Error.Params) != 0 || eb.Error.Detail != "" {
		t.Errorf("%s: %d %s, want %d %s without params or detail", what, status, b, wantStatus, code)
	}
}

// Desktop mode: a new path is taken only with the file dialog's grant
// (used up; not another path's), never inside the data directory, and only
// when it is a native executable; every refusal of a granted or lexically
// bad path is the same answer, its reason in the log; without a grant
// nothing on disk is looked at (an existing and a missing path get the same
// answer, and no link is followed); a path equal to the stored one needs
// no grant; nothing is written when the path is refused.
func TestClaudeCLISettingsDesktopPathGrant(t *testing.T) {
	logs := logCapture(t)
	d := newCLIDesktop(t)
	var evals []string
	var evalMu sync.Mutex
	d.srv.evalSymlinks = func(p string) (string, error) {
		evalMu.Lock()
		evals = append(evals, p)
		evalMu.Unlock()
		return filepath.EvalSymlinks(p)
	}
	evalCount := func() int {
		evalMu.Lock()
		defer evalMu.Unlock()
		return len(evals)
	}
	exe := testCLIExe(t)
	v := d.cliProvider("Claude CLI")
	d.f.set(v.ID, llm.CLIAuthInfo{State: llm.CLIAuthSignedIn, Path: testCLIPath, Version: testCLIVersion})

	// granted: stored, the grant used up, the providers checked again
	d.grant(exe)
	status, s, b := d.put(map[string]any{"path": "  " + exe + "  "})
	if status != http.StatusOK || s.Path != exe || s.IgnoreEnv || s.PathAuto != "" || d.set.ClaudeCLIPath() != exe {
		t.Fatalf("granted: %d %s", status, b)
	}
	if d.granted(exe) {
		t.Fatal("the grant was not used up")
	}
	if _, _, _, warmed := d.f.counts(); !slices.Equal(warmed, []string{v.ID}) {
		t.Fatalf("warmed %v", warmed)
	}
	// the same path again (and the switch): no grant needed, nothing checked
	before := evalCount()
	if status, s, b := d.put(map[string]any{"path": exe, "ignore_env": true}); status != http.StatusOK || s.Path != exe || !s.IgnoreEnv {
		t.Fatalf("unchanged path: %d %s", status, b)
	}
	if evalCount() != before {
		t.Fatal("an unchanged path was looked at")
	}
	// cleared: no grant needed; then the path again without a grant: refused
	if status, s, b := d.put(map[string]any{"path": ""}); status != http.StatusOK || s.Path != "" || !s.IgnoreEnv || s.PathAuto != testCLIPath {
		t.Fatalf("cleared: %d %s", status, b)
	}

	// without a grant: nothing on disk is looked at — an existing and a
	// missing file get the same answer; a grant of another path is no grant
	other := filepath.Join(t.TempDir(), "claude-other.exe")
	d.grant(other)
	missing := filepath.Join(t.TempDir(), "missing", filepath.Base(exe))
	before = evalCount()
	var answers [][]byte
	for _, p := range []string{exe, missing, strings.ToUpper(exe[:1]) + exe[1:] + "x"} {
		status, _, b := d.put(map[string]any{"path": p, "ignore_env": false})
		wantErr(t, "not granted "+p, status, b, http.StatusForbidden, CodeClaudeCLIPathNotGranted)
		answers = append(answers, b)
	}
	if !bytes.Equal(answers[0], answers[1]) || !bytes.Equal(answers[1], answers[2]) {
		t.Errorf("not granted: different answers %s / %s / %s", answers[0], answers[1], answers[2])
	}
	if evalCount() != before {
		t.Fatalf("a path without a grant was looked at: %v", evals)
	}
	if !d.granted(other) {
		t.Fatal("another path's grant was used")
	}
	if d.set.ClaudeCLIPath() != "" || !d.set.ClaudeCLIIgnoreEnv() {
		t.Fatalf("a refused PUT wrote: %q %v", d.set.ClaudeCLIPath(), d.set.ClaudeCLIIgnoreEnv())
	}

	// granted but not usable — inside the data directory, a folder, a missing
	// file, npm's launcher — and lexically bad paths: one answer, the reason
	// in the log, the grant given back
	inData := filepath.Join(d.cfg.DataDir, filepath.Base(exe))
	dir := t.TempDir()
	refused := []string{inData, dir, missing}
	if runtime.GOOS == "windows" {
		shim := filepath.Join(t.TempDir(), "claude.cmd")
		if err := os.WriteFile(shim, []byte("@echo off\r\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		refused = append(refused, shim)
	}
	var invalid [][]byte
	for _, p := range refused {
		d.grant(p)
		status, _, b := d.put(map[string]any{"path": p, "ignore_env": false})
		wantErr(t, "granted "+p, status, b, http.StatusBadRequest, CodeClaudeCLIPathInvalid)
		invalid = append(invalid, b)
		if !d.granted(p) {
			t.Errorf("%s: the grant of a refused request was not given back", p)
		}
	}
	for _, p := range []string{"claude", filepath.Join("relative", "claude"), `\\server\share\claude.exe`, "https://example.invalid/claude",
		"C:\\x\x00claude.exe", "/" + strings.Repeat("a", 5000)} {
		status, _, b := d.put(map[string]any{"path": p, "ignore_env": false})
		wantErr(t, "lexical "+p, status, b, http.StatusBadRequest, CodeClaudeCLIPathInvalid)
		invalid = append(invalid, b)
	}
	for _, b := range invalid[1:] {
		if !bytes.Equal(b, invalid[0]) {
			t.Errorf("refusals differ: %s / %s", invalid[0], b)
		}
	}
	for _, why := range []string{"inside the data directory", "refused the chosen CLI path", "did not grant"} {
		if !strings.Contains(logs.String(), why) {
			t.Errorf("the log has no %q", why)
		}
	}
	if d.set.ClaudeCLIPath() != "" || !d.set.ClaudeCLIIgnoreEnv() {
		t.Fatalf("a refused PUT wrote: %q %v", d.set.ClaudeCLIPath(), d.set.ClaudeCLIIgnoreEnv())
	}
	if status, b := d.send("PUT", "/api/settings/claude-cli", "not an object"); status != http.StatusBadRequest || errCode(t, b) != "request.bad_json" {
		t.Errorf("bad json: %d %s", status, b)
	}
}

// Web mode (no desktop shell, so no file dialog and no grant): a new path
// is refused with its own code, nothing written; clearing it, a path equal
// to the stored one and the switch work; path_auto comes from the findings;
// a change has every CLI provider checked again and their pages told.
func TestClaudeCLISettingsWebMode(t *testing.T) {
	ctx := context.Background()
	e, f := newCLIEnv(t)
	exe := testCLIExe(t)
	call := func(method string, body any) ClaudeCLISettings {
		t.Helper()
		var s ClaudeCLISettings // a new value each time (path_auto is omitted when empty)
		e.call(method, "/api/settings/claude-cli", body, http.StatusOK, &s)
		return s
	}
	if s := call("GET", nil); s != (ClaudeCLISettings{}) {
		t.Fatalf("defaults: %+v", s)
	}
	if _, b := e.do("GET", "/api/settings/claude-cli", nil); string(b) != "{\"path\":\"\",\"ignore_env\":false}\n" {
		t.Fatalf("defaults: %s", b)
	}
	v := e.cliProvider("Claude CLI")
	f.set(v.ID, llm.CLIAuthInfo{State: llm.CLIAuthSignedIn, Path: testCLIPath, Version: testCLIVersion})
	if s := call("GET", nil); s.PathAuto != testCLIPath || s.Path != "" {
		t.Fatalf("path_auto: %+v", s)
	}
	r := openSSE(t, e.ts.URL+"/api/events")
	waitClients(t, e.hub, 1)

	for _, body := range []map[string]any{{"path": exe}, {"path": exe, "ignore_env": true}, {"path": "relative"}} {
		res, b := e.do("PUT", "/api/settings/claude-cli", body)
		wantErr(t, fmt.Sprint(body), res.StatusCode, b, http.StatusForbidden, CodeClaudeCLIPathDesktopOnly)
	}
	if e.set.ClaudeCLIPath() != "" || e.set.ClaudeCLIIgnoreEnv() {
		t.Fatalf("a refused PUT wrote: %q %v", e.set.ClaudeCLIPath(), e.set.ClaudeCLIIgnoreEnv())
	}
	if s := call("PUT", map[string]any{"ignore_env": true}); !s.IgnoreEnv || s.Path != "" {
		t.Fatalf("switch: %+v", s)
	}
	r.next(3*time.Second, changedProvider(v.ID))
	if _, _, _, warmed := f.counts(); !slices.Equal(warmed, []string{v.ID}) {
		t.Fatalf("warmed %v", warmed)
	}
	// nothing, or the same values: nothing changes, nothing is checked
	call("PUT", map[string]any{})
	call("PUT", map[string]any{"path": "", "ignore_env": true})
	if _, _, _, warmed := f.counts(); len(warmed) != 1 {
		t.Fatalf("warmed %v, want one check", warmed)
	}
	// a path chosen in the desktop application: kept when sent back,
	// cleared on request
	if err := e.set.SetClaudeCLIPath(ctx, exe); err != nil {
		t.Fatal(err)
	}
	if s := call("PUT", map[string]any{"path": exe, "ignore_env": false}); s.Path != exe || s.IgnoreEnv {
		t.Fatalf("the stored path sent back: %+v", s)
	}
	if s := call("PUT", map[string]any{"path": "   "}); s.Path != "" || e.set.ClaudeCLIPath() != "" || s.PathAuto != testCLIPath {
		t.Fatalf("cleared: %+v", s)
	}
	f.forget(v.ID) // "checking": no path_auto
	if s := call("GET", nil); s.PathAuto != "" {
		t.Fatalf("path_auto while checking: %+v", s)
	}
	if info := e.callErrInfo("PUT", "/api/settings/claude-cli", "not an object", http.StatusBadRequest); info.Code != "request.bad_json" {
		t.Errorf("bad json: %+v", info)
	}
}

// Without CLI providers or without the backend a change runs no check.
func TestClaudeCLISettingsWithoutProvidersOrBackend(t *testing.T) {
	e, f := newCLIEnv(t)
	e.call("PUT", "/api/settings/claude-cli", map[string]any{"ignore_env": true}, http.StatusOK, nil)
	if _, _, _, warmed := f.counts(); len(warmed) != 0 {
		t.Fatalf("warmed %v without a CLI provider", warmed)
	}
	bare := newSubEnv(t, newFakeSubs())
	bare.cliProvider("Claude CLI")
	var s ClaudeCLISettings
	bare.call("PUT", "/api/settings/claude-cli", map[string]any{"ignore_env": true}, http.StatusOK, &s)
	if !s.IgnoreEnv || s.PathAuto != "" {
		t.Fatalf("without the backend: %+v", s)
	}
}

// The three routes are /api/ routes like the others: in desktop mode they
// need the access token, and a request another site's page sent is refused
// in both modes.
func TestClaudeCLIRoutesProtected(t *testing.T) {
	body := []byte(`{"ignore_env":true}`)
	desk := newCLIDesktop(t)
	desk.f.checkPanic = true
	v := desk.cliProvider("Claude CLI")
	routes := []struct {
		method, path string
		body         []byte
	}{
		{"POST", "/api/providers/" + v.ID + "/cli/recheck", nil},
		{"GET", "/api/settings/claude-cli", nil},
		{"PUT", "/api/settings/claude-cli", body},
	}
	for _, rt := range routes {
		res, b := desk.doWith(rt.method, rt.path, rt.body, "", "")
		if res.StatusCode != http.StatusUnauthorized || errCode(t, b) != "auth.token_required" {
			t.Errorf("desktop %s %s without the token: %d %s", rt.method, rt.path, res.StatusCode, b)
		}
		res, b = desk.doWith(rt.method, rt.path, rt.body, testToken[:63]+"0", "")
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("desktop %s %s with a wrong token: %d %s", rt.method, rt.path, res.StatusCode, b)
		}
		for _, site := range []string{"cross-site", "same-site"} {
			res, b = desk.doHeaders(rt.method, rt.path, rt.body, map[string]string{TokenHeader: testToken, "Sec-Fetch-Site": site, "Origin": "http://evil.example"})
			if res.StatusCode != http.StatusForbidden || errCode(t, b) != "app.cross_site" {
				t.Errorf("desktop %s %s %s: %d %s", rt.method, rt.path, site, res.StatusCode, b)
			}
		}
		res, b = desk.doWith(rt.method, rt.path, rt.body, testToken, "evil.example:80")
		if res.StatusCode != http.StatusForbidden || errCode(t, b) != "auth.bad_host" {
			t.Errorf("desktop %s %s with another host: %d %s", rt.method, rt.path, res.StatusCode, b)
		}
	}
	if desk.set.ClaudeCLIIgnoreEnv() {
		t.Fatal("a refused request wrote the switch")
	}
	if res, b := desk.doHeaders("PUT", "/api/settings/claude-cli", body, map[string]string{TokenHeader: testToken, "Sec-Fetch-Site": "same-origin"}); res.StatusCode != http.StatusOK {
		t.Fatalf("own page with the token: %d %s", res.StatusCode, b)
	}

	// web mode: no token, the same cross-site checks
	web, wf := newCLIEnv(t)
	wf.checkPanic = true
	w := web.cliProvider("Claude CLI")
	for _, rt := range []struct {
		method, path string
		body         []byte
	}{{"POST", "/api/providers/" + w.ID + "/cli/recheck", nil}, {"PUT", "/api/settings/claude-cli", body}} {
		for _, h := range []map[string]string{{"Sec-Fetch-Site": "cross-site"}, {"Sec-Fetch-Site": "same-site"}, {"Origin": "http://evil.example"}, {"Origin": "null"}} {
			res, b := web.doHeaders(rt.method, rt.path, rt.body, h)
			if res.StatusCode != http.StatusForbidden || errCode(t, b) != "app.cross_site" {
				t.Errorf("web %s %s %v: %d %s", rt.method, rt.path, h, res.StatusCode, b)
			}
		}
	}
	if res, b := web.doHeaders("GET", "/api/settings/claude-cli", nil, map[string]string{"Sec-Fetch-Site": "cross-site"}); res.StatusCode != http.StatusForbidden {
		t.Errorf("web GET cross-site: %d %s", res.StatusCode, b)
	}
	if web.set.ClaudeCLIIgnoreEnv() {
		t.Fatal("a refused request wrote the switch")
	}
}

// The views and the log never carry an account's e-mail or organization:
// the plan's name is the only label, and the diagnostics' text has none.
func TestClaudeCLIViewsCarryNoAccount(t *testing.T) {
	logs := logCapture(t)
	e, f := newCLIEnv(t)
	v := e.cliProvider("Claude CLI")
	f.set(v.ID, llm.CLIAuthInfo{State: llm.CLIAuthNone, Path: testCLIPath,
		Err: codedCLI(llm.CodeCLISignedOut, map[string]any{"provider": v.ID, "expired": false})})
	var sys System
	e.call("POST", "/api/system/recheck", nil, http.StatusOK, &sys)
	_, list := e.do("GET", "/api/providers", nil)
	_, acc := e.do("GET", "/api/providers/"+v.ID+"/account", nil)
	sysJSON, _ := json.Marshal(sys)
	for _, s := range []string{string(list), string(acc), string(sysJSON), logs.String(), fmt.Sprintf("%v %+v %#v", e.provider(v.ID).Auth, *e.provider(v.ID).Auth, *e.provider(v.ID).Auth)} {
		if strings.Contains(s, "example.invalid") {
			t.Errorf("an account's e-mail reached a view or the log: %s", s)
		}
	}
}

// WaitAuthView (for a caller that may wait, such as the diagnostics) runs
// the wire's preflight and answers its result; when its context ends first
// it answers what AuthView knows.
func TestClaudeCLIWaitAuthView(t *testing.T) {
	f := newFakeCLIWire(t)
	b := f.backend()
	p := model.Provider{ID: "cli-1", Name: "Claude CLI", Type: model.ProviderClaudeCLI}
	f.next = llm.CLIAuthInfo{State: llm.CLIAuthSignedIn, Path: testCLIPath, Version: testCLIVersion, Plan: "pro"}
	if a := b.WaitAuthView(context.Background(), p); a.State != AuthStateSignedIn || a.AccountLabel != "pro" || a.CLIPath != testCLIPath {
		t.Fatalf("waited: %+v", a)
	}
	if a := b.AuthView(context.Background(), p); a.State != AuthStateSignedIn {
		t.Fatalf("the views after the wait: %+v", a)
	}
	f.slow = true
	f.forget(p.ID)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if a := b.WaitAuthView(ctx, p); a.Error == nil || a.Error.Code != CodeCLIChecking {
		t.Fatalf("timed out: %+v", a)
	}
	if _, checks, _, _ := f.counts(); checks != 0 {
		t.Fatalf("WaitAuthView ran a fresh check (%d)", checks)
	}
	if len(f.waits) != 2 {
		t.Fatalf("waits %v", f.waits)
	}
}
