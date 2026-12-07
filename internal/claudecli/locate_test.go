// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// ---- Locate ----

// mkFile creates an (empty) file with mode 0755.
func mkFile(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// isolateLocate points PATH and the home directory at empty directories.
func isolateLocate(t *testing.T) (home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", "")
	return home
}

func TestLocateOverride(t *testing.T) {
	isolateLocate(t)
	dir := t.TempDir()
	exe := mkFile(t, dir, exeName())
	if got, err := Locate(exe); err != nil || !samePath(got, exe) {
		t.Fatalf("Locate(%s) = %s, %v", exe, got, err)
	}
	// A relative override is refused, even when it names a file that exists
	// from the current directory.
	t.Chdir(dir)
	if got, err := Locate(exeName()); KindOf(err) != KindNotInstalled {
		t.Fatalf("Locate(relative) = %s, %v; want KindNotInstalled", got, err)
	}
	if _, err := Locate(filepath.Join(dir, "missing", exeName())); KindOf(err) != KindNotInstalled {
		t.Fatalf("missing: %v", err)
	}
	sub := filepath.Join(dir, "sub")
	if runtime.GOOS == "windows" {
		sub += ".exe"
	}
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Locate(sub); KindOf(err) != KindNotInstalled {
		t.Fatalf("directory: %v", err)
	}
	if runtime.GOOS == "windows" {
		for _, n := range []string{"claude.cmd", "claude.bat", "claude.ps1", "claude.txt"} {
			p := mkFile(t, dir, n)
			if _, err := Locate(p); KindOf(err) != KindUnsupportedInstall {
				t.Fatalf("%s: %v", n, err)
			}
		}
	} else {
		p := filepath.Join(dir, "noexec")
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Locate(p); KindOf(err) != KindNotInstalled {
			t.Fatalf("not executable: %v", err)
		}
	}
}

func TestLocateSearchesPathThenNativeLocation(t *testing.T) {
	home := isolateLocate(t)
	a, b := t.TempDir(), t.TempDir()
	want := mkFile(t, b, exeName())
	t.Setenv("PATH", a+string(os.PathListSeparator)+b)
	if got, err := Locate(""); err != nil || !samePath(got, want) {
		t.Fatalf("Locate = %s, %v; want %s", got, err, want)
	}

	// Not on PATH: the native install location.
	t.Setenv("PATH", a)
	native := mkFile(t, filepath.Join(home, ".local", "bin"), exeName())
	if got, err := Locate(""); err != nil || !samePath(got, native) {
		t.Fatalf("Locate = %s, %v; want %s", got, err, native)
	}
	// PATH wins over the native location.
	t.Setenv("PATH", b)
	if got, err := Locate(""); err != nil || !samePath(got, want) {
		t.Fatalf("Locate = %s, %v; want the PATH one %s", got, err, want)
	}
}

func TestLocateNotFound(t *testing.T) {
	isolateLocate(t)
	t.Setenv("PATH", t.TempDir())
	if _, err := Locate(""); KindOf(err) != KindNotInstalled {
		t.Fatalf("Locate = %v", err)
	}
}

// A relative PATH entry (the current directory) is never searched.
func TestLocateSkipsRelativePathEntries(t *testing.T) {
	isolateLocate(t)
	dir := t.TempDir()
	mkFile(t, dir, exeName())
	t.Chdir(dir)
	t.Setenv("PATH", "."+string(os.PathListSeparator)+"sub")
	if got, err := Locate(""); KindOf(err) != KindNotInstalled {
		t.Fatalf("Locate = %s, %v; the current directory was searched", got, err)
	}
}

func TestLocateWindowsShims(t *testing.T) {
	if runtime.GOOS != "windows" {
		return // npm shims are a Windows matter
	}
	home := isolateLocate(t)
	npm := t.TempDir()
	mkFile(t, npm, "claude.cmd")
	mkFile(t, npm, "claude") // npm's sh script next to it
	t.Setenv("PATH", npm)
	_, err := Locate("")
	e := mustKind(t, err, KindUnsupportedInstall)
	if !strings.Contains(e.Detail, ".cmd") {
		t.Fatalf("detail %q", e.Detail)
	}
	// With the native build installed as well, that one is used.
	native := mkFile(t, filepath.Join(home, ".local", "bin"), "claude.exe")
	if got, err := Locate(""); err != nil || !samePath(got, native) {
		t.Fatalf("Locate = %s, %v; want %s", got, err, native)
	}
}

// ---- versions ----

func TestParseVersionOutput(t *testing.T) {
	for in, want := range map[string]string{
		"2.1.328 (Claude Code)\n":                             "2.1.328",
		"2.1.330 (Claude Code)\r\n":                           "2.1.330",
		"warning: something\nclaude 3.0.12-beta\n":            "3.0.12",
		"node 22.11.0 is deprecated\n2.1.330 (Claude Code)\n": "2.1.330",
	} {
		if got, ok := parseVersionOutput([]byte(in)); !ok || got != want {
			t.Errorf("parseVersionOutput(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	if _, ok := parseVersionOutput([]byte("Claude Code\n")); ok {
		t.Error("a version was found in text without one")
	}
}

func TestCompareVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"2.1.328", "2.1.259", 1}, {"2.1.259", "2.1.259", 0}, {"2.1.258", "2.1.259", -1},
		{"2.1.1000", "2.1.259", 1}, {"3.0.0", "2.9.999", 1}, {"2.10.0", "2.9.0", 1},
		{"2.1.328 (Claude Code)", "2.1.328", 0},
	} {
		got, err := CompareVersions(c.a, c.b)
		if err != nil || got != c.want {
			t.Errorf("CompareVersions(%q, %q) = %d, %v; want %d", c.a, c.b, got, err, c.want)
		}
	}
	if _, err := CompareVersions("two", "2.1.0"); err == nil {
		t.Error("a non-version compared")
	}
}

