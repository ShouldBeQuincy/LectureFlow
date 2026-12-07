// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The fake CLI: the test binary itself. When LFCLAUDECLI_FAKE_SCRIPT names a
// script, TestMain plays the Claude Code CLI instead of running the tests:
// it records what it was given (argv, environment, stdin, working
// directory, the system prompt file) in LFCLAUDECLI_FAKE_RECORD and then
// follows the script. No real CLI is ever run by these tests.
//
// Script directives, one per line ("#" starts a comment):
//
//	nostdin            (anywhere) do not read stdin before the script runs
//	stdout <text>      write text and "\n" to stdout
//	stderr <text>      write text and "\n" to stderr
//	replay <file>      copy a file to stdout (relative to the script)
//	replaylines <file> <from> <to>   copy lines from..to (1-based) of a file
//	sleep <duration>   sleep (at most 30 s)
//	ticks <n> <dur>    n stream_event lines, dur apart (n <= 1000)
//	statusticks <n> <dur>  n system/status lines, dur apart (n <= 1000)
//	bigline <bytes>    one line of that many bytes (<= 64 MiB)
//	flood <bytes>      whole short stream_event lines, at least that many bytes (<= 64 MiB)
//	spawn              start a grandchild that sleeps (its pid: <record>.child)
//	hang               sleep 60 s, then exit 0 (tests end it long before)
//	exit <code>        exit with code
//
// The end of the script exits with 0. Every loop is bounded, and a write
// error (the reader is gone) ends the fake at once.
const (
	envFakeScript  = "LFCLAUDECLI_FAKE_SCRIPT"
	envFakeRecord  = "LFCLAUDECLI_FAKE_RECORD"
	envFakeSleeper = "LFCLAUDECLI_FAKE_SLEEPER"
)

func TestMain(m *testing.M) {
	if pidFile := os.Getenv(envFakeSleeper); pidFile != "" {
		os.Exit(runSleeper(pidFile))
	}
	if script := os.Getenv(envFakeScript); script != "" {
		os.Exit(runFake(script))
	}
	os.Exit(m.Run())
}

// fakeRecord is what the fake CLI was given.
type fakeRecord struct {
	Args       []string `json:"args"`
	Env        []string `json:"env"`
	Stdin      []byte   `json:"stdin"`
	Cwd        string   `json:"cwd"`
	CwdEntries []string `json:"cwd_entries"`
	SysFile    string   `json:"sys_file"`
	SysContent []byte   `json:"sys_content"`
	SysErr     string   `json:"sys_err"`
	PID        int      `json:"pid"`
}

func runSleeper(pidFile string) int {
	if err := writeAtomic(pidFile, []byte(strconv.Itoa(os.Getpid()))); err != nil {
		return 3
	}
	time.Sleep(60 * time.Second)
	return 0
}

