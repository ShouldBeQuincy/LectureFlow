// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

// The fake Claude Code CLI of this package's tests: the test binary itself
// (the technique of internal/claudecli's tests). When LFLLM_FAKE_CLAUDE_DIR
// names a directory, TestMain plays the CLI instead of running the tests:
// it appends what it was given to calls.log there and follows the script of
// the command it was started as:
//
//	claude --version      version-<n>.txt, else version.txt, else "2.1.330 (Claude Code)"
//	claude auth status    auth-<n>.txt, else auth.txt, else a subscription sign-in
//	claude -p …           run-<n>.txt, else run.txt, else exit 3
//
// n counts the invocations of that command, from 1. Script directives, one
// per line ("#" starts a comment; the scripts of
// internal/claudecli/testdata/scripts work as they are):
//
//	stdout <text>      write text and "\n" to stdout
//	stderr <text>      write text and "\n" to stderr
//	replay <file>      copy a file to stdout (absolute, or relative to the directory)
//	replaylines <file> <from> <to>
//	                   copy lines from..to (1-based) of a file to stdout
//	sleep <duration>   sleep (at most 30 s)
//	ticks <n> <dur>    n stream_event lines, dur apart (n <= 1000, dur <= 5 s)
//	hang               sleep 60 s, then exit 0 (the tests end it long before)
//	exit <code>        exit with code
//
// No real CLI is ever run by these tests: TestMain points the wire at a
// path that does not exist until a test configures the fake (useFakeCLI).
const envFakeClaudeDir = "LFLLM_FAKE_CLAUDE_DIR"

func TestMain(m *testing.M) {
	if os.Getenv(fixtureVersionMask) == "1" {
		os.Exit(printFixtureVersionMask())
	}
	if dir := os.Getenv(envFakeClaudeDir); dir != "" {
		os.Exit(runFakeClaude(dir))
	}
	ConfigureCLI(noCLIRuntime())
	os.Exit(m.Run())
}

// noCLIRuntime is the wire's runtime between tests: a CLI path that does not
// exist, so that nothing reaches a real Claude Code CLI on this machine.
func noCLIRuntime() CLIRuntime {
	name := "claude"
	if runtime.GOOS == "windows" {
		name = "claude.exe"
	}
	missing := filepath.Join(os.TempDir(), "lectureflow-llm-tests-no-claude", name)
	return CLIRuntime{PathOverride: func() string { return missing }}
}

