// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

//go:build !windows

package claudecli

import (
	"os/exec"
	"sync"
	"syscall"

	"lectureflow/internal/procutil"
)

// procTree is the CLI's process tree: the CLI runs in a process group of its
// own, and ending the tree kills the whole group (internal/colab
// login_unix.go). procutil.Start (procutil.Tied) adds the parent death
// signal on Linux; macOS has none, so a CLI there can outlive a crash of
// LectureFlow.
type procTree struct {
	cmd *exec.Cmd

	mu   sync.Mutex
	proc *procutil.Process
}

// newTree prepares cmd (own process group; cmd.Cancel ends the whole tree).
func newTree(cmd *exec.Cmd) *procTree {
	t := &procTree{cmd: cmd}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = t.kill
	return t
}

func (t *procTree) started(p *procutil.Process) {
	t.mu.Lock()
	t.proc = p
	t.mu.Unlock()
}

// kill sends SIGKILL to the group and to the CLI (a group that is gone
// already is fine). Safe to call more than once.
func (t *procTree) kill() error {
	if t.cmd.Process != nil {
		pid := t.cmd.Process.Pid
		if pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
		_ = t.cmd.Process.Kill()
	}
	return nil
}

// cleanup runs after cmd.Wait: whatever the CLI left running in its group is
// killed.
func (t *procTree) cleanup() {
	if t.cmd.Process != nil && t.cmd.Process.Pid > 0 {
		_ = syscall.Kill(-t.cmd.Process.Pid, syscall.SIGKILL)
	}
	t.mu.Lock()
	p := t.proc
	t.mu.Unlock()
	if p != nil {
		_ = p.Close()
	}
}