func TestCheckVersion(t *testing.T) {
	if err := CheckVersion(MinVersion); err != nil {
		t.Fatal(err)
	}
	// The version the success whitelist was verified with is the minimum.
	if MinVersion != "2.1.330" {
		t.Fatalf("MinVersion %s", MinVersion)
	}
	for _, v := range []string{"2.1.330", "2.1.331", "2.2.0", "3.0.0"} {
		if err := CheckVersion(v); err != nil {
			t.Fatalf("%s: %v", v, err)
		}
	}
	for _, v := range []string{"2.1.329", "2.1.328", "2.1.259", "2.1.258"} {
		e := mustKind(t, CheckVersion(v), KindTooOld)
		if e.CLIVersion != v || !strings.Contains(e.Detail, MinVersion) {
			t.Fatalf("error %+v", e)
		}
	}
	mustKind(t, CheckVersion("latest"), KindIncompatible)
}

// fakeProbe makes the test binary play the CLI for Version (which uses the
// process environment) and returns the record file.
func fakeProbe(t *testing.T, script string) (exe, record string) {
	t.Helper()
	dir := t.TempDir()
	sp := filepath.Join(dir, "script.txt")
	if err := os.WriteFile(sp, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	record = filepath.Join(dir, "record.json")
	t.Setenv(envFakeScript, sp)
	t.Setenv(envFakeRecord, record)
	return fakeExe(t), record
}

func readRecord(t *testing.T, path string) fakeRecord {
	t.Helper()
	f := &fakeEnv{t: t, record: path}
	return f.rec()
}

func TestVersion(t *testing.T) {
	exe, record := fakeProbe(t, "stdout 2.1.328 (Claude Code)\nexit 0\n")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	v, err := Version(ctx, exe)
	if err != nil || v != "2.1.328" {
		t.Fatalf("Version = %q, %v", v, err)
	}
	rec := readRecord(t, record)
	if !reflect.DeepEqual(rec.Args, []string{"--version"}) {
		t.Fatalf("argv %q", rec.Args)
	}
	// A new, empty directory of its own, removed afterwards (not the system's
	// temporary directory itself).
	if samePath(rec.Cwd, os.TempDir()) || !samePath(filepath.Dir(rec.Cwd), os.TempDir()) ||
		!strings.HasPrefix(filepath.Base(rec.Cwd), "lfclaude-probe-") || len(rec.CwdEntries) != 0 {
		t.Fatalf("cwd %s (entries %v)", rec.Cwd, rec.CwdEntries)
	}
	if _, err := os.Stat(rec.Cwd); !os.IsNotExist(err) {
		t.Fatalf("the probe's directory still exists (%v)", err)
	}
}

// VersionEnv starts `claude --version` from the env it is given, not from
// the caller's process environment, cleaned by CleanEnv(env, false).
func TestVersionEnvGivenEnvironment(t *testing.T) {
	exe, record := fakeProbe(t, "stdout 2.1.330 (Claude Code)\nexit 0\n")
	t.Setenv("LF_TEST_VERSION_ENV_CALLER", "1")
	t.Setenv("DISABLE_AUTOUPDATER", "")
	os.Unsetenv("DISABLE_AUTOUPDATER")
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "LF_TEST_VERSION_ENV_CALLER=") {
			env = append(env, kv)
		}
	}
	env = append(env, "LF_TEST_VERSION_ENV_REQUEST=1", "CLAUDECODE=1", "ANTHROPIC_API_KEY=test-not-a-real-key")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	v, err := VersionEnv(ctx, exe, env)
	if err != nil || v != "2.1.330" {
		t.Fatalf("VersionEnv = %q, %v", v, err)
	}
	rec := readRecord(t, record)
	keys := envKeys(rec.Env)
	if !keys["LF_TEST_VERSION_ENV_REQUEST"] || keys["LF_TEST_VERSION_ENV_CALLER"] {
		t.Errorf("environment: given variable %v, caller-only variable %v; want true, false",
			keys["LF_TEST_VERSION_ENV_REQUEST"], keys["LF_TEST_VERSION_ENV_CALLER"])
	}
	if keys["CLAUDECODE"] || !keys["ANTHROPIC_API_KEY"] {
		t.Errorf("environment: CLAUDECODE %v, ANTHROPIC_API_KEY %v; want false, true", keys["CLAUDECODE"], keys["ANTHROPIC_API_KEY"])
	}
	if !slices.Contains(rec.Env, "DISABLE_AUTOUPDATER=1") {
		t.Error("DISABLE_AUTOUPDATER=1 was not added")
	}
}

