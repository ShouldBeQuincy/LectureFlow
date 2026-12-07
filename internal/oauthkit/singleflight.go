// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package oauthkit

import (
	"context"
	"sync"
)

// Group runs one function at a time for all its callers: a Do while a run
// is in progress waits for that run's result instead of starting another
// (a token refresh: concurrent 401s refresh once, and a rotating refresh
// token is never sent twice). The zero Group is ready to use.
type Group[T any] struct {
	mu sync.Mutex
	f  *flight[T]
}

type flight[T any] struct {
	done chan struct{}
	val  T
	err  error
}

// Do returns the result of the run in progress, or starts fn and returns
// its result. fn runs with ctx's values but without its cancellation: a
// caller that gives up (its ctx ends; Do then returns ctx.Err()) neither
// aborts the run for the others nor drops an answer that already rotated a
// credential; fn must bound itself (request timeouts). A Do after the run
// ended starts a new one. A Do whose ctx has already ended returns
// ctx.Err() and starts nothing: a caller that gave up must not leave a
// detached run behind (the owner of what fn uses may be shutting it down;
// fn should still check that itself, see chatgptauth.Client.Close).
func (g *Group[T]) Do(ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, err
	}
	g.mu.Lock()
	f := g.f
	if f == nil {
		f = &flight[T]{done: make(chan struct{})}
		g.f = f
		go func() {
			v, err := fn(context.WithoutCancel(ctx))
			g.mu.Lock()
			f.val, f.err = v, err
			g.f = nil
			g.mu.Unlock()
			close(f.done)
		}()
	}
	g.mu.Unlock()
	select {
	case <-f.done:
		return f.val, f.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// Running reports whether a run is in progress.
func (g *Group[T]) Running() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.f != nil
}
