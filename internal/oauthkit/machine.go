// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package oauthkit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// LoginState is the state of a sign-in (the Colab sign-in's states,
// internal/colab/login.go, with "exchanging" for its "importing").
type LoginState string

const (
	StateIdle       LoginState = "idle"       // no sign-in since the machine was made
	StateWaiting    LoginState = "waiting"    // the user signs in in the browser
	StateExchanging LoginState = "exchanging" // the callback arrived: the code is being redeemed
	StateDone       LoginState = "done"       // signed in
	StateFailed     LoginState = "failed"     // LoginStatus.Err says why
	StateCancelled  LoginState = "cancelled"  // cancelled (or the app quit)
)

// DefaultExchangeTimeout bounds Flow.Exchange.
const DefaultExchangeTimeout = 2 * time.Minute

// LoginStatus is a snapshot of the machine. AuthURL is set while waiting
// only; it carries the state, the PKCE challenge and the provider's
// parameters, so it is never logged (String, LogValue).
type LoginStatus struct {
	State     LoginState
	AuthURL   string
	StartedAt time.Time // zero before the first sign-in
	Err       error     // StateFailed only
}

// String never shows the authorization URL.
func (s LoginStatus) String() string {
	if s.Err != nil {
		return fmt.Sprintf("sign-in %s: %v", s.State, s.Err)
	}
	return "sign-in " + string(s.State)
}

// GoString is String (also for %#v).
func (s LoginStatus) GoString() string { return s.String() }

// LogValue keeps the authorization URL out of logs.
func (s LoginStatus) LogValue() slog.Value {
	attrs := []slog.Attr{slog.String("state", string(s.State))}
	if s.Err != nil {
		attrs = append(attrs, slog.Any("err", s.Err))
	}
	return slog.GroupValue(attrs...)
}

// Flow is one sign-in for Machine.Start.
type Flow struct {
	// Listen configures the loopback listener (state and path included).
	Listen ListenConfig
	// AuthURL builds the authorization URL for the listener's redirect URI.
	AuthURL func(redirectURI string) (string, error)
	// Exchange redeems the callback (state already checked; it may carry
	// an error response). Its ctx ends on Cancel, Close and after
	// MachineOptions.ExchangeTimeout. A nil error is StateDone.
	Exchange func(ctx context.Context, redirectURI string, cb *Callback) error
}

// MachineOptions configure a Machine.
type MachineOptions struct {
	// OnChange is called after every change of the status, outside the
	// machine's lock, in order for one sign-in.
	OnChange        func(LoginStatus)
	ExchangeTimeout time.Duration // 0 = DefaultExchangeTimeout
	Now             func() time.Time
}

// Machine runs sign-ins one at a time. Safe for concurrent use.
type Machine struct {
	o MachineOptions

	mu     sync.Mutex
	st     LoginStatus
	run    *loginRun // nil = none in progress
	closed bool
}

type loginRun struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
}

// NewMachine makes an idle machine.
func NewMachine(o MachineOptions) *Machine {
	if o.ExchangeTimeout <= 0 {
		o.ExchangeTimeout = DefaultExchangeTimeout
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Machine{o: o, st: LoginStatus{State: StateIdle}}
}

// Status is the current status.
func (m *Machine) Status() LoginStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.st
}

// Active reports whether a sign-in is in progress.
func (m *Machine) Active() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.run != nil
}

