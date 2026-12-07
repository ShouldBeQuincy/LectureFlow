// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package oauthkit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testPath = "/auth/callback"

// browser is the test's stand-in for the user's browser: no proxy, no
// redirects followed, no connection reuse.
func browser() *http.Client {
	return &http.Client{
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       10 * time.Second,
	}
}

type answer struct {
	status int
	header http.Header
	body   string
}

func visit(t *testing.T, method, rawURL string, host string) answer {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	resp, err := browser().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, rawURL, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return answer{resp.StatusCode, resp.Header, string(b)}
}

func listen(t *testing.T, cfg ListenConfig) *Loopback {
	t.Helper()
	if cfg.Path == "" {
		cfg.Path = testPath
	}
	if cfg.State == "" {
		cfg.State = "state_test_123"
	}
	lb, err := Listen(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lb.Close() })
	return lb
}

func waitShort(t *testing.T, lb *Loopback) (*Callback, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return lb.Wait(ctx)
}

func assertClosed(t *testing.T, port int) {
	t.Helper()
	c, err := net.DialTimeout("tcp4", net.JoinHostPort(LoopbackHost, strconv.Itoa(port)), time.Second)
	if err == nil {
		_ = c.Close()
		t.Fatalf("port %d still accepts connections", port)
	}
}

func assertPageHeaders(t *testing.T, h http.Header) {
	t.Helper()
	if h.Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q", h.Get("Cache-Control"))
	}
	csp := h.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "style-src 'sha256-", "base-uri 'none'", "form-action 'none'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	if strings.Contains(csp, "script-src") || strings.Contains(csp, "unsafe") {
		t.Errorf("CSP %q allows more than the page's style", csp)
	}
	if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("headers %v", h)
	}
}

func assertSelfContained(t *testing.T, body string) {
	t.Helper()
	low := strings.ToLower(body)
	for _, bad := range []string{"<script", "http://", "https://", "src=", "href=", "@import", "url("} {
		if strings.Contains(low, bad) {
			t.Errorf("page contains %q: %s", bad, body)
		}
	}
}

func TestLoopbackBindsIPv4LoopbackOnly(t *testing.T) {
	lb := listen(t, ListenConfig{})
	addr := lb.ln.Addr().(*net.TCPAddr)
	if !addr.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("bound %v", addr)
	}
	want := fmt.Sprintf("http://127.0.0.1:%d/auth/callback", lb.Port())
	if lb.RedirectURI() != want {
		t.Fatalf("redirect URI %q, want %q", lb.RedirectURI(), want)
	}
	if strings.Contains(lb.RedirectURI(), "localhost") {
		t.Fatal("localhost in redirect URI")
	}
}

func TestLoopbackSuccess(t *testing.T) {
	lb := listen(t, ListenConfig{Page: PageText{Lang: "zh-CN", SuccessTitle: "已收到登录", SuccessBody: "回到应用"}})
	a := visit(t, http.MethodGet, lb.RedirectURI()+"?code=code_test_1&state=state_test_123&client_id=oaiapp_test&scope=a+b", "")
	if a.status != http.StatusOK {
		t.Fatalf("status %d", a.status)
	}
	assertPageHeaders(t, a.header)
	assertSelfContained(t, a.body)
	if !strings.Contains(a.body, `lang="zh-CN"`) || !strings.Contains(a.body, "已收到登录") || !strings.Contains(a.body, "回到应用") {
		t.Fatalf("body %s", a.body)
	}
	if strings.Contains(a.body, "code_test_1") || strings.Contains(a.body, "state_test_123") {
		t.Fatal("the page echoes the code or the state")
	}
	cb, err := waitShort(t, lb)
	if err != nil {
		t.Fatal(err)
	}
	if cb.Code != "code_test_1" || cb.Error != "" || cb.Params.Get("client_id") != "oaiapp_test" || cb.Params.Get("scope") != "a b" {
		t.Fatalf("callback %+v / %v", cb, cb.Params)
	}
	assertClosed(t, lb.Port())
	// Wait again: same outcome.
	cb2, err := lb.Wait(context.Background())
	if err != nil || cb2 != cb {
		t.Fatalf("second Wait = %v, %v", cb2, err)
	}
	if s := fmt.Sprintf("%v %+v %#v", cb, cb, cb); strings.Contains(s, "code_test_1") {
		t.Fatalf("callback printed its code: %s", s)
	}
}

func TestLoopbackEscapesCallerText(t *testing.T) {
	lb := listen(t, ListenConfig{Page: PageText{Lang: `"><script>`, FailureTitle: "<script>alert(1)</script>", FailureBody: "<img src=x>"}})
	a := visit(t, http.MethodGet, lb.RedirectURI()+"?state=wrong", "")
	if a.status != http.StatusBadRequest {
		t.Fatalf("status %d", a.status)
	}
	if strings.Contains(a.body, "<script>") || strings.Contains(a.body, "<img") || !strings.Contains(a.body, "&lt;script&gt;") {
		t.Fatalf("not escaped: %s", a.body)
	}
	if !strings.Contains(a.body, `lang="en"`) {
		t.Fatalf("bad lang kept: %s", a.body)
	}
}

