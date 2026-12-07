// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

// Review evidence for task p4-oai, before and after: this file uses only
// what the baseline (33787eae) already has, so the same scenarios with a
// DECLARED text/event-stream run on the baseline and on the change; the
// logged lines (no timings) are compared. Loopback / in-process only.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

func p4bDesc(out responsesOutcome, err error) string {
	switch {
	case err != nil:
		if errors.Is(err, errIdle) {
			return "error: idle"
		}
		return "error: " + err.Error()
	case out.aerr == nil:
		return "ok: " + out.res.Text
	}
	return out.fail.class.String() + ": " + out.aerr.err.Error()
}

func p4bErr(err error) string {
	if err == nil {
		return "ok"
	}
	return fmt.Sprintf("%s permanent=%v", infoOf(err).Code, sched.IsPermanent(err))
}

func p4bDialect(codex bool) (*responsesDialect, []byte) {
	d, m := respDialect(responsesFields{}), "gpt-test-list"
	if codex {
		d, m = codexTestDialect(responsesFields{}), "gpt-test-codex"
	}
	body, _, err := d.buildBody(responsesRequest{model: m, input: respUser})
	if err != nil {
		panic(err)
	}
	return d, body
}

func p4bEnv(t *testing.T, codex bool) *subEnv {
	if codex {
		return newCodexEnv(t).subEnv
	}
	return newSubEnv(t)
}

type p4bRT struct {
	u  *url.URL
	tr *http.Transport
}

func (l p4bRT) RoundTrip(req *http.Request) (*http.Response, error) {
	r2 := req.Clone(req.Context())
	r2.URL.Scheme, r2.URL.Host, r2.Host = l.u.Scheme, l.u.Host, l.u.Host
	return l.tr.RoundTrip(r2)
}

// p4bHang: a loopback server sending 200 text/event-stream headers, then
// nothing until the client hangs up.
func p4bHang(t *testing.T) (p4bRT, *atomic.Int64) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Request-Id", "req_p4b")
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
		}
	}))
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	u, _ := url.Parse(srv.URL)
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	return p4bRT{u: u, tr: tr}, &hits
}

type p4bCut struct {
	data string
	err  error
	pos  int
}

func (b *p4bCut) Read(p []byte) (int, error) {
	if b.pos < len(b.data) {
		n := copy(p, b.data[b.pos:])
		b.pos += n
		return n, nil
	}
	return 0, b.err
}
func (b *p4bCut) Close() error { return nil }

func p4bFixed(status int, h http.Header, body func() io.ReadCloser, posts *int) roundTripFunc {
	return func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			req.Body.Close()
		}
		if posts != nil {
			*posts++
		}
		hh := http.Header{"X-Request-Id": {"req_p4b"}}
		for k, v := range h {
			hh[k] = v
		}
		return &http.Response{StatusCode: status, Header: hh, Body: body(), Request: req}, nil
	}
}

func p4bEnd(e *subEnv) string {
	var b strings.Builder
	for _, r := range e.ends() {
		fmt.Fprintf(&b, "[result=%s status=%d request_id=%s bytes=%d usage_missing=%v]", r.Result, r.Status, r.RequestID, r.ResponseBytes, r.UsageMissing)
	}
	return b.String()
}