func writeAtomic(path string, b []byte) error {
	if err := os.WriteFile(path+".tmp", b, 0o644); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func runFake(script string) int {
	src, err := os.ReadFile(script)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake: script:", err)
		return 3
	}
	lines := strings.Split(strings.ReplaceAll(string(src), "\r\n", "\n"), "\n")
	rec := fakeRecord{Args: os.Args[1:], Env: os.Environ(), PID: os.Getpid()}
	rec.Cwd, _ = os.Getwd()
	if entries, err := os.ReadDir(rec.Cwd); err == nil {
		for _, e := range entries {
			rec.CwdEntries = append(rec.CwdEntries, e.Name())
		}
	}
	readStdin := true
	for _, l := range lines {
		if strings.TrimSpace(l) == "nostdin" {
			readStdin = false
		}
	}
	if readStdin {
		rec.Stdin, _ = io.ReadAll(io.LimitReader(os.Stdin, 11<<20))
	}
	for i, a := range rec.Args {
		if a == "--system-prompt-file" && i+1 < len(rec.Args) {
			rec.SysFile = rec.Args[i+1]
			b, err := os.ReadFile(rec.SysFile)
			if err != nil {
				rec.SysErr = err.Error()
			}
			rec.SysContent = b
		}
	}
	recPath := os.Getenv(envFakeRecord)
	if recPath != "" {
		b, _ := json.Marshal(rec)
		if err := writeAtomic(recPath, b); err != nil {
			fmt.Fprintln(os.Stderr, "fake: record:", err)
			return 3
		}
	}
	dir := filepath.Dir(script)
	out := os.Stdout
	write := func(b []byte) bool {
		_, err := out.Write(b)
		return err == nil
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
			continue
		}
		cmd, arg, _ := strings.Cut(line, " ")
		switch cmd {
		case "nostdin":
		case "replaylines":
			// <file> may hold spaces: the two numbers are the last fields.
			rest, toStr, _ := cutLast(arg)
			file, fromStr, _ := cutLast(rest)
			from, err1 := strconv.Atoi(fromStr)
			to, err2 := strconv.Atoi(toStr)
			b, err3 := os.ReadFile(file)
			if err1 != nil || err2 != nil || err3 != nil || from < 1 || to < from {
				fmt.Fprintln(os.Stderr, "fake: replaylines:", arg)
				return 3
			}
			all := strings.SplitAfter(string(b), "\n")
			if to > len(all) {
				return 3
			}
			if !write([]byte(strings.Join(all[from-1:to], ""))) {
				return 4
			}
		case "stdout":
			if !write([]byte(arg + "\n")) {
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
			if !write(b) {
				return 4
			}
		case "sleep":
			d, err := time.ParseDuration(arg)
			if err != nil {
				return 3
			}
			time.Sleep(min(d, 30*time.Second))
		case "ticks", "statusticks":
			nStr, durStr, _ := strings.Cut(arg, " ")
			n, err1 := strconv.Atoi(nStr)
			d, err2 := time.ParseDuration(durStr)
			if err1 != nil || err2 != nil || n > 1000 {
				return 3
			}
			line := `{"type":"stream_event","event":{"type":"ping"}}` + "\n"
			if cmd == "statusticks" {
				line = `{"type":"system","subtype":"status","status":"requesting"}` + "\n"
			}
			for i := 0; i < n; i++ {
				if !write([]byte(line)) {
					return 4
				}
				time.Sleep(min(d, 5*time.Second))
			}
		case "bigline", "flood":
			n, err := strconv.Atoi(arg)
			if err != nil || n > 64<<20 {
				return 3
			}
			var chunk []byte
			if cmd == "bigline" {
				chunk = bytes.Repeat([]byte("x"), 64<<10)
			} else {
				// Whole lines only: n is rounded up to a multiple of the line.
				one := []byte(`{"type":"stream_event","event":{"type":"ping"}}` + "\n")
				chunk = bytes.Repeat(one, 1024)
				n = (n + len(one) - 1) / len(one) * len(one)
			}
			for sent := 0; sent < n; {
				c := chunk
				if n-sent < len(c) {
					c = c[:n-sent]
				}
				if !write(c) {
					return 4
				}
				sent += len(c)
			}
			if cmd == "bigline" && !write([]byte("\n")) {
				return 4
			}
		case "spawn":
			if recPath == "" {
				return 3
			}
			self, err := os.Executable()
			if err != nil {
				return 3
			}
			c := exec.Command(self)
			c.Env = append(os.Environ(), envFakeSleeper+"="+recPath+".child")
			c.Stdout = os.Stdout // holds the pipe like a helper of the CLI would
			if err := c.Start(); err != nil {
				fmt.Fprintln(os.Stderr, "fake: spawn:", err)
				return 3
			}
		case "hang":
			time.Sleep(60 * time.Second)
			return 0
		case "exit":
			code, err := strconv.Atoi(arg)
			if err != nil {
				return 3
			}
			return code
		default:
			fmt.Fprintln(os.Stderr, "fake: unknown directive", cmd)
			return 3
		}
	}
	return 0
}

// cutLast splits s at its last space.
func cutLast(s string) (before, after string, ok bool) {
	i := strings.LastIndexByte(s, ' ')
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+1:], true
}

// ---- helpers for the tests ----

// testEnv is the test process's environment without billing / routing
// variables (the runner may have some; a Run would then refuse to start).
func testEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if !isBillingVar(k) {
			env = append(env, kv)
		}
	}
	return env
}

// fakeEnv is one fake CLI run's directories and files.
type fakeEnv struct {
	t      *testing.T
	dir    string
	script string
	record string
	work   string
	temp   string
}

