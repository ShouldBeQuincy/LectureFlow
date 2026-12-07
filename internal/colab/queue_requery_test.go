// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package colab

// C214: the pace of the requests for an accelerator. Without one to give,
// Colab holds the POST about 30 s and answers a generic 503 (observed
// 2026-11-23): such a refusal is asked again after Backoff.Requery with the
// doubling started over; quick refusals back off exponentially; while
// Colab asks for a reCAPTCHA ("p") the lecture waits with remote_captcha
// and the back-off stays at 30 s at most. Every refusal asked again is
// logged without secrets.

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/model"
)

// assignTry is one scripted assign call of the fake (fakeColab.assignScript).
type assignTry struct {
	p      bool          // the GET's "p" (Colab wants a reCAPTCHA)
	took   time.Duration // how long the POST is held, on the fake clock
	status int           // the POST's answer; 0 = a runtime (unless drop)
	drop   bool          // the POST loses its connection without an answer
	// getLost: the GET is held took and gets no usable answer (no POST)
	getLost bool
}

// scriptedAcquire borrows a runtime on the fake whose assign calls follow
// script, with a wait limit of limitMin minutes. It returns the session (or
// the error), the waiting reasons acquire reported and the pauses it took.
type scriptedAcquire struct {
	e      *fakeEnv
	s      *liveSession
	err    error
	waits  []string        // WaitingFor of the waiting events with a reason
	sleeps []time.Duration // the pauses of acquire (from its start)
	posts  int             // POST /tun/m/assign requests
}

func runScripted(t *testing.T, limitMin int, script ...assignTry) scriptedAcquire {
	t.Helper()
	set := t4()
	set.MaxQueueWaitMin = limitMin
	e := newFakeEnv(t, set)
	e.f.mu.Lock()
	e.f.assignScript = slices.Clone(script)
	e.f.mu.Unlock()
	e.clk.mu.Lock()
	before := len(e.clk.sleeps)
	e.clk.mu.Unlock()
	var evs eventLog
	jp := &jobProgress{b: e.b, out: evs.add, est: -1, j: &jobState{started: e.clk.Now()}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r := scriptedAcquire{e: e}
	r.s, r.err = e.b.acquire(ctx, e.b.Settings(), jp)
	for _, ev := range evs.all() {
		if ev.Step == StepWaitAccelerator && ev.WaitingFor != "" {
			r.waits = append(r.waits, ev.WaitingFor)
		}
	}
	e.clk.mu.Lock()
	r.sleeps = slices.Clone(e.clk.sleeps[before:])
	e.clk.mu.Unlock()
	e.f.mu.Lock()
	r.posts = e.f.assignPosts
	e.f.mu.Unlock()
	if r.err == nil {
		t.Cleanup(func() { _ = e.b.release(context.Background(), ReleaseQueueEmpty) })
	}
	return r
}

// refusalLines are the log lines of the refusals asked again.
func (r scriptedAcquire) refusalLines() []string {
	var out []string
	for _, l := range strings.Split(r.e.log.String(), "\n") {
		if strings.Contains(l, "no runtime yet; asking again") {
			out = append(out, l)
		}
	}
	return out
}

func secs(s ...float64) []time.Duration {
	out := make([]time.Duration, len(s))
	for i, v := range s {
		out[i] = time.Duration(v * float64(time.Second))
	}
	return out
}

func repeatWait(w string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = w
	}
	return out
}

