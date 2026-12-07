// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"lectureflow/internal/procutil"
)

const (
	// MaxUserBytes caps Request.User: the CLI's documented stdin limit is
	// 10 MB, taken here as 10,000,000 bytes (the smaller reading).
	MaxUserBytes = 10_000_000
	// maxTurns caps Request.MaxTurns.
	maxTurns = 3
	// maxSchemaBytes caps Request.Schema (it is a command-line argument;
	// Windows command lines end at 32,767 characters).
	maxSchemaBytes = 16 << 10
	// waitDelay bounds how long the CLI's pipes may stay open after it ended
	// or was killed (exec.Cmd.WaitDelay).
	waitDelay = 2 * time.Second
	// defaultResultGrace is how long the CLI may keep running after its
	// result line before it is ended (the answer is complete by then).
	defaultResultGrace = 5 * time.Second
	// tempPattern names the system prompt files and cwdPattern the
	// per-run working directories (SweepTemp removes these and nothing
	// else).
	tempPattern = "lfclaude-sys-*.txt"
	cwdPattern  = "lfclaude-cwd-*"
)

// Causes of the run's context.
var (
	errTimeout     = errors.New("claudecli: the run timed out")
	errIdle        = errors.New("claudecli: no output within the idle timeout")
	errAborted     = errors.New("claudecli: the output was refused")
	errAfterResult = errors.New("claudecli: the CLI kept running after its result")
)

// Run runs one inference with the CLI and returns its answer. A failure of
// the CLI is a *Error (KindOf), with the last rate limit state the CLI
// reported (Error.Limits) however it ended; a Request that cannot be used
// is ErrInvalidRequest (nothing started); when ctx ends first, Run returns
// ctx.Err(), or a *Canceled that wraps it with that state when the CLI had
// reported one. Without IgnoreEnvAPIKey, a billing / routing variable in
// the environment (BillingVarsIn) is KindWrongBilling before anything
// starts. The system prompt's temporary file and the run's working
// directory are removed however the run ends; the CLI's process tree is
// ended within a few seconds of a cancellation, Timeout or IdleTimeout.
func Run(ctx context.Context, r Request) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if err := r.normalize(); err != nil {
		return Response{}, err
	}
	if r.Env == nil {
		r.Env = os.Environ()
	}
	if !r.IgnoreEnvAPIKey {
		if names := BillingVarsIn(r.Env); len(names) > 0 {
			for i, n := range names {
				names[i] = token(n)
			}
			return Response{}, &Error{Kind: KindWrongBilling,
				Detail: "the environment sets " + strings.Join(names, ", ") + ", which would take the CLI off the subscription"}
		}
	}
	if len(r.User) > MaxUserBytes {
		return Response{}, &Error{Kind: KindInputTooLarge,
			Detail: fmt.Sprintf("the user part is %d bytes; the CLI accepts at most %d", len(r.User), MaxUserBytes)}
	}
	sys, err := writeTemp(r.TempDir, r.System)
	if err != nil {
		return Response{}, fmt.Errorf("claudecli: write the system prompt file: %w", err)
	}
	defer removeTemp(sys)
	cwd, err := os.MkdirTemp(r.WorkDir, cwdPattern)
	if err != nil {
		return Response{}, fmt.Errorf("claudecli: create the working directory: %w", err)
	}
	defer removeDir(cwd)
	return run(ctx, r, sys, cwd)
}

