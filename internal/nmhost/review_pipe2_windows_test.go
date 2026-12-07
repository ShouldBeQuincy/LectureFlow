// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package nmhost

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/bridge"
)

// Review, round 2, of the overlapped write path of pipeConn: the OVERLAPPED
// across stack moves, the byte count of a write ended by its deadline, what
// the peer sees after a write timeout, concurrent writers, Close racing
// writes, and handles over many writes and timeouts.

// reviewGrowStack makes the calling goroutine's stack large, so a GC can
// shrink (move) it later while the goroutine waits in a pending write.
//
//go:noinline
func reviewGrowStack(n int) byte {
	var pad [4096]byte
	pad[n%len(pad)] = byte(n)
	if n == 0 {
		return pad[0]
	}
	return reviewGrowStack(n-1) + pad[(n*7)%len(pad)]
}

// The kernel keeps the address of a pending write's OVERLAPPED until the
// write completes. Here the writing goroutine's stack moves while the write
// is pending (a GC shrinks it while Write waits for its state lock); after
// the peer has read every byte, Write must report the whole write.
func TestReview2PipePendingWriteSurvivesStackMove(t *testing.T) {
	cl, srv := reviewPipePair(t)
	pc := cl.(*pipeConn)
	payload := bytes.Repeat([]byte{0x5a}, 256<<10)
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		reviewGrowStack(48)
		n, err := cl.Write(payload)
		done <- result{n, err}
	}()
	time.Sleep(200 * time.Millisecond) // pending: the server end does not read yet
	pc.stateMu.Lock()                  // Write parks here on its next look at the deadline
	time.Sleep(60 * time.Millisecond)
	runtime.GC()
	runtime.GC()
	pc.stateMu.Unlock()
	if err := srv.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	got := 0
	buf := make([]byte, 64<<10)
	for got < len(payload) {
		n, err := srv.Read(buf)
		got += n
		if err != nil {
			t.Fatalf("read after %d bytes: %v", got, err)
		}
	}
	select {
	case r := <-done:
		if r.err != nil || r.n != len(payload) {
			t.Fatalf("the peer read all %d bytes, but Write reported (%d, %v)", got, r.n, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Write did not return after the peer read all its bytes")
	}
}

// The same stack move, but the peer never reads: the write deadline must
// still end the write (CancelIoEx is given the OVERLAPPED's address).
func TestReview2PipeDeadlineAfterStackMove(t *testing.T) {
	cl, _ := reviewPipePair(t)
	pc := cl.(*pipeConn)
	if err := cl.SetWriteDeadline(time.Now().Add(600 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		reviewGrowStack(48)
		_, err := cl.Write(make([]byte, 256<<10))
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	pc.stateMu.Lock()
	time.Sleep(60 * time.Millisecond)
	runtime.GC()
	runtime.GC()
	pc.stateMu.Unlock()
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("the write ended with %v, want its deadline", err)
		}
	case <-time.After(5 * time.Second):
		cl.Close()
		err := <-done
		t.Fatalf("the 600 ms deadline did not end the write within 5 s once its stack had moved (after Close: %v)", err)
	}
}

// A write that the peer reads only in part and that ends at its deadline
// reports the bytes the peer received (io.Writer: n is what was written).
func TestReview2PipePartialWriteCount(t *testing.T) {
	cl, srv := reviewPipePair(t)
	payload := make([]byte, 512<<10)
	if err := cl.SetWriteDeadline(time.Now().Add(800 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := cl.Write(payload)
		done <- result{n, err}
	}()
	got := 0
	buf := make([]byte, 16<<10)
	_ = srv.SetReadDeadline(time.Now().Add(5 * time.Second))
	for got < 150<<10 {
		n, err := srv.Read(buf)
		got += n
		if err != nil {
			t.Fatalf("read after %d bytes: %v", got, err)
		}
	}
	var r result
	select {
	case r = <-done:
	case <-time.After(5 * time.Second):
		cl.Close()
		t.Fatal("the write did not end at its deadline")
	}
	if !errors.Is(r.err, os.ErrDeadlineExceeded) {
		t.Fatalf("Write ended with (%d, %v), want a deadline error", r.n, r.err)
	}
	var ne net.Error
	if !errors.As(r.err, &ne) || !ne.Timeout() {
		t.Errorf("deadline error %v is not a net.Error with Timeout()", r.err)
	}
	// What the pipe still holds was written too.
	_ = srv.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	for {
		n, err := srv.Read(buf)
		got += n
		if err != nil {
			break
		}
	}
	t.Logf("Write reported %d bytes; the peer received %d of %d", r.n, got, len(payload))
	if r.n != got {
		t.Errorf("Write reported %d bytes written, the peer received %d", r.n, got)
	}
}

// After the Server's write timeout the connection ends: the peer gets at
// most the start of the frame that timed out, then the end of the stream,
// never a later frame after a torn one.
func TestReview2ServerWriteTimeoutEndsStream(t *testing.T) {
	ep := uniquePipe(t)
	ln, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	big := make([]bridge.Course, 0, 4000)
	for i := range 4000 {
		big = append(big, bridge.Course{ID: fmt.Sprintf("%026d", i), Name: strings.Repeat("x", 20)})
	}
	log, _ := newTestLogger()
	s := NewServer(ServerOptions{Handler: helloOverride{fakeHandler: newFakeHandler(), courses: big}, Log: log, WriteTimeout: 300 * time.Millisecond})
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
	// Read the length and 60 KiB of the reply, then stop reading.
	_ = nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	var hdr [4]byte
	if _, err := io.ReadFull(nc, hdr[:]); err != nil {
		t.Fatal(err)
	}
	want := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16 | int(hdr[3])<<24
	read := 0
	buf := make([]byte, 4<<10)
	for read < 60<<10 {
		n, err := nc.Read(buf)
		read += n
		if err != nil {
			t.Fatalf("after %d bytes: %v", read, err)
		}
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the server kept the connection after its write timeout")
	}
	// Whatever is left is the rest of that one frame, then the end.
	_ = nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		n, err := nc.Read(buf)
		read += n
		if err != nil {
			t.Logf("frame of %d bytes; the peer got %d of it before %v", want, read, err)
			break
		}
	}
	if read >= want {
		t.Errorf("the whole frame (%d bytes) arrived although the write timed out", want)
	}
}

// Two goroutines write large frames at once (each write pends on the
// pipe's buffer): every frame arrives whole and in each writer's order.
func TestReview2PipeConcurrentWritersKeepFramesWhole(t *testing.T) {
	cl, srv := reviewPipePair(t)
	const perWriter, size = 60, 70 << 10
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for w := byte(1); w <= 2; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			frame := make([]byte, size)
			for i := range perWriter {
				for k := range frame {
					frame[k] = w
				}
				frame[0], frame[1] = w, byte(i)
				if err := bridge.WriteFrame(cl, frame, 1<<20); err != nil {
					errs <- fmt.Errorf("writer %d frame %d: %w", w, i, err)
					return
				}
			}
		}()
	}
	next := map[byte]int{1: 0, 2: 0}
	_ = srv.SetReadDeadline(time.Now().Add(60 * time.Second))
	for range 2 * perWriter {
		b, err := bridge.ReadFrame(srv, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		if len(b) != size {
			t.Fatalf("frame of %d bytes, want %d", len(b), size)
		}
		w := b[0]
		if w != 1 && w != 2 || int(b[1]) != next[w] {
			t.Fatalf("frame from writer %d numbered %d, want %d", w, b[1], next[w])
		}
		for k := 2; k < len(b); k++ {
			if b[k] != w {
				t.Fatalf("writer %d frame %d torn at byte %d (%d)", w, b[1], k, b[k])
			}
		}
		next[w]++
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// reviewPipePairNoCleanup is a connected pair whose listener is closed at
// once; the caller closes both ends.
func reviewPipePairNoCleanup(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ep := uniquePipe(t)
	ln, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	acc := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			c = nil
		}
		acc <- c
	}()
	cl, err := Dial(t.Context(), ep)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case s := <-acc:
		if s == nil {
			cl.Close()
			t.Fatal("accept failed")
		}
		return cl, s
	case <-time.After(5 * time.Second):
		cl.Close()
		t.Fatal("accept timed out")
	}
	return nil, nil
}