// A refusal Colab held for 20 s or more (a 503, or no answer at all) is
// asked again after 3 s and the doubling starts over from 5 s; quick ones
// in between back off as before. Every refusal is logged with its status
// (or the kind of transport failure), duration, reCAPTCHA flag and next
// pause, and nothing secret.
func TestAcquireRequeryAfterLongPoll(t *testing.T) {
	r := runScripted(t, 30,
		assignTry{status: 412},                                 // quick: 5 s
		assignTry{status: 412},                                 // quick: 10 s
		assignTry{status: 503, took: 30500 * time.Millisecond}, // held: 3 s, doubling from 5 s again
		assignTry{status: 412},                                 // quick: 5 s
		assignTry{status: 503, took: time.Second},              // quick 503: 10 s
		assignTry{drop: true, took: 25 * time.Second},          // held, no answer: 3 s
		assignTry{}, // assigned
	)
	if r.err != nil {
		t.Fatalf("acquire: %v", r.err)
	}
	if r.s.rec.State != StateRunning || r.posts != 7 {
		t.Errorf("state %s after %d POSTs", r.s.rec.State, r.posts)
	}
	if want := secs(5, 10, 3, 5, 10, 3); !slices.Equal(r.sleeps, want) {
		t.Errorf("pauses %v, want %v", r.sleeps, want)
	}
	if want := repeatWait(model.WaitRemoteQueue, 6); !slices.Equal(r.waits, want) {
		t.Errorf("waiting %v, want %v", r.waits, want)
	}
	lines := r.refusalLines()
	if len(lines) != 6 {
		t.Fatalf("%d refusal lines:\n%s", len(lines), r.e.log.String())
	}
	for i, want := range []string{
		"try=1 status=412 ms=0 captcha=false long_poll=false next_ms=5000",
		"try=2 status=412 ms=0 captcha=false long_poll=false next_ms=10000",
		"try=3 status=503 ms=30500 captcha=false long_poll=true next_ms=3000",
		"try=4 status=412 ms=0 captcha=false long_poll=false next_ms=5000",
		"try=5 status=503 ms=1000 captcha=false long_poll=false next_ms=10000",
	} {
		if !strings.Contains(lines[i], "level=INFO") || !strings.Contains(lines[i], "accelerator=T4 "+want) {
			t.Errorf("refusal %d: %s, want %q", i+1, lines[i], want)
		}
	}
	// No HTTP answer: status 0 and the kind of the failure, a word, not the
	// error's text.
	if !regexp.MustCompile(`accelerator=T4 try=6 status=0 net=(timeout|dns|eof|dial|read|write|network) ms=25000 captcha=false long_poll=true next_ms=3000$`).
		MatchString(lines[5]) {
		t.Errorf("refusal 6: %s", lines[5])
	}
	host := strings.TrimPrefix(r.e.f.srv.URL, "http://")
	for _, l := range lines {
		for _, secret := range []string{"ya29.fake", "xsrf-fake", "fake-proxy-token", "gpu-fake-1", r.s.rec.NotebookHash,
			host, "127.0.0.1", "Bearer", "tun/m/assign"} {
			if strings.Contains(l, secret) {
				t.Errorf("refusal line names %q: %s", secret, l)
			}
		}
	}
	assertNoSecrets(t, "log", r.e.log.String())
}

// Quick refusals back off exponentially as before (5 s doubling to 2 min);
// a 429 or 412 is never a long poll however long it took, and a 5xx
// within 20 s is quick.
func TestAcquireQuickRefusalsBackOff(t *testing.T) {
	r := runScripted(t, 30,
		assignTry{status: 503},
		assignTry{status: 429, took: 30 * time.Second},
		assignTry{status: 500, took: 19 * time.Second},
		assignTry{status: 412, took: 30 * time.Second},
		assignTry{drop: true},
		assignTry{status: 502},
		assignTry{},
	)
	if r.err != nil {
		t.Fatalf("acquire: %v", r.err)
	}
	if want := secs(5, 10, 20, 40, 80, 120); !slices.Equal(r.sleeps, want) {
		t.Errorf("pauses %v, want %v", r.sleeps, want)
	}
	if want := repeatWait(model.WaitRemoteQueue, 6); !slices.Equal(r.waits, want) {
		t.Errorf("waiting %v, want %v", r.waits, want)
	}
	lines := r.refusalLines()
	if len(lines) != 6 {
		t.Fatalf("%d refusal lines:\n%s", len(lines), r.e.log.String())
	}
	for i, l := range lines {
		if !strings.Contains(l, "long_poll=false") {
			t.Errorf("refusal %d taken for a long poll: %s", i+1, l)
		}
	}
	if !strings.Contains(lines[4], "status=0 net=") {
		t.Errorf("a lost connection: %s", lines[4])
	}
}

// A GET without a usable answer is no long poll however long it took (no
// network, a black hole: Colab searched nothing): 5, 10, 20 s, not 3 s.
func TestAcquireGetWithoutAnswerBacksOff(t *testing.T) {
	r := runScripted(t, 30,
		assignTry{getLost: true, took: 30 * time.Second},
		assignTry{getLost: true, took: 25 * time.Second},
		assignTry{getLost: true, took: 21 * time.Second},
		assignTry{},
	)
	if r.err != nil {
		t.Fatalf("acquire: %v", r.err)
	}
	if want := secs(5, 10, 20); !slices.Equal(r.sleeps, want) || r.posts != 1 {
		t.Errorf("pauses %v after %d POSTs, want %v after 1", r.sleeps, r.posts, want)
	}
	if want := repeatWait(model.WaitRemoteQueue, 3); !slices.Equal(r.waits, want) {
		t.Errorf("waiting %v, want %v", r.waits, want)
	}
	lines := r.refusalLines()
	if len(lines) != 3 {
		t.Fatalf("%d refusal lines:\n%s", len(lines), r.e.log.String())
	}
	re := regexp.MustCompile(`accelerator=T4 try=\d status=0 net=(timeout|dns|eof|dial|read|write|network) ms=(\d+) captcha=false long_poll=false next_ms=(\d+)$`)
	for i, want := range [][2]string{{"30000", "5000"}, {"25000", "10000"}, {"21000", "20000"}} {
		m := re.FindStringSubmatch(lines[i])
		if m == nil || m[2] != want[0] || m[3] != want[1] {
			t.Errorf("refusal %d: %s, want ms=%s next_ms=%s", i+1, lines[i], want[0], want[1])
		}
	}
}

