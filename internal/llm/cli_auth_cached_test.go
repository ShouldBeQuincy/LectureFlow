// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/model"
)

// ccli-step4: CLIAuthCached, what the settings page shows of a provider's
// Claude Code CLI — the last preflight's findings, never waiting for the
// CLI — and OnCLIAuthChange, which tells the page to read it again.

// authObserver records the providers OnCLIAuthChange's function was told
// about; it is removed after the test.
type authObserver struct {
	mu  sync.Mutex
	ids []string
}

func observeCLIAuth(t *testing.T) *authObserver {
	t.Helper()
	o := &authObserver{}
	OnCLIAuthChange(func(id string) {
		// never under the wire's lock: reading it here would deadlock
		_ = CLIOveragePaused(id)
		o.mu.Lock()
		o.ids = append(o.ids, id)
		o.mu.Unlock()
	})
	t.Cleanup(func() { OnCLIAuthChange(nil) })
	return o
}

func (o *authObserver) count(id string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, x := range o.ids {
		if x == id {
			n++
		}
	}
	return n
}

// Without findings: "not known" at once, one check in the background, then
// what it found (executable, version, plan, expiry); later calls answer it
// without running the CLI again, and the observer is told once.
func TestCLIAuthCachedWithoutFindings(t *testing.T) {
	f := useFakeCLI(t)
	o := observeCLIAuth(t)
	f.script("auth", `stdout {"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty","subscriptionType":"team",`+
		`"loginExpiresAt":"2099-12-23T05:19:34Z","email":"student.cli-test@example.invalid","orgId":"org-test-0001","orgName":"Example Test Org"}`+"\n")
	var ok bool
	quickly(t, 2*time.Second, "CLIAuthCached without findings", func() { _, ok = CLIAuthCached("p1") })
	if ok {
		t.Fatal("findings before any preflight")
	}
	waitCLIBackground(t)
	info, ok := CLIAuthCached("p1")
	if !ok || info.State != CLIAuthSignedIn || info.Err != nil || !samePathFold(info.Path, f.exe) || info.Version != "2.1.330" ||
		info.Plan != "team" || info.ExpiresAt == nil || info.CheckedAt.IsZero() {
		t.Fatalf("findings %+v (ok %v)", info, ok)
	}
	if s := fmt.Sprintf("%+v %#v", info, info); strings.Contains(s, "example.invalid") || strings.Contains(s, "Example Test Org") || strings.Contains(s, "org-test-0001") {
		t.Fatalf("account fields reached the findings: %s", s)
	}
	for range 20 {
		if i, ok := CLIAuthCached("p1"); !ok || i.State != CLIAuthSignedIn {
			t.Fatalf("fresh findings changed: %+v %v", i, ok)
		}
	}
	waitCLIBackground(t)
	if k := f.kinds(); !slices.Equal(k, []string{"version", "auth"}) {
		t.Fatalf("calls %v, want one preflight", k)
	}
	if n := o.count("p1"); n != 1 {
		t.Fatalf("observer told %d times, want 1", n)
	}
	// the copy shares nothing with the kept findings
	*info.ExpiresAt = time.Time{}
	if again, _ := CLIAuthCached("p1"); again.ExpiresAt == nil || again.ExpiresAt.IsZero() {
		t.Fatal("a caller changed the kept findings")
	}
	if len(f.runs()) != 0 {
		t.Fatal("an inference run was started")
	}
}

