// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package oauthkit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type recorder struct {
	mu     sync.Mutex
	states []LoginState
}

func (r *recorder) on(st LoginStatus) {
	r.mu.Lock()
	r.states = append(r.states, st.State)
	r.mu.Unlock()
}

func (r *recorder) get() []LoginState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]LoginState(nil), r.states...)
}

// testFlow builds a flow whose authorization URL carries the redirect URI
// (as a provider's would) and whose exchange is fn.
func testFlow(state string, timeout time.Duration, fn func(ctx context.Context, redirect string, cb *Callback) error) Flow {
	return Flow{
		Listen: ListenConfig{Path: testPath, State: state, Timeout: timeout},
		AuthURL: func(redirect string) (string, error) {
			return "https://auth.example.test/authorize?" + url.Values{"redirect_uri": {redirect}, "state": {state}}.Encode(), nil
		},
		Exchange: fn,
	}
}

// redirectOf is the redirect URI inside an authorization URL of testFlow.
func redirectOf(t *testing.T, authURL string) string {
	t.Helper()
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get("redirect_uri")
}

func waitMachine(t *testing.T, m *Machine) LoginStatus {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := m.Wait(ctx)
	if err != nil {
		t.Fatalf("machine did not finish: %v", err)
	}
	return st
}

func TestMachineHappyPath(t *testing.T) {
	rec := &recorder{}
	m := NewMachine(MachineOptions{OnChange: rec.on})
	if m.Status().State != StateIdle {
		t.Fatal("not idle")
	}
	var gotRedirect, gotCode string
	st, err := m.Start(testFlow("st_1", 0, func(ctx context.Context, redirect string, cb *Callback) error {
		gotRedirect, gotCode = redirect, cb.Code
		return nil
	}))
	if err != nil || st.State != StateWaiting || st.AuthURL == "" || st.StartedAt.IsZero() {
		t.Fatalf("start = %+v, %v", st, err)
	}
	if !m.Active() {
		t.Fatal("not active")
	}
	redirect := redirectOf(t, st.AuthURL)
	if a := visit(t, http.MethodGet, redirect+"?code=code_x&state=st_1", ""); a.status != 200 {
		t.Fatalf("callback status %d", a.status)
	}
	end := waitMachine(t, m)
	if end.State != StateDone || end.Err != nil || end.AuthURL != "" {
		t.Fatalf("end %+v", end)
	}
	if gotRedirect != redirect || gotCode != "code_x" {
		t.Fatalf("exchange saw %q %q", gotRedirect, gotCode)
	}
	want := []LoginState{StateWaiting, StateExchanging, StateDone}
	if got := rec.get(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("states %v, want %v", got, want)
	}
	if m.Active() {
		t.Fatal("still active")
	}
	// A new sign-in may start after the first one ended.
	if _, err := m.Start(testFlow("st_2", 0, func(context.Context, string, *Callback) error { return nil })); err != nil {
		t.Fatal(err)
	}
	m.Cancel(5 * time.Second)
}

func TestMachineOneAtATime(t *testing.T) {
	m := NewMachine(MachineOptions{})
	defer m.Close()
	var ok atomic.Int32
	var running atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := m.Start(testFlow(fmt.Sprintf("st_%d", i), 0, func(context.Context, string, *Callback) error { return nil }))
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ErrLoginRunning):
				running.Add(1)
			default:
				t.Errorf("start: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if ok.Load() != 1 || running.Load() != 15 {
		t.Fatalf("started %d, refused %d", ok.Load(), running.Load())
	}
}

func TestMachineCancelWhileWaiting(t *testing.T) {
	rec := &recorder{}
	m := NewMachine(MachineOptions{OnChange: rec.on})
	called := false
	st, err := m.Start(testFlow("st", 0, func(context.Context, string, *Callback) error { called = true; return nil }))
	if err != nil {
		t.Fatal(err)
	}
	end := m.Cancel(5 * time.Second)
	if end.State != StateCancelled || end.Err != nil || end.AuthURL != "" {
		t.Fatalf("end %+v", end)
	}
	if called {
		t.Fatal("exchange called")
	}
	u, _ := url.Parse(redirectOf(t, st.AuthURL))
	assertClosed(t, mustPort(t, u.Port()))
	if got := rec.get(); fmt.Sprint(got) != fmt.Sprint([]LoginState{StateWaiting, StateCancelled}) {
		t.Fatalf("states %v", got)
	}
}