func TestReviewP4BeforeAfterDeclared(t *testing.T) {
	defer func(d time.Duration) { MaxAttemptTimeout = d }(MaxAttemptTimeout)
	sse := llmtest.ResponsesSSE("review answer", nil)
	created := strings.SplitAfter(sse, "\n\n")[0]
	declared := http.Header{"Content-Type": {"text/event-stream"}}
	str := func(s string) func() io.ReadCloser {
		return func() io.ReadCloser { return io.NopCloser(strings.NewReader(s)) }
	}
	for _, codex := range []bool{false, true} {
		log := func(what, got string) { t.Logf("P4B codex=%v %s => %s", codex, what, got) }
		// send: hang after the headers
		{
			rt, _ := p4bHang(t)
			d, body := p4bDialect(codex)
			hc := &http.Client{Transport: rt}
			_, err := d.send(context.Background(), hc, body, responsesSendOptions{idle: 200 * time.Millisecond})
			log("send hang idle", p4bDesc(responsesOutcome{}, err))
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(150*time.Millisecond, cancel)
			_, err = d.send(ctx, hc, body, responsesSendOptions{idle: time.Minute})
			cancel()
			log("send hang cancel", fmt.Sprint(errors.Is(err, context.Canceled)))
			ctx, cancel = context.WithTimeout(context.Background(), 300*time.Millisecond)
			_, err = d.send(ctx, hc, body, responsesSendOptions{})
			cancel()
			log("send hang deadline", fmt.Sprint(errors.Is(err, context.DeadlineExceeded)))
		}
		// attempt: hang after the headers (idle, cancel, attempt timeout)
		{
			e := p4bEnv(t, codex)
			rt, hits := p4bHang(t)
			vt := &virtualIdle{}
			e.c.newIdleTimer = vt.new
			e.c.Backoff = nil
			e.c.http.Transport = rt
			done := make(chan struct{})
			go func() {
				defer close(done)
				waitUntil(t, "headers", func() bool { return hits.Load() >= 1 && vt.resetsOfLatest() >= 1 })
				time.Sleep(50 * time.Millisecond)
				vt.advance(time.Duration(model.DefaultLLMIdleTimeoutS) * time.Second)
			}()
			_, err := e.complete(context.Background(), false)
			<-done
			log("attempt hang idle", p4bErr(err)+" "+p4bEnd(e))
		}
		{
			e := p4bEnv(t, codex)
			rt, hits := p4bHang(t)
			vt := &virtualIdle{}
			e.c.newIdleTimer = vt.new
			e.c.Backoff = nil
			e.c.http.Transport = rt
			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				waitUntil(t, "headers", func() bool { return hits.Load() >= 1 && vt.resetsOfLatest() >= 1 })
				time.Sleep(50 * time.Millisecond)
				cancel()
			}()
			_, err := e.complete(ctx, false)
			cancel()
			log("attempt hang cancel", fmt.Sprintf("canceled=%v usage=%d %s", errors.Is(err, context.Canceled), len(e.usage.all()), p4bEnd(e)))
		}
		{
			MaxAttemptTimeout = 800 * time.Millisecond
			e := p4bEnv(t, codex)
			rt, _ := p4bHang(t)
			e.c.newIdleTimer = (&virtualIdle{}).new
			e.c.Backoff = nil
			e.c.http.Transport = rt
			_, err := e.complete(context.Background(), false)
			MaxAttemptTimeout = 30 * time.Minute
			log("attempt hang attempt-timeout", p4bErr(err)+" "+p4bEnd(e))
		}
		// connection cut
		for _, c := range []struct {
			name, data string
			err        error
		}{
			{"cut ev+unexpectedEOF", "ev", io.ErrUnexpectedEOF},
			{"cut reset before any byte", "", errors.New("wsarecv: reset")},
			{"cut after created", created + `data: {"type":"response.output_text.delta","delta":"pa`, io.ErrUnexpectedEOF},
			{"cut ev+clean EOF", "ev", io.EOF},
		} {
			body := func() io.ReadCloser { return &p4bCut{data: c.data, err: c.err} }
			d, rb := p4bDialect(codex)
			out, err := d.send(context.Background(), &http.Client{Transport: p4bFixed(200, declared, body, nil)}, rb, responsesSendOptions{idle: 10 * time.Second})
			log("send "+c.name, p4bDesc(out, err))
			e := p4bEnv(t, codex)
			posts := 0
			e.c.http.Transport = p4bFixed(200, declared, body, &posts)
			_, err = e.complete(context.Background(), false)
			log("attempt "+c.name, fmt.Sprintf("%s posts=%d waits=%v %s", p4bErr(err), posts, e.rec.waits, p4bEnd(e)))
		}
		// limits
		{
			d, rb := p4bDialect(codex)
			pad := func() io.ReadCloser {
				return io.NopCloser(&padReader{head: []byte(created), line: []byte(": " + strings.Repeat("p", 1000) + "\n")})
			}
			out, err := d.send(context.Background(), &http.Client{Transport: p4bFixed(200, declared, pad, nil)}, rb, responsesSendOptions{idle: 10 * time.Second})
			log("send total cap", fmt.Sprintf("%s permanent=%v bytes=%d", p4bDesc(out, err), out.aerr != nil && out.aerr.permanent, out.bytes))
			e := p4bEnv(t, codex)
			posts := 0
			e.c.http.Transport = p4bFixed(200, declared, str(created+"data: "+strings.Repeat("L", maxStreamLine+10)+"\n\n"), &posts)
			_, err = e.complete(context.Background(), false)
			log("attempt long line", fmt.Sprintf("%s posts=%d", p4bErr(err), posts))
		}
		// a 200 page, retries and backoff
		{
			e := p4bEnv(t, codex)
			posts := 0
			e.c.http.Transport = p4bFixed(200, http.Header{"Content-Type": {"text/html"}}, str("data: {}\n\n"), &posts)
			_, err := e.complete(context.Background(), false)
			log("attempt 200 text/html", fmt.Sprintf("%s posts=%d waits=%v %s", p4bErr(err), posts, e.rec.waits, p4bEnd(e)))
		}
		// a normal answer
		{
			e := p4bEnv(t, codex)
			posts := 0
			e.c.http.Transport = p4bFixed(200, declared, str(sse), &posts)
			res, err := e.complete(context.Background(), false)
			log("attempt normal", fmt.Sprintf("%s text=%q posts=%d %s", p4bErr(err), res.Text, posts, p4bEnd(e)))
		}
		if !codex {
			continue
		}
		// Codex protection: the challenge header on each status, and on a
		// declared 200 stream (review R111), with the passive observer.
		for _, c := range []struct {
			name   string
			status int
			h      http.Header
			body   string
		}{
			{"challenge 403 html", 403, http.Header{"Cf-Mitigated": {"challenge"}, "Content-Type": {"text/html"}}, "<html></html>"},
			{"challenge 429 json", 429, http.Header{"Cf-Mitigated": {"challenge"}, "Content-Type": {"application/json"}}, `{}`},
			{"challenge 503 json", 503, http.Header{"Cf-Mitigated": {"challenge"}, "Content-Type": {"application/json"}}, `{}`},
			{"challenge 200 text/html", 200, http.Header{"Cf-Mitigated": {"challenge"}, "Content-Type": {"text/html"}}, "<html>Just a moment...</html>"},
			{"challenge 200 text/event-stream", 200, http.Header{"Cf-Mitigated": {"challenge"}, "Content-Type": {"text/event-stream"}, "X-Codex-Primary-Used-Percent": {"73"}}, sse},
			{"no challenge 200 text/event-stream", 200, http.Header{"Content-Type": {"text/event-stream"}, "X-Codex-Primary-Used-Percent": {"73"}}, sse},
		} {
			e := p4bEnv(t, codex)
			deliveries := 0
			e.c.SetPlanUsageSink(func(string, model.PlanUsage) { deliveries++ })
			posts := 0
			e.c.http.Transport = p4bFixed(c.status, c.h, str(c.body), &posts)
			_, err := e.complete(context.Background(), false)
			log("attempt "+c.name, fmt.Sprintf("%s posts=%d usage_records=%d observer=%d", p4bErr(err), posts, len(e.usage.all()), deliveries))
			d, rb := p4bDialect(codex)
			out, err := d.send(context.Background(), &http.Client{Transport: p4bFixed(c.status, c.h, str(c.body), nil)}, rb, responsesSendOptions{idle: 10 * time.Second})
			log("send "+c.name, p4bDesc(out, err))
		}
	}
}