// Close races pending writes (with and without deadlines) 200 times: the
// writes end with an error within two seconds, Close never hangs, and no
// handle is left behind.
func TestReview2PipeCloseRacesWrites(t *testing.T) {
	warmCl, warmSrv := reviewPipePairNoCleanup(t)
	warmCl.Close()
	warmSrv.Close()
	before := reviewHandleCount(t)
	for i := range 200 {
		cl, srv := reviewPipePairNoCleanup(t)
		if i%2 == 0 {
			_ = cl.SetWriteDeadline(time.Now().Add(time.Duration(rand.IntN(4000)) * time.Microsecond))
		}
		done := make(chan error, 1)
		go func() {
			buf := make([]byte, 96<<10)
			for {
				if _, err := cl.Write(buf); err != nil {
					done <- err
					return
				}
			}
		}()
		time.Sleep(time.Duration(rand.IntN(3000)) * time.Microsecond)
		closed := make(chan error, 1)
		go func() { closed <- cl.Close() }()
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Fatalf("round %d: Close hung", i)
		}
		select {
		case err := <-done:
			if !errors.Is(err, net.ErrClosed) && !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("round %d: write ended with %v", i, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("round %d: a write still blocked 2 s after Close", i)
		}
		srv.Close()
	}
	runtime.GC()
	after := reviewHandleCount(t)
	t.Logf("process handles %d before, %d after 200 rounds", before, after)
	if after-before > 20 {
		t.Errorf("200 rounds left %d handles open", after-before)
	}
}