// fakeCLICall is one line of calls.log.
type fakeCLICall struct {
	Kind   string   `json:"kind"` // version | auth | run
	Args   []string `json:"args"`
	Stdin  string   `json:"stdin"`
	System string   `json:"system"`
	Cwd    string   `json:"cwd"`
	APIKey bool     `json:"api_key"` // ANTHROPIC_API_KEY was in its environment
	PID    int      `json:"pid"`
	At     int64    `json:"at"` // when it started (Unix nanoseconds)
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
	rec := fakeCLICall{Kind: kind, Args: args, PID: os.Getpid(), At: time.Now().UnixNano()}
	rec.Cwd, _ = os.Getwd()
	_, rec.APIKey = os.LookupEnv("ANTHROPIC_API_KEY")
	if kind == "run" {
		b, _ := io.ReadAll(io.LimitReader(os.Stdin, 11<<20))
		rec.Stdin = string(b)
		for i, a := range args {
			if a == "--system-prompt-file" && i+1 < len(args) {
				b, _ := os.ReadFile(args[i+1])
				rec.System = string(b)
			}
		}
	}
	logPath := filepath.Join(dir, "calls.log")
	n := 1
	if old, err := os.ReadFile(logPath); err == nil {
		for _, line := range strings.Split(string(old), "\n") {
			var c fakeCLICall
			if json.Unmarshal([]byte(line), &c) == nil && c.Kind == kind {
				n++
			}
		}
	}
	line, _ := json.Marshal(rec)
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake: log:", err)
		return 3
	}
	_, werr := f.Write(append(line, '\n'))
	if cerr := f.Close(); werr != nil || cerr != nil {
		return 3
	}

	script := ""
	for _, name := range []string{fmt.Sprintf("%s-%d.txt", kind, n), kind + ".txt"} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			script = string(b)
			break
		}
	}
	if script == "" {
		switch kind {
		case "version":
			script = "stdout 2.1.330 (Claude Code)\n"
		case "auth":
			script = `stdout {"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty","subscriptionType":"team"}` + "\n"
		default:
			script = "stderr fake: no run script\nexit 3\n"
		}
	}
	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()
	for _, line := range strings.Split(strings.ReplaceAll(script, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
			continue
		}
		cmd, arg, _ := strings.Cut(line, " ")
		switch cmd {
		case "stdout":
			if _, err := out.WriteString(arg + "\n"); err != nil {
				return 4
			}
		case "stderr":
			fmt.Fprintln(os.Stderr, arg)
		case "replay":
			p := arg
			if !filepath.IsAbs(p) {
				p = filepath.Join(dir, p)
			}
			b, err := os.ReadFile(p)
			if err != nil {
				fmt.Fprintln(os.Stderr, "fake: replay:", err)
				return 3
			}
			if _, err := out.Write(b); err != nil {
				return 4
			}
		case "replaylines":
			f := strings.Fields(arg)
			if len(f) != 3 {
				return 3
			}
			from, err1 := strconv.Atoi(f[1])
			to, err2 := strconv.Atoi(f[2])
			b, err3 := os.ReadFile(f[0])
			if err1 != nil || err2 != nil || err3 != nil || from < 1 || to < from {
				fmt.Fprintln(os.Stderr, "fake: replaylines:", arg)
				return 3
			}
			lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
			for i := from; i <= to && i <= len(lines); i++ {
				if _, err := out.WriteString(lines[i-1] + "\n"); err != nil {
					return 4
				}
			}
		case "sleep":
			d, err := time.ParseDuration(arg)
			if err != nil {
				return 3
			}
			out.Flush()
			time.Sleep(min(d, 30*time.Second))
		case "ticks":
			nStr, durStr, _ := strings.Cut(arg, " ")
			n, err1 := strconv.Atoi(nStr)
			d, err2 := time.ParseDuration(durStr)
			if err1 != nil || err2 != nil || n > 1000 {
				return 3
			}
			for i := 0; i < n; i++ {
				if _, err := out.WriteString(`{"type":"stream_event","event":{"type":"ping"}}` + "\n"); err != nil {
					return 4
				}
				if out.Flush() != nil {
					return 4
				}
				time.Sleep(min(d, 5*time.Second))
			}
		case "hang":
			out.Flush()
			time.Sleep(60 * time.Second)
			return 0
		case "exit":
			code, err := strconv.Atoi(arg)
			if err != nil {
				return 3
			}
			out.Flush()
			return code
		default:
			fmt.Fprintln(os.Stderr, "fake: unknown directive", cmd)
			return 3
		}
	}
	return 0
}

// ---------- helpers ----------

// fakeCLI is one test's fake CLI: its script directory and the wire's
// directories.
type fakeCLI struct {
	t          *testing.T
	dir        string // scripts and calls.log
	work, temp string
	exe        string
	// bg is CLIRuntime.Background (cancelBackground ends it; the test's
	// cleanup does too, and waits for the background checks).
	bg               context.Context
	cancelBackground context.CancelFunc
}

