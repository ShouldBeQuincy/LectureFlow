// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// MinVersion is the oldest CLI this package runs: the one the success
// whitelist, the stream shapes and the billing checks were verified with
// (UPSTREAM.md). --permission-prompts alone needs 2.1.259 (official CLI
// reference), but an older CLI that accepts the options may still answer
// in a shape this package refuses; "update Claude Code" is the clearer
// error.
const MinVersion = "2.1.330"

// probeTimeout bounds `claude --version` and `claude auth status` (a
// variable: a test shortens it).
var probeTimeout = 10 * time.Second

// probeOutputMax caps their stdout.
const probeOutputMax = 64 << 10

// exeName is the CLI's file name on this system.
func exeName() string {
	if runtime.GOOS == "windows" {
		return "claude.exe"
	}
	return "claude"
}

// shimExts are npm's launchers on Windows (unsupported: see checkExecutable).
var shimExts = []string{".cmd", ".bat", ".ps1"}

// Locate finds the CLI. A non-empty override (the user's setting) is the
// only candidate and is checked as given; it must be an absolute path (a
// relative one would depend on the working directory and is refused as
// KindNotInstalled). Otherwise the directories of PATH
// are searched (absolute entries only: never the current directory), then
// the official native install location (Windows
// %USERPROFILE%\.local\bin\claude.exe; elsewhere ~/.local/bin/claude). On
// Windows only claude.exe counts; when only an npm shim (claude.cmd / .bat
// / .ps1) is found the error is KindUnsupportedInstall. The private copy
// inside the Claude desktop app's data directory is never looked for.
// Errors are *Error (KindNotInstalled, KindUnsupportedInstall).
func Locate(override string) (string, error) {
	l := executableLocator{resolve: filepath.EvalSymlinks, stat: os.Stat}
	if override != "" {
		return l.candidate(override)
	}
	home, _ := os.UserHomeDir()
	return l.search(filepath.SplitList(os.Getenv("PATH")), home)
}

type executableLocator struct {
	resolve func(string) (string, error)
	stat    func(string) (os.FileInfo, error)
}

