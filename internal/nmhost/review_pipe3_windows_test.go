// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package nmhost

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Review, round 3, of the chunked overlapped write: the deadline covers the
// whole Write, byte counts stay exact across cancelled and normal writes on
// the reused OVERLAPPED, two concurrent Close calls, and no handle is left
// by writes that complete at once or by a Close with no write in flight.

// A 400 ms deadline ends a 4 MiB write to a slow reader (16 KiB every 20 ms,
// so the whole frame would take over 5 s): the deadline belongs to the
// Write, not to each 4 KiB chunk.
func TestReview3DeadlineCoversWholeWrite(t *testing.T) {
	cl, srv := r3Pair(t)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		buf := make([]byte, 16<<10)
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			_ = srv.SetReadDeadline(time.Now().Add(time.Second))
			if _, err := srv.Read(buf); err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
				return
			}
		}
	}()
	if err := cl.SetWriteDeadline(time.Now().Add(400 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	n, err := cl.Write(make([]byte, 4<<20))
	took := time.Since(start)
	t.Logf("the deadline ended the write after %v with %d bytes written", took, n)
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Write = (%d, %v), want its deadline", n, err)
	}
	if took > 1500*time.Millisecond {
		t.Errorf("a 400 ms deadline ended the write only after %v", took)
	}
}

// 100 rounds of a write ended by its deadline (reader paused) followed by a
// normal write: every byte carries its stream offset, so a byte count that
// is off by anything breaks the pattern the reader checks; at the end the
// reader has exactly the bytes the writes reported.
func TestReview3TimeoutThenWriteAccounting(t *testing.T) {
	cl, srv := r3Pair(t)
	var paused atomic.Bool
	var received atomic.Int64
	readerErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 7<<10)
		var off int64
		for {
			if paused.Load() {
				time.Sleep(time.Millisecond)
				continue
			}
			_ = srv.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
			n, err := srv.Read(buf)
			for i := range n {
				if want := byte((off + int64(i)) % 251); buf[i] != want {
					readerErr <- fmt.Errorf("stream byte %d is %d, want %d", off+int64(i), buf[i], want)
					return
				}
			}
			off += int64(n)
			received.Store(off)
			if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
				readerErr <- nil
				return
			}
		}
	}()
	pattern := func(off int64, size int) []byte {
		b := make([]byte, size)
		for i := range b {
			b[i] = byte((off + int64(i)) % 251)
		}
		return b
	}
	var off int64
	timeouts := 0
	for i := range 100 {
		paused.Store(true)
		time.Sleep(2 * time.Millisecond)
		_ = cl.SetWriteDeadline(time.Now().Add(15 * time.Millisecond))
		n1, err1 := cl.Write(pattern(off, 96<<10))
		off += int64(n1)
		switch {
		case errors.Is(err1, os.ErrDeadlineExceeded):
			timeouts++
		case err1 != nil:
			t.Fatalf("round %d: %v", i, err1)
		}
		_ = cl.SetWriteDeadline(time.Time{})
		paused.Store(false)
		n2, err2 := cl.Write(pattern(off, 5<<10))
		if err2 != nil || n2 != 5<<10 {
			t.Fatalf("round %d: the write after a timed-out one = (%d, %v)", i, n2, err2)
		}
		off += int64(n2)
	}
	deadline := time.Now().Add(10 * time.Second)
	for received.Load() < off && time.Now().Before(deadline) {
		select {
		case err := <-readerErr:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Millisecond):
		}
	}
	select {
	case err := <-readerErr:
		if err != nil {
			t.Fatal(err)
		}
	default:
	}
	t.Logf("%d of 100 writes timed out; %d bytes reported, %d received", timeouts, off, received.Load())
	if received.Load() != off {
		t.Fatalf("the reader got %d bytes, the writes reported %d", received.Load(), off)
	}
	if timeouts < 90 {
		t.Errorf("only %d of 100 writes timed out", timeouts)
	}
}

// Two Close calls at once while a write is pending, 50 times: both return,
// the write ends with net.ErrClosed, and no handle is left.
func TestReview3ConcurrentCloseWithPendingWrite(t *testing.T) {
	warmCl, warmSrv := reviewPipePairNoCleanup(t)
	warmCl.Close()
	warmSrv.Close()
	before := reviewHandleCount(t)
	for i := range 50 {
		cl, srv := reviewPipePairNoCleanup(t)
		wdone := make(chan error, 1)
		go func() {
			_, err := cl.Write(make([]byte, 256<<10)) // pends: nobody reads
			wdone <- err
		}()
		time.Sleep(time.Duration(rand.IntN(5000)) * time.Microsecond)
		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = cl.Close()
			}()
		}
		closed := make(chan struct{})
		go func() {
			wg.Wait()
			close(closed)
		}()
		select {
		case <-closed:
		case <-time.After(3 * time.Second):
			t.Fatalf("round %d: two concurrent Close calls hung", i)
		}
		select {
		case err := <-wdone:
			if !errors.Is(err, net.ErrClosed) {
				t.Errorf("round %d: pending write ended with %v", i, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("round %d: the pending write outlived Close", i)
		}
		srv.Close()
	}
	after := reviewHandleCount(t)
	t.Logf("process handles %d before, %d after 50 rounds", before, after)
	if after-before > 20 {
		t.Errorf("50 rounds left %d handles open", after-before)
	}
}

// Writes that complete at once (the pipe has room) and a Close with no
// write in flight, on 100 connections: no handle is left.
func TestReview3SyncWritesAndIdleCloseLeaveNoHandle(t *testing.T) {
	warmCl, warmSrv := reviewPipePairNoCleanup(t)
	warmCl.Close()
	warmSrv.Close()
	before := reviewHandleCount(t)
	small := make([]byte, 512)
	for i := range 100 {
		cl, srv := reviewPipePairNoCleanup(t)
		for k := range 20 {
			if n, err := cl.Write(small); n != len(small) || err != nil {
				t.Fatalf("connection %d write %d: (%d, %v)", i, k, n, err)
			}
		}
		if err := cl.Close(); err != nil {
			t.Fatalf("connection %d: close: %v", i, err)
		}
		if n, err := cl.Write(small); n != 0 || !errors.Is(err, net.ErrClosed) {
			t.Fatalf("connection %d: write after Close = (%d, %v)", i, n, err)
		}
		srv.Close()
	}
	after := reviewHandleCount(t)
	t.Logf("process handles %d before, %d after 100 connections x 20 writes", before, after)
	if after-before > 20 {
		t.Errorf("100 connections left %d handles open", after-before)
	}
}
