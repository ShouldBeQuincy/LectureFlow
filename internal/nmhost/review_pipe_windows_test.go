// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package nmhost

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"lectureflow/internal/bridge"
)

// Review of the named pipe connection that reads and writes through two
// handles of one pipe end (race fix 2026-12-01): deadlines, Close, handle
// ownership and concurrent use.

var (
	reviewKernel32             = windows.NewLazySystemDLL("kernel32.dll")
	procReviewHandleCount      = reviewKernel32.NewProc("GetProcessHandleCount")
	procReviewHandleInfomation = reviewKernel32.NewProc("GetHandleInformation")
)

// reviewPipePair is a connected client and server end of a fresh pipe.
func reviewPipePair(t *testing.T) (client, server net.Conn) {
	t.Helper()
	ep := uniquePipe(t)
	ln, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	type accepted struct {
		c   net.Conn
		err error
	}
	acc := make(chan accepted, 1)
	go func() {
		c, err := ln.Accept()
		acc <- accepted{c, err}
	}()
	cl, err := Dial(t.Context(), ep)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case a := <-acc:
		if a.err != nil {
			cl.Close()
			t.Fatal(a.err)
		}
		t.Cleanup(func() {
			cl.Close()
			a.c.Close()
		})
		return cl, a.c
	case <-time.After(5 * time.Second):
		cl.Close()
		t.Fatal("accept timed out")
	}
	return nil, nil
}

// reviewWriteChunks writes 64 KiB chunks (at most 8 MiB) and reports how
// the writing ended.
func reviewWriteChunks(c net.Conn) <-chan error {
	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 64<<10)
		for range 128 {
			if _, err := c.Write(buf); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	return done
}

// Every deadline setter of both ends succeeds (net.Conn contract; the
// server's writer relies on SetWriteDeadline).
func TestReviewPipeDeadlinesAccepted(t *testing.T) {
	cl, srv := reviewPipePair(t)
	at := time.Now().Add(time.Hour)
	for _, end := range []struct {
		name string
		c    net.Conn
	}{{"client", cl}, {"server", srv}} {
		if err := end.c.SetReadDeadline(at); err != nil {
			t.Errorf("%s SetReadDeadline: %v", end.name, err)
		}
		if err := end.c.SetWriteDeadline(at); err != nil {
			t.Errorf("%s SetWriteDeadline: %v", end.name, err)
		}
		if err := end.c.SetDeadline(at); err != nil {
			t.Errorf("%s SetDeadline: %v", end.name, err)
		}
	}
}

// A write deadline ends a write the peer never reads.
func TestReviewPipeWriteDeadlineEndsBlockedWrite(t *testing.T) {
	cl, _ := reviewPipePair(t) // the server end never reads
	derr := cl.SetWriteDeadline(time.Now().Add(300 * time.Millisecond))
	start := time.Now()
	done := reviewWriteChunks(cl)
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("a write to a peer that never reads ended after %v with %v, want a deadline error (SetWriteDeadline: %v)", time.Since(start), err, derr)
		}
		t.Logf("blocked write ended after %v: %v", time.Since(start), err)
	case <-time.After(5 * time.Second):
		cl.Close() // unblocks the writer
		err := <-done
		t.Fatalf("the write deadline (300 ms) did not end a write blocked for 5 s (SetWriteDeadline: %v; after Close: %v)", derr, err)
	}
}

// The production server over a real named pipe: a client that never reads
// a reply larger than the pipe's buffers is dropped after WriteTimeout
// (TestServerWriteTimeoutClosesConnection covers net.Pipe only).
func TestReviewServerWriteTimeoutOnNamedPipe(t *testing.T) {
	ep := uniquePipe(t)
	ln, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	big := make([]bridge.Course, 0, 4000) // about 240 KB of JSON, under MaxToBrowser
	for i := range 4000 {
		big = append(big, bridge.Course{ID: fmt.Sprintf("%026d", i), Name: strings.Repeat("x", 20)})
	}
	log, _ := newTestLogger()
	s := NewServer(ServerOptions{Handler: helloOverride{fakeHandler: newFakeHandler(), courses: big}, Log: log, WriteTimeout: 200 * time.Millisecond})
	defer s.Close()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		s.ServeConn(nc, true)
	}()
	nc, err := Dial(t.Context(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	c := &client{t: t, nc: nc}
	c.send(hello("h"))
	start := time.Now()
	select {
	case <-ended:
		t.Logf("the connection ended %v after the hello", time.Since(start))
	case <-time.After(5 * time.Second):
		t.Fatal("over a named pipe a client that never reads kept the connection open for 5 s (WriteTimeout 200 ms)")
	}
}

// Close ends a pending Read and a pending Write within seconds.
func TestReviewPipeCloseUnblocksReadAndWrite(t *testing.T) {
	cl, _ := reviewPipePair(t) // the server end neither reads nor writes
	readDone := make(chan error, 1)
	go func() {
		_, err := cl.Read(make([]byte, 1))
		readDone <- err
	}()
	writeDone := reviewWriteChunks(cl)
	time.Sleep(300 * time.Millisecond)
	select {
	case err := <-readDone:
		t.Fatalf("the read did not block: %v", err)
	case err := <-writeDone:
		t.Fatalf("the write did not block: %v", err)
	default:
	}
	start := time.Now()
	closed := make(chan error, 1)
	go func() { closed <- cl.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Errorf("close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close hung for 5 s with a read and a write pending")
	}
	for _, op := range []struct {
		name string
		ch   <-chan error
	}{{"read", readDone}, {"write", writeDone}} {
		select {
		case err := <-op.ch:
			if err == nil {
				t.Errorf("the blocked %s returned no error after Close", op.name)
			}
			t.Logf("%s ended %v after Close began: %v", op.name, time.Since(start), err)
		case <-time.After(3 * time.Second):
			t.Errorf("the blocked %s was still blocked 3 s after Close", op.name)
		}
	}
	t.Logf("second Close: %v", cl.Close())
}

func reviewRawHandle(t *testing.T, f *os.File) windows.Handle {
	t.Helper()
	rc, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var h windows.Handle
	if err := rc.Control(func(fd uintptr) { h = windows.Handle(fd) }); err != nil {
		t.Fatal(err)
	}
	return h
}

func reviewHandleFlags(h windows.Handle) (uint32, error) {
	var flags uint32
	r, _, err := procReviewHandleInfomation.Call(uintptr(h), uintptr(unsafe.Pointer(&flags)))
	if r == 0 {
		return 0, err
	}
	return flags, nil
}

func reviewHandleCount(t *testing.T) int {
	t.Helper()
	var n uint32
	r, _, err := procReviewHandleCount.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&n)))
	if r == 0 {
		t.Fatal(err)
	}
	return int(n)
}

