// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/claudecli"
	"lectureflow/internal/config"
	"lectureflow/internal/devices"
	"lectureflow/internal/dirperm"
	"lectureflow/internal/llm"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

// ccli-step3: the Claude Code CLI wiring of the application (claudecli.go).
// No real CLI runs here: the CLI is this test binary, which plays it when
// LFCMD_FAKE_CLAUDE_DIR names a directory (TestMain): it appends what it was
// started as to calls.log there and follows the script <kind>.txt of the
// command (version, auth, run; one directive per line: "stdout <text>",
// "sleep <duration>" (30 s at most), "exit <code>"). Without a script:
// version 2.1.330, a subscription sign-in, and a run fails (exit 3).
const envFakeClaude = "LFCMD_FAKE_CLAUDE_DIR"

func TestMain(m *testing.M) {
	if dir := os.Getenv(envFakeClaude); dir != "" {
		os.Exit(runFakeClaude(dir))
	}
	// If a filter removes the fake's selector, never dispatch CLI arguments
	// to m.Run (in particular, "auth status" is not a Go test flag).
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "auth" || os.Args[1] == "-p") {
		os.Exit(3)
	}
	os.Exit(m.Run())
}

type fakeClaudeCall struct {
	Kind     string         `json:"kind"` // version | auth | run
	Args     []string       `json:"args,omitempty"`
	Presence *configEnvBits `json:"presence,omitempty"`
}

func runFakeClaude(dir string) int {
	args := os.Args[1:]
	kind := "run"
	switch {
	case len(args) == 1 && args[0] == "--version":
		kind = "version"
	case len(args) == 2 && args[0] == "auth" && args[1] == "status":
		kind = "auth"
	}
	call := fakeClaudeCall{Kind: kind, Args: args}
	if _, err := os.Stat(filepath.Join(dir, configEnvObserve)); err == nil {
		if kind == "run" && (len(args) == 0 || args[0] != "-p") {
			return 3
		}
		call.Args, call.Presence = nil, observeConfigEnv()
	} else if !os.IsNotExist(err) {
		return 3
	}
	line, _ := json.Marshal(call)
	f, err := os.OpenFile(filepath.Join(dir, "calls.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 3
	}
	_, werr := f.Write(append(line, '\n'))
	if cerr := f.Close(); werr != nil || cerr != nil {
		return 3
	}
	script := map[string]string{
		"version": "stdout 2.1.330 (Claude Code)",
		"auth":    `stdout {"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty","subscriptionType":"team"}`,
		"run":     "exit 3",
	}[kind]
	if b, err := os.ReadFile(filepath.Join(dir, kind+".txt")); err == nil {
		script = string(b)
	}
	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()
	for _, l := range strings.Split(strings.ReplaceAll(script, "\r\n", "\n"), "\n") {
		cmd, arg, _ := strings.Cut(l, " ")
		switch cmd {
		case "stdout":
			fmt.Fprintln(out, arg)
		case "sleep":
			d, err := time.ParseDuration(arg)
			if err != nil {
				return 3
			}
			out.Flush()
			time.Sleep(min(d, 30*time.Second))
		case "exit":
			n, err := strconv.Atoi(arg)
			if err != nil {
				return 3
			}
			out.Flush()
			return n
		}
	}
	return 0
}

// cmdFakeClaude is one test's fake CLI.
type cmdFakeClaude struct {
	t        *testing.T
	dir, exe string
}

// useCmdFakeClaude prepares the fake (the test sets the application's
// claude_cli.path to f.exe) and keeps this machine's billing and routing
// variables out of the test (with one, the preflight refuses the CLI before
// running it).
func useCmdFakeClaude(t *testing.T) *cmdFakeClaude {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := &cmdFakeClaude{t: t, dir: t.TempDir(), exe: exe}
	t.Setenv(envFakeClaude, f.dir)
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		u := strings.ToUpper(k)
		if k != "" && (strings.HasPrefix(u, "ANTHROPIC_") || u == "CLAUDE_CODE_OAUTH_TOKEN" || strings.HasPrefix(u, "CLAUDE_CODE_USE_")) {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
	return f
}

func (f *cmdFakeClaude) script(kind, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, kind+".txt"), []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *cmdFakeClaude) kinds() []string {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, "calls.log"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	var k []string
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var c fakeClaudeCall
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			f.t.Fatalf("calls.log: %v", err)
		}
		k = append(k, c.Kind)
	}
	return k
}

