// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package chatgptauth

import (
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"lectureflow/internal/oauthkit"
)

// No browser, store entry or active exchange is needed to observe cancellation.
type pendingLogoutFlow struct {
	*oauthkit.Machine
	cancels atomic.Int32
}

func (*pendingLogoutFlow) Active() bool { return true }
func (f *pendingLogoutFlow) Cancel(time.Duration) oauthkit.LoginStatus {
	f.cancels.Add(1)
	return oauthkit.LoginStatus{State: oauthkit.StateCancelled}
}

type observedLogoutTransport struct{ calls atomic.Int32 }

func (r *observedLogoutTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.calls.Add(1)
	return nil, errors.New("local observation boundary")
}

// A single artificial lifetime, with no credential values, also exercises the
// existing successful sign-out branch. The store only counts the empty clear.
func TestLogoutConfirmationMatchesCurrent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &countingCreds{inner: &memCreds{}}
		transport := new(observedLogoutTransport)
		var notices atomic.Int32
		c, err := New(Config{Credentials: store, HostID: &memHost{}, ClientID: &memClientID{}, Transport: transport,
			OnChange: func() { notices.Add(1) }})
		if err != nil {
			t.Fatal(err)
		}
		flow := &pendingLogoutFlow{Machine: oauthkit.NewMachine(oauthkit.MachineOptions{})}
		c.machine = flow
		defer c.Close()
		c.login, c.loaded = make(chan struct{}), true
		current := c.login
		if _, err := c.LogoutIfLogin(t.Context(), current); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if flow.cancels.Load() != 1 || store.clears.Load() != 1 || store.ops() != 1 || transport.calls.Load() != 0 || notices.Load() != 1 {
			t.Fatal("matching the only local lifetime did not complete the existing empty-store sign-out")
		}
		select {
		case <-current:
		default:
			t.Fatal("the confirmed lifetime remained open")
		}
	})
}

func TestLogoutConfirmationAfterLoginCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &countingCreds{inner: &memCreds{}}
		transport := new(observedLogoutTransport)
		var notices atomic.Int32
		c, err := New(Config{Credentials: store, HostID: &memHost{}, ClientID: &memClientID{}, Transport: transport,
			OnChange: func() { notices.Add(1) }})
		if err != nil {
			t.Fatal(err)
		}
		flow := &pendingLogoutFlow{Machine: oauthkit.NewMachine(oauthkit.MachineOptions{})}
		c.machine = flow
		defer c.Close()
		profile := secret{AccountLabel: "fixture", SignedInAt: time.Unix(42, 0)}
		c.mu.Lock()
		c.setCredLocked(&profile)
		first := c.login
		c.setCredLocked(&profile) // a rotation within this sign-in
		if c.login != first || first == nil {
			t.Fatal("renewal changed the sign-in lifetime")
		}
		c.mu.Unlock()

		// A replacement commit already owns the operation lock when the old
		// confirmation arrives. Both snapshots have identical display fields.
		c.opMu.Lock()
		ready := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			close(ready)
			_, err := c.LogoutIfLogin(t.Context(), first)
			done <- err
		}()
		<-ready
		c.mu.Lock()
		c.resetLocked()
		c.setCredLocked(&profile)
		second, gen := c.login, c.gen
		c.mu.Unlock()
		c.opMu.Unlock()
		if !errors.Is(<-done, ErrLoginChanged) {
			t.Fatal("old confirmation was not refused")
		}
		if _, err := c.LogoutIfLogin(t.Context(), nil); !errors.Is(err, ErrLoginChanged) {
			t.Fatal("missing lifetime was not refused")
		}
		synctest.Wait()
		if flow.cancels.Load() != 0 || transport.calls.Load() != 0 || store.ops() != 0 || notices.Load() != 0 {
			t.Fatalf("cancel=%d transport=%d store=%d notify=%d, want all zero", flow.cancels.Load(), transport.calls.Load(), store.ops(), notices.Load())
		}
		if c.gen != gen || c.cred != &profile || c.login != second || first == second {
			t.Fatal("the new sign-in was reset")
		}
		select {
		case <-second:
			t.Fatal("new sign-in ended")
		default:
		}
		select {
		case <-first:
		default:
			t.Fatal("old sign-in is still live")
		}
	})
}
