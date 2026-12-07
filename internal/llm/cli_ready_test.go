// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/model"
)

// ccli-step3: CLIReady, the cli_login checker of settings.CredentialReady,
// answers from the last preflight's verdict without waiting and checks in
// the background (one check at a time); WarmCLI queues such checks;
// ForgetCLIStatus forgets the results without lifting the overage pauses.

const (
	authSignedIn  = "stdout {\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"apiProvider\":\"firstParty\",\"subscriptionType\":\"team\"}\n"
	authSignedOut = "stdout {\"loggedIn\":false,\"authMethod\":\"none\"}\nexit 1\n"
)

// waitCLIBackground waits for the background checks to end (a test fails
// when they take more than 20 s).
func waitCLIBackground(t *testing.T) {
	t.Helper()
	if !WaitCLIBackground(20 * time.Second) {
		t.Fatal("the background checks did not end within 20 s")
	}
}

// quickly fails the test when fn takes longer than d (CLIReady must not wait
// for the CLI).
func quickly(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	start := time.Now()
	fn()
	if took := time.Since(start); took > d {
		t.Fatalf("%s took %s (more than %s)", what, took, d)
	}
}

// Without a verdict: false at once, one check in the background, then the
// verdict; a fresh verdict is answered without checking again.
func TestCLIReadyWithoutVerdict(t *testing.T) {
	f := useFakeCLI(t)
	var got bool
	quickly(t, 2*time.Second, "CLIReady without a verdict", func() { got = CLIReady("p1") })
	if got {
		t.Fatal("ready before any preflight")
	}
	waitCLIBackground(t)
	if k := f.kinds(); !slices.Equal(k, []string{"version", "auth"}) {
		t.Fatalf("calls %v, want one preflight", k)
	}
	if !CLIReady("p1") {
		t.Fatal("not ready after a signed-in preflight")
	}
	for range 20 {
		if !CLIReady("p1") {
			t.Fatal("a fresh verdict changed")
		}
	}
	waitCLIBackground(t)
	if k := f.kinds(); len(k) != 2 {
		t.Fatalf("a fresh verdict was checked again: %v", k)
	}
	if len(f.runs()) != 0 {
		t.Fatal("an inference run was started")
	}
}

// An old verdict (past CLIStatusTTL, or forgotten) is checked once more in
// the background and answered as true meanwhile — an old "ready" as it is,
// an old "not ready" too (a request's own preflight decides); a fresh "not
// ready" is false.
func TestCLIReadyStaleVerdict(t *testing.T) {
	f := useFakeCLI(t)
	var offset time.Duration
	old := cliNow
	cliNow = func() time.Time { return time.Now().Add(offset) }
	t.Cleanup(func() { cliNow = old })

	WarmCLI("p1")
	waitCLIBackground(t)
	if !CLIReady("p1") {
		t.Fatal("not ready after a signed-in preflight")
	}

	// past the TTL, now signed out: the old "ready" once more, then "not"
	f.script("auth", authSignedOut)
	offset = CLIStatusTTL + time.Second
	if !CLIReady("p1") {
		t.Fatal("an old verdict was not answered")
	}
	waitCLIBackground(t)
	if CLIReady("p1") {
		t.Fatal("still ready after a signed-out check")
	}
	if k := f.kinds(); !slices.Equal(k, []string{"version", "auth", "version", "auth"}) {
		t.Fatalf("calls %v", k)
	}

	// forgotten (a settings change): the old "not ready" is answered as
	// true, then the new verdict
	f.script("auth", authSignedIn)
	ForgetCLIStatus()
	if !CLIReady("p1") {
		t.Fatal("a forgotten \"not ready\" was not answered as true")
	}
	waitCLIBackground(t)
	if !CLIReady("p1") {
		t.Fatal("not ready after signing in and a check")
	}
	// InvalidateCLIStatus forgets it as well
	f.script("auth", authSignedOut)
	InvalidateCLIStatus()
	if !CLIReady("p1") {
		t.Fatal("a forgotten verdict was not answered as it was")
	}
	waitCLIBackground(t)
	if CLIReady("p1") {
		t.Fatal("ready after InvalidateCLIStatus and a signed-out check")
	}
	if len(f.runs()) != 0 {
		t.Fatal("an inference run was started")
	}
}