// useFakeCLI makes the wire run the fake (as the user's chosen path), with
// empty working and temporary directories, and a clean state (no cached
// preflight, no readiness verdicts, no rate limits, no pauses); everything
// is put back after the test, once the background checks have ended. Tests
// that use it must not run in parallel (the wire's state and the
// environment are process-wide).
func useFakeCLI(t *testing.T) *fakeCLI {
	t.Helper()
	root := t.TempDir()
	f := &fakeCLI{t: t, dir: filepath.Join(root, "fake"), work: filepath.Join(root, "cwd"), temp: filepath.Join(root, "tmp")}
	for _, d := range []string{f.dir, f.work, f.temp} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f.exe = exe
	t.Setenv(envFakeClaudeDir, f.dir)
	// The machine's own billing and routing variables stay out of the
	// fake's environment (a test that wants one sets it).
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		u := strings.ToUpper(k)
		if k != "" && (strings.HasPrefix(u, "ANTHROPIC_") || u == "CLAUDE_CODE_OAUTH_TOKEN" || strings.HasPrefix(u, "CLAUDE_CODE_USE_")) {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
	f.bg, f.cancelBackground = context.WithCancel(context.Background())
	resetCLIState()
	ConfigureCLI(CLIRuntime{WorkDir: f.work, TempDir: f.temp, PathOverride: func() string { return exe }, Background: f.bg})
	t.Cleanup(func() {
		f.cancelBackground()
		if !WaitCLIBackground(15 * time.Second) {
			t.Error("the background checks did not end")
		}
		ConfigureCLI(noCLIRuntime())
		resetCLIState()
	})
	return f
}

// configure replaces the runtime's functions (the directories, the fake's
// path and the background context stay).
func (f *fakeCLI) configure(ignoreKey, allowOverage func(string) bool) {
	exe := f.exe
	ConfigureCLI(CLIRuntime{WorkDir: f.work, TempDir: f.temp, PathOverride: func() string { return exe },
		IgnoreEnvAPIKey: ignoreKey, AllowOverage: allowOverage, Background: f.bg})
}

// resetCLIState forgets everything the wire keeps between requests (not
// while background checks run: the caller has waited for them).
func resetCLIState() {
	s := cliRT
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status, s.limits, s.overage = nil, nil, nil
	s.ready, s.pending = nil, nil
}

// script writes the script of a command ("run", "run-2", "auth", "version").
func (f *fakeCLI) script(name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name+".txt"), []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// scriptFile uses one of internal/claudecli/testdata/scripts as a script.
func (f *fakeCLI) scriptFile(name, file string) {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "claudecli", "testdata", "scripts", file))
	if err != nil {
		f.t.Fatal(err)
	}
	f.script(name, string(b))
}

// replay makes a command replay one of internal/claudecli/testdata/real (a
// recorded stream of the real CLI) and exit with code.
func (f *fakeCLI) replay(name, sample string, code int) {
	f.t.Helper()
	abs, err := filepath.Abs(filepath.Join("..", "claudecli", "testdata", "real", sample))
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := os.Stat(abs); err != nil {
		f.t.Fatal(err)
	}
	f.script(name, fmt.Sprintf("replay %s\nexit %d\n", abs, code))
}

// replayLines is replay for lines from..to (1-based) of the sample.
func (f *fakeCLI) replayLines(name, sample string, from, to, code int) {
	f.t.Helper()
	abs, err := filepath.Abs(filepath.Join("..", "claudecli", "testdata", "real", sample))
	if err != nil {
		f.t.Fatal(err)
	}
	if strings.ContainsAny(abs, " \t") {
		f.t.Fatalf("the sample's path has a space: %s", abs) // replaylines splits on spaces
	}
	f.script(name, fmt.Sprintf("replaylines %s %d %d\nexit %d\n", abs, from, to, code))
}

// calls are the fake's invocations so far.
func (f *fakeCLI) calls() []fakeCLICall {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, "calls.log"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	var out []fakeCLICall
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var c fakeCLICall
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			f.t.Fatalf("calls.log: %v", err)
		}
		out = append(out, c)
	}
	return out
}

// kinds lists the commands the fake was started as, in order.
func (f *fakeCLI) kinds() []string {
	var k []string
	for _, c := range f.calls() {
		k = append(k, c.Kind)
	}
	return k
}

// runs are the inference runs among the calls.
func (f *fakeCLI) runs() []fakeCLICall {
	var r []fakeCLICall
	for _, c := range f.calls() {
		if c.Kind == "run" {
			r = append(r, c)
		}
	}
	return r
}

// waitRun waits until the fake has been started as a run.
func (f *fakeCLI) waitRun(d time.Duration) bool { return f.waitRuns(1, d) }