// newCLITestApp builds the application in test mode (fake ASR, fake LLM, no
// device probes) on a new data directory, with claude_cli.path set to the
// fake when f is not nil. It is not started.
func newCLITestApp(t *testing.T, f *cmdFakeClaude) *App {
	t.Helper()
	t.Cleanup(func() { claudecli.SetConfiguredKeyVarSource(nil) })
	ctx, cancel := context.WithCancel(context.Background())
	cfg := config.Default()
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	llmtest.New(t).Configure(cfg) // never the real API
	fakeASR, err := filepath.Abs(filepath.Join("..", "..", "testdata", "fake_asr.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ASR.FakeResult = fakeASR
	app, err := buildApp(ctx, cfg, AppOptions{Devices: func(o *devices.RegistryOptions) {
		o.CUDAName = func(context.Context) (string, error) { return "", nil }
		o.Probe = func(context.Context) (*devices.OVProbe, error) {
			return &devices.OVProbe{Devices: []devices.OVDevice{}, Ignored: []devices.OVDevice{}}, nil
		}
	}})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		app.Close()
		cancel()
	})
	if f != nil {
		if err := app.Settings.SetClaudeCLIPath(ctx, f.exe); err != nil {
			t.Fatal(err)
		}
	}
	return app
}

func addCLIProvider(t *testing.T, app *App, name string, allowOverage bool) model.Provider {
	t.Helper()
	typ := model.ProviderClaudeCLI
	p, err := app.Settings.CreateProvider(context.Background(), settings.ProviderInput{Name: &name, Type: &typ, AllowPaidOverage: &allowOverage})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// waitUntil polls cond for up to 15 s.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitCLIChecks(t *testing.T) {
	t.Helper()
	if !llm.WaitCLIBackground(20 * time.Second) {
		t.Fatal("the CLI's background checks did not end within 20 s")
	}
}

// The data directory gets the CLI wire's two folders, private to the user.
func TestClaudeCLIFoldersCreated(t *testing.T) {
	app := newCLITestApp(t, nil)
	for _, name := range []string{"cwd", "tmp"} {
		d := filepath.Join(app.Cfg.DataDir, claudeCLIDir, name)
		fi, err := os.Stat(d)
		if err != nil || !fi.IsDir() {
			t.Fatalf("%s: %v", d, err)
		}
		e, err := dirperm.Check(d)
		if err != nil {
			t.Fatal(err)
		}
		if e.Exposed() {
			t.Errorf("%s is open to other accounts: %+v", d, e)
		}
	}
	work, temp := claudeCLIDirs(app.Cfg.DataDir) // again: the existing folders
	if work != filepath.Join(app.Cfg.DataDir, claudeCLIDir, "cwd") || temp != filepath.Join(app.Cfg.DataDir, claudeCLIDir, "tmp") {
		t.Fatalf("dirs %q %q", work, temp)
	}
	// a file where the folder should be: the wire's default, no error
	blocked := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocked, claudeCLIDir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if work, temp := claudeCLIDirs(blocked); work != "" || temp != "" {
		t.Fatalf("dirs over a file: %q %q", work, temp)
	}
}