// CLIReady returns at once while the CLI is slow to answer, also when many
// callers ask at the same time, and they start no more than one check.
func TestCLIReadyDoesNotWait(t *testing.T) {
	f := useFakeCLI(t)
	f.script("auth", "sleep 3s\n"+authSignedIn)
	quickly(t, 2*time.Second, "CLIReady while the CLI is slow", func() {
		if CLIReady("p1") {
			t.Error("ready before any verdict")
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for !slices.Contains(f.kinds(), "auth") {
		if time.Now().After(deadline) {
			t.Fatal("the background check did not reach `claude auth status`")
		}
		time.Sleep(20 * time.Millisecond)
	}
	quickly(t, 2*time.Second, "100 concurrent CLIReady calls", func() {
		var wg sync.WaitGroup
		for range 100 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if CLIReady("p1") {
					t.Error("ready while the first check runs")
				}
			}()
		}
		wg.Wait()
	})
	waitCLIBackground(t)
	if !CLIReady("p1") {
		t.Fatal("not ready after the slow check")
	}
	if k := f.kinds(); !slices.Equal(k, []string{"version", "auth"}) {
		t.Fatalf("calls %v, want one preflight", k)
	}
}

// The background checks run one at a time, each provider once, however many
// callers ask for however many providers.
func TestCLIReadySingleFlight(t *testing.T) {
	f := useFakeCLI(t)
	// signed out: not cached, so every provider's check runs the CLI
	f.script("auth", "sleep 300ms\n"+authSignedOut)
	providers := []string{"p1", "p2", "p3"}
	var wg sync.WaitGroup
	for _, p := range providers {
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				CLIReady(p)
			}()
		}
	}
	wg.Wait()
	waitCLIBackground(t)
	calls := f.calls()
	if len(calls) != 2*len(providers) {
		t.Fatalf("%d calls, want %d (one preflight per provider): %v", len(calls), 2*len(providers), f.kinds())
	}
	for i, c := range calls {
		want := "version"
		if i%2 == 1 {
			want = "auth"
		}
		if c.Kind != want {
			t.Fatalf("calls %v: two checks overlapped", f.kinds())
		}
		// the next check starts after the previous `auth status` (300 ms)
		if i > 0 && i%2 == 0 && time.Duration(c.At-calls[i-1].At) < 250*time.Millisecond {
			t.Errorf("check %d started %s after the previous auth status", i/2+1, time.Duration(c.At-calls[i-1].At))
		}
	}
	for _, p := range providers {
		if CLIReady(p) {
			t.Errorf("%s ready", p)
		}
	}
	waitCLIBackground(t)
	if n := len(f.calls()); n != 2*len(providers) {
		t.Fatalf("fresh verdicts were checked again: %d calls", n)
	}
}