// A GET without a usable answer while Colab asks for a reCAPTCHA keeps the
// last answered "p": the lecture still waits with remote_captcha and the
// back-off stays at 30 s at most, also after a GET held 30 s.
func TestAcquireRecaptchaKeptWhenGetFails(t *testing.T) {
	r := runScripted(t, 30,
		assignTry{p: true, status: 503},
		assignTry{getLost: true},
		assignTry{p: true, status: 503},
		assignTry{p: true, status: 503},
		assignTry{getLost: true, took: 30 * time.Second},
		assignTry{}, // "p" false again: assigned
	)
	if r.err != nil {
		t.Fatalf("acquire: %v", r.err)
	}
	if want := secs(5, 10, 20, 30, 30); !slices.Equal(r.sleeps, want) || r.posts != 4 {
		t.Errorf("pauses %v after %d POSTs, want %v after 4", r.sleeps, r.posts, want)
	}
	if want := repeatWait(model.WaitRemoteCaptcha, 5); !slices.Equal(r.waits, want) {
		t.Errorf("waiting %v, want %v", r.waits, want)
	}
	logs := r.e.log.String()
	if n := strings.Count(logs, "level=WARN msg=\"colab: Colab asks for a reCAPTCHA"); n != 1 {
		t.Errorf("reCAPTCHA warning logged %d times:\n%s", n, logs)
	}
	if n := strings.Count(logs, "no longer asks for a reCAPTCHA"); n != 1 {
		t.Errorf("end of the reCAPTCHA logged %d times:\n%s", n, logs)
	}
	lines := r.refusalLines()
	if len(lines) != 5 {
		t.Fatalf("%d refusal lines:\n%s", len(lines), logs)
	}
	for i, l := range lines {
		if !strings.Contains(l, "captcha=true long_poll=false") {
			t.Errorf("refusal %d: %s", i+1, l)
		}
	}
	for _, i := range []int{1, 4} {
		if !strings.Contains(lines[i], "status=0 net=") {
			t.Errorf("refusal %d (GET without an answer): %s", i+1, lines[i])
		}
	}
}

// While the GET's "p" says Colab wants a reCAPTCHA the lecture waits with
// remote_captcha, the POSTs go on and back off as quick refusals (even a
// held one), at most 30 s apart; the warning is logged once when it turns
// true. When "p" turns false again the lecture waits with remote_queue and
// a long-polled refusal is asked again after 3 s.
func TestAcquireRecaptchaWait(t *testing.T) {
	r := runScripted(t, 30,
		assignTry{p: true, status: 503},
		assignTry{p: true, status: 503},
		assignTry{p: true, status: 503},
		assignTry{p: true, status: 503, took: 30 * time.Second}, // not a long poll while p
		assignTry{p: true, status: 503},
		assignTry{status: 503, took: 30400 * time.Millisecond},
		assignTry{status: 412},
		assignTry{},
	)
	if r.err != nil {
		t.Fatalf("acquire: %v", r.err)
	}
	if want := secs(5, 10, 20, 30, 30, 3, 5); !slices.Equal(r.sleeps, want) {
		t.Errorf("pauses %v, want %v", r.sleeps, want)
	}
	want := append(repeatWait(model.WaitRemoteCaptcha, 5), model.WaitRemoteQueue, model.WaitRemoteQueue)
	if !slices.Equal(r.waits, want) {
		t.Errorf("waiting %v, want %v", r.waits, want)
	}
	logs := r.e.log.String()
	if n := strings.Count(logs, "level=WARN msg=\"colab: Colab asks for a reCAPTCHA"); n != 1 {
		t.Errorf("reCAPTCHA warning logged %d times:\n%s", n, logs)
	}
	if n := strings.Count(logs, "no longer asks for a reCAPTCHA"); n != 1 {
		t.Errorf("end of the reCAPTCHA logged %d times:\n%s", n, logs)
	}
	lines := r.refusalLines()
	if len(lines) != 7 {
		t.Fatalf("%d refusal lines:\n%s", len(lines), logs)
	}
	for i, l := range lines {
		if wantC := i < 5; strings.Contains(l, "captcha=true") != wantC {
			t.Errorf("refusal %d: captcha should be %v: %s", i+1, wantC, l)
		}
	}
	if !strings.Contains(lines[5], "long_poll=true next_ms=3000") {
		t.Errorf("held refusal after the reCAPTCHA: %s", lines[5])
	}
	assertNoSecrets(t, "log", logs)
}

