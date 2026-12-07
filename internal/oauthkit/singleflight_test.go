// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package oauthkit

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGroupRunsOnceForConcurrentCallers(t *testing.T) {
	var g Group[string]
	var calls atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{})
	fn := func(context.Context) (string, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return "tok_test_1", nil
	}
	const n = 32
	var wg sync.WaitGroup
	results := make([]string, n)
	go func() { _, _ = g.Do(context.Background(), fn) }()
	<-started
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			v, err := g.Do(context.Background(), fn)
			if err != nil {
				t.Error(err)
			}
			results[i] = v
		}(i)
	}
	time.Sleep(20 * time.Millisecond) // let them all join the run
	if !g.Running() {
		t.Fatal("not running")
	}
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("fn ran %d times", calls.Load())
	}
	for _, r := range results {
		if r != "tok_test_1" {
			t.Fatalf("result %q", r)
		}
	}
	// A later call runs again.
	v, err := g.Do(context.Background(), func(context.Context) (string, error) { return "tok_test_2", nil })
	if err != nil || v != "tok_test_2" {
		t.Fatalf("second run %q %v", v, err)
	}
}

func TestGroupCallerCancelDoesNotAbortRun(t *testing.T) {
	var g Group[int]
	release := make(chan struct{})
	runCtxErr := make(chan error, 1)
	finished := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := g.Do(ctx, func(rctx context.Context) (int, error) {
			<-release
			runCtxErr <- rctx.Err()
			close(finished)
			return 7, nil
		})
		errc <- err
	}()
	for !g.Running() {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller err %v", err)
	}
	// Another caller joins the same run and gets its result.
	got := make(chan int, 1)
	calling := make(chan struct{})
	go func() {
		close(calling)
		v, _ := g.Do(context.Background(), func(context.Context) (int, error) { return -1, nil })
		got <- v
	}()
	<-calling
	time.Sleep(50 * time.Millisecond)
	close(release)
	<-finished
	if err := <-runCtxErr; err != nil {
		t.Fatalf("the run's context was cancelled: %v", err)
	}
	if v := <-got; v != 7 {
		t.Fatalf("joined caller got %d", v)
	}
}