// localCLIName is purely lexical. Check the original spelling: Clean would
// lose some double-separator prefixes on Unix. Never promote a relative
// resolver result to a path on this computer.
func localCLIName(p string) bool {
	q := strings.ReplaceAll(p, "/", `\`)
	return filepath.IsAbs(p) && !strings.ContainsRune(p, 0) &&
		!strings.HasPrefix(q, `\\`) && !strings.HasPrefix(q, `\??\`)
}

func (l executableLocator) resolvedLocal(path string) (string, error) {
	p, err := l.resolve(path)
	if err != nil || !localCLIName(p) {
		return "", &Error{Kind: KindNotInstalled, Detail: "the CLI path did not resolve to a local file"}
	}
	return filepath.Clean(p), nil
}

func (l executableLocator) search(dirs []string, home string) (string, error) {
	name := exeName()
	shim := ""
	for _, dir := range dirs {
		if !localCLIName(dir) {
			continue
		}
		if p, err := l.candidate(filepath.Join(dir, name)); err == nil {
			return p, nil
		}
		if runtime.GOOS == "windows" && shim == "" {
			for _, ext := range shimExts {
				p, err := l.resolvedLocal(filepath.Join(dir, "claude"+ext))
				if err != nil {
					continue
				}
				if fi, err := l.stat(p); err == nil && fi.Mode().IsRegular() {
					shim = ext
					break
				}
			}
		}
	}
	if localCLIName(home) {
		if p, err := l.candidate(filepath.Join(home, ".local", "bin", name)); err == nil {
			return p, nil
		}
	}
	if shim != "" {
		return "", &Error{Kind: KindUnsupportedInstall,
			Detail: "only an npm shim (claude" + shim + ") was found; install the native build of Claude Code"}
	}
	return "", &Error{Kind: KindNotInstalled, Detail: "Claude Code was not found on PATH or in its native install location"}
}

// candidate checks a configured or discovered path.
func (l executableLocator) candidate(path string) (string, error) {
	if !localCLIName(path) {
		return "", &Error{Kind: KindNotInstalled, Detail: "the configured CLI path is not an absolute path"}
	}
	abs := filepath.Clean(path)
	if err := checkExecutable(abs); err != nil {
		return "", err
	}
	resolved, err := l.resolvedLocal(abs)
	if err != nil {
		return "", err
	}
	if err := checkExecutable(resolved); err != nil {
		return "", err
	}
	fi, err := l.stat(resolved)
	switch {
	case err != nil:
		return "", &Error{Kind: KindNotInstalled, Detail: "the configured CLI path does not exist"}
	case !fi.Mode().IsRegular():
		return "", &Error{Kind: KindNotInstalled, Detail: "the CLI path is not a regular file"}
	case !executableMode(fi):
		return "", &Error{Kind: KindNotInstalled, Detail: "the configured CLI path is not executable"}
	}
	return resolved, nil // callers use the checked target, not the original link
}

// executableMode: Windows decides by extension; elsewhere an execute bit.
func executableMode(fi os.FileInfo) bool {
	return runtime.GOOS == "windows" || fi.Mode().Perm()&0o111 != 0
}

// ---- version ----

// reVersionTriple finds the version in `claude --version`'s output
// ("2.1.328 (Claude Code)").
var reVersionTriple = regexp.MustCompile(`\b(\d{1,6})\.(\d{1,6})\.(\d{1,6})\b`)

// Version is VersionEnv with env nil: `claude --version` with
// CleanEnv(os.Environ(), false), cleaned like a Run's, the billing /
// routing variables kept (it reads no credential).
func Version(ctx context.Context, path string) (string, error) {
	return VersionEnv(ctx, path, nil)
}

// VersionEnv runs `claude --version` (10 s at most) with env (nil =
// os.Environ()), cleaned as AuthStatus cleans its env: by CleanEnv without
// removing the billing / routing variables unless the caller removed them.
// A caller that probes for a request passes the environment it passes to
// AuthStatus, so that every child of the request starts from the same one
// (D55). It returns the version ("2.1.328"). Errors are *Error, or
// ctx.Err().
func VersionEnv(ctx context.Context, path string, env []string) (string, error) {
	out, stderr, code, err := probe(ctx, path, env, "--version")
	if err != nil {
		return "", err
	}
	if code != 0 {
		d := fmt.Sprintf("`claude --version` exited with code %d", code)
		if s := stderrDetail(stderr); s != "" {
			d += "; stderr: " + s
		}
		return "", &Error{Kind: KindCrashed, Detail: d}
	}
	v, ok := parseVersionOutput(out)
	if !ok {
		return "", &Error{Kind: KindIncompatible, Detail: "the output of `claude --version` holds no version number"}
	}
	return v, nil
}

// parseVersionOutput returns the version of the line that names Claude Code
// ("2.1.328 (Claude Code)"), else of the first line that has one (another
// line may be a warning that holds a version of something else).
func parseVersionOutput(out []byte) (string, bool) {
	lines := strings.Split(string(out), "\n")
	for _, pass := range []bool{true, false} {
		for _, line := range lines {
			if pass && !strings.Contains(line, "(Claude Code)") {
				continue
			}
			if m := reVersionTriple.FindStringSubmatch(line); m != nil {
				return m[1] + "." + m[2] + "." + m[3], true
			}
		}
	}
	return "", false
}

// reVersionPrefix is a version at the start of a string.
var reVersionPrefix = regexp.MustCompile(`^\s*(\d{1,6})\.(\d{1,6})\.(\d{1,6})`)

// parseVersion reads "major.minor.patch" (a suffix after the patch number,
// "-beta.1" or " (Claude Code)", is ignored).
func parseVersion(s string) ([3]int, error) {
	var v [3]int
	m := reVersionPrefix.FindStringSubmatch(s)
	if m == nil {
		return v, fmt.Errorf("claudecli: %q is not a version", s)
	}
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return v, fmt.Errorf("claudecli: %q is not a version", s)
		}
		v[i] = n
	}
	return v, nil
}

// CompareVersions compares two versions by their three numbers: -1 when a
// is older than b, 0 when equal, 1 when newer.
func CompareVersions(a, b string) (int, error) {
	va, err := parseVersion(a)
	if err != nil {
		return 0, err
	}
	vb, err := parseVersion(b)
	if err != nil {
		return 0, err
	}
	for i := range va {
		switch {
		case va[i] < vb[i]:
			return -1, nil
		case va[i] > vb[i]:
			return 1, nil
		}
	}
	return 0, nil
}

// CheckVersion returns nil when v is MinVersion or newer; else a *Error
// (KindTooOld, or KindIncompatible for a value that is not a version).
func CheckVersion(v string) error {
	c, err := CompareVersions(v, MinVersion)
	if err != nil {
		return &Error{Kind: KindIncompatible, Detail: "the CLI's version could not be read"}
	}
	if c < 0 {
		return &Error{Kind: KindTooOld, CLIVersion: cleanVersion(v),
			Detail: fmt.Sprintf("Claude Code %s is too old; LectureFlow needs %s or later", cleanVersion(v), MinVersion)}
	}
	return nil
}

// ---- auth status ----

// AuthStatus runs `claude auth status` (10 s at most) with env (nil =
// os.Environ(); cleaned like a Run's environment, but the billing / routing
// variables are kept unless the caller removed them: pass
// CleanEnv(os.Environ(), true) to see what a Run with IgnoreEnvAPIKey
// sees). With a billing variable set the CLI reports it here (authMethod
// "api_key", "oauth_token" or "third_party"). The command prints JSON and exits
// with 0 when signed in and 1 when not; both are read. Only the fields of
// Status are kept: the account fields (email, orgId, orgName) are never
// read. Errors are *Error, or ctx.Err().
func AuthStatus(ctx context.Context, path string, env []string) (Status, error) {
	out, stderr, code, err := probe(ctx, path, env, "auth", "status")
	if err != nil {
		return Status{}, err
	}
	if code != 0 && code != 1 {
		d := fmt.Sprintf("`claude auth status` exited with code %d", code)
		if s := stderrDetail(stderr); s != "" {
			d += "; stderr: " + s
		}
		return Status{}, &Error{Kind: KindCrashed, Detail: d}
	}
	st, ok := parseAuthStatus(out)
	if !ok {
		return Status{}, &Error{Kind: KindIncompatible,
			Detail: fmt.Sprintf("`claude auth status` (exit code %d) did not print the expected JSON", code)}
	}
	return st, nil
}

// parseAuthStatus reads the JSON object of `claude auth status` (text
// around it, such as a warning line, is skipped).
func parseAuthStatus(out []byte) (Status, bool) {
	i, j := bytes.IndexByte(out, '{'), bytes.LastIndexByte(out, '}')
	if i < 0 || j < i {
		return Status{}, false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(out[i:j+1], &m) != nil || m == nil {
		return Status{}, false
	}
	_, hasLoggedIn := m["loggedIn"]
	_, hasMethod := m["authMethod"]
	if !hasLoggedIn && !hasMethod {
		return Status{}, false // not the auth status JSON
	}
	var st Status
	st.AuthMethod = fieldString(m, "authMethod")
	st.APIKeySource = fieldString(m, "apiKeySource")
	st.APIProvider = fieldString(m, "apiProvider")
	st.SubscriptionType = fieldString(m, "subscriptionType")
	if raw, ok := firstOf(m, "loginExpiresAt"); ok {
		st.LoginExpiresAt = rawTime(raw)
	}
	if b, ok := rawBool(m["loggedIn"]); ok {
		st.LoggedIn = b
	} else {
		st.LoggedIn = st.AuthMethod != "" && st.AuthMethod != "none"
	}
	if st.AuthMethod == "" && !st.LoggedIn {
		st.AuthMethod = "none"
	}
	st.Subscription = st.LoggedIn && st.AuthMethod == "claude.ai" &&
		(st.APIProvider == "" || st.APIProvider == "firstParty")
	return st, true
}

// ---- small commands ----

// probe runs the CLI with args (probeTimeout at most; env nil =
// os.Environ(), cleaned by CleanEnv without removing the billing variables)
// in a new, empty directory of its own (removed afterwards), and returns its
// stdout, the end of its stderr and its exit code.
func probe(ctx context.Context, path string, env []string, args ...string) (stdout []byte, stderr string, code int, err error) {
	if err := checkExecutable(path); err != nil {
		return nil, "", 0, err
	}
	if err := ctx.Err(); err != nil {
		return nil, "", 0, err
	}
	if env == nil {
		env = os.Environ()
	}
	dir, err := os.MkdirTemp("", "lfclaude-probe-*")
	if err != nil {
		return nil, "", 0, &Error{Kind: KindStartFailed,
			Detail: "a working directory for the CLI could not be created: " + stderrDetail(err.Error())}
	}
	defer removeDir(dir)
	pctx, stop := context.WithTimeoutCause(ctx, probeTimeout, errTimeout)
	defer stop()
	out := &capBuffer{max: probeOutputMax}
	tail := &tailBuffer{n: 16 << 10}
	cmd := exec.CommandContext(pctx, path, args...)
	cmd.Dir = dir
	cmd.Env = CleanEnv(env, false)
	cmd.Stdout = out
	cmd.Stderr = tail
	cmd.WaitDelay = waitDelay
	tree := newTree(cmd)
	proc, err := procutil.Start(cmd, procutil.Tied)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", 0, ctx.Err()
		}
		return nil, "", 0, startError(err)
	}
	tree.started(proc)
	waited := false
	defer func() {
		if !waited {
			_ = tree.kill()
			tree.cleanup()
		}
	}()
	werr := cmd.Wait()
	waited = true
	tree.cleanup()
	if ctx.Err() != nil {
		return nil, "", 0, ctx.Err()
	}
	if errors.Is(context.Cause(pctx), errTimeout) {
		return nil, "", 0, &Error{Kind: KindTimeout, Detail: fmt.Sprintf("`claude %s` did not finish within %s", strings.Join(args, " "), probeTimeout)}
	}
	if out.over {
		return nil, "", 0, &Error{Kind: KindBadOutput, Detail: fmt.Sprintf("`claude %s` printed more than %d bytes", strings.Join(args, " "), probeOutputMax)}
	}
	if werr != nil {
		var ee *exec.ExitError
		switch {
		case errors.As(werr, &ee):
			code = ee.ExitCode()
		case errors.Is(werr, exec.ErrWaitDelay):
		default:
			code = -1
		}
	}
	return out.bytes(), tail.String(), code, nil
}

// capBuffer keeps the first max bytes written to it; over reports more.
type capBuffer struct {
	max int

	mu   sync.Mutex
	buf  []byte
	over bool
}

func (b *capBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.max - len(b.buf); room < len(p) {
		if room > 0 {
			b.buf = append(b.buf, p[:room]...)
		}
		b.over = true
		return len(p), nil
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *capBuffer) bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf...)
}
