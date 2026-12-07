// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package colab

// v3.3.x gap 3 (faillog.go): a failure that ends in colab.unavailable, or a
// failed release, is logged with what the request got — endpoint, method,
// HTTP status or kind of transport failure, how long it took, whether it
// timed out — and nothing that identifies the runtime or the account. (Red
// before: the lines said only the code, e.g. code=colab.unavailable.)

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// logLine returns the first line of the log whose message contains msg.
func logLine(t *testing.T, log, msg string) string {
	t.Helper()
	for _, l := range strings.Split(log, "\n") {
		if strings.Contains(l, msg) {
			return l
		}
	}
	t.Fatalf("no log line says %q:\n%s", msg, log)
	return ""
}

// wantFields fails unless line holds every one of fields (key=value texts).
func wantFields(t *testing.T, what, line string, fields ...string) {
	t.Helper()
	for _, f := range fields {
		if !strings.Contains(line, " "+f) {
			t.Errorf("%s: %q missing in %s", what, f, line)
		}
	}
}

// noIdentity checks the log for what must never be in it: the tokens, the
// runtime's endpoint id, the server's address, the proxy token's query
// parameter.
func noIdentity(t *testing.T, e *fakeEnv) {
	t.Helper()
	e.checkSecrets(t)
	logs := e.log.String()
	for _, w := range []string{"gpu-fake-1", "127.0.0.1", "colab-runtime-proxy-token", "/rt/", "authuser"} {
		if strings.Contains(logs, w) {
			t.Errorf("log contains %q", w)
		}
	}
}

// Starting the first kernel ("建 kernel") answers 503 every time while the
// probe answers: the retried step's give-up and the lecture's line say
// which request failed, with which status, and how long it took.
func TestUnavailableLectureLogsTheFailedRequest(t *testing.T) {
	e := newFakeEnv(t, t4())
	ctx := context.Background()
	e.f.fault(fakeFault{method: http.MethodPost, suffix: "/rt/api/kernels", times: -1, status: 503})
	_, err := e.b.Transcribe(ctx, e.lecture(t, "l1"), nil)
	if Code(err) != CodeUnavailable || !IsFallback(err) {
		t.Fatalf("err %v (code %s), want a hand-back with %s", err, Code(err), CodeUnavailable)
	}
	e.b.handbacksSettled()
	logs := e.log.String()
	giveUp := logLine(t, logs, "did not come back within the probe window")
	wantFields(t, "give-up", giveUp, "step=start_kernel", "code=colab.unavailable", "endpoint=api/kernels", "method=POST",
		"kind=http", "status=503", "req_ms=", "timeout=false", "ms=", "attempts=3")
	attempt := logLine(t, logs, "it was probed after a wait")
	wantFields(t, "attempt", attempt, "step=start_kernel", "kind=http", "status=503", "attempt=1")
	lecture := logLine(t, logs, "lecture failed on Colab; back to the local devices")
	wantFields(t, "lecture", lecture, "code=colab.unavailable", "release=true", "lecture_step=wait_accelerator", "endpoint=api/kernels",
		"method=POST", "kind=http", "status=503", "timeout=false")
	noIdentity(t, e)
}

// The kernel's start times out and so does every probe ("GET runtime 每次
// 10 s 超时" of 2026-11-18): the lines say net=timeout, timeout=true, and
// the give-up names the probe's failure too.
func TestTimedOutRequestAndProbeAreLogged(t *testing.T) {
	e := newFakeEnv(t, t4(), func(o *Options) {
		o.RuntimeTimeout = 300 * time.Millisecond
		o.Retry.ProbeTimeout = 300 * time.Millisecond
	})
	ctx := context.Background()
	e.f.fault(fakeFault{method: http.MethodPost, suffix: "/rt/api/kernels", times: -1, hang: true})
	e.f.fault(fakeFault{method: http.MethodGet, suffix: "/rt/api/kernels", skip: 1, times: -1, hang: true}) // the boot's probe goes through
	_, err := e.b.Transcribe(ctx, e.lecture(t, "l1"), nil)
	if Code(err) != CodeUnavailable {
		t.Fatalf("err %v (code %s), want %s", err, Code(err), CodeUnavailable)
	}
	e.b.handbacksSettled()
	logs := e.log.String()
	giveUp := logLine(t, logs, "did not come back within the probe window")
	wantFields(t, "give-up", giveUp, "step=start_kernel", "endpoint=api/kernels", "method=POST", "kind=net", "net=timeout",
		"timeout=true", "probe_endpoint=api/kernels", "probe_method=GET", "probe_kind=net", "probe_net=timeout", "probe_timeout=true")
	probe := logLine(t, logs, "the runtime did not answer the probe")
	wantFields(t, "probe", probe, "step=start_kernel", "endpoint=api/kernels", "method=GET", "kind=net", "net=timeout",
		"timeout=true", "req_ms=")
	lecture := logLine(t, logs, "lecture failed on Colab; back to the local devices")
	wantFields(t, "lecture", lecture, "code=colab.unavailable", "kind=net", "net=timeout", "timeout=true", "req_ms=")
	noIdentity(t, e)
}