// Start begins f. Errors: ErrInvalidConfig, ErrClosed and ErrLoginRunning
// leave the status as it was; when the listener cannot be opened or the
// URL cannot be built the status becomes failed with that error, which is
// also returned.
func (m *Machine) Start(f Flow) (LoginStatus, error) {
	if f.AuthURL == nil || f.Exchange == nil {
		return m.Status(), fmt.Errorf("%w: a flow needs AuthURL and Exchange", ErrInvalidConfig)
	}
	m.mu.Lock()
	if m.closed {
		st := m.st
		m.mu.Unlock()
		return st, ErrClosed
	}
	if m.run != nil {
		st := m.st
		m.mu.Unlock()
		return st, ErrLoginRunning
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	run := &loginRun{cancel: cancel, done: make(chan struct{})}
	m.run = run
	m.mu.Unlock()

	fail := func(err error) (LoginStatus, error) {
		m.finish(run, StateFailed, err, true)
		cancel(nil)
		close(run.done)
		return m.Status(), err
	}
	lb, err := Listen(f.Listen)
	if err != nil {
		return fail(err)
	}
	authURL, err := f.AuthURL(lb.RedirectURI())
	if err != nil {
		_ = lb.Close()
		return fail(err)
	}
	m.mu.Lock()
	m.st = LoginStatus{State: StateWaiting, AuthURL: authURL, StartedAt: m.o.Now()}
	st := m.st
	m.mu.Unlock()
	m.notify(st)
	go m.supervise(ctx, run, f, lb)
	return st, nil
}

// supervise waits for the callback, redeems it and ends the run.
func (m *Machine) supervise(ctx context.Context, run *loginRun, f Flow, lb *Loopback) {
	defer close(run.done)
	defer run.cancel(nil)
	cb, err := lb.Wait(ctx)
	if err != nil {
		if errors.Is(err, ErrCancelled) || errors.Is(err, ErrClosed) || ctx.Err() != nil {
			m.finish(run, StateCancelled, nil, false)
		} else {
			m.finish(run, StateFailed, err, false)
		}
		return
	}
	m.update(run, func(s *LoginStatus) { s.State, s.AuthURL = StateExchanging, "" })
	ectx, ecancel := context.WithTimeout(ctx, m.o.ExchangeTimeout)
	err = f.Exchange(ectx, lb.RedirectURI(), cb)
	ecancel()
	switch {
	case err == nil:
		m.finish(run, StateDone, nil, false)
	case ctx.Err() != nil:
		m.finish(run, StateCancelled, nil, false)
	default:
		m.finish(run, StateFailed, err, false)
	}
}

// update changes run's status (ignored once run is over) and reports it.
func (m *Machine) update(run *loginRun, fn func(*LoginStatus)) {
	m.mu.Lock()
	if m.run != run {
		m.mu.Unlock()
		return
	}
	fn(&m.st)
	st := m.st
	m.mu.Unlock()
	m.notify(st)
}

// finish sets run's final status and frees the machine for the next
// sign-in. fresh: the run never reached waiting (StartedAt is set now).
func (m *Machine) finish(run *loginRun, state LoginState, err error, fresh bool) {
	m.mu.Lock()
	if m.run != run {
		m.mu.Unlock()
		return
	}
	if fresh {
		m.st = LoginStatus{StartedAt: m.o.Now()}
	}
	m.st.State, m.st.Err, m.st.AuthURL = state, err, ""
	m.run = nil
	st := m.st
	m.mu.Unlock()
	m.notify(st)
}

func (m *Machine) notify(st LoginStatus) {
	if m.o.OnChange != nil {
		m.o.OnChange(st)
	}
}

// Cancel ends the sign-in in progress and waits up to wait for it to end
// (the status is then cancelled, or done when the exchange finished
// first). Without one it only returns the status.
func (m *Machine) Cancel(wait time.Duration) LoginStatus {
	m.mu.Lock()
	run := m.run
	m.mu.Unlock()
	if run == nil {
		return m.Status()
	}
	run.cancel(ErrCancelled)
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-run.done:
	case <-t.C:
	}
	return m.Status()
}

// Wait blocks until no sign-in is in progress (or ctx ends) and returns
// the status.
func (m *Machine) Wait(ctx context.Context) (LoginStatus, error) {
	m.mu.Lock()
	run := m.run
	m.mu.Unlock()
	if run == nil {
		return m.Status(), nil
	}
	select {
	case <-run.done:
		return m.Status(), nil
	case <-ctx.Done():
		return m.Status(), ctx.Err()
	}
}

// Close cancels the sign-in in progress (waiting up to 10 s for it to end)
// and refuses new ones (the app quits).
func (m *Machine) Close() {
	m.mu.Lock()
	m.closed = true
	run := m.run
	m.mu.Unlock()
	if run == nil {
		return
	}
	run.cancel(ErrClosed)
	t := time.NewTimer(10 * time.Second)
	defer t.Stop()
	select {
	case <-run.done:
	case <-t.C:
	}
}