// newFake prepares a run of the fake with an inline script.
func newFake(t *testing.T, script string) *fakeEnv {
	t.Helper()
	f := newFakeDirs(t)
	f.script = filepath.Join(f.dir, "script.txt")
	if err := os.WriteFile(f.script, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	return f
}

// newFakeFile prepares a run of the fake with testdata/scripts/<name>.
func newFakeFile(t *testing.T, name string) *fakeEnv {
	t.Helper()
	f := newFakeDirs(t)
	abs, err := filepath.Abs(filepath.Join("testdata", "scripts", name))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatal(err)
	}
	f.script = abs
	return f
}

// newFakeReplay prepares a run that replays testdata/real/<name>, writes
// stderr lines and exits with code.
func newFakeReplay(t *testing.T, name string, code int, stderr ...string) *fakeEnv {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("testdata", "real", name))
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("replay " + abs + "\n")
	for _, s := range stderr {
		b.WriteString("stderr " + s + "\n")
	}
	fmt.Fprintf(&b, "exit %d\n", code)
	return newFake(t, b.String())
}

func newFakeDirs(t *testing.T) *fakeEnv {
	t.Helper()
	dir := t.TempDir()
	f := &fakeEnv{t: t, dir: dir, record: filepath.Join(dir, "record.json"),
		work: filepath.Join(dir, "cwd"), temp: filepath.Join(dir, "tmp")}
	for _, d := range []string{f.work, f.temp} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// fakeExe is the test binary (it plays the CLI).
func fakeExe(t *testing.T) string {
	t.Helper()
	p, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeVars are the variables that make the test binary play the CLI.
func (f *fakeEnv) fakeVars() []string {
	return []string{envFakeScript + "=" + f.script, envFakeRecord + "=" + f.record}
}

// request is a Request for the fake with defaults the tests change.
func (f *fakeEnv) request() Request {
	return Request{
		Path:    fakeExe(f.t),
		Model:   "haiku",
		System:  "Reply with the single word pong.",
		User:    "ping",
		Timeout: 60 * time.Second,
		WorkDir: f.work,
		TempDir: f.temp,
		Env:     append(testEnv(), f.fakeVars()...),
	}
}

// rec reads what the fake was given (fails when it did not run).
func (f *fakeEnv) rec() fakeRecord {
	f.t.Helper()
	b, err := os.ReadFile(f.record)
	if err != nil {
		f.t.Fatalf("the fake CLI left no record: %v", err)
	}
	var r fakeRecord
	if err := json.Unmarshal(b, &r); err != nil {
		f.t.Fatal(err)
	}
	return r
}

// waitRecord waits until the fake has started (its record exists).
func (f *fakeEnv) waitRecord(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(f.record); err == nil {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// childPID waits for the fake's grandchild to report its pid.
func (f *fakeEnv) childPID(d time.Duration) int {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(f.record + ".child"); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return 0
}

// tempFiles lists what the run left: the files in its temporary directory
// and its working directories in WorkDir.
func (f *fakeEnv) tempFiles() []string {
	f.t.Helper()
	var names []string
	for _, dir := range []string{f.temp, f.work} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			f.t.Fatal(err)
		}
		for _, e := range entries {
			if dir == f.temp || strings.HasPrefix(e.Name(), "lfclaude-") {
				names = append(names, e.Name())
			}
		}
	}
	return names
}

// assertGone fails unless process pid ends within d.
func assertGone(t *testing.T, pid int, d time.Duration, what string) {
	t.Helper()
	if pid <= 0 {
		t.Fatalf("%s: no pid", what)
	}
	deadline := time.Now().Add(d)
	for processAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("%s (pid %d) is still running %s later", what, pid, d)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// mustKind fails unless err is a *Error of kind k; it returns it.
func mustKind(t *testing.T, err error, k Kind) *Error {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want %s", k)
	}
	e, ok := err.(*Error)
	if !ok {
		t.Fatalf("error %T (%v), want *Error %s", err, err, k)
	}
	if e.Kind != k {
		t.Fatalf("kind %s (%s), want %s", e.Kind, e.Detail, k)
	}
	return e
}

// run runs the fake with r under a test deadline.
func runFakeReq(t *testing.T, r Request) (Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	return Run(ctx, r)
}
