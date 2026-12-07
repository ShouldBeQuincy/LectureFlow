// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"context"
	"sync"
)

// scanLock serializes scans and control operations. Its FIFO waiters keep a
// self-test from losing the lock to every new scan, and a cancelled waiter can
// leave the queue without waiting for a long running scan to finish.
type scanLock struct {
	mu      sync.Mutex
	held    bool
	waiters []*scanWaiter
}

type scanWaiter struct {
	ready   chan struct{}
	granted bool // guarded by scanLock.mu
}

func (l *scanLock) Lock() {
	l.mu.Lock()
	if !l.held && len(l.waiters) == 0 {
		l.held = true
		l.mu.Unlock()
		return
	}
	w := &scanWaiter{ready: make(chan struct{})}
	l.waiters = append(l.waiters, w)
	l.mu.Unlock()
	<-w.ready
}

func (l *scanLock) LockContext(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	l.mu.Lock()
	if !l.held && len(l.waiters) == 0 {
		l.held = true
		l.mu.Unlock()
		return true
	}
	w := &scanWaiter{ready: make(chan struct{})}
	l.waiters = append(l.waiters, w)
	l.mu.Unlock()
	select {
	case <-w.ready:
		if ctx.Err() != nil {
			l.Unlock()
			return false
		}
		return true
	case <-ctx.Done():
		l.mu.Lock()
		if w.granted {
			l.mu.Unlock()
			l.Unlock()
			return false
		}
		for i, queued := range l.waiters {
			if queued == w {
				copy(l.waiters[i:], l.waiters[i+1:])
				l.waiters[len(l.waiters)-1] = nil
				l.waiters = l.waiters[:len(l.waiters)-1]
				break
			}
		}
		l.mu.Unlock()
		return false
	}
}

func (l *scanLock) TryLock() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held || len(l.waiters) != 0 {
		return false
	}
	l.held = true
	return true
}

func (l *scanLock) Unlock() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held {
		panic("sched: unlock of unlocked scan lock")
	}
	if len(l.waiters) == 0 {
		l.held = false
		return
	}
	w := l.waiters[0]
	copy(l.waiters, l.waiters[1:])
	l.waiters[len(l.waiters)-1] = nil
	l.waiters = l.waiters[:len(l.waiters)-1]
	w.granted = true
	close(w.ready)
}