func mustPort(t *testing.T, s string) int {
	t.Helper()
	var p int
	if _, err := fmt.Sscan(s, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestMachineCancelDuringExchange(t *testing.T) {
	m := NewMachine(MachineOptions{})
	entered := make(chan struct{})
	st, err := m.Start(testFlow("st", 0, func(ctx context.Context, _ string, _ *Callback) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}))
	if err != nil {
		t.Fatal(err)
	}
	visit(t, http.MethodGet, redirectOf(t, st.AuthURL)+"?code=c&state=st", "")
	<-entered
	if s := m.Status(); s.State != StateExchanging {
		t.Fatalf("state %s", s.State)
	}
	if end := m.Cancel(5 * time.Second); end.State != StateCancelled {
		t.Fatalf("end %+v", end)
	}
}

func TestMachineFailures(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		m := NewMachine(MachineOptions{})
		if _, err := m.Start(testFlow("st", 50*time.Millisecond, func(context.Context, string, *Callback) error { return nil })); err != nil {
			t.Fatal(err)
		}
		if end := waitMachine(t, m); end.State != StateFailed || !errors.Is(end.Err, ErrTimeout) {
			t.Fatalf("end %+v", end)
		}
	})
	t.Run("state mismatch", func(t *testing.T) {
		m := NewMachine(MachineOptions{})
		called := false
		st, err := m.Start(testFlow("st", 0, func(context.Context, string, *Callback) error { called = true; return nil }))
		if err != nil {
			t.Fatal(err)
		}
		redirect := redirectOf(t, st.AuthURL)
		visit(t, http.MethodGet, redirect+"?code=c&state=other", "")
		if s := m.Status(); s.State != StateWaiting {
			t.Fatalf("one wrong state ended the sign-in: %+v", s)
		}
		for i := 0; i < maxBadCallbacks; i++ {
			visit(t, http.MethodGet, redirect+"?code=c&state=other", "")
		}
		if end := waitMachine(t, m); end.State != StateFailed || !errors.Is(end.Err, ErrStateMismatch) || called {
			t.Fatalf("end %+v called %v", end, called)
		}
	})
	t.Run("exchange error", func(t *testing.T) {
		m := NewMachine(MachineOptions{})
		boom := errors.New("exchange failed")
		st, err := m.Start(testFlow("st", 0, func(context.Context, string, *Callback) error { return boom }))
		if err != nil {
			t.Fatal(err)
		}
		visit(t, http.MethodGet, redirectOf(t, st.AuthURL)+"?code=c&state=st", "")
		if end := waitMachine(t, m); end.State != StateFailed || !errors.Is(end.Err, boom) {
			t.Fatalf("end %+v", end)
		}
	})
	t.Run("exchange timeout", func(t *testing.T) {
		m := NewMachine(MachineOptions{ExchangeTimeout: 30 * time.Millisecond})
		st, err := m.Start(testFlow("st", 0, func(ctx context.Context, _ string, _ *Callback) error {
			<-ctx.Done()
			return ctx.Err()
		}))
		if err != nil {
			t.Fatal(err)
		}
		visit(t, http.MethodGet, redirectOf(t, st.AuthURL)+"?code=c&state=st", "")
		if end := waitMachine(t, m); end.State != StateFailed || !errors.Is(end.Err, context.DeadlineExceeded) {
			t.Fatalf("end %+v", end)
		}
	})
	t.Run("port busy", func(t *testing.T) {
		busy, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer busy.Close()
		m := NewMachine(MachineOptions{})
		f := testFlow("st", 0, func(context.Context, string, *Callback) error { return nil })
		f.Listen.Ports = []int{busy.Addr().(*net.TCPAddr).Port}
		st, err := m.Start(f)
		if !errors.Is(err, ErrPortUnavailable) || st.State != StateFailed || !errors.Is(st.Err, ErrPortUnavailable) || m.Active() {
			t.Fatalf("start = %+v, %v", st, err)
		}
	})
	t.Run("auth url error", func(t *testing.T) {
		m := NewMachine(MachineOptions{})
		f := testFlow("st", 0, func(context.Context, string, *Callback) error { return nil })
		bad := errors.New("no url")
		f.AuthURL = func(string) (string, error) { return "", bad }
		if st, err := m.Start(f); !errors.Is(err, bad) || st.State != StateFailed || m.Active() {
			t.Fatalf("start = %+v, %v", st, err)
		}
	})
	t.Run("invalid flow", func(t *testing.T) {
		m := NewMachine(MachineOptions{})
		if st, err := m.Start(Flow{}); !errors.Is(err, ErrInvalidConfig) || st.State != StateIdle {
			t.Fatalf("start = %+v, %v", st, err)
		}
	})
}

func TestMachineClose(t *testing.T) {
	m := NewMachine(MachineOptions{})
	if _, err := m.Start(testFlow("st", 0, func(context.Context, string, *Callback) error { return nil })); err != nil {
		t.Fatal(err)
	}
	m.Close()
	if st := m.Status(); st.State != StateCancelled {
		t.Fatalf("after close %+v", st)
	}
	if _, err := m.Start(testFlow("st", 0, func(context.Context, string, *Callback) error { return nil })); !errors.Is(err, ErrClosed) {
		t.Fatalf("start after close: %v", err)
	}
}

func TestLoginStatusNeverPrintsURL(t *testing.T) {
	st := LoginStatus{State: StateWaiting, AuthURL: "https://auth.example.test/authorize?state=secret_state_x"}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "status", st)
	for _, s := range []string{fmt.Sprint(st), fmt.Sprintf("%+v", st), fmt.Sprintf("%#v", st), buf.String()} {
		if strings.Contains(s, "secret_state_x") {
			t.Fatalf("URL printed: %s", s)
		}
	}
}