// Each end holds a reading and a writing handle that are distinct and not
// inheritable; Close releases both, a second Close releases nothing more,
// and many connections leave no handle behind.
func TestReviewPipeConnHandles(t *testing.T) {
	cl, srv := reviewPipePair(t)
	for _, end := range []struct {
		name string
		c    net.Conn
	}{{"client", cl}, {"server", srv}} {
		pc := end.c.(*pipeConn)
		rh, wh := reviewRawHandle(t, pc.File), reviewRawHandle(t, pc.write)
		if rh == wh {
			t.Errorf("%s: reading and writing share handle %#x", end.name, rh)
		}
		for _, h := range []windows.Handle{rh, wh} {
			fl, err := reviewHandleFlags(h)
			if err != nil {
				t.Fatalf("%s: handle %#x: %v", end.name, h, err)
			}
			if fl&windows.HANDLE_FLAG_INHERIT != 0 {
				t.Errorf("%s: handle %#x is inheritable", end.name, h)
			}
		}
		if err := end.c.Close(); err != nil {
			t.Errorf("%s close: %v", end.name, err)
		}
		for _, h := range []windows.Handle{rh, wh} {
			if _, err := reviewHandleFlags(h); err == nil {
				t.Errorf("%s: handle %#x still open after Close", end.name, h)
			}
		}
		if err := end.c.Close(); err != nil {
			t.Logf("%s second close: %v", end.name, err)
		}
	}

	ep := uniquePipe(t)
	ln, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cycle := func() {
		acc := make(chan net.Conn, 1)
		go func() {
			c, err := ln.Accept()
			if err != nil {
				c = nil
			}
			acc <- c
		}()
		c, err := Dial(t.Context(), ep)
		if err != nil {
			t.Fatal(err)
		}
		var s net.Conn
		select {
		case s = <-acc:
		case <-time.After(5 * time.Second):
		}
		if s == nil {
			c.Close()
			t.Fatal("accept failed")
		}
		c.Close()
		s.Close()
	}
	cycle() // the listener's next instance, the runtime's own handles
	before := reviewHandleCount(t)
	const n = 40
	for range n {
		cycle()
	}
	after := reviewHandleCount(t)
	t.Logf("process handles %d before, %d after %d connections", before, after, n)
	if after-before > 20 {
		t.Errorf("%d connections left %d handles open", n, after-before)
	}
}

// Reads and writes run at once in both directions (the bridge's reader and
// writer goroutines); frames arrive whole and in order. Under -race this is
// the regression test of the shared runtime offset.
func TestReviewPipeConcurrentReadWrite(t *testing.T) {
	cl, srv := reviewPipePair(t)
	const frames = 2000
	errs := make(chan error, 4)
	var wg sync.WaitGroup
	pump := func(w net.Conn, tag string) {
		defer wg.Done()
		for i := range frames {
			if err := bridge.WriteFrame(w, []byte(fmt.Sprintf("%s %d", tag, i)), 64); err != nil {
				errs <- fmt.Errorf("%s write %d: %w", tag, i, err)
				return
			}
		}
	}
	drain := func(r net.Conn, tag string) {
		defer wg.Done()
		for i := range frames {
			b, err := bridge.ReadFrame(r, 64)
			if err != nil {
				errs <- fmt.Errorf("%s read %d: %w", tag, i, err)
				return
			}
			if want := fmt.Sprintf("%s %d", tag, i); string(b) != want {
				errs <- fmt.Errorf("read %q, want %q", b, want)
				return
			}
		}
	}
	wg.Add(4)
	go pump(cl, "up")
	go drain(srv, "up")
	go pump(srv, "down")
	go drain(cl, "down")
	finished := make(chan struct{})
	go func() {
		wg.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(60 * time.Second):
		cl.Close()
		srv.Close()
		<-finished
		t.Fatal("the frames did not get through within 60 s")
	}
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// Accept and dialPipe return newPipeConn's result as a net.Conn: when it
// fails, the net.Conn has to be nil (callers write `if c != nil { c.Close() }`).
func TestReviewPipeConnErrorIsNilConn(t *testing.T) {
	asAccept := func(h windows.Handle) (net.Conn, error) { return newPipeConn(h, `\\.\pipe\lectureflow-review`) }
	c, err := asAccept(windows.Handle(0x7ffffff0)) // no such handle: DuplicateHandle fails
	if err == nil {
		c.Close()
		t.Fatal("no error for a handle that does not exist")
	}
	if c != nil {
		t.Errorf("the error %q came with a non-nil net.Conn (%T); `if c != nil { c.Close() }` would dereference a nil *pipeConn", err, c)
	}
}
