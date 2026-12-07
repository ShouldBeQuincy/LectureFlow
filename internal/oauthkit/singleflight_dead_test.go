// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package oauthkit

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

// R107 M1: a caller whose ctx has already ended starts no detached run
// (and does not join one either).
func TestGroupDeadCallerStartsNothing(t *testing.T) {
	var g Group[int]
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	v, err := g.Do(ctx, func(context.Context) (int, error) {
		calls.Add(1)
		return 1, nil
	})
	if !errors.Is(err, context.Canceled) || v != 0 {
		t.Fatalf("Do = %d, %v", v, err)
	}
	if g.Running() || calls.Load() != 0 {
		t.Fatalf("a run was started (running %v, calls %d)", g.Running(), calls.Load())
	}
	// a live caller still runs
	if v, err := g.Do(context.Background(), func(context.Context) (int, error) { calls.Add(1); return 2, nil }); err != nil || v != 2 || calls.Load() != 1 {
		t.Fatalf("live caller: %d %v (calls %d)", v, err, calls.Load())
	}
}