// A release that fails says what the release request got and how long the
// attempt took.
func TestFailedReleaseLogsTheFailedRequest(t *testing.T) {
	e := newFakeEnv(t, t4())
	ctx := context.Background()
	if _, err := e.b.Transcribe(ctx, e.lecture(t, "l1"), nil); err != nil {
		t.Fatal(err)
	}
	e.b.removalsSettled()
	e.f.fault(fakeFault{method: http.MethodPost, suffix: "/tun/m/unassign/gpu-fake-1", times: -1, status: 500})
	if err := e.b.QueueDrained(ctx); Code(err) != CodeReleaseFailed {
		t.Fatalf("QueueDrained: %v (code %s), want %s", err, Code(err), CodeReleaseFailed)
	}
	line := logLine(t, e.log.String(), "releasing the runtime failed; will retry")
	wantFields(t, "release", line, "reason=queue_empty", "code=colab.release_failed", "step=release", "ms=",
		"endpoint=tun/m/unassign", "method=POST", "kind=http", "status=500", "req_ms=", "timeout=false")
	noIdentity(t, e)
}

// failFields on its own: the error's text never goes into a field.
func TestFailFieldsCarryNoText(t *testing.T) {
	secret := "https://host.example/rt?colab-runtime-proxy-token=" + testProxyToken
	for _, err := range []error{
		netError{text: "GET api/contents: " + secret, kind: "timeout", endpoint: "api/contents", method: "GET", took: 1500 * time.Millisecond},
		fallbackErr(CodeUnavailable, map[string]any{"endpoint": "colab"}, &httpError{endpoint: "api/kernels", status: 502}),
		errors.New(secret),
		context.DeadlineExceeded,
	} {
		got := fmt.Sprint(failFields(err)...)
		if strings.Contains(got, "host.example") || strings.Contains(got, testProxyToken) {
			t.Errorf("failFields(%T) = %s, holds the error's text", err, got)
		}
		if !strings.Contains(got, "timeout") {
			t.Errorf("failFields(%T) = %s, without the timeout field", err, got)
		}
	}
	got := failFields(netError{kind: "timeout", endpoint: "api/contents", method: "GET", took: 1500 * time.Millisecond})
	want := []any{"endpoint", "api/contents", "method", "GET", "kind", "net", "net", "timeout", "req_ms", int64(1500), "timeout", true}
	if len(got) != len(want) {
		t.Fatalf("failFields = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("failFields = %v, want %v", got, want)
		}
	}
}

// A request that was answered within one step of the clock (Windows' clock
// moves in steps) is a measured one: its line says req_ms=0, not nothing.
// (Red before, on such a clock: the two tests above found no req_ms.)
func TestRequestAnsweredAtOnceIsMeasured(t *testing.T) {
	for _, start := range []time.Time{time.Now(), time.Now().Add(time.Hour)} {
		if d := requestTook(start); d <= 0 {
			t.Fatalf("requestTook = %v, want more than 0", d)
		}
	}
	atOnce := requestTook(time.Now().Add(time.Hour)) // the clock did not move
	for _, err := range []error{
		&httpError{endpoint: "api/kernels", status: 503, method: "POST", took: atOnce},
		netError{kind: "eof", endpoint: "api/kernels", method: "POST", took: atOnce},
	} {
		got := fmt.Sprintln(failFields(err)...)
		if !strings.Contains(got, " req_ms 0 ") {
			t.Errorf("failFields(%T) = %s, without req_ms 0", err, got)
		}
	}
	// not measured (an error made without a request's start): no req_ms
	if got := fmt.Sprintln(failFields(&httpError{endpoint: "api/kernels", status: 503})...); strings.Contains(got, "req_ms") {
		t.Errorf("failFields = %s: req_ms of a request that was not measured", got)
	}
}
