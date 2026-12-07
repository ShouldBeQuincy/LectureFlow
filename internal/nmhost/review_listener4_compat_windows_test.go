// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package nmhost

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// Review, round 4, of the listener: who else may own the pipe name. These
// tests use only functions the original pipe_windows.go also has, so they
// build against it through -overlay for a comparison.

const review4ChildEnv = "LECTUREFLOW_REVIEW4_CHILD" // "squat|name" or "instance|name"

// TestReview4Child is the child side of the tests below; it does nothing
// unless review4ChildEnv is set. "squat" creates the pipe name itself (its
// first instance); "instance" adds an instance to an existing pipe. It
// prints "created" or "error: ..." and holds the instance until stdin
// closes (at most 15 s).
func TestReview4Child(t *testing.T) {
	v := os.Getenv(review4ChildEnv)
	if v == "" {
		return
	}
	mode, name, _ := strings.Cut(v, "|")
	h, err := createPipeInstance(name, nil, mode == "squat")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println("created")
	done := make(chan struct{})
	go func() {
		io.Copy(io.Discard, os.Stdin)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
	}
	windows.CloseHandle(h)
}

// review4Spawn starts this test binary as a child in mode for name, at low
// integrity when low is set, and returns its first line and a stop func.
func review4Spawn(t *testing.T, mode, name string, low bool) (string, func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestReview4Child$")
	cmd.Env = append(os.Environ(), review4ChildEnv+"="+mode+"|"+name)
	if low {
		cmd.SysProcAttr = &syscall.SysProcAttr{Token: syscall.Token(lowIntegrityToken(t))}
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start a child (low integrity %v): %v", low, err)
	}
	lines := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(out).ReadString('\n')
		lines <- strings.TrimSpace(line)
		io.Copy(io.Discard, out)
	}()
	stop := func() {
		stdin.Close()
		done := make(chan struct{})
		go func() {
			cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			cmd.Process.Kill()
			<-done
		}
	}
	select {
	case line := <-lines:
		return line, stop
	case <-time.After(10 * time.Second):
		stop()
		t.Fatalf("the child (low integrity %v) said nothing in 10 s", low)
	}
	return "", stop
}

// Another process of this user that created the name first, at medium or
// at low integrity: Listen refuses the name (ErrInUse) instead of joining.
func TestReview4SquatBeforeListenIsRefused(t *testing.T) {
	for _, low := range []bool{false, true} {
		ep := uniquePipe(t)
		res, stop := review4Spawn(t, "squat", ep, low)
		if res != "created" {
			stop()
			t.Fatalf("the child (low integrity %v) could not create the pipe: %q", low, res)
		}
		ln, err := Listen(ep)
		if ln != nil {
			ln.Close()
		}
		stop()
		if !errors.Is(err, ErrInUse) {
			t.Errorf("Listen over a pipe another process created first (low integrity %v) = %v, want ErrInUse", low, err)
		}
	}
}

// After Listen, can another process add an instance of the name (and so
// take some of the clients)? Windows lets the owner's own processes at the
// same integrity do it (the DACL grants the user GENERIC_ALL); a low
// integrity process of the same user must be refused (no write up).
func TestReview4InstanceAfterListen(t *testing.T) {
	ep := uniquePipe(t)
	ln, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	lowRes, stopLow := review4Spawn(t, "instance", ep, true)
	stopLow()
	medRes, stopMed := review4Spawn(t, "instance", ep, false)
	stopMed()
	t.Logf("another process of this user adds an instance after Listen: medium integrity %q, low integrity %q", medRes, lowRes)
	if !strings.HasPrefix(lowRes, "error:") {
		t.Errorf("a low integrity process of this user added an instance of the listener's pipe: %q", lowRes)
	}
}
