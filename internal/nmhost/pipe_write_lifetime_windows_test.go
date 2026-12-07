// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package nmhost

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// A cancellation request may return before the kernel has finished the IRP.
// Delay the kernel completion by leaving the pending write in place, then
// verify Write retains its operation memory until the peer finishes reading.
func TestPipeWriteWaitsForCancellationCompletion(t *testing.T) {
	cl, srv := reviewPipePair(t)
	pc := cl.(*pipeConn)
	cancelled := make(chan struct{}, 1)
	pc.cancelWrite = func(windows.Handle, *windows.Overlapped) error {
		select {
		case cancelled <- struct{}{}:
		default:
		}
		return nil
	}
	const size = 256 << 10
	if err := cl.SetWriteDeadline(time.Now().Add(250 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() { n, err := cl.Write(make([]byte, size)); done <- result{n, err} }()
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("the pending write was not cancelled at its deadline")
	}
	select {
	case r := <-done:
		t.Fatalf("Write returned before the pending kernel operation completed: (%d, %v)", r.n, r.err)
	case <-time.After(100 * time.Millisecond):
	}
	_ = srv.SetReadDeadline(time.Now().Add(5 * time.Second))
	go io.Copy(io.Discard, srv)
	select {
	case r := <-done:
		// The next chunk sees the expired deadline after the pending one completes.
		if r.n <= 0 || !errors.Is(r.err, os.ErrDeadlineExceeded) {
			t.Fatalf("completed pending write = (%d, %v), want positive bytes and deadline", r.n, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Write did not return after the peer drained it")
	}
}

func TestPipeConcurrentWritesAreSerialized(t *testing.T) {
	cl, srv := reviewPipePair(t)
	const size = 256 << 10
	start := make(chan struct{})
	done := make(chan error, 2)
	for _, b := range []byte{'a', 'b'} {
		go func() {
			<-start
			_, err := cl.Write(bytes.Repeat([]byte{b}, size))
			done <- err
		}()
	}
	close(start)
	_ = srv.SetReadDeadline(time.Now().Add(10 * time.Second))
	got := make([]byte, size*2)
	if _, err := io.ReadFull(srv, got); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	a, b := bytes.Repeat([]byte{'a'}, size), bytes.Repeat([]byte{'b'}, size)
	if !bytes.Equal(got[:size], a) || !bytes.Equal(got[size:], b) {
		if !bytes.Equal(got[:size], b) || !bytes.Equal(got[size:], a) {
			t.Fatal("concurrent Write calls interleaved")
		}
	}
}

func TestPipePendingWriteRetainsStackBuffer(t *testing.T) {
	cl, srv := reviewPipePair(t)
	pc := cl.(*pipeConn)
	_ = pc.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if n, err := pc.Write(make([]byte, pipeBuffer)); n != pipeBuffer || err != nil {
		t.Fatalf("prefill pipe: %d, %v", n, err)
	}
	_ = pc.SetWriteDeadline(time.Time{})
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		reviewGrowStack(48)
		var payload [pipeWriteChunk]byte
		for i := range payload {
			payload[i] = byte(i*37 + 11)
		}
		n, err := pc.Write(payload[:])
		done <- result{n, err}
	}()
	time.Sleep(100 * time.Millisecond)
	pc.stateMu.Lock()
	time.Sleep(60 * time.Millisecond)
	runtime.GC()
	runtime.GC()
	var churn sync.WaitGroup
	for range 64 {
		churn.Add(1)
		go func() { defer churn.Done(); reviewGrowStack(48) }()
	}
	churn.Wait()
	pc.stateMu.Unlock()
	_ = srv.SetReadDeadline(time.Now().Add(5 * time.Second))
	got := make([]byte, pipeBuffer+pipeWriteChunk)
	if _, err := io.ReadFull(srv, got); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.n != pipeWriteChunk || r.err != nil {
			t.Fatalf("Write = (%d, %v)", r.n, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pending write did not finish")
	}
	for i, b := range got[pipeBuffer:] {
		if b != byte(i*37+11) {
			t.Fatalf("pending write byte %d changed: %d", i, b)
		}
	}
}

func TestPipeCancelledWriteCountsOddSizedRead(t *testing.T) {
	cl, srv := reviewPipePair(t)
	if err := cl.SetWriteDeadline(time.Now().Add(400 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() { n, err := cl.Write(make([]byte, 128<<10)); done <- result{n, err} }()
	time.Sleep(100 * time.Millisecond)
	_ = srv.SetReadDeadline(time.Now().Add(3 * time.Second))
	var first [1]byte
	if _, err := io.ReadFull(srv, first[:]); err != nil {
		t.Fatal(err)
	}
	var r result
	select {
	case r = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("write did not reach deadline")
	}
	if !errors.Is(r.err, os.ErrDeadlineExceeded) {
		t.Fatalf("write = (%d, %v)", r.n, r.err)
	}
	got := 1
	_ = srv.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	buf := make([]byte, 8<<10)
	for {
		n, err := srv.Read(buf)
		got += n
		if err != nil {
			break
		}
	}
	if r.n != got {
		t.Fatalf("Write reported %d bytes, peer received %d", r.n, got)
	}
}

func TestPipeCloseRetainsWriteHandleUntilWriterEnds(t *testing.T) {
	cl, _ := reviewPipePair(t)
	pc := cl.(*pipeConn)
	h := reviewRawHandle(t, pc.write)
	entered := make(chan struct{})
	release := make(chan struct{})
	pc.cancelWrite = func(windows.Handle, *windows.Overlapped) error {
		close(entered)
		<-release
		return nil
	}
	if err := cl.SetWriteDeadline(time.Now().Add(250 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := cl.Write(make([]byte, 256<<10)); done <- err }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("write did not enter cancellation")
	}
	closed := make(chan error, 1)
	go func() { closed <- cl.Close() }()
	time.Sleep(100 * time.Millisecond)
	select {
	case err := <-closed:
		t.Errorf("Close returned before the active writer released its operation: %v", err)
	default:
	}
	if _, err := reviewHandleFlags(h); err != nil {
		t.Errorf("Close released the write handle while Write still owned it: %v", err)
	}
	close(release)
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("Write after Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Write did not end after Close")
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after Write")
	}
}