// The user's wait limit ends the borrowing with either pace: CodeQueueTimeout,
// back to the local devices, the session forgotten after one GET that
// confirms nothing was assigned.
func TestAcquireWaitLimitBothPaces(t *testing.T) {
	held := make([]assignTry, 10)
	for i := range held {
		held[i] = assignTry{status: 503, took: 30 * time.Second}
	}
	captcha := make([]assignTry, 10)
	for i := range captcha {
		captcha[i] = assignTry{p: true, status: 503}
	}
	for _, tc := range []struct {
		name   string
		script []assignTry
		sleeps []time.Duration
		posts  int
		wait   string
	}{
		// 0–30 s held, 3 s, 33–63 s held: 3 s more would pass the minute
		{"long poll", held, secs(3), 2, model.WaitRemoteQueue},
		// 5, 10, 20 s; then 30 s (the reCAPTCHA cap) would pass the minute
		{"quick refusals with reCAPTCHA", captcha, secs(5, 10, 20), 4, model.WaitRemoteCaptcha},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runScripted(t, 1, tc.script...)
			if Code(r.err) != CodeQueueTimeout || !IsFallback(r.err) {
				t.Fatalf("err %v", r.err)
			}
			if !slices.Equal(r.sleeps, tc.sleeps) || r.posts != tc.posts {
				t.Errorf("pauses %v after %d POSTs, want %v after %d", r.sleeps, r.posts, tc.sleeps, tc.posts)
			}
			if len(r.waits) == 0 || r.waits[0] != tc.wait {
				t.Errorf("waiting %v", r.waits)
			}
			ctx := context.Background()
			if st := r.e.b.Status(ctx); st.State != StateNone {
				t.Errorf("status %+v", st)
			}
			if v, _, _ := r.e.kv.GetKV(ctx, KVSession); v != "" {
				t.Errorf("record left: %s", v)
			}
			logs := r.e.log.String()
			if !strings.Contains(logs, "no accelerator within the wait limit") ||
				!strings.Contains(logs, "try="+strconv.Itoa(tc.posts)+" status=503") {
				t.Errorf("give-up not logged with the last refusal:\n%s", logs)
			}
			assertNoSecrets(t, "error", errTexts(r.err)...)
		})
	}
}

// The replay sample of the observed long poll: two 503s held 30.5 s each,
// asked again after 3 s each time; the queue wait counts for the window.
func TestReplayQueueLongPoll(t *testing.T) {
	e := newEnv(t, "queue_long_poll.json").withCredential(t).startup(t)
	ctx := context.Background()
	var evs eventLog
	jp := &jobProgress{b: e.b, out: evs.add, est: -1, j: &jobState{started: e.clk.Now()}}
	s, err := e.b.acquire(ctx, e.b.Settings(), jp)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if s.rec.State != StateRunning || s.rec.Endpoint != "gpu-t4-s-replay1" {
		t.Errorf("session %+v", s.rec)
	}
	if want := secs(3, 3); !slices.Equal(e.clk.sleeps, want) {
		t.Errorf("pauses %v, want %v", e.clk.sleeps, want)
	}
	waits := 0
	for _, ev := range evs.all() {
		if ev.WaitingFor == model.WaitRemoteQueue {
			waits++
		}
	}
	if waits != 2 {
		t.Errorf("%d waiting events", waits)
	}
	if st := e.b.Status(ctx); st.WindowUsedSec != 67 || st.State != StateRunning {
		t.Errorf("status %+v", st)
	}
	if n := strings.Count(e.log.String(), "status=503 ms=30500 captcha=false long_poll=true next_ms=3000"); n != 2 {
		t.Errorf("%d long-poll refusals logged:\n%s", n, e.log.String())
	}
	if err := e.b.release(ctx, ReleaseQueueEmpty); err != nil {
		t.Fatal(err)
	}
	e.rs.finish()
	e.checkClean(t)
}
