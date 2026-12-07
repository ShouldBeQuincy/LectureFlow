// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

//go:build !windows

package claudecli

import "syscall"

// processAlive reports whether process pid is still running (a zombie
// counts until it is reaped; the grandchild is reaped by init quickly).
func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}