// The runtime reads the settings: the chosen CLI, the switch, and each
// provider's allow_paid_overage.
func TestClaudeCLIRuntimeFromSettings(t *testing.T) {
	ctx := context.Background()
	app := newCLITestApp(t, nil)
	set := app.Settings
	allowed := addCLIProvider(t, app, "Allowed", true)
	paused := addCLIProvider(t, app, "Paused", false)
	rt := claudeCLIRuntime(set, "w", "t", ctx)
	if rt.WorkDir != "w" || rt.TempDir != "t" || rt.Background != ctx {
		t.Fatalf("runtime %+v", rt)
	}
	if rt.PathOverride() != "" || rt.IgnoreEnvAPIKey(allowed.ID) {
		t.Fatalf("defaults: %q %v", rt.PathOverride(), rt.IgnoreEnvAPIKey(allowed.ID))
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := set.SetClaudeCLIPath(ctx, exe); err != nil {
		t.Fatal(err)
	}
	if err := set.SetClaudeCLIIgnoreEnv(ctx, true); err != nil {
		t.Fatal(err)
	}
	if rt.PathOverride() != filepath.Clean(exe) || !rt.IgnoreEnvAPIKey(paused.ID) || !rt.IgnoreEnvAPIKey("any") {
		t.Fatalf("after the settings: %q %v", rt.PathOverride(), rt.IgnoreEnvAPIKey(paused.ID))
	}
	if !rt.AllowOverage(allowed.ID) || rt.AllowOverage(paused.ID) || rt.AllowOverage("missing") {
		t.Fatalf("allow overage: %v %v %v", rt.AllowOverage(allowed.ID), rt.AllowOverage(paused.ID), rt.AllowOverage("missing"))
	}
	legacy := addCLIProvider(t, app, "Legacy", false)
	legacy.Type = model.ProviderCodexCompat
	legacy.AllowOverage = true
	if err := app.Store.UpdateProvider(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if err := set.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if rt.AllowOverage(legacy.ID) {
		t.Fatal("a legacy non-CLI provider enabled CLI paid overage")
	}
	if ids := claudeCLIProviders(set); !slices.Equal(ids, sortedIDs(allowed.ID, paused.ID)) {
		t.Fatalf("providers %v", ids)
	}
}

func sortedIDs(ids ...string) []string {
	slices.Sort(ids)
	return ids
}

// Without a provider that uses the CLI, starting runs no preflight (the CLI
// is not even looked for), and neither do settings writes.
func TestClaudeCLINoProviderNoPreflight(t *testing.T) {
	f := useCmdFakeClaude(t)
	app := newCLITestApp(t, f)
	name, typ, url, key := "Other", model.ProviderOpenAI, "https://other.example.test/v1", "sk-test-not-a-real-key"
	if _, err := app.Settings.CreateProvider(context.Background(), settings.ProviderInput{Name: &name, Type: &typ, BaseURL: &url, APIKey: &key}); err != nil {
		t.Fatal(err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if warmClaudeCLI(app.Settings) {
		t.Fatal("warmClaudeCLI found a provider")
	}
	if err := app.Settings.SetClaudeCLIIgnoreEnv(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	waitCLIChecks(t)
	app.Close()
	if k := f.kinds(); len(k) != 0 {
		t.Fatalf("the CLI was run without a provider that uses it: %v", k)
	}
}

// With such a provider, starting runs one preflight in the background (no
// inference request); CredentialReady follows the preflights' verdicts,
// never waits for the CLI, and a settings change the preflight depends on
// has it checked again (other settings writes do not).
func TestClaudeCLIStartPreflightAndCredentialReady(t *testing.T) {
	ctx := context.Background()
	f := useCmdFakeClaude(t)
	app := newCLITestApp(t, f)
	p := addCLIProvider(t, app, "CLI", false)
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the start's preflight", func() bool { return len(f.kinds()) >= 2 })
	waitCLIChecks(t)
	if k := f.kinds(); !slices.Equal(k, []string{"version", "auth"}) {
		t.Fatalf("calls %v, want one preflight", k)
	}
	if !app.Settings.CredentialReady(ctx, p) {
		t.Fatal("not ready after a signed-in preflight")
	}

	// an unrelated settings write: the fresh verdict stays, nothing runs
	name, typ, url, key := "Other", model.ProviderOpenAI, "https://other.example.test/v1", "sk-test-not-a-real-key"
	if _, err := app.Settings.CreateProvider(ctx, settings.ProviderInput{Name: &name, Type: &typ, BaseURL: &url, APIKey: &key}); err != nil {
		t.Fatal(err)
	}
	if !app.Settings.CredentialReady(ctx, p) {
		t.Fatal("not ready after an unrelated write")
	}
	waitCLIChecks(t)
	if k := f.kinds(); len(k) != 2 {
		t.Fatalf("an unrelated write had the CLI checked again: %v", k)
	}

	// signed out, then the billing switch changes: the old verdict once
	// more, then "not ready"
	f.script("auth", "stdout {\"loggedIn\":false,\"authMethod\":\"none\"}\nexit 1\n")
	if err := app.Settings.SetClaudeCLIIgnoreEnv(ctx, true); err != nil {
		t.Fatal(err)
	}
	if !app.Settings.CredentialReady(ctx, p) {
		t.Fatal("the old verdict was not answered")
	}
	waitUntil(t, "not ready after signing out", func() bool { return !app.Settings.CredentialReady(ctx, p) })
	waitCLIChecks(t)
	if k := f.kinds(); !slices.Equal(k, []string{"version", "auth", "version", "auth"}) {
		t.Fatalf("calls %v", k)
	}

	// signed in again, the CLI slow to answer, and the provider edited:
	// CredentialReady answers at once — the forgotten "not ready" as true,
	// since a request's own preflight decides (llm.CLIReady) — and the
	// check confirms it
	f.script("auth", "sleep 3s\nstdout {\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"apiProvider\":\"firstParty\"}\n")
	newName := "CLI renamed"
	if _, err := app.Settings.UpdateProvider(ctx, p.ID, settings.ProviderInput{Name: &newName}); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		start := time.Now()
		ready := app.Settings.CredentialReady(ctx, p)
		if took := time.Since(start); took > 2*time.Second {
			t.Fatalf("CredentialReady took %s while the CLI was slow", took)
		}
		if !ready {
			t.Fatal("a forgotten \"not ready\" was not answered as true while the check ran")
		}
	}
	waitCLIChecks(t)
	if !app.Settings.CredentialReady(ctx, p) {
		t.Fatal("not ready after the slow check found the CLI signed in")
	}
	if k := f.kinds(); !slices.Equal(k, []string{"version", "auth", "version", "auth", "version", "auth"}) {
		t.Fatalf("calls %v", k)
	}

	waitCLIChecks(t)
	for _, k := range f.kinds() {
		if k == "run" {
			t.Fatal("an inference run was started")
		}
	}
}

// Stopping the application ends a check that hangs (its process with it).
func TestClaudeCLIShutdownEndsTheCheck(t *testing.T) {
	f := useCmdFakeClaude(t)
	f.script("auth", "sleep 30s\n")
	app := newCLITestApp(t, f)
	addCLIProvider(t, app, "CLI", false)
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the start's preflight reaching auth status", func() bool { return slices.Contains(f.kinds(), "auth") })
	start := time.Now()
	app.Close()
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("stopping took %s", took)
	}
	if !llm.WaitCLIBackground(time.Second) {
		t.Fatal("the check still runs after the stop")
	}
}