// `claude --version` starts from CleanEnv(os.Environ(), false): a host
// session's variables are gone, the auto-updater is off, the billing
// variables stay.
func TestVersionEnvironment(t *testing.T) {
	exe, record := fakeProbe(t, "stdout 2.1.330 (Claude Code)\nexit 0\n")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_CODE_EFFORT_LEVEL", "max")
	t.Setenv("ANTHROPIC_API_KEY", "test-not-a-real-key")
	t.Setenv("DISABLE_AUTOUPDATER", "")
	os.Unsetenv("DISABLE_AUTOUPDATER")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := Version(ctx, exe); err != nil {
		t.Fatal(err)
	}
	rec := readRecord(t, record)
	keys := envKeys(rec.Env)
	if keys["CLAUDECODE"] || keys["CLAUDE_CODE_EFFORT_LEVEL"] || !keys["ANTHROPIC_API_KEY"] {
		t.Errorf("environment: CLAUDECODE %v, CLAUDE_CODE_EFFORT_LEVEL %v, ANTHROPIC_API_KEY %v",
			keys["CLAUDECODE"], keys["CLAUDE_CODE_EFFORT_LEVEL"], keys["ANTHROPIC_API_KEY"])
	}
	if !slices.Contains(rec.Env, "DISABLE_AUTOUPDATER=1") {
		t.Error("DISABLE_AUTOUPDATER=1 was not added")
	}
}

