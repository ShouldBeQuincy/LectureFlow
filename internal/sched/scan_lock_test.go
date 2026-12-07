// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"context"
	"testing"
	"time"
)

func TestScanLockCancelledWaiterAndFIFO(t *testing.T) {
	var l scanLock
	l.Lock()
	queued := func(n int) {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			l.mu.Lock()
			got := len(l.waiters)
			l.mu.Unlock()
			if got == n {
				return
			}
			select {
			case <-deadline:
				t.Fatalf("%d waiters queued, want %d", got, n)
			case <-time.After(time.Millisecond):
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan bool, 1)
	go func() { first <- l.LockContext(ctx) }()
	queued(1)
	order := make(chan int, 2)
	release := make(chan struct{})
	for i := 1; i <= 2; i++ {
		go func(i int) {
			l.Lock()
			order <- i
			<-release
			l.Unlock()
		}(i)
		queued(i + 1)
	}
	cancel()
	select {
	case got := <-first:
		if got {
			l.Unlock()
			t.Fatal("cancelled waiter acquired the lock")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled waiter did not leave the queue")
	}
	l.Unlock()
	for want := 1; want <= 2; want++ {
		select {
		case got := <-order:
			if got != want {
				t.Fatalf("acquisition order %d, want %d", got, want)
			}
			release <- struct{}{}
		case <-time.After(2 * time.Second):
			t.Fatalf("waiter %d did not acquire the lock", want)
		}
	}
}