// waitRuns waits until the fake has recorded n runs (a run killed early may
// write its record a moment after the wire gave up on it) and reports
// whether it has.
func (f *fakeCLI) waitRuns(n int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if len(f.runs()) >= n {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// argValue is the value after flag in args ("" when absent); present
// reports the flag.
func argValue(args []string, flag string) (value string, present bool) {
	for i, a := range args {
		if a == flag {
			if i+1 < len(args) {
				return args[i+1], true
			}
			return "", true
		}
	}
	return "", false
}

// cliStore turns the providers named in ids into claude_cli providers as
// the settings service reads them: the settings validation does not accept
// the type yet, so the provider is stored as an OpenAI one and read back as
// the Claude Code CLI (no base_url, no key).
type cliStore struct {
	db.Store
	ids map[string]bool
}

func (s cliStore) ListProviders(ctx context.Context) ([]model.Provider, error) {
	ps, err := s.Store.ListProviders(ctx)
	for i := range ps {
		if s.ids[ps[i].ID] {
			ps[i].Type, ps[i].BaseURL, ps[i].APIKey = model.ProviderClaudeCLI, "", ""
		}
	}
	return ps, err
}

// cliTestClient is an HTTPClient in settings mode with one claude_cli
// provider "Sub", an API pool that records rate feedback, the subscription
// recorder the wire reports to (sub), the old wires' cost recorder (budget:
// the CLI wire must never call it), a backoff that does not wait (rec) and
// a call log in logDir.
type cliTestClient struct {
	c      *HTTPClient
	st     db.Store
	set    *settings.Service
	p      model.Provider
	pool   *feedbackPool
	sub    *fakeSubRecorder
	budget *costRecorder
	rec    *recorder
	logDir string
}

// subs are the usage records the wire sent so far.
func (tc *cliTestClient) subs() []SubscriptionUsage { return tc.sub.all() }

// noBudget fails when the wire reported to the daily budget's recorders.
func (tc *cliTestClient) noBudget(t *testing.T) {
	t.Helper()
	if n := len(tc.budget.reqs) + len(tc.budget.all()); n != 0 {
		t.Errorf("the daily budget's recorders got %d calls", n)
	}
}

func newCLITestClient(t *testing.T) *cliTestClient {
	t.Helper()
	ctx := context.Background()
	st, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.SetKV(ctx, model.KVSettingsImported, "1")
	base, err := settings.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	stored := addProvider(t, base, "Sub", model.ProviderOpenAI, "http://127.0.0.1:9", testKey)
	set := settings.New(cliStore{Store: st, ids: map[string]bool{stored.ID: true}}, nil)
	if err := set.Load(ctx); err != nil {
		t.Fatal(err)
	}
	set.Config().DataDir = t.TempDir()
	p, ok := set.Provider(stored.ID)
	if !ok || p.Type != model.ProviderClaudeCLI || p.Caps().Wire != model.WireCLIStream {
		t.Fatalf("provider %+v", p)
	}
	tc := &cliTestClient{st: st, set: set, p: p, pool: &feedbackPool{}, sub: &fakeSubRecorder{}, budget: &costRecorder{cost: 0.25, price: true},
		rec: &recorder{}, logDir: t.TempDir()}
	tc.c = NewWithSettings(set, tc.pool, tc.budget, tc.logDir, nil)
	tc.c.SetSubscriptionRecorder(tc.sub)
	tc.c.Sleep = tc.rec.sleep
	t.Cleanup(func() { tc.c.CloseLogs() })
	return tc
}

// ctx is a context whose requests go to the provider with mdl and effort.
func (tc *cliTestClient) ctx(mdl, effort string) context.Context {
	return WithTarget(context.Background(), model.LLMSnapshot{ProviderID: tc.p.ID, ProviderName: tc.p.Name, Model: mdl,
		Params: model.RoleParams{Effort: effort}})
}

// records are the call log's records so far.
func (tc *cliTestClient) records(t *testing.T) []callRecord {
	t.Helper()
	var out []callRecord
	files, _ := filepath.Glob(filepath.Join(tc.logDir, callsPrefix+"*"+callLogExt))
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var r callRecord
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			out = append(out, r)
		}
	}
	return out
}

// logText is everything in the log folder.
func (tc *cliTestClient) logText(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	entries, _ := os.ReadDir(tc.logDir)
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(tc.logDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		b.Write(data)
	}
	return b.String()
}