// The probe's own working directory cannot be created (the temporary
// directory is gone): a *Error, nothing started.
func TestProbeWorkingDirectoryFailure(t *testing.T) {
	exe, record := fakeProbe(t, "stdout 2.1.330 (Claude Code)\nexit 0\n")
	missing := filepath.Join(t.TempDir(), "missing", "deeper")
	for _, k := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(k, missing)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := Version(ctx, exe)
	mustKind(t, err, KindStartFailed)
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatalf("the CLI was started (%v)", err)
	}
}

func TestVersionFailures(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	exe, _ := fakeProbe(t, "stdout Claude Code\nexit 0\n")
	_, err := Version(ctx, exe)
	mustKind(t, err, KindIncompatible)

	exe, _ = fakeProbe(t, "stderr boom\nexit 2\n")
	_, err = Version(ctx, exe)
	e := mustKind(t, err, KindCrashed)
	if !strings.Contains(e.Detail, "code 2") || !strings.Contains(e.Detail, "boom") {
		t.Fatalf("detail %q", e.Detail)
	}

	exe, _ = fakeProbe(t, "flood 100000\nexit 0\n")
	_, err = Version(ctx, exe)
	mustKind(t, err, KindBadOutput)

	_, err = Version(ctx, filepath.Join(t.TempDir(), exeName()))
	mustKind(t, err, KindNotInstalled)

	done, stop := context.WithCancel(context.Background())
	stop()
	if _, err := Version(done, exe); err != context.Canceled {
		t.Fatalf("cancelled: %v", err)
	}
}

// ---- auth status ----

func TestAuthStatus(t *testing.T) {
	t.Parallel()
	expiry := time.Date(2026, 12, 23, 5, 19, 34, 270e6, time.UTC)
	cases := []struct {
		name string
		out  string
		code int
		want Status
	}{
		{"subscription", `{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty","loginExpiresAt":"2026-12-23T05:19:34.270Z",` +
			`"subscriptionType":"team","planTier":"other","storedClaudeAiLogin":true,"email":"user@example.invalid",` +
			`"orgId":"00000000-0000-4000-8000-000000000009","orgName":"Example Org"}`, 0,
			Status{LoggedIn: true, AuthMethod: "claude.ai", APIProvider: "firstParty", LoginExpiresAt: &expiry, SubscriptionType: "team", Subscription: true}},
		{"signed out", `{"loggedIn":false,"authMethod":"none","apiProvider":"firstParty"}`, 1,
			Status{AuthMethod: "none", APIProvider: "firstParty"}},
		{"oauth token", `{"loggedIn":true,"authMethod":"oauth_token","apiProvider":"firstParty"}`, 0,
			Status{LoggedIn: true, AuthMethod: "oauth_token", APIProvider: "firstParty"}},
		{"api key", `{"loggedIn":true,"authMethod":"api_key","apiKeySource":"ANTHROPIC_API_KEY","apiProvider":"firstParty"}`, 0,
			Status{LoggedIn: true, AuthMethod: "api_key", APIKeySource: "ANTHROPIC_API_KEY", APIProvider: "firstParty"}},
		{"api key helper", `{"loggedIn":true,"authMethod":"api_key_helper","apiKeySource":"apiKeyHelper","apiProvider":"firstParty"}`, 0,
			Status{LoggedIn: true, AuthMethod: "api_key_helper", APIKeySource: "apiKeyHelper", APIProvider: "firstParty"}},
		{"third party", `{"loggedIn":true,"authMethod":"third_party","apiProvider":"bedrock"}`, 0,
			Status{LoggedIn: true, AuthMethod: "third_party", APIProvider: "bedrock"}},
		{"expiry in milliseconds, a warning line", "note: something\n" + `{"loggedIn":true,"authMethod":"claude.ai","loginExpiresAt":1798003174270}`, 0,
			Status{LoggedIn: true, AuthMethod: "claude.ai", Subscription: true, LoginExpiresAt: func() *time.Time {
				t := time.UnixMilli(1798003174270).UTC()
				return &t
			}()}},
		// A claude.ai login only counts when logged in and first-party.
		{"claude.ai through a cloud provider", `{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"bedrock"}`, 0,
			Status{LoggedIn: true, AuthMethod: "claude.ai", APIProvider: "bedrock"}},
		{"claude.ai not logged in", `{"loggedIn":false,"authMethod":"claude.ai","apiProvider":"firstParty"}`, 1,
			Status{AuthMethod: "claude.ai", APIProvider: "firstParty"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t, fmt.Sprintf("stdout %s\nexit %d\n", strings.ReplaceAll(c.out, "\n", "\nstdout "), c.code))
			env := append(os.Environ(), f.fakeVars()...)
			env = append(env, "CLAUDECODE=1", "ANTHROPIC_API_KEY=test-not-a-real-key")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			st, err := AuthStatus(ctx, fakeExe(t), env)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(st, c.want) {
				t.Fatalf("status %+v, want %+v", st, c.want)
			}
			if s := fmt.Sprintf("%+v %#v", st, st); strings.Contains(s, "example.invalid") || strings.Contains(s, "Example Org") ||
				strings.Contains(s, "00000000-0000-4000-8000-000000000009") {
				t.Fatalf("account fields reached Status: %s", s)
			}
			rec := f.rec()
			if !reflect.DeepEqual(rec.Args, []string{"auth", "status"}) {
				t.Fatalf("argv %q", rec.Args)
			}
			keys := envKeys(rec.Env)
			if keys["CLAUDECODE"] || !keys["ANTHROPIC_API_KEY"] || !keys["DISABLE_AUTOUPDATER"] {
				t.Fatalf("environment: CLAUDECODE %v, ANTHROPIC_API_KEY %v, DISABLE_AUTOUPDATER %v",
					keys["CLAUDECODE"], keys["ANTHROPIC_API_KEY"], keys["DISABLE_AUTOUPDATER"])
			}
		})
	}
}

