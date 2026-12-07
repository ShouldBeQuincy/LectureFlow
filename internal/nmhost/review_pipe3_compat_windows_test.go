// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package nmhost

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"lectureflow/internal/bridge"
)

// Review, round 3. These tests use only the package's net.Conn surface, so
// they also build against the original pipe_windows.go (one os.File for
// both directions) for a comparison through -overlay.

// r3Pair is a connected client and server end of a fresh pipe.
func r3Pair(t *testing.T) (client, server net.Conn) {
	t.Helper()
	ep := uniquePipe(t)
	ln, err := Listen(ep)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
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
		t.Cleanup(func() {
			cl.Close()
			s.Close()
		})
		return cl, s
	case <-time.After(5 * time.Second):
		cl.Close()
		t.Fatal("accept timed out")
	}
	return nil, nil
}

// countingReader counts the Read calls it passes on.
type countingReader struct {
	r     io.Reader
	calls int
}

func (c *countingReader) Read(p []byte) (int, error) {
	c.calls++
	return c.r.Read(p)
}

// 4 MiB frames there and back, 20 times: the round trip time and how many
// reads the receiving side needs per frame (logged for a comparison; the
// test fails only if a frame is damaged or a round trip takes over 5 s).
func TestReview3RoundTrip4MiB(t *testing.T) {
	cl, srv := r3Pair(t)
	const size, rounds = 4 << 20, 20
	frame := make([]byte, size)
	for i := range frame {
		frame[i] = byte(i % 251)
	}
	echoErr := make(chan error, 1)
	sr := &countingReader{r: srv}
	go func() {
		for range rounds {
			b, err := bridge.ReadFrame(sr, 8<<20)
			if err != nil {
				echoErr <- err
				return
			}
			if err := bridge.WriteFrame(srv, b, 8<<20); err != nil {
				echoErr <- err
				return
			}
		}
		echoErr <- nil
	}()
	var total, worst time.Duration
	for i := range rounds {
		start := time.Now()
		if err := bridge.WriteFrame(cl, frame, 8<<20); err != nil {
			t.Fatal(err)
		}
		b, err := bridge.ReadFrame(cl, 8<<20)
		if err != nil {
			t.Fatal(err)
		}
		d := time.Since(start)
		total += d
		worst = max(worst, d)
		if !bytes.Equal(b, frame) {
			t.Fatalf("round %d: frame damaged", i)
		}
		if d > 5*time.Second {
			t.Fatalf("round %d took %v", i, d)
		}
	}
	if err := <-echoErr; err != nil {
		t.Fatal(err)
	}
	t.Logf("4 MiB there and back: mean %v, worst %v over %d rounds; %d reads per received frame on the server", total/rounds, worst, rounds, sr.calls/rounds)
}

// A client the server does not trust closes its end at once; the next dial
// right after must still find the pipe (the name never disappears while
// the listener runs). Counts dials that saw ErrNotListening.
func TestReview3DialAfterRefusedClients(t *testing.T) {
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
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	real := serverTokenOf
	defer func() { serverTokenOf = real }()
	serverTokenOf = func(windows.Handle) (pipeServerToken, error) {
		return pipeServerToken{user: me.User.Sid, integrity: mandatoryLowRID}, nil
	}
	const dials = 500
	notListening := 0
	for i := range dials {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		c, err := Dial(ctx, ep)
		cancel()
		if c != nil {
			c.Close()
		}
		switch {
		case errors.Is(err, ErrForeign):
		case errors.Is(err, ErrNotListening):
			notListening++
		default:
			t.Fatalf("dial %d: %v", i, err)
		}
	}
	t.Logf("%d of %d dials right after a refused client found no pipe instance", notListening, dials)
	if notListening > 0 {
		t.Errorf("%d of %d dials saw ErrNotListening while the listener was running", notListening, dials)
	}
}
