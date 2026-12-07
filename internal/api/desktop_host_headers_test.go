// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// pipeListener hands out the in-memory connections sent to it, until it is
// closed.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// A request with two Host headers gets no access in desktop mode: net/http
// refuses it with 400 before any handler runs, so neither the access token
// nor the Host check is asked, whichever of the two hosts is the allowed
// one and whether or not the token is sent. The control, the same request
// with one Host header, is served.
//
// The requests go over an in-memory connection, not the loopback interface:
// web filtering software on the computer that runs the test may forward the
// first Host header only (seen with an antivirus product's inspection of
// loopback traffic), and the server would then be shown another request
// than the one this test sends.
func TestDesktopRejectsDuplicateHostWithoutAccess(t *testing.T) {
	clearDiagnosticTestEnv(t)
	e := newDesktopEnv(t, &DesktopOptions{Token: testToken})
	addr := e.ts.Listener.Addr().String()
	var served atomic.Int64
	ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		e.ts.Config.Handler.ServeHTTP(w, r)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	for _, tc := range []struct {
		name   string
		hosts  []string
		token  string
		want   int
		served int64
	}{
		{"foreign host first", []string{"other.example.invalid", addr}, testToken, http.StatusBadRequest, 0},
		{"foreign host second", []string{addr, "other.example.invalid"}, testToken, http.StatusBadRequest, 0},
		{"no token", []string{addr, "other.example.invalid"}, "", http.StatusBadRequest, 0},
		{"the allowed host twice", []string{addr, addr}, testToken, http.StatusBadRequest, 0},
		{"one host (control)", []string{addr}, testToken, http.StatusOK, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			if err := client.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
				t.Fatal(err)
			}
			select {
			case ln.conns <- server:
			case <-time.After(10 * time.Second):
				t.Fatal("the server did not take the connection")
			}
			before := served.Load()
			var request strings.Builder
			request.WriteString("GET /api/courses HTTP/1.1\r\n")
			for _, h := range tc.hosts {
				fmt.Fprintf(&request, "Host: %s\r\n", h)
			}
			if tc.token != "" {
				fmt.Fprintf(&request, "%s: %s\r\n", TokenHeader, tc.token)
			}
			request.WriteString("Connection: close\r\n\r\n")
			if _, err := io.WriteString(client, request.String()); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(client), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if _, err := io.Copy(io.Discard, resp.Body); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.want {
				t.Errorf("status = %d, want %d", resp.StatusCode, tc.want)
			}
			if n := served.Load() - before; n != tc.served {
				t.Errorf("the handlers were asked %d times, want %d", n, tc.served)
			}
		})
	}
}