// CLIAuthCached returns at once while the CLI is slow to answer, also for
// many callers at the same time, and they start one check only.
func TestCLIAuthCachedDoesNotWait(t *testing.T) {
	f := useFakeCLI(t)
	f.script("auth", "sleep 3s\n"+authSignedIn)
	quickly(t, 2*time.Second, "CLIAuthCached while the CLI is slow", func() {
		if _, ok := CLIAuthCached("p1"); ok {
			t.Error("findings before the first check ended")
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for !slices.Contains(f.kinds(), "auth") {
		if time.Now().After(deadline) {
			t.Fatal("the background check did not reach `claude auth status`")
		}
		time.Sleep(20 * time.Millisecond)
	}
	quickly(t, 2*time.Second, "100 concurrent CLIAuthCached calls", func() {
		var wg sync.WaitGroup
		for range 100 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, ok := CLIAuthCached("p1"); ok {
					t.Error("findings while the first check runs")
				}
			}()
		}
		wg.Wait()
	})
	waitCLIBackground(t)
	if i, ok := CLIAuthCached("p1"); !ok || i.State != CLIAuthSignedIn {
		t.Fatalf("after the slow check: %+v %v", i, ok)
	}
	if k := f.kinds(); !slices.Equal(k, []string{"version", "auth"}) {
		t.Fatalf("calls %v, want one preflight", k)
	}
}

// Every state CLIAuth reports is kept as it is (the same fields), also a
// probe that failed for a passing reason; the observer is told of each
// change and not of a check that found the same again.
func TestCLIAuthCachedStates(t *testing.T) {
	f := useFakeCLI(t)
	o := observeCLIAuth(t)
	ctx := context.Background()
	for i, c := range []struct {
		version, auth, state, code string
		env                        string
	}{
		{"", authSignedOut, CLIAuthNone, CodeCLISignedOut, ""},
		{"", "stdout {\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"loginExpiresAt\":\"2020-01-01T00:00:00Z\"}\n", CLIAuthExpired, CodeCLISignedOut, ""},
		{"", "stdout {\"loggedIn\":true,\"authMethod\":\"oauth_token\"}\n", CLIAuthWrongBilling, CodeCLIWrongBilling, ""},
		{"", authSignedIn, CLIAuthWrongBilling, CodeCLIWrongBilling, "ANTHROPIC_API_KEY"},
		{"stdout 2.1.100 (Claude Code)\n", "", CLIAuthNotInstalled, CodeCLITooOld, ""},
		{"stderr boom\nexit 2\n", "", CLIAuthError, CodeCLICrashed, ""},
		{"", authSignedIn, CLIAuthSignedIn, "", ""},
	} {
		f.script("version", "stdout 2.1.330 (Claude Code)\n")
		f.script("auth", authSignedIn)
		if c.version != "" {
			f.script("version", c.version)
		}
		if c.auth != "" {
			f.script("auth", c.auth)
		}
		t.Setenv("ANTHROPIC_API_KEY", "")
		if c.env != "" {
			t.Setenv(c.env, "test-not-a-real-key")
		} else {
			unsetForTest(t, "ANTHROPIC_API_KEY")
		}
		got := CLIAuth(ctx, "p1", true)
		info, ok := CLIAuthCached("p1")
		if !ok || info.State != c.state || testCodeOf(info.Err) != c.code || info.Path != got.Path || info.Version != got.Version ||
			info.Plan != got.Plan || !slices.Equal(info.BillingVars, got.BillingVars) || !info.CheckedAt.Equal(got.CheckedAt) {
			t.Errorf("%s: cached %+v (ok %v), CLIAuth %+v", c.state, info, ok, got)
		}
		if c.env != "" && !slices.Equal(info.BillingVars, []string{c.env}) {
			t.Errorf("billing vars %v", info.BillingVars)
		}
		if n := o.count("p1"); n != i+1 {
			t.Errorf("%s: observer told %d times, want %d", c.state, n, i+1)
		}
	}
	// the same again: nothing to tell
	CLIAuth(ctx, "p1", true)
	if n := o.count("p1"); n != 7 {
		t.Errorf("observer told %d times after the same findings, want 7", n)
	}
	// not installed: no executable
	ConfigureCLI(CLIRuntime{WorkDir: f.work, TempDir: f.temp, PathOverride: func() string { return filepath.Join(t.TempDir(), filepath.Base(f.exe)) },
		Background: f.bg})
	if _, ok := CLIAuthCached("p1"); ok {
		t.Fatal("findings kept across ConfigureCLI")
	}
	waitCLIBackground(t)
	if info, ok := CLIAuthCached("p1"); !ok || info.State != CLIAuthNotInstalled || info.Path != "" || testCodeOf(info.Err) != CodeCLINotInstalled {
		t.Fatalf("not installed: %+v %v", info, ok)
	}
	if len(f.runs()) != 0 {
		t.Fatal("an inference run was started")
	}
}

// unsetForTest removes a variable for the test (t.Setenv restores it).
func unsetForTest(t *testing.T, k string) {
	t.Helper()
	t.Setenv(k, "")
	if err := os.Unsetenv(k); err != nil {
		t.Fatal(err)
	}
}

// Findings that were forgotten are "not known" (checked again in the
// background); findings older than CLIStatusTTL are answered all the same
// while they are checked again.
func TestCLIAuthCachedForgottenAndOld(t *testing.T) {
	f := useFakeCLI(t)
	o := observeCLIAuth(t)
	var offset time.Duration
	old := cliNow
	cliNow = func() time.Time { return time.Now().Add(offset) }
	t.Cleanup(func() { cliNow = old })

	WarmCLI("p1")
	waitCLIBackground(t)
	if i, ok := CLIAuthCached("p1"); !ok || i.State != CLIAuthSignedIn {
		t.Fatalf("after the warm-up: %+v %v", i, ok)
	}
	// older than the TTL, now signed out: the old findings once more, then
	// the new ones, and the observer is told
	f.script("auth", authSignedOut)
	offset = CLIStatusTTL + time.Second
	if i, ok := CLIAuthCached("p1"); !ok || i.State != CLIAuthSignedIn {
		t.Fatalf("old findings not answered: %+v %v", i, ok)
	}
	waitCLIBackground(t)
	if i, ok := CLIAuthCached("p1"); !ok || i.State != CLIAuthNone {
		t.Fatalf("after the check: %+v %v", i, ok)
	}
	if n := o.count("p1"); n != 2 {
		t.Fatalf("observer told %d times, want 2", n)
	}
	// forgotten (a settings change, "重新检测"): not known until checked
	for _, forget := range []func(){ForgetCLIStatus, InvalidateCLIStatus} {
		f.script("auth", authSignedIn)
		forget()
		if _, ok := CLIAuthCached("p1"); ok {
			t.Fatal("forgotten findings answered")
		}
		waitCLIBackground(t)
		if i, ok := CLIAuthCached("p1"); !ok || i.State != CLIAuthSignedIn {
			t.Fatalf("after the check: %+v %v", i, ok)
		}
		f.script("auth", authSignedOut)
		CLIAuth(context.Background(), "p1", true)
	}
	if k := f.kinds(); len(k) != 2*6 {
		t.Fatalf("calls %v, want six preflights", k)
	}
}

// A check that ends because its context did leaves nothing: the provider
// stays "not known", and nothing is told.
func TestCLIAuthCachedCancelledCheck(t *testing.T) {
	f := useFakeCLI(t)
	o := observeCLIAuth(t)
	f.script("auth", "hang\n")
	CLIAuthCached("p1")
	deadline := time.Now().Add(10 * time.Second)
	for !slices.Contains(f.kinds(), "auth") {
		if time.Now().After(deadline) {
			t.Fatal("the background check did not reach `claude auth status`")
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.cancelBackground()
	if !WaitCLIBackground(10 * time.Second) {
		t.Fatal("the check did not end after the cancel")
	}
	cliRT.mu.Lock()
	_, kept := cliRT.auths["p1"]
	cliRT.mu.Unlock()
	if kept || o.count("p1") != 0 {
		t.Fatalf("a cancelled check left findings (%v) or told the observer (%d)", kept, o.count("p1"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	CLIAuth(ctx, "p1", true)
	if _, ok := CLIAuthCached("p1"); ok {
		t.Fatal("a cancelled CLIAuth left findings")
	}
}

// A run refused because the CLI signed out forgets the findings of every
// provider and tells the observer about the refused one; a request's own
// preflight leaves its findings like a check does.
func TestCLIAuthCachedFollowsRuns(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	o := observeCLIAuth(t)
	f.replayLines("run-1", "notloggedin-2.1.328.jsonl", 3, 5, 1)
	ctx := WithJSONSchema(tc.ctx("sonnet", ""), `{"type":"object","properties":{"zh":{"type":"string"}},"required":["zh"],"additionalProperties":false}`)
	_, err := tc.c.Complete(ctx, model.RoleTranslate, "s", "u", true)
	mustCode(t, err, CodeCLISignedOut, true)
	// the request's preflight found the CLI signed in, then the run was
	// refused: told twice (the findings, then the refusal)
	if n := o.count(tc.p.ID); n != 2 {
		t.Fatalf("observer told %d times, want 2", n)
	}
	if _, ok := CLIAuthCached(tc.p.ID); ok {
		t.Fatal("findings answered after the refused run")
	}
	waitCLIBackground(t)
	if i, ok := CLIAuthCached(tc.p.ID); !ok || i.State != CLIAuthSignedIn {
		t.Fatalf("after the check: %+v %v", i, ok)
	}
}

// cliAuthKey leaves out what names the provider or the request, and not
// what the page shows.
func TestCLIAuthKey(t *testing.T) {
	a := CLIAuthInfo{State: CLIAuthNone, Path: "/x/claude", Version: "2.1.330",
		Err: model.Errorf(CodeCLISignedOut, map[string]any{"provider": "p1", "expired": false}, fmt.Errorf("x"))}
	b := a
	b.Err = model.Errorf(CodeCLISignedOut, map[string]any{"provider": "Claude", "expired": false}, fmt.Errorf("y"))
	b.CheckedAt = time.Now()
	if cliAuthKey(a) != cliAuthKey(b) {
		t.Fatal("the provider's name or the check's time changed the key")
	}
	for _, c := range []func(*CLIAuthInfo){
		func(i *CLIAuthInfo) { i.State = CLIAuthExpired },
		func(i *CLIAuthInfo) { i.Path = "/y/claude" },
		func(i *CLIAuthInfo) { i.Version = "2.1.331" },
		func(i *CLIAuthInfo) { i.Plan = "pro" },
		func(i *CLIAuthInfo) { i.BillingVars = []string{"ANTHROPIC_API_KEY"} },
		func(i *CLIAuthInfo) { e := time.Now(); i.ExpiresAt = &e },
		func(i *CLIAuthInfo) {
			i.Err = model.Errorf(CodeCLISignedOut, map[string]any{"provider": "p1", "expired": true}, fmt.Errorf("x"))
		},
		func(i *CLIAuthInfo) {
			i.Err = model.Errorf(CodeCLICrashed, map[string]any{"provider": "p1"}, fmt.Errorf("x"))
		},
		func(i *CLIAuthInfo) { i.Err = nil },
	} {
		x := a
		c(&x)
		if cliAuthKey(x) == cliAuthKey(a) {
			t.Errorf("a change the page shows kept the key: %+v", x)
		}
	}
}
