// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package oauthkit

// Review R112 S5: a provider that appends a known fixed suffix to the state
// (ListenConfig.StateSuffixes); a line in the log for every ignored request;
// the number of ignored requests in the timeout error.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const testSuffix = ".onboarding_entrypoint=life_sciences"

func callbackURL(lb *Loopback, state string) string {
	return lb.RedirectURI() + "?" + url.Values{"code": {"code_test_suffix"}, "state": {state}}.Encode()
}

func TestStateSuffixAccepted(t *testing.T) {
	lb := listen(t, ListenConfig{State: "state_test_abc", StateSuffixes: []string{testSuffix}})
	if a := visit(t, "GET", callbackURL(lb, "state_test_abc"+testSuffix), ""); a.status != 200 {
		t.Fatalf("status %d", a.status)
	}
	cb, err := waitShort(t, lb)
	if err != nil || cb.Code != "code_test_suffix" {
		t.Fatalf("Wait: %v", err)
	}
	// the plain state still works
	lb2 := listen(t, ListenConfig{State: "state_test_abc", StateSuffixes: []string{testSuffix}})
	visit(t, "GET", callbackURL(lb2, "state_test_abc"), "")
	if _, err := waitShort(t, lb2); err != nil {
		t.Fatal(err)
	}
}

// Only exactly state + a configured suffix: no other suffix, no part of
// one, nothing before the state, and no suffix at all unless configured.
func TestStateSuffixOnlyExact(t *testing.T) {
	for _, tc := range []struct {
		suffixes []string
		state    string
	}{
		{nil, "state_test_abc" + testSuffix},
		{[]string{testSuffix}, "state_test_abc" + testSuffix + "x"},
		{[]string{testSuffix}, "state_test_abc" + testSuffix[:10]},
		{[]string{testSuffix}, "state_test_abc.other=1"},
		{[]string{testSuffix}, "x" + "state_test_abc" + testSuffix},
		{[]string{testSuffix}, testSuffix},
		{[]string{testSuffix}, "state_test_ab" + testSuffix},
	} {
		lb := listen(t, ListenConfig{State: "state_test_abc", StateSuffixes: tc.suffixes})
		if a := visit(t, "GET", callbackURL(lb, tc.state), ""); a.status != 400 {
			t.Fatalf("%q accepted (%d)", tc.state, a.status)
		}
		// ignored, not decisive: the right one still works
		visit(t, "GET", callbackURL(lb, "state_test_abc"), "")
		if _, err := waitShort(t, lb); err != nil {
			t.Fatalf("%q: %v", tc.state, err)
		}
	}
}

func TestStateSuffixInvalidConfig(t *testing.T) {
	for _, s := range []string{"", strings.Repeat("a", 129), "a\nb", "é"} {
		if _, err := Listen(ListenConfig{Path: testPath, State: "state_test_abc", StateSuffixes: []string{s}}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("suffix %q: %v", s, err)
		}
	}
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Every ignored request leaves a line without any part of the request; the
// timeout says how many there were.
func TestIgnoredCallbacksLoggedAndCounted(t *testing.T) {
	var logs lockedBuf
	lb := listen(t, ListenConfig{State: "state_test_abc", Timeout: 300 * time.Millisecond,
		Logger: slog.New(slog.NewJSONHandler(&logs, nil))})
	for i := 0; i < 3; i++ {
		visit(t, "GET", lb.RedirectURI()+"?"+url.Values{"code": {"code_test_secret_9"}, "state": {fmt.Sprintf("state_test_wrong_%d", i)}}.Encode(), "")
	}
	_, err := waitShort(t, lb)
	var te *TimeoutError
	if !errors.Is(err, ErrTimeout) || !errors.As(err, &te) || te.Ignored != 3 || IgnoredCallbacks(err) != 3 {
		t.Fatalf("Wait: %v", err)
	}
	if IgnoredCallbacks(fmt.Errorf("outer: %w", err)) != 3 || IgnoredCallbacks(ErrTimeout) != 0 || IgnoredCallbacks(nil) != 0 {
		t.Fatal("IgnoredCallbacks")
	}
	out := logs.String()
	if n := strings.Count(out, "without this sign-in's state was ignored"); n != 3 {
		t.Fatalf("%d log lines: %s", n, out)
	}
	for _, s := range []string{"code_test_secret_9", "state_test_wrong", "state_test_abc"} {
		if strings.Contains(out, s) || strings.Contains(err.Error(), s) {
			t.Fatalf("%q in the log or the error", s)
		}
	}

	// a deadline of Wait's ctx is a timeout with the count too
	lb2 := listen(t, ListenConfig{State: "state_test_abc"})
	visit(t, "GET", callbackURL(lb2, "state_test_nope"), "")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := lb2.Wait(ctx); IgnoredCallbacks(err) != 1 || !errors.Is(err, ErrTimeout) {
		t.Fatalf("ctx deadline: %v", err)
	}
	// without a Logger nothing is logged and nothing breaks; no ignored
	// request: Ignored 0
	lb3 := listen(t, ListenConfig{State: "state_test_abc", Timeout: 50 * time.Millisecond})
	if _, err := waitShort(t, lb3); !errors.Is(err, ErrTimeout) || IgnoredCallbacks(err) != 0 {
		t.Fatalf("no ignored: %v", err)
	}
}
