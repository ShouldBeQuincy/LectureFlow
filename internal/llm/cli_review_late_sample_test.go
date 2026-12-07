// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/claudecli"
	"lectureflow/internal/model"
)

// Review finding 4 (2026-11-28): under one sign-in, an earlier request's
// answer without overage arrives after a later request confirmed paid
// overage and paused the provider. The late answer is older news than the
// pause (sent before it began): the provider stays paused, and neither the
// cached limits nor the usage receiver (OnLimits) go back to "no overage"
// with the older reset time.
func TestReviewOlderCLISampleAfterConfirmedPause(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	var mu sync.Mutex
	var last bool
	var stamp int64
	published := func() (bool, int64) {
		mu.Lock()
		defer mu.Unlock()
		return last, stamp
	}
	rt := cliRT.runtime()
	rt.OnLimits = func(_, _ string, l *claudecli.Limits, _ time.Time) {
		if l != nil && l.ResetsAt != nil {
			mu.Lock()
			last, stamp = l.Overage.InUse, l.ResetsAt.Unix()
			mu.Unlock()
		}
	}
	ConfigureCLI(rt)
	oldReset := time.Now().Add(6 * time.Hour).Unix()
	newReset := time.Now().Add(time.Hour).Unix()
	f.script("run-1", cliSuccessScript("slow, older", cliRateLimitAt(false, oldReset), cliUsage))
	f.script("run-2", cliSuccessScript("confirmed paid", cliRateLimitAt(true, newReset), cliUsage))
	ctx, cancel := context.WithTimeout(tc.ctx("sonnet", "high"), 12*time.Second)
	defer cancel()
	start, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var one error
	go func() {
		defer close(done)
		_, one = tc.c.Complete(WithFirstEventHook(ctx, func() {
			close(start)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}), model.RoleSummary, "system", "test", false)
	}()
	defer func() { unblock(); <-done }()
	select {
	case <-start:
	case <-done:
		t.Fatalf("first request returned early: %v", one)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := tc.c.Complete(ctx, model.RoleSummary, "system", "test", false); err != nil {
		t.Fatal(err)
	}
	if inUse, at := published(); !CLIOveragePaused(tc.p.ID) || !inUse || at != newReset {
		t.Fatal("second request did not publish the confirmed pause")
	}
	unblock()
	<-done
	if one != nil {
		t.Fatal(one)
	}
	snap, _, ok := CLILimits(tc.p.ID)
	if !ok || snap.ResetsAt == nil {
		t.Fatal("no snapshot")
	}
	inUse, at := published()
	if !CLIOveragePaused(tc.p.ID) || !snap.Overage.InUse || !inUse || at != newReset {
		t.Fatalf("actuallyPaused=%t cachedInUse=%t publishedInUse=%t publishedResetIsOlder=%t",
			CLIOveragePaused(tc.p.ID), snap.Overage.InUse, inUse, at == oldReset)
	}
	if snap.ResetsAt.Unix() != newReset {
		t.Fatalf("the cached reset time is the older answer's: %v, want %v", snap.ResetsAt.Unix(), newReset)
	}
}