// A check that started before the results were forgotten leaves a verdict
// that is not fresh (and no cached status): the next CLIReady checks again.
func TestCLIReadyCheckOverlappingAForget(t *testing.T) {
	f := useFakeCLI(t)
	f.script("auth", "sleep 500ms\n"+authSignedIn)
	CLIReady("p1")
	deadline := time.Now().Add(10 * time.Second)
	for !slices.Contains(f.kinds(), "auth") {
		if time.Now().After(deadline) {
			t.Fatal("the background check did not reach `claude auth status`")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ForgetCLIStatus()
	waitCLIBackground(t)
	if !CLIReady("p1") { // the verdict is kept, but old: answered, and checked again
		t.Fatal("the verdict of the overlapping check is lost")
	}
	waitCLIBackground(t)
	if k := f.kinds(); !slices.Equal(k, []string{"version", "auth", "version", "auth"}) {
		t.Fatalf("calls %v, want a second preflight that reads the CLI again", k)
	}
	if !CLIReady("p1") {
		t.Fatal("not ready")
	}
	waitCLIBackground(t)
	if n := len(f.calls()); n != 4 {
		t.Fatalf("%d calls after a fresh verdict", n)
	}
}

// WarmCLI checks every provider in the background; a second provider of the
// same CLI is answered from the cached status without running it again.
func TestWarmCLI(t *testing.T) {
	f := useFakeCLI(t)
	WarmCLI("a", "b", "")
	waitCLIBackground(t)
	if k := f.kinds(); !slices.Equal(k, []string{"version", "auth"}) {
		t.Fatalf("calls %v", k)
	}
	if !CLIReady("a") || !CLIReady("b") {
		t.Fatal("warmed providers not ready")
	}
	if len(f.runs()) != 0 {
		t.Fatal("an inference run was started")
	}
}

// The verdicts of CLIAuth and of a request's runs are CLIReady's too: a
// run refused because the CLI signed out makes the provider not ready at
// once.
func TestCLIReadyFollowsPreflightsAndRuns(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	if info := CLIAuth(context.Background(), tc.p.ID, true); info.State != CLIAuthSignedIn {
		t.Fatalf("CLIAuth %+v", info)
	}
	if !CLIReady(tc.p.ID) {
		t.Fatal("not ready after CLIAuth")
	}
	waitCLIBackground(t)
	if n := len(f.calls()); n != 2 {
		t.Fatalf("CLIReady checked again after CLIAuth: %v", f.kinds())
	}
	// the recorded stream of a signed-out CLI was asked with a schema (its
	// init offers the StructuredOutput tool)
	f.replayLines("run-1", "notloggedin-2.1.328.jsonl", 3, 5, 1)
	ctx := WithJSONSchema(tc.ctx("sonnet", ""), `{"type":"object","properties":{"zh":{"type":"string"}},"required":["zh"],"additionalProperties":false}`)
	_, err := tc.c.Complete(ctx, model.RoleTranslate, "s", "u", true)
	mustCode(t, err, CodeCLISignedOut, true)
	if CLIReady(tc.p.ID) {
		t.Fatal("ready after a run refused as signed out")
	}
	waitCLIBackground(t)
	if n := len(f.calls()); n != 3 {
		t.Fatalf("a fresh verdict after the refused run was checked again: %v", f.kinds())
	}
}

// ForgetCLIStatus keeps a pause for paid overage; InvalidateCLIStatus lifts
// it.
func TestForgetCLIStatusKeepsOveragePause(t *testing.T) {
	useFakeCLI(t)
	cliRT.mu.Lock()
	cliRT.overage = map[string]cliOverage{"p1": {}}
	cliRT.mu.Unlock()
	ForgetCLIStatus()
	if !CLIOveragePaused("p1") {
		t.Fatal("ForgetCLIStatus lifted the overage pause")
	}
	InvalidateCLIStatus()
	if CLIOveragePaused("p1") {
		t.Fatal("InvalidateCLIStatus kept the overage pause")
	}
}

// Cancelling CLIRuntime.Background ends the check that runs (its process
// with it) and drops the queued ones; nothing is recorded for them.
func TestCLIBackgroundStopsWithContext(t *testing.T) {
	f := useFakeCLI(t)
	f.script("auth", "hang\n")
	CLIReady("p1")
	CLIReady("p2")
	deadline := time.Now().Add(10 * time.Second)
	for !slices.Contains(f.kinds(), "auth") {
		if time.Now().After(deadline) {
			t.Fatal("the background check did not reach `claude auth status`")
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.cancelBackground()
	start := time.Now()
	if !WaitCLIBackground(10 * time.Second) {
		t.Fatal("the background check did not end after the cancel")
	}
	if took := time.Since(start); took > 8*time.Second {
		t.Fatalf("ending the check took %s", took)
	}
	cliRT.mu.Lock()
	_, p1 := cliRT.ready["p1"]
	_, p2 := cliRT.ready["p2"]
	cliRT.mu.Unlock()
	if p1 || p2 {
		t.Fatalf("verdicts recorded after the cancel: p1 %v p2 %v", p1, p2)
	}
	if k := f.kinds(); !slices.Equal(k, []string{"version", "auth"}) {
		t.Fatalf("calls %v: a queued check ran after the cancel", k)
	}
	// asked again after the stop: nothing runs
	if CLIReady("p1") {
		t.Fatal("ready")
	}
	waitCLIBackground(t)
	if n := len(f.calls()); n != 2 {
		t.Fatalf("a check ran after the stop: %v", f.kinds())
	}
}

// The user signs in in a terminal after a "not ready" verdict: once it is
// older than CLIStatusTTL, CLIReady answers true at once (the first
// "重试" goes ahead, its request's preflight finds the CLI signed in) and
// checks again in the background, which finds it ready. While the verdict
// is fresh it stays false.
func TestCLIReadyAfterSigningInInATerminal(t *testing.T) {
	f := useFakeCLI(t)
	var offset time.Duration
	old := cliNow
	cliNow = func() time.Time { return time.Now().Add(offset) }
	t.Cleanup(func() { cliNow = old })
	f.script("auth", authSignedOut)
	WarmCLI("p1")
	waitCLIBackground(t)
	if CLIReady("p1") {
		t.Fatal("ready although signed out")
	}
	f.script("auth", "sleep 1s\n"+authSignedIn) // signed in in a terminal
	offset = CLIStatusTTL / 2
	if CLIReady("p1") {
		t.Fatal("a fresh \"not ready\" was answered as true")
	}
	offset = CLIStatusTTL + time.Second
	var got bool
	quickly(t, 2*time.Second, "CLIReady with an old verdict", func() { got = CLIReady("p1") })
	if !got {
		t.Fatal("an old \"not ready\" was not answered as true")
	}
	waitCLIBackground(t)
	if !CLIReady("p1") {
		t.Fatal("not ready after the check found the CLI signed in")
	}
	if k := f.kinds(); !slices.Equal(k, []string{"version", "auth", "version", "auth"}) {
		t.Fatalf("calls %v", k)
	}
}

// A preflight whose probe failed for a passing reason (a crash of `claude
// --version`, a time-out, a cancel) leaves the verdict as it was: a "ready"
// stays ready, and where there was none, none is made up.
func TestCLIReadyKeepsVerdictOnPassingFailures(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	if info := CLIAuth(context.Background(), tc.p.ID, true); info.State != CLIAuthSignedIn {
		t.Fatalf("CLIAuth %+v", info)
	}
	f.script("version", "stderr boom\nexit 2\n")
	if info := CLIAuth(context.Background(), tc.p.ID, true); info.State != CLIAuthError || testCodeOf(info.Err) != CodeCLICrashed {
		t.Fatalf("CLIAuth after a crash %+v", info)
	}
	if !CLIReady(tc.p.ID) {
		t.Fatal("a crash of the probe made the provider not ready")
	}
	// A cancelled probe neither.
	f.script("version", "hang\n")
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	CLIAuth(ctx, tc.p.ID, true)
	if !CLIReady(tc.p.ID) {
		t.Fatal("a cancelled probe made the provider not ready")
	}
	// No verdict before: none after a crash.
	f.script("version", "stderr boom\nexit 2\n")
	CLIAuth(context.Background(), "p-new", true)
	cliRT.mu.Lock()
	_, made := cliRT.ready["p-new"]
	cliRT.mu.Unlock()
	if made {
		t.Fatal("a crash of the probe made up a verdict")
	}
	// A real "not ready" is noted as before.
	f.script("version", "stdout 2.1.330 (Claude Code)\n")
	f.script("auth", authSignedOut)
	if info := CLIAuth(context.Background(), tc.p.ID, true); info.State != CLIAuthNone {
		t.Fatalf("CLIAuth signed out %+v", info)
	}
	if CLIReady(tc.p.ID) {
		t.Fatal("ready after a signed-out preflight")
	}
	waitCLIBackground(t)
	if len(f.runs()) != 0 {
		t.Fatal("an inference run was started")
	}
}
