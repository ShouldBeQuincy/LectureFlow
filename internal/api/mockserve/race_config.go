// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import "sync/atomic"

// raceConfig publishes a complete immutable value. Mock timing overrides in
// tests can be restored while an earlier request's timer is still running.
type raceConfig[T any] struct{ value atomic.Pointer[T] }

func newRaceConfig[T any](initial T) *raceConfig[T] {
	c := new(raceConfig[T])
	c.Store(initial)
	return c
}

func (c *raceConfig[T]) Load() T { return *c.value.Load() }

func (c *raceConfig[T]) Store(v T) { c.value.Store(&v) }