// 2000 completed writes and 200 writes ended by their deadlines leave no
// handle behind (each write has its own event).
func TestReview2PipeNoHandleLeakOverWritesAndTimeouts(t *testing.T) {
	cl, srv := reviewPipePair(t)
	slow, _ := reviewPipePair(t)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		buf := make([]byte, 64<<10)
		for {
			if _, err := srv.Read(buf); err != nil {
				return
			}
		}
	}()
	small := make([]byte, 1<<10)
	big := make([]byte, 128<<10)
	for range 50 { // warm up: the runtime's threads for blocking waits exist before counting
		_, _ = cl.Write(small)
	}
	for range 10 {
		_ = slow.SetWriteDeadline(time.Now().Add(3 * time.Millisecond))
		_, _ = slow.Write(big)
	}
	before := reviewHandleCount(t)
	for i := range 2000 {
		if _, err := cl.Write(small); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	mid := reviewHandleCount(t)
	timeouts := 0
	var werr error
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for range 200 {
			_ = slow.SetWriteDeadline(time.Now().Add(3 * time.Millisecond))
			if _, err := slow.Write(big); errors.Is(err, os.ErrDeadlineExceeded) {
				timeouts++
			} else if err != nil {
				werr = err
				return
			}
		}
	}()
	select {
	case <-finished:
	case <-time.After(60 * time.Second):
		slow.Close() // unblocks the write
		<-finished
		t.Fatalf("a write with a 3 ms deadline was still blocked after 60 s (%d had timed out)", timeouts)
	}
	if werr != nil {
		t.Fatal(werr)
	}
	after := reviewHandleCount(t)
	t.Logf("handles: %d before, %d after 2000 writes, %d after 200 writes with deadlines (%d timed out)", before, mid, after, timeouts)
	if timeouts < 190 {
		t.Errorf("only %d of 200 writes timed out", timeouts)
	}
	if mid-before > 20 || after-before > 20 {
		t.Errorf("handles grew by %d after the writes and by %d after the timeouts", mid-before, after-before)
	}
	cl.Close()
	<-drained
}