func TestLoopbackDefaultsText(t *testing.T) {
	lb := listen(t, ListenConfig{})
	a := visit(t, http.MethodGet, lb.RedirectURI()+"?code=c&state=state_test_123", "")
	if !strings.Contains(a.body, "Sign-in received") {
		t.Fatalf("body %s", a.body)
	}
}

// A request without this sign-in's state is answered and ignored: it does
// not end the sign-in, and the real callback still works afterwards.
func TestLoopbackIgnoresWrongState(t *testing.T) {
	for _, q := range []string{
		"?code=c&state=state_test_124",
		"?code=c",
		"?code=c&state=",
		"?code=c&state=state_test_12",
		"",
		"?code=c&state=state_test_123&state=state_test_123",
		"?state=%zz",
		"?error=access_denied&state=other",
	} {
		t.Run(q, func(t *testing.T) {
			lb := listen(t, ListenConfig{})
			a := visit(t, http.MethodGet, lb.RedirectURI()+q, "")
			if a.status != http.StatusBadRequest {
				t.Fatalf("status %d", a.status)
			}
			assertPageHeaders(t, a.header)
			assertSelfContained(t, a.body)
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			if cb, err := lb.Wait(ctx); !errors.Is(err, ErrTimeout) || cb != nil {
				// Wait with a short deadline stops the listener: use a fresh one below.
				t.Fatalf("a request without the state decided the sign-in: %v %v", cb, err)
			}
			lb2 := listen(t, ListenConfig{})
			visit(t, http.MethodGet, lb2.RedirectURI()+q, "")
			if a := visit(t, http.MethodGet, lb2.RedirectURI()+"?code=good&state=state_test_123", ""); a.status != 200 {
				t.Fatalf("real callback status %d", a.status)
			}
			if cb, err := waitShort(t, lb2); err != nil || cb.Code != "good" {
				t.Fatalf("callback %v err %v", cb, err)
			}
		})
	}
}

func TestLoopbackTooManyWrongStates(t *testing.T) {
	lb := listen(t, ListenConfig{})
	for i := 0; i < maxBadCallbacks; i++ {
		if a := visit(t, http.MethodGet, lb.RedirectURI()+"?code=c&state=wrong", ""); a.status != 400 {
			t.Fatalf("request %d: status %d", i, a.status)
		}
	}
	select {
	case <-lb.resReady:
		t.Fatal("ended before the limit")
	default:
	}
	visit(t, http.MethodGet, lb.RedirectURI()+"?code=c&state=wrong", "")
	if _, err := waitShort(t, lb); !errors.Is(err, ErrStateMismatch) {
		t.Fatalf("err = %v", err)
	}
	assertClosed(t, lb.Port())
}

// The timer may fire before Listen has stored it (reviewer's probe R102-5).
func TestLoopbackTinyTimeout(t *testing.T) {
	for i := 0; i < 300; i++ {
		lb, err := Listen(ListenConfig{Path: testPath, State: "state_test_x", Timeout: time.Nanosecond})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := waitShort(t, lb); !errors.Is(err, ErrTimeout) {
			t.Fatalf("err = %v", err)
		}
		_ = lb.Close()
	}
}

// With the right state, a response that is not valid decides the sign-in.
func TestLoopbackMalformedCallback(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  error
	}{
		{"repeated code", "?code=c&code=d&state=state_test_123", ErrMalformedCallback},
		{"repeated error", "?error=a&error=b&state=state_test_123", ErrMalformedCallback},
		{"neither code nor error", "?state=state_test_123", ErrMalformedCallback},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lb := listen(t, ListenConfig{})
			a := visit(t, http.MethodGet, lb.RedirectURI()+tc.query, "")
			if a.status != http.StatusBadRequest {
				t.Fatalf("status %d", a.status)
			}
			assertPageHeaders(t, a.header)
			assertSelfContained(t, a.body)
			if _, err := waitShort(t, lb); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			assertClosed(t, lb.Port())
		})
	}
}

func TestLoopbackErrorResponse(t *testing.T) {
	lb := listen(t, ListenConfig{})
	a := visit(t, http.MethodGet, lb.RedirectURI()+"?error=access_denied&error_description=no&state=state_test_123", "")
	if a.status != http.StatusBadRequest || !strings.Contains(a.body, "Sign-in failed") {
		t.Fatalf("answer %d %s", a.status, a.body)
	}
	cb, err := waitShort(t, lb)
	if err != nil || cb.Error != "access_denied" || cb.ErrorDescription != "no" || cb.Code != "" {
		t.Fatalf("callback %+v err %v", cb, err)
	}
}

