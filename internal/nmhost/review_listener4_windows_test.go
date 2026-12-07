// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package nmhost

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Review, round 4, of the listener's create-before-close Accept: handles
// over many refused clients, the error path when no replacement can be
// created, Close racing a pending ConnectNamedPipe, and the DACL of
// instances long after the first one is gone.

// review4RefusingDialer makes Dial refuse every server (a low integrity
// token): the client connects and leaves at once.
func review4RefusingDialer(t *testing.T) {
	t.Helper()
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	real := serverTokenOf
	t.Cleanup(func() { serverTokenOf = real })
	serverTokenOf = func(windows.Handle) (pipeServerToken, error) {
		return pipeServerToken{user: me.User.Sid, integrity: mandatoryLowRID}, nil
	}
}

// 10 000 refused clients: the process's handle count after 2000 and after
// 10 000 stays at the same level (a one-off cost, not a leak per client).
func TestReview4RefusedDialsHandleGrowth(t *testing.T) {
	ep := uniquePipe(t)
	ln, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	review4RefusingDialer(t)
	dial := func(n int) {
		for i := range n {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			c, err := Dial(ctx, ep)
			cancel()
			if c != nil {
				c.Close()
			}
			if !errors.Is(err, ErrForeign) {
				t.Fatalf("dial %d: %v", i, err)
			}
		}
	}
	dial(200)
	c0 := reviewHandleCount(t)
	dial(2000)
	c1 := reviewHandleCount(t)
	dial(8000)
	c2 := reviewHandleCount(t)
	t.Logf("process handles: %d after 200 refused clients, %d after 2200, %d after 10 200", c0, c1, c2)
	if c1-c0 > 10 || c2-c1 > 10 {
		t.Errorf("handles grew with the number of clients: %d, %d, %d", c0, c1, c2)
	}
}

// When no replacement instance can be created, Accept closes the client's
// instance, returns an error and leaves no handle behind; Close still
// works afterwards.
func TestReview4AcceptReplacementFailure(t *testing.T) {
	// A pipe whose DACL gives this user read access only: a new instance of
	// it (FILE_CREATE_PIPE_INSTANCE) is refused.
	sid, err := currentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GR;;;" + sid + ")")
	if err != nil {
		t.Fatal(err)
	}
	blockName := uniquePipe(t)
	blocker, err := createPipeInstance(blockName, &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(blocker)
	if h, err := createPipeInstance(blockName, nil, false); err == nil {
		windows.CloseHandle(h)
		t.Fatal("the read-only pipe accepted a new instance")
	}
	before := reviewHandleCount(t)
	for range 20 {
		ep := uniquePipe(t)
		ln, err := Listen(ep)
		if err != nil {
			t.Fatal(err)
		}
		pl := ln.(*pipeListener)
		pl.name = blockName // replacements cannot be created
		res := make(chan error, 1)
		go func() {
			c, err := ln.Accept()
			if err == nil {
				c.Close()
			}
			res <- err
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		c, derr := Dial(ctx, ep)
		cancel()
		select {
		case err := <-res:
			if err == nil || !strings.Contains(err.Error(), "create pipe") {
				t.Errorf("Accept without a replacement = %v, want a create pipe error", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Accept did not return")
		}
		if c != nil {
			// The client's instance was closed: its read ends.
			_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, err := c.Read(make([]byte, 1)); err == nil {
				t.Error("the client's connection stayed usable")
			}
			c.Close()
		} else {
			t.Logf("dial: %v", derr)
		}
		if err := ln.Close(); err != nil {
			t.Fatal(err)
		}
	}
	after := reviewHandleCount(t)
	t.Logf("process handles %d before, %d after 20 failed replacements", before, after)
	if after-before > 10 {
		t.Errorf("20 failed replacements left %d handles", after-before)
	}
}

// Close while Accept waits in ConnectNamedPipe, 200 times: Close returns at
// once, Accept ends with net.ErrClosed, nothing serves the name afterwards
// (ErrNotListening) and no handle is left.
func TestReview4CloseRacesPendingAccept(t *testing.T) {
	warm, err := Listen(uniquePipe(t))
	if err != nil {
		t.Fatal(err)
	}
	warm.Close()
	before := reviewHandleCount(t)
	for i := range 200 {
		ep := uniquePipe(t)
		ln, err := Listen(ep)
		if err != nil {
			t.Fatal(err)
		}
		res := make(chan error, 1)
		go func() {
			c, err := ln.Accept()
			if err == nil {
				c.Close()
			}
			res <- err
		}()
		time.Sleep(time.Duration(rand.IntN(3000)) * time.Microsecond)
		start := time.Now()
		if err := ln.Close(); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("round %d: Close took %v", i, d)
		}
		select {
		case err := <-res:
			if !errors.Is(err, net.ErrClosed) {
				t.Fatalf("round %d: Accept after Close = %v", i, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("round %d: Accept still waiting 2 s after Close", i)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		c, err := Dial(ctx, ep)
		cancel()
		if c != nil {
			c.Close()
		}
		if !errors.Is(err, ErrNotListening) {
			t.Fatalf("round %d: dial after Close = %v, want ErrNotListening", i, err)
		}
	}
	after := reviewHandleCount(t)
	t.Logf("process handles %d before, %d after 200 Close/Accept races", before, after)
	if after-before > 10 {
		t.Errorf("200 rounds left %d handles", after-before)
	}
}

// After a failed replacement no instance of the name is left and the next
// Accept creates the pipe anew (l.next invalid): that pipe must get the
// listener's DACL too, not the default one.
func TestReview4RecreatedPipeKeepsDACL(t *testing.T) {
	ep := uniquePipe(t)
	ln, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	pl := ln.(*pipeListener)
	windows.CloseHandle(pl.next) // the state Accept leaves after a failed replacement
	pl.next = windows.InvalidHandle
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			close(accepted)
			return
		}
		accepted <- c
	}()
	var c net.Conn
	deadline := time.Now().Add(5 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		c, err = Dial(ctx, ep)
		cancel()
		if err == nil || !errors.Is(err, ErrNotListening) || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond) // Accept has not created the pipe yet
	}
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s, ok := <-accepted
	if !ok {
		t.Fatal("accept failed")
	}
	defer s.Close()
	sd, err := windows.GetSecurityInfo(reviewRawHandle(t, s.(*pipeConn).File), windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if dacl := sd.String(); !strings.HasPrefix(dacl, "D:P") || strings.Count(dacl, "(A;") != 1 {
		t.Fatalf("the re-created pipe has DACL %s, want the protected user-only one", dacl)
	}
}

// Thirty accept cycles, long after the first instance is gone: every
// connection's pipe still has the protected user-only DACL.
func TestReview4DACLAfterManyReplacements(t *testing.T) {
	ep := uniquePipe(t)
	ln, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				close(accepted)
				return
			}
			accepted <- c
		}
	}()
	first := ""
	for i := range 30 {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		c, err := Dial(ctx, ep)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		s := <-accepted
		h := reviewRawHandle(t, s.(*pipeConn).File)
		sd, err := windows.GetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		dacl := sd.String()
		if first == "" {
			first = dacl
		}
		if dacl != first || !strings.HasPrefix(dacl, "D:P") || strings.Count(dacl, "(A;") != 1 {
			t.Fatalf("connection %d: DACL %s, first %s", i, dacl, first)
		}
		c.Close()
		s.Close()
	}
	t.Logf("30 connections, DACL %s", first)
}