func TestAuthStatusFailures(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, script string
		kind         Kind
	}{
		{"exit 3", "stderr broken\nexit 3\n", KindCrashed},
		{"text output", "stdout Not logged in\nexit 1\n", KindIncompatible},
		{"other JSON", "stdout {\"ok\":true}\nexit 0\n", KindIncompatible},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t, c.script)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, err := AuthStatus(ctx, fakeExe(t), append(os.Environ(), f.fakeVars()...))
			mustKind(t, err, c.kind)
		})
	}
}

// A probe that hangs is stopped at probeTimeout (shortened here; this test
// is not parallel, so no other test runs while it is changed).
func TestProbeTimeout(t *testing.T) {
	old := probeTimeout
	probeTimeout = 3 * time.Second
	defer func() { probeTimeout = old }()
	f := newFake(t, "hang\n")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	begin := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := AuthStatus(ctx, fakeExe(t), append(os.Environ(), f.fakeVars()...))
		done <- err
	}()
	if !f.waitRecord(30 * time.Second) {
		t.Fatal("the fake CLI did not start")
	}
	select {
	case err := <-done:
		mustKind(t, err, KindTimeout)
	case <-time.After(60 * time.Second):
		t.Fatal("AuthStatus did not return")
	}
	if d := time.Since(begin); d > probeTimeout+10*time.Second {
		t.Fatalf("took %s", d)
	}
	assertGone(t, f.rec().PID, 5*time.Second, "the fake CLI")
}

func TestStatusExpired(t *testing.T) {
	now := time.Now()
	past, future := now.Add(-time.Minute), now.Add(time.Hour)
	if (Status{}).Expired(now) || (Status{LoginExpiresAt: &future}).Expired(now) || !(Status{LoginExpiresAt: &past}).Expired(now) {
		t.Fatal("Expired")
	}
}
