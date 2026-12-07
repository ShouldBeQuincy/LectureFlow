// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexauth

import (
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
)

type stoppedCredentialTransport struct{ calls atomic.Int32 }

func (s *stoppedCredentialTransport) RoundTrip(*http.Request) (*http.Response, error) {
	s.calls.Add(1)
	return nil, errors.New("stopped before transport")
}

func TestRequestCredentialsChecksGenerationBeforeStoreRead(t *testing.T) {
	store := &countingCreds{inner: &memCreds{}}
	transport := &stoppedCredentialTransport{}
	c, err := New(Config{Credentials: store, Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	// These local markers are the only sign-in state in the fixture.
	c.mu.Lock()
	c.beginLoginLocked()
	g1 := c.login.Done()
	c.endLoginLocked()
	c.beginLoginLocked()
	g2 := c.login.Done()
	c.mu.Unlock()

	if _, err := c.RequestCredentials(t.Context(), g1, ""); !errors.Is(err, ErrLoginChanged) || store.ops() != 0 || transport.calls.Load() != 0 {
		t.Fatalf("g1: changed=%t store_calls=%d transport=%d; want true,0,0", errors.Is(err, ErrLoginChanged), store.ops(), transport.calls.Load())
	}
	_, err = c.RequestCredentials(t.Context(), g2, "")
	var ce *Error
	emptyStore := errors.As(err, &ce) && ce.Kind == KindNotSignedIn
	if !emptyStore || store.loads.Load() != 1 || store.ops() != 1 || transport.calls.Load() != 0 {
		t.Fatalf("g2: empty_store=%t loads=%d store_calls=%d transport=%d; want true,1,1,0", emptyStore, store.loads.Load(), store.ops(), transport.calls.Load())
	}
}
