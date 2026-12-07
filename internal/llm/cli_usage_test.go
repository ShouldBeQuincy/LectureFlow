// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/claudecli"
	"lectureflow/internal/model"
)

// The first CLI process has begun answering. Hold its stream at message_start
// until a fresh preflight and a second request have reported the new limits.
func TestCLIUsageLateResponse(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	var published []string
	rt := cliRT.runtime()
	rt.OnLimits = func(_ string, plan string, l *claudecli.Limits, _ time.Time) {
		published = append(published, plan)
	}
	ConfigureCLI(rt)
	oldReset := time.Now().Add(time.Hour).Truncate(time.Second)
	newReset := oldReset.Add(7 * time.Hour)
	f.script("run-1", cliSuccessScript("old", cliRateLimitAt(false, oldReset.Unix()), cliUsage))
	f.script("run-2", cliSuccessScript("new", cliRateLimitAt(true, newReset.Unix()), cliUsage))
	ctx, cancel := context.WithTimeout(tc.ctx("sonnet", "high"), 15*time.Second)
	defer cancel()
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var oldErr error
	go func() {
		defer close(done)
		ctx := WithFirstEventHook(ctx, func() {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
		_, oldErr = tc.c.Complete(ctx, model.RoleSummary, "s", "u", false)
	}()
	defer func() { unblock(); <-done }()
	select {
	case <-started:
	case <-done:
		t.Fatalf("first request ended before the stream started: %v", oldErr)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if a := CLIAuth(ctx, tc.p.ID, true); a.State != CLIAuthSignedIn || a.Plan != "team" {
		t.Fatalf("new preflight: %+v", a)
	}
	if _, err := tc.c.Complete(ctx, model.RoleSummary, "s", "u", false); err != nil {
		t.Fatal(err)
	}
	unblock()
	<-done
	if oldErr != nil {
		t.Fatal(oldErr)
	}
	l, _, ok := CLILimits(tc.p.ID)
	if !ok || !l.Overage.InUse || l.ResetsAt == nil || !l.ResetsAt.Equal(newReset) || !CLIOveragePaused(tc.p.ID) || !slices.Equal(published, []string{"team"}) {
		t.Fatalf("after the late answer: limits %+v, callbacks %v, paused %v", l, published, CLIOveragePaused(tc.p.ID))
	}
	if _, err := tc.c.Complete(ctx, model.RoleSummary, "s", "u", false); err == nil || len(f.runs()) != 2 {
		t.Fatalf("the new pause did not hold: %v, %d runs", err, len(f.runs()))
	}
}

func TestCLIUsageOnFailedRequests(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	var events []string
	rt := cliRT.runtime()
	rt.OnLimits = func(_ string, plan string, l *claudecli.Limits, _ time.Time) {
		if l == nil {
			events = append(events, "cleared")
			return
		}
		events = append(events, plan)
	}
	ConfigureCLI(rt)
	f.script("run-1", cliSuccessScript("ok", cliRateLimit(false), cliUsage))
	f.replay("run-2", "i-fable-credits-2.1.330.jsonl", 1)
	f.script("run-3", cliWithRateLimit(t, "auth-401.txt", cliRateLimit(false)))
	request := func(m string) error {
		_, err := tc.c.Complete(tc.ctx(m, "high"), model.RoleSummary, "s", "u", false)
		return err
	}
	if err := request("sonnet"); err != nil {
		t.Fatal(err)
	}
	mustCode(t, request("fable"), CodeCLIModelNeedsCredits, true)
	if !slices.Equal(events, []string{"team"}) {
		t.Fatalf("the model-specific refusal changed the account: %v", events)
	}
	mustCode(t, request("sonnet"), CodeCLISignedOut, true)
	if !slices.Equal(events, []string{"team", "cleared"}) {
		t.Fatalf("the authentication failure published a window: %v", events)
	}
	if _, _, ok := CLILimits(tc.p.ID); ok {
		t.Error("the signed-out account retained its limits")
	}
}

// A deferred end or an answer without billing data from the superseded
// probe cannot admit a second attempt through the new account's pause.
func TestCLIUsageOverageProbeOwner(t *testing.T) {
	useFakeCLI(t)
	start := func() uint64 {
		t.Helper()
		noteCLILimits("cli", &claudecli.Limits{Overage: claudecli.Overage{InUse: true, Known: true}})
		AllowCLIOverageProbe("cli")
		paused, _, probe, wait := cliRT.overageGate("cli", 0)
		if paused || probe == 0 || wait != nil {
			t.Fatal("explicit probe did not acquire the pause")
		}
		return probe
	}
	old := start()
	InvalidateCLIStatus()
	current := start()
	if _, concluded := cliRT.concludeOverageProbe("cli", old); concluded {
		t.Fatal("a late answer decided the new account's probe")
	}
	cliRT.endOverageProbe("cli", old)
	if paused, _, probe, wait := cliRT.overageGate("cli", old); paused || probe != 0 || wait == nil {
		t.Fatal("a retry of the old request could run alongside the current probe")
	}
	if _, concluded := cliRT.concludeOverageProbe("cli", current); !concluded {
		t.Fatal("the current probe could not conclude its own pause")
	}
}

func TestCLIUsageOverlappingPreflights(t *testing.T) {
	f := useFakeCLI(t)
	ctx := context.Background()
	gen := cliRT.generation()
	// Pause the first preflight immediately after its processes have returned,
	// before it can publish its verdict. A fresh check in the same generation
	// now reports a signed-out account.
	old, err := cliPreflightIn(ctx, "cli", "CLI", "", false, gen)
	if err != nil {
		t.Fatal(err)
	}
	f.script("auth", authSignedOut)
	if got := CLIAuth(ctx, "cli", true); got.State != CLIAuthNone {
		t.Fatalf("new preflight: %+v", got)
	}
	cliRT.noteReady("cli", gen, old.login, nil)
	cliRT.noteAuth("cli", gen, old.login, cliAuthInfoOf(old, nil))
	old.noteCLILimits("cli", &claudecli.Limits{Type: "five_hour", Status: "allowed"})
	if a, ok := CLIAuthCached("cli"); !ok || a.State != CLIAuthNone || CLIReady("cli") {
		t.Fatalf("the old preflight replaced the newer sign-out: %+v", a)
	}
	if _, _, ok := CLILimits("cli"); ok {
		t.Error("late limits reached the signed-out account")
	}
}

func TestCLIUsageRediscoveredPath(t *testing.T) {
	f := useFakeCLI(t)
	ctx := context.Background()
	old, err := cliPreflight(ctx, "cli", "CLI", "", false)
	if err != nil {
		t.Fatal(err)
	}
	l := &claudecli.Limits{Type: "five_hour", Status: "allowed"}
	old.noteCLILimits("cli", l)
	// The resolved path changes without a settings write. The replacement
	// disappears before its version probe, so no new observation can help.
	other := old
	other.path = filepath.Join(t.TempDir(), "missing-cli")
	if _, err := cliRT.probeShared(ctx, other, cliRT.generation(), false); err == nil {
		t.Fatal("missing executable passed its probe")
	}
	old.noteCLILimits("cli", l)
	if _, _, ok := CLILimits("cli"); ok || len(f.runs()) != 0 {
		t.Fatal("the previous executable could still publish its limits")
	}
}

func TestCLIUsageReprobeAndRestart(t *testing.T) {
	f := useFakeCLI(t)
	now := time.Now()
	clock := cliNow
	cliNow = func() time.Time { return now }
	t.Cleanup(func() { cliNow = clock })
	ctx := context.Background()
	var oldEvents, newEvents []string
	rt := cliRT.runtime()
	rt.OnLimits = func(_ string, plan string, _ *claudecli.Limits, _ time.Time) { oldEvents = append(oldEvents, plan) }
	ConfigureCLI(rt)
	check := func() cliReady {
		t.Helper()
		r, err := cliPreflight(ctx, "cli", "CLI", "", false)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	old := check()
	oldReset := now.Add(2 * time.Hour).UTC()
	l := &claudecli.Limits{Type: "five_hour", Status: "allowed", ResetsAt: &oldReset, Overage: claudecli.Overage{InUse: true, Known: true}}
	old.noteCLILimits("cli", l)
	now = now.Add(CLIStatusTTL + time.Second)
	if _, _, ok := CLILimits("cli"); !ok || len(f.calls()) != 2 {
		t.Fatal("reading past the TTL removed the report or ran the CLI")
	}
	next := check()
	if _, _, ok := CLILimits("cli"); ok || !CLIOveragePaused("cli") {
		t.Fatal("a new auth observation retained limits or lifted the paid-overage pause")
	}
	next.noteCLILimits("cli", l)
	rt.OnLimits = func(_ string, plan string, _ *claudecli.Limits, _ time.Time) { newEvents = append(newEvents, plan) }
	ConfigureCLI(rt)
	old.noteCLILimits("cli", l)
	next.noteCLILimits("cli", l)
	if _, _, ok := CLILimits("cli"); ok || len(newEvents) != 0 || !slices.Equal(oldEvents, []string{"team", "", "team", ""}) {
		t.Fatalf("old runtime published into the new one: old %v, new %v", oldEvents, newEvents)
	}
	later := oldReset.Add(5 * time.Hour)
	latest := *l
	latest.ResetsAt = &later
	check().noteCLILimits("cli", &latest)
	old.noteCLILimits("cli", l)
	if paused, until, _, _ := cliRT.overageGate("cli", 0); !paused || !until.Equal(later) {
		t.Fatalf("old spending shortened the new pause: paused %v, until %v", paused, until)
	}
	if !slices.Equal(newEvents, []string{"team"}) || len(f.runs()) != 0 {
		t.Fatalf("new runtime: %v, calls %v", newEvents, f.kinds())
	}
	InvalidateCLIStatus()
	if paused, until := old.noteCLILimits("cli", l); !paused || !until.IsZero() {
		t.Fatalf("late spending after a reset: paused %v, old account's reset time %v", paused, until)
	}
}
