// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

//go:build windows

package claudecli

import (
	"os/exec"
	"sync"
	"syscall"

	"lectureflow/internal/procutil"
)

// createNoWindow is CREATE_NO_WINDOW: no console window flashes up (the
// desktop app's service has no console; internal/colab/hide_windows.go).
const createNoWindow = 0x08000000

// procTree is the CLI's process tree. procutil.Start (procutil.Tied) puts
// the CLI into a job object with KILL_ON_JOB_CLOSE before it runs, so every
// process it starts is a member too; closing the job ends them all at once,
// and the system closes it when LectureFlow ends, however it ends.
type procTree struct {
	cmd *exec.Cmd

	mu   sync.Mutex
	proc *procutil.Process
}

// newTree prepares cmd (hidden window; cmd.Cancel ends the whole tree).
func newTree(cmd *exec.Cmd) *procTree {
	t := &procTree{cmd: cmd}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	cmd.Cancel = t.kill
	return t
}

// started records the job of the started CLI.
func (t *procTree) started(p *procutil.Process) {
	t.mu.Lock()
	t.proc = p
	t.mu.Unlock()
}

// kill ends the tree: the job is closed (every member is killed) and the CLI
// itself is killed as well (for a job that could not be created, or a kill
// before the CLI was put into it). Safe to call more than once.
func (t *procTree) kill() error {
	t.mu.Lock()
	p := t.proc
	t.mu.Unlock()
	if p != nil {
		_ = p.Close()
	}
	if t.cmd.Process != nil {
		_ = t.cmd.Process.Kill()
	}
	return nil
}

// cleanup runs after cmd.Wait: whatever the CLI left running in its job
// ends with the job.
func (t *procTree) cleanup() {
	t.mu.Lock()
	p := t.proc
	t.mu.Unlock()
	if p != nil {
		_ = p.Close()
	}
}