// reModel / reEffort: what may be passed as --model / --effort (a value
// starting with "-" would be read as an option).
var (
	reModel  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@/\[\]-]{0,127}$`)
	reEffort = regexp.MustCompile(`^[a-z]{1,16}$`)
)

// normalize checks r and makes its paths absolute; Schema is compacted,
// MaxTurns brought into 1..3.
func (r *Request) normalize() error {
	if err := checkExecutable(r.Path); err != nil {
		return err
	}
	if !reModel.MatchString(r.Model) {
		return invalid("the model name is empty or not a model name")
	}
	if r.Effort != "" && !reEffort.MatchString(r.Effort) {
		return invalid("the effort level is not a level name")
	}
	if strings.TrimSpace(r.System) == "" {
		// The CLI's own system prompt would be used (an agent prompt with
		// the machine's details): the caller always has one of its own.
		return invalid("the system prompt is empty")
	}
	if len(r.Schema) > 0 {
		var buf bytes.Buffer
		if err := json.Compact(&buf, r.Schema); err != nil {
			return invalid("the JSON schema is not valid JSON")
		}
		if buf.Len() == 0 || buf.Bytes()[0] != '{' {
			return invalid("the JSON schema is not a JSON object")
		}
		if buf.Len() > maxSchemaBytes {
			return invalid("the JSON schema is longer than %d bytes", maxSchemaBytes)
		}
		r.Schema = buf.Bytes()
	}
	r.MaxTurns = min(max(r.MaxTurns, 1), maxTurns)
	if r.Timeout < 0 || r.IdleTimeout < 0 {
		return invalid("a timeout is negative")
	}
	var err error
	if r.WorkDir, err = existingDir(r.WorkDir, "working directory"); err != nil {
		return err
	}
	if r.TempDir, err = existingDir(r.TempDir, "temporary directory"); err != nil {
		return err
	}
	if within(r.TempDir, r.WorkDir) {
		return invalid("the temporary directory must not be the working directory or inside it")
	}
	return nil
}

// checkExecutable: an absolute path (no PATH lookup, never the current
// directory); on Windows a .exe (a .cmd / .bat / .ps1 shim would run
// through cmd.exe or PowerShell, whose quoting the arguments do not
// survive).
func checkExecutable(path string) error {
	// Reject network and device namespaces before looking at the filesystem.
	if strings.HasPrefix(strings.ReplaceAll(path, `\`, "/"), "//") {
		return invalid("the CLI must be a local executable file")
	}
	if path == "" || !filepath.IsAbs(path) {
		return invalid("the CLI path is empty or not absolute")
	}
	if runtime.GOOS == "windows" {
		switch ext := strings.ToLower(filepath.Ext(path)); ext {
		case ".exe":
		case ".cmd", ".bat", ".ps1":
			return &Error{Kind: KindUnsupportedInstall, Detail: "the CLI found is an npm shim (" + ext + "); install the native build of Claude Code"}
		default:
			return &Error{Kind: KindUnsupportedInstall, Detail: "the CLI path is not a .exe; install the native build of Claude Code"}
		}
	}
	return nil
}

func existingDir(dir, what string) (string, error) {
	if dir == "" {
		return "", invalid("no %s", what)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", invalid("the %s: %v", what, err)
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return "", invalid("the %s does not exist", what)
	}
	if !fi.IsDir() {
		return "", invalid("the %s is not a directory", what)
	}
	return abs, nil
}

// within reports whether path is dir or inside it (case-insensitively on
// Windows).
func within(path, dir string) bool {
	p, d := filepath.Clean(path), filepath.Clean(dir)
	if runtime.GOOS == "windows" {
		p, d = strings.ToLower(p), strings.ToLower(d)
	}
	rel, err := filepath.Rel(d, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// args are the CLI's arguments (design note §4, "子进程的参数"):
//
//	-p --output-format stream-json --verbose --include-partial-messages
//	--model <Model> [--effort <Effort>] --system-prompt-file <file>
//	--tools "" --disallowedTools "mcp__*" --strict-mcp-config
//	--safe-mode --disable-slash-commands --no-session-persistence
//	--permission-prompts none --max-turns <N> [--json-schema <Schema>]
//
// --tools "" removes every built-in tool; --disallowedTools "mcp__*" and
// --strict-mcp-config keep MCP tools out; --safe-mode turns off CLAUDE.md,
// skills, plugins, hooks and auto-memory (--setting-sources "" does not
// turn off the user's plugins and hooks, seen with 2.1.328); --permission-
// prompts none denies anything that would ask (needs 2.1.259, MinVersion).
// Not --bare: it never reads the subscription login.
func (r *Request) args(systemFile string) []string {
	a := []string{"-p", "--output-format", "stream-json", "--verbose", "--include-partial-messages",
		"--model", r.Model}
	if r.Effort != "" {
		a = append(a, "--effort", r.Effort)
	}
	a = append(a, "--system-prompt-file", systemFile,
		"--tools", "", "--disallowedTools", "mcp__*", "--strict-mcp-config",
		"--safe-mode", "--disable-slash-commands", "--no-session-persistence",
		"--permission-prompts", "none", "--max-turns", strconv.Itoa(r.MaxTurns))
	if len(r.Schema) > 0 {
		a = append(a, "--json-schema", string(r.Schema))
	}
	return a
}

// watchdog holds the run's timers: the idle timer, restarted by every line
// until the result arrives, and the grace timer started by the result.
type watchdog struct {
	cancel context.CancelCauseFunc
	idle   time.Duration
	grace  time.Duration

	mu         sync.Mutex
	idleTimer  *time.Timer
	graceTimer *time.Timer
	resulted   bool
	stopped    bool
}

// newWatchdog starts the idle timer (idle 0 = none).
func newWatchdog(cancel context.CancelCauseFunc, idle, grace time.Duration) *watchdog {
	w := &watchdog{cancel: cancel, idle: idle, grace: grace}
	if idle > 0 {
		w.idleTimer = time.AfterFunc(idle, func() { cancel(errIdle) })
	}
	return w
}

// activity: a line arrived (the idle timer restarts, unless the result is
// in).
func (w *watchdog) activity() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.idleTimer != nil && !w.resulted && !w.stopped {
		w.idleTimer.Reset(w.idle)
	}
}

// result: the result line arrived; the idle timer stops for good and the
// CLI gets grace to end by itself.
func (w *watchdog) result() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.resulted || w.stopped {
		return
	}
	w.resulted = true
	if w.idleTimer != nil {
		w.idleTimer.Stop()
	}
	cancel := w.cancel
	w.graceTimer = time.AfterFunc(w.grace, func() { cancel(errAfterResult) })
}

// stop stops both timers for good.
func (w *watchdog) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	if w.idleTimer != nil {
		w.idleTimer.Stop()
	}
	if w.graceTimer != nil {
		w.graceTimer.Stop()
	}
}

// run starts the CLI in cwd and reads its answer.
func run(ctx context.Context, r Request, systemFile, cwd string) (Response, error) {
	base, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	runCtx := base
	var testDeadline <-chan time.Time
	if r.Timeout > 0 {
		if r.timeoutStart == nil {
			var stop context.CancelFunc
			runCtx, stop = context.WithTimeoutCause(base, r.Timeout, errTimeout)
			defer stop()
		} else {
			deadline := make(chan time.Time, 1)
			testDeadline = deadline
			finished := make(chan struct{})
			defer close(finished)
			go func() {
				select {
				case <-r.timeoutStart:
				case <-finished:
					return
				}
				at := time.Now().Add(r.Timeout)
				timer := time.NewTimer(r.Timeout)
				defer timer.Stop()
				select {
				case <-timer.C:
					deadline <- at
					cancel(errTimeout)
				case <-finished:
				}
			}()
		}
	}
	grace := r.resultGrace
	if grace <= 0 {
		grace = defaultResultGrace
	}
	wd := newWatchdog(cancel, r.IdleTimeout, grace)
	defer wd.stop()

	p := &parser{
		schema:   len(r.Schema) > 0,
		onFirst:  r.OnFirstEvent,
		observe:  r.observe,
		activity: wd.activity,
		resulted: wd.result,
		stopProc: func() { cancel(errAborted) },
	}
	stderr := &tailBuffer{n: stderrTailBytes}
	cmd := exec.CommandContext(runCtx, r.Path, r.args(systemFile)...)
	cmd.Dir = cwd
	cmd.Env = CleanEnv(r.Env, r.IgnoreEnvAPIKey)
	cmd.Stdin = strings.NewReader(r.User)
	cmd.Stdout = p
	cmd.Stderr = stderr
	cmd.WaitDelay = waitDelay
	tree := newTree(cmd)
	var proc *procutil.Process
	waited := false
	defer func() {
		if proc != nil && !waited { // includes a panic in start reporting
			_ = tree.kill()
			_ = cmd.Wait()
			tree.cleanup()
		}
	}()
	create := func() error {
		var err error
		proc, err = procutil.Start(cmd, procutil.Tied)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			switch cause := context.Cause(runCtx); {
			case errors.Is(cause, errTimeout):
				return &Error{Kind: KindTimeout, Detail: "the run timed out before the CLI started"}
			case errors.Is(cause, errIdle):
				return &Error{Kind: KindIdleTimeout, Detail: "the idle timeout passed before the CLI started"}
			}
			return startError(err)
		}
		tree.started(proc)
		return nil
	}
	var err error
	if r.StartProcess != nil {
		err = r.StartProcess(create)
	} else {
		err = create()
	}
	if err != nil {
		return Response{}, err
	}
	if proc == nil {
		return Response{}, invalid("the process creator did not start the CLI")
	}
	werr := cmd.Wait()
	waited = true
	wd.stop()
	peak := proc.Usage().PeakMemory
	tree.cleanup()
	p.flush()

	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		// Cancelled: still the rate limit state read so far (it may say the
		// run drew on paid overage), with the cancellation's error.
		if l := p.limits.clone(); l != nil {
			return Response{}, &Canceled{Err: err, Limits: l}
		}
		return Response{}, err
	}
	if resp, err, ok := p.verdict(); ok {
		resp.peakMemory = peak
		return resp, err
	}
	version := p.version
	switch cause := context.Cause(runCtx); {
	case errors.Is(cause, errTimeout):
		// How long before the timeout the last line of the answer came:
		// counted to the deadline, not to now (ending the process took a
		// moment).
		since := time.Duration(-1)
		deadline, ok := runCtx.Deadline()
		if testDeadline != nil {
			select {
			case deadline = <-testDeadline:
				ok = true
			default:
			}
		}
		if ok && !p.lastOutputAt.IsZero() {
			since = max(deadline.Sub(p.lastOutputAt), 0)
		}
		return Response{}, &Error{Kind: KindTimeout, Detail: fmt.Sprintf("no result within %s", r.Timeout), CLIVersion: version,
			Limits: p.limits.clone(), Answering: p.answering, SinceOutput: since}
	case errors.Is(cause, errIdle):
		return Response{}, &Error{Kind: KindIdleTimeout, Detail: fmt.Sprintf("no output from the CLI for %s", r.IdleTimeout), CLIVersion: version, Limits: p.limits.clone()}
	}
	return Response{}, noResult(werr, stderr.String(), p.junk, version, p.limits.clone())
}

// noResult classifies a CLI that ended without a result line; limits is
// the last rate limit state it reported (nil: none), as on every *Error.
func noResult(werr error, stderr string, junk int, version string, limits *Limits) error {
	code, signaled := 0, false
	if werr != nil {
		var ee *exec.ExitError
		switch {
		case errors.As(werr, &ee):
			code = ee.ExitCode()
			signaled = code < 0
		case errors.Is(werr, exec.ErrWaitDelay):
		default:
			code = -1
		}
	}
	if code != 0 || signaled {
		if opt, ok := unknownOption(stderr); ok {
			d := "the CLI does not accept one of LectureFlow's options"
			if opt != "" {
				d = "the CLI does not accept the option " + opt
			}
			return &Error{Kind: KindIncompatible, Detail: d + "; update Claude Code or LectureFlow", CLIVersion: version, Limits: limits}
		}
		d := fmt.Sprintf("the CLI exited with code %d without a result", code)
		if signaled {
			d = "the CLI was ended by a signal without a result"
		}
		if s := stderrDetail(stderr); s != "" {
			d += "; stderr: " + s
		}
		return &Error{Kind: KindCrashed, Detail: d, CLIVersion: version, Limits: limits}
	}
	d := "the CLI exited without a result"
	if junk > 0 {
		d += fmt.Sprintf(" (%d line(s) of its output were not stream-json)", junk)
	}
	return &Error{Kind: KindBadOutput, Detail: d, CLIVersion: version, Limits: limits}
}

// startError classifies a CLI that could not be started: missing is
// KindNotInstalled, anything else (access denied, out of resources) is
// KindStartFailed with the redacted system error.
func startError(err error) error {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, exec.ErrNotFound) {
		return &Error{Kind: KindNotInstalled, Detail: "the CLI executable was not found"}
	}
	return &Error{Kind: KindStartFailed, Detail: "the CLI could not be started: " + stderrDetail(err.Error())}
}

// writeTemp writes content to a new file in dir (UTF-8 as given, no BOM;
// mode 0600 where the system has modes) and returns its path.
func writeTemp(dir, content string) (string, error) {
	f, err := os.CreateTemp(dir, tempPattern)
	if err != nil {
		return "", err
	}
	name := f.Name()
	_, werr := io.WriteString(f, content)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr != nil {
		removeTemp(name)
		return "", werr
	}
	return name, nil
}

// removeTemp removes a temporary file, retrying for a moment (Windows: the
// ended CLI may still hold it briefly).
func removeTemp(path string) {
	for i := 0; i < 30; i++ {
		err := os.Remove(path)
		if err == nil || errors.Is(err, fs.ErrNotExist) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// removeDir removes a directory this package created, retrying for a
// moment (Windows: the ended CLI's working directory may stay in use
// briefly).
func removeDir(path string) {
	for i := 0; i < 30; i++ {
		if err := os.RemoveAll(path); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// sweepMinAge is how old (by modification time) an entry must be for
// SweepTemp to remove it: another LectureFlow may be running with the same
// directories, and its runs last at most 30 minutes (the HTTP client's
// MaxAttemptTimeout).
const sweepMinAge = time.Hour

// SweepTemp removes what a crashed LectureFlow left in dir: system prompt
// files ("lfclaude-sys-*.txt", regular files) and per-run working
// directories ("lfclaude-cwd-*", real directories, with their content)
// last modified more than an hour ago (sweepMinAge); nothing else. It
// returns how many it removed. Call it at start-up, before any Run, on
// Request.TempDir and on Request.WorkDir.
func SweepTemp(dir string) (int, error) {
	if dir == "" {
		return 0, invalid("no temporary directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	n := 0
	var first error
	note := func(err error) {
		if err == nil {
			n++
		} else if first == nil {
			first = err
		}
	}
	for _, e := range entries {
		name := e.Name()
		isTemp, _ := filepath.Match(tempPattern, name)
		isCwd, _ := filepath.Match(cwdPattern, name)
		if !isTemp && !isCwd {
			continue
		}
		path := filepath.Join(dir, name)
		fi, err := os.Lstat(path)
		if err != nil || time.Since(fi.ModTime()) < sweepMinAge {
			continue
		}
		switch mode := fi.Mode(); {
		case isTemp && mode.IsRegular():
			note(os.Remove(path))
		case isCwd && mode.IsDir() && mode&(fs.ModeSymlink|fs.ModeIrregular) == 0:
			note(os.RemoveAll(path))
		}
	}
	return n, first
}