func TestLoopbackIgnoresOtherRequests(t *testing.T) {
	lb := listen(t, ListenConfig{})
	base := fmt.Sprintf("http://127.0.0.1:%d", lb.Port())
	good := "?code=c&state=state_test_123"
	for _, tc := range []struct {
		method, url, host string
		status            int
	}{
		{http.MethodGet, base + "/", "", 404},
		{http.MethodGet, base + "/favicon.ico", "", 404},
		{http.MethodGet, base + "/auth/callback/" + good, "", 404},
		{http.MethodGet, base + "/auth/callbackx" + good, "", 404},
		{http.MethodGet, base + "/AUTH/callback" + good, "", 404},
		{http.MethodPost, base + testPath + good, "", 405},
		{http.MethodHead, base + testPath + good, "", 405},
		{http.MethodPut, base + testPath + good, "", 405},
		{http.MethodGet, base + testPath + good, fmt.Sprintf("localhost:%d", lb.Port()), 404},
		{http.MethodGet, base + testPath + good, "evil.example", 404},
		{http.MethodGet, base + testPath + good, "127.0.0.1", 404},
	} {
		a := visit(t, tc.method, tc.url, tc.host)
		if a.status != tc.status {
			t.Fatalf("%s %s (Host %q): status %d, want %d", tc.method, tc.url, tc.host, a.status, tc.status)
		}
		assertPageHeaders(t, a.header)
	}
	// None of them counted: the real callback still works.
	if a := visit(t, http.MethodGet, lb.RedirectURI()+good, ""); a.status != 200 {
		t.Fatalf("callback status %d", a.status)
	}
	if cb, err := waitShort(t, lb); err != nil || cb.Code != "c" {
		t.Fatalf("callback %v err %v", cb, err)
	}
}

// The second callback is refused even when it arrives before the listener
// has finished closing (white box: straight into the handler).
func TestLoopbackSecondCallbackRefused(t *testing.T) {
	lb := listen(t, ListenConfig{})
	target := lb.RedirectURI() + "?code=first&state=state_test_123"
	r1 := httptest.NewRequest(http.MethodGet, target, nil)
	r1.Host = lb.host
	w1 := httptest.NewRecorder()
	lb.ServeHTTP(w1, r1)
	if w1.Code != 200 {
		t.Fatalf("first status %d", w1.Code)
	}
	r2 := httptest.NewRequest(http.MethodGet, lb.RedirectURI()+"?code=second&state=state_test_123", nil)
	r2.Host = lb.host
	w2 := httptest.NewRecorder()
	lb.ServeHTTP(w2, r2)
	if w2.Code != 404 {
		t.Fatalf("second status %d", w2.Code)
	}
	cb, err := waitShort(t, lb)
	if err != nil || cb.Code != "first" {
		t.Fatalf("callback %v err %v", cb, err)
	}
	// And over the network once closed.
	if _, err := browser().Get(target); err == nil {
		t.Fatal("a callback after the first one was answered")
	}
}

func TestLoopbackTimeout(t *testing.T) {
	lb := listen(t, ListenConfig{Timeout: 50 * time.Millisecond})
	start := time.Now()
	if _, err := waitShort(t, lb); !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("timeout took too long")
	}
	assertClosed(t, lb.Port())
}

func TestLoopbackWaitContext(t *testing.T) {
	lb := listen(t, ListenConfig{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	if _, err := lb.Wait(ctx); !errors.Is(err, ErrCancelled) {
		t.Fatalf("err = %v", err)
	}
	assertClosed(t, lb.Port())

	lb2 := listen(t, ListenConfig{})
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()
	if _, err := lb2.Wait(ctx2); !errors.Is(err, ErrTimeout) {
		t.Fatalf("deadline err = %v", err)
	}
}

func TestLoopbackClose(t *testing.T) {
	lb := listen(t, ListenConfig{})
	done := make(chan error, 1)
	go func() { _, err := waitShort(t, lb); done <- err }()
	time.Sleep(20 * time.Millisecond)
	_ = lb.Close()
	if err := <-done; !errors.Is(err, ErrClosed) {
		t.Fatalf("err = %v", err)
	}
	assertClosed(t, lb.Port())
}

func TestLoopbackPortBusy(t *testing.T) {
	busy, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	port := busy.Addr().(*net.TCPAddr).Port
	if _, err := Listen(ListenConfig{Ports: []int{port}, Path: testPath, State: "s"}); !errors.Is(err, ErrPortUnavailable) {
		t.Fatalf("err = %v", err)
	}
	lb := listen(t, ListenConfig{Ports: []int{port, 0}})
	if lb.Port() == port || lb.Port() == 0 {
		t.Fatalf("port %d", lb.Port())
	}
}

func TestListenInvalidConfig(t *testing.T) {
	for _, cfg := range []ListenConfig{
		{Path: "", State: "s"},
		{Path: "auth/callback", State: "s"},
		{Path: "/auth/callback?x=1", State: "s"},
		{Path: "/auth/callback", State: ""},
		{Path: "/auth/callback", State: "s", Ports: []int{70000}},
		{Path: "/auth/callback", State: "s", Ports: []int{-1}},
	} {
		if _, err := Listen(cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("%+v: err = %v", cfg, err)
		}
	}
}
