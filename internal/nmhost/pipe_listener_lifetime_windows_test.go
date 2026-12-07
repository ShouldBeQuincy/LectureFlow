// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package nmhost

import (
	"context"
	"errors"
	"net"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestPipeListenerRequiresFirstInstance(t *testing.T) {
	ep := uniquePipe(t)
	sa, err := pipeSecurity()
	if err != nil {
		t.Fatal(err)
	}
	squatter, err := createPipeInstance(ep, sa, false)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(squatter)
	ln, err := Listen(ep)
	if ln != nil {
		ln.Close()
	}
	if !errors.Is(err, ErrInUse) {
		t.Fatalf("Listen over an existing pipe = %v, want ErrInUse", err)
	}
}

func TestPipeListenerReplacementKeepsSecurityAndCloses(t *testing.T) {
	ep := uniquePipe(t)
	ln, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 2)
	done := make(chan error, 1)
	go func() {
		for range 2 {
			c, err := ln.Accept()
			if err != nil {
				done <- err
				return
			}
			accepted <- c
		}
		_, err := ln.Accept()
		done <- err
	}()
	var descriptors [2]string
	type pipeInfo struct{ flags, outSize, inSize, maxInstances, state uint32 }
	var info [2]pipeInfo
	for i := range 2 {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		c, err := Dial(ctx, ep)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		server := <-accepted
		sd, err := windows.GetSecurityInfo(windows.Handle(server.(*pipeConn).File.Fd()), windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		descriptors[i] = sd.String()
		h := windows.Handle(server.(*pipeConn).File.Fd())
		v := &info[i]
		if err := windows.GetNamedPipeInfo(h, &v.flags, &v.outSize, &v.inSize, &v.maxInstances); err != nil {
			t.Fatal(err)
		}
		if err := windows.GetNamedPipeHandleState(h, &v.state, nil, nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
		c.Close()
		server.Close()
	}
	if descriptors[0] != descriptors[1] {
		t.Fatalf("replacement DACL %q differs from first %q", descriptors[1], descriptors[0])
	}
	if !strings.HasPrefix(descriptors[1], "D:P") || strings.Count(descriptors[1], "(A;") != 1 || !strings.Contains(descriptors[1], ";;FA;;;") {
		t.Fatalf("replacement DACL grants unexpected access: %s", descriptors[1])
	}
	if info[0] != info[1] || info[1].flags&windows.PIPE_TYPE_MESSAGE != 0 || info[1].state&(windows.PIPE_READMODE_MESSAGE|windows.PIPE_NOWAIT) != 0 || info[1].outSize != pipeBuffer || info[1].inSize != pipeBuffer || info[1].maxInstances != windows.PIPE_UNLIMITED_INSTANCES {
		t.Fatalf("replacement pipe mode and capacity %v differ from the first %v", info[1], info[0])
	}
	start := time.Now()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("Close did not promptly interrupt Accept")
	}
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Accept after Close = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Accept remained blocked after Close")
	}
	sa, err := pipeSecurity()
	if err != nil {
		t.Fatal(err)
	}
	h, err := createPipeInstance(ep, sa, true)
	if err != nil {
		t.Fatalf("Close left a pipe instance behind: %v", err)
	}
	windows.CloseHandle(h)
}

func TestPipeListenerRefusedClientsLeaveNoHandles(t *testing.T) {
	ep := uniquePipe(t)
	ln, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	real := serverTokenOf
	defer func() { serverTokenOf = real }()
	serverTokenOf = func(windows.Handle) (pipeServerToken, error) {
		return pipeServerToken{user: me.User.Sid, integrity: mandatoryLowRID}, nil
	}
	refuse := func(i int) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		c, err := Dial(ctx, ep)
		cancel()
		if c != nil {
			c.Close()
		}
		if !errors.Is(err, ErrForeign) {
			t.Fatalf("refused dial %d: %v", i, err)
		}
	}
	for i := range 100 {
		refuse(i)
	}
	runtime.GC()
	before := reviewHandleCount(t)
	for i := range 2000 {
		refuse(i)
	}
	ln.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Accept remained blocked after Close")
	}
	runtime.GC()
	after := reviewHandleCount(t)
	t.Logf("handles: %d before, %d after 2000 refused clients and Close", before, after)
	if after-before > 20 {
		t.Fatalf("2000 refused clients left %d handles", after-before)
	}
}
