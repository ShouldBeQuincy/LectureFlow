// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

// Independent review evidence for task p4-oai: a 200 Responses answer
// without Content-Type whose body is SSE. Nothing here leaves this computer:
// every answer comes from an in-process RoundTripper or a loopback httptest
// server (127.0.0.1); the dialects' real host names are never dialled.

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
	"testing/iotest"
	"time"

	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

const p4Text = "review answer"

var p4Usage = llmtest.ResponsesUsage{Input: 1200, Cached: 400, Output: 300, Reasoning: 100}

func p4SSE() string { return llmtest.ResponsesSSE(p4Text, &p4Usage) }

func p4DataFirst() string { return strings.Replace(p4SSE(), "event: response.created\n", "", 1) }

// p4DataOnly is the stream without any event: line (a proxy that keeps only
// data lines).
func p4DataOnly() string {
	var b strings.Builder
	for _, line := range strings.SplitAfter(p4SSE(), "\n") {
		if !strings.HasPrefix(line, "event:") {
			b.WriteString(line)
		}
	}
	return b.String()
}

// p4Body is a canned answer's body; its reads are counted.
type p4Body struct {
	r io.Reader
	n *atomic.Int64
}

func (b *p4Body) Read(p []byte) (int, error) { b.n.Add(1); return b.r.Read(p) }
func (b *p4Body) Close() error               { return nil }

// p4Case is one canned answer.
type p4Case struct {
	name    string
	status  int
	header  http.Header
	body    string
	oneByte bool
}

// p4Transport answers every request with c, a fresh body each time.
type p4Transport struct {
	c     p4Case
	reads atomic.Int64
	posts atomic.Int64
}

func (t *p4Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		req.Body.Close()
	}
	t.posts.Add(1)
	var r io.Reader = strings.NewReader(t.c.body)
	if t.c.oneByte {
		r = iotest.OneByteReader(r)
	}
	h := http.Header{"X-Request-Id": {"req_review_p4"}}
	for k, v := range t.c.header {
		h[k] = append([]string(nil), v...)
	}
	return &http.Response{StatusCode: t.c.status, Header: h, Body: &p4Body{r: r, n: &t.reads}, ContentLength: -1, Request: req}, nil
}

func p4Dialect(codex bool) (*responsesDialect, []byte) {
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

func p4Describe(out responsesOutcome, err error) string {
	switch {
	case err != nil:
		return "error: " + err.Error()
	case out.aerr == nil:
		return "ok: " + out.res.Text
	}
	return out.fail.class.String() + ": " + out.aerr.err.Error()
}

// p4Send is the stand-alone path (responses_stream.go send).
func p4Send(codex bool, rt http.RoundTripper) (responsesOutcome, error) {
	d, body := p4Dialect(codex)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return d.send(ctx, &http.Client{Transport: rt}, body, responsesSendOptions{idle: 10 * time.Second})
}

func p4Env(t *testing.T, codex bool) *subEnv {
	t.Helper()
	if codex {
		return newCodexEnv(t).subEnv
	}
	return newSubEnv(t)
}

func p4ErrDescribe(err error) string {
	if err == nil {
		return "ok"
	}
	return fmt.Sprintf("%s permanent=%v", infoOf(err).Code, sched.IsPermanent(err))
}

// p4Attempt is the production path (HTTPClient: wire_responses.go,
// responses_attempt.go) with its retries.
func p4Attempt(t *testing.T, codex bool, rt *p4Transport) string {
	t.Helper()
	e := p4Env(t, codex)
	e.c.http.Transport = rt
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := e.complete(ctx, false)
	e.check()
	if err == nil {
		return fmt.Sprintf("ok: %s (posts %d)", res.Text, rt.posts.Load())
	}
	return fmt.Sprintf("%s (posts %d)", p4ErrDescribe(err), rt.posts.Load())
}

// Q1: the protection first, then the bounded peek; every row on both paths
// and both dialects.
func TestReviewP4BoundaryTable(t *testing.T) {
	sse, dataFirst := p4SSE(), p4DataFirst()
	ch := func(ct ...string) http.Header {
		h := http.Header{"Cf-Mitigated": {"challenge"}}
		if len(ct) == 1 {
			h["Content-Type"] = []string{ct[0]}
		}
		return h
	}
	ct := func(v string) http.Header { return http.Header{"Content-Type": {v}} }
	none := http.Header{}
	sp := func(n int) string { return strings.Repeat(" ", n) }
	const (
		ok      = "ok"
		bad     = "bad_response"
		blocked = "blocked"
		rec     = "" // recorded only
	)
	rows := []struct {
		p4Case
		codex, official string
	}{
		{p4Case{"challenge 200 noCT data:", 200, ch(), dataFirst, false}, blocked, ok},
		{p4Case{"challenge 200 noCT event:", 200, ch(), sse, false}, blocked, ok},
		{p4Case{"challenge 200 noCT event: 1-byte reads", 200, ch(), sse, true}, blocked, ok},
		{p4Case{"challenge 200 text/event-stream", 200, ch("text/event-stream"), sse, false}, ok, ok}, // R111: declared streams are answers even with a challenge header.
		{p4Case{"challenge 200 text/html data:", 200, ch("text/html"), dataFirst, false}, blocked, bad},
		{p4Case{"challenge 403 noCT data:", 403, ch(), dataFirst, false}, blocked, rec},
		{p4Case{"challenge 401 noCT event:", 401, ch(), sse, false}, blocked, rec},
		{p4Case{"challenge 429 noCT data:", 429, ch(), dataFirst, false}, blocked, rec},
		{p4Case{"challenge 503 noCT event:", 503, ch(), sse, false}, blocked, rec},
		{p4Case{"challenge 302 noCT data:", 302, ch(), dataFirst, false}, blocked, rec},
		{p4Case{"200 text/html data:", 200, ct("text/html"), dataFirst, false}, bad, bad},
		{p4Case{"200 application/json data:", 200, ct("application/json"), dataFirst, false}, bad, bad},
		{p4Case{"200 text/plain data:", 200, ct("text/plain"), dataFirst, false}, bad, bad},
		{p4Case{"200 text/plain; charset=utf-8 event:", 200, ct("text/plain; charset=utf-8"), sse, false}, bad, bad},
		{p4Case{"200 application/octet-stream event:", 200, ct("application/octet-stream"), sse, false}, bad, bad},
		{p4Case{"200 ' TEXT/EVENT-STREAM; charset=utf-8'", 200, ct(" TEXT/EVENT-STREAM; charset=utf-8"), sse, false}, ok, ok},
		{p4Case{"200 Content-Type key with empty value", 200, ct(""), sse, false}, ok, ok},
		{p4Case{"noCT html after whitespace", 200, none, " \r\n\t<html><body>blocked</body></html>", false}, bad, bad},
		{p4Case{"noCT BOM <!doctype", 200, none, "\xef\xbb\xbf<!doctype html><html></html>", false}, bad, bad},
		{p4Case{"noCT <!DOCTYPE", 200, none, "<!DOCTYPE html><title>Just a moment...</title>", false}, bad, bad},
		{p4Case{"noCT JSON error object", 200, none, `{"error":{"code":"usage_limit_reached","resets_at":1764000000}}`, false}, bad, bad},
		{p4Case{"noCT empty", 200, none, "", false}, bad, bad},
		{p4Case{"noCT whitespace only", 200, none, " \r\n\t\n\n", false}, bad, bad},
		{p4Case{"noCT one byte 'd'", 200, none, "d", false}, bad, bad},
		{p4Case{"noCT one byte ':'", 200, none, ":", false}, bad, bad},
		{p4Case{"noCT 'Event:' (capital E)", 200, none, strings.Replace(sse, "event:", "Event:", 1), false}, bad, bad},
		{p4Case{"noCT 'data' without colon first", 200, none, "data\n\n" + sse, false}, bad, bad},
		{p4Case{"noCT 'id:' first", 200, none, "id: 1\n" + sse, false}, ok, ok},
		{p4Case{"noCT 'retry:' first", 200, none, "retry: 1000\n" + sse, false}, ok, ok},
		{p4Case{"noCT whitespace then BOM", 200, none, " \xef\xbb\xbf" + sse, false}, bad, bad},
		{p4Case{"noCT 251 spaces + event: (crosses 256)", 200, none, sp(251) + sse, false}, bad, bad},
		{p4Case{"noCT 256 spaces + ':'", 200, none, sp(256) + ": x\n" + sse, false}, bad, bad},
		{p4Case{"noCT event:", 200, none, sse, false}, ok, ok},
		{p4Case{"noCT event: 1-byte reads", 200, none, sse, true}, ok, ok},
		{p4Case{"noCT data:", 200, none, dataFirst, false}, ok, ok},
		{p4Case{"noCT data: 1-byte reads", 200, none, dataFirst, true}, ok, ok},
		{p4Case{"noCT ': comment' first", 200, none, ": keep-alive\n\n" + sse, false}, ok, ok},
		{p4Case{"noCT BOM event: 1-byte reads", 200, none, "\xef\xbb\xbf" + sse, true}, ok, ok},
		{p4Case{"noCT BOM + CRLF/space/tab + data:", 200, none, "\xef\xbb\xbf\r\n \t" + dataFirst, false}, bad, bad}, // A leading space or tab makes this an unknown SSE field.
		{p4Case{"noCT CRLF line ends", 200, none, strings.ReplaceAll(sse, "\n", "\r\n"), false}, ok, ok},
		{p4Case{"noCT 250 spaces + event: (ends at 256)", 200, none, sp(250) + sse, false}, bad, bad},        // Whitespace is a field name prefix, not preamble.
		{p4Case{"noCT 255 spaces + ':' (ends at 256)", 200, none, sp(255) + ": x\n" + sse, false}, bad, bad}, // Same at the prefix cap.
		{p4Case{"noCT 250 blank lines + event: (ends at 256)", 200, none, strings.Repeat("\n", 250) + sse, false}, ok, ok},
		{p4Case{"noCT 251 blank lines + event: (crosses 256)", 200, none, strings.Repeat("\n", 251) + sse, false}, bad, bad},
		{p4Case{"noCT 255 blank lines + ':' (ends at 256)", 200, none, strings.Repeat("\n", 255) + ": x\n" + sse, false}, ok, ok},
		{p4Case{"noCT 256 blank lines + ':' (crosses 256)", 200, none, strings.Repeat("\n", 256) + ": x\n" + sse, false}, bad, bad},
		{p4Case{"noCT 'data:{' without space", 200, none, strings.Replace(dataFirst, "data: ", "data:", 1), false}, ok, ok},
	}
	want := func(class string, attempt bool, codex bool) func(string) bool {
		switch class {
		case ok:
			if attempt {
				return func(s string) bool { return s == "ok: "+p4Text+" (posts 1)" }
			}
			return func(s string) bool { return s == "ok: "+p4Text }
		case bad:
			if attempt {
				return func(s string) bool {
					return s == fmt.Sprintf("%s permanent=false (posts %d)", CodeBadResponse, len(DefaultBackoff)+1)
				}
			}
			return func(s string) bool { return strings.HasPrefix(s, "bad_response: ") }
		case blocked:
			if attempt {
				return func(s string) bool { return s == CodeCodexBlocked+" permanent=true (posts 1)" }
			}
			return func(s string) bool { return strings.HasPrefix(s, "blocked: ") }
		}
		return func(string) bool { return true }
	}
	t.Logf("%-44s | %-58s | %-48s | %s | %-58s | %s", "case", "codex send", "codex attempt", "reads(blocked)", "official send", "official attempt")
	for _, r := range rows {
		cs, err := p4Send(true, &p4Transport{c: r.p4Case})
		codexSend := p4Describe(cs, err)
		sendRT := &p4Transport{c: r.p4Case}
		_, _ = p4Send(true, sendRT)
		attRT := &p4Transport{c: r.p4Case}
		codexAtt := p4Attempt(t, true, attRT)
		os, err := p4Send(false, &p4Transport{c: r.p4Case})
		offSend := p4Describe(os, err)
		offAtt := p4Attempt(t, false, &p4Transport{c: r.p4Case})
		reads := "-"
		if r.codex == blocked {
			reads = fmt.Sprintf("%d/%d", sendRT.reads.Load(), attRT.reads.Load())
		}
		t.Logf("%-44s | %-58s | %-48s | %-14s | %-58s | %s", r.name, codexSend, codexAtt, reads, offSend, offAtt)
		if !want(r.codex, false, true)(codexSend) || !want(r.codex, true, true)(codexAtt) {
			t.Errorf("%s: codex want %s, got send %q, attempt %q", r.name, r.codex, codexSend, codexAtt)
		}
		if r.codex == blocked && (sendRT.reads.Load() != 0 || attRT.reads.Load() != 0) {
			t.Errorf("%s: the body of a challenged answer was read (%d, %d reads)", r.name, sendRT.reads.Load(), attRT.reads.Load())
		}
		if !want(r.official, false, false)(offSend) || !want(r.official, true, false)(offAtt) {
			t.Errorf("%s: official want %s, got send %q, attempt %q", r.name, r.official, offSend, offAtt)
		}
	}
}

// p4Project is a parse's outcome without its timings.
func p4Project(out responsesOutcome, err error, withBytes bool) string {
	deref := func(p *int64) string {
		if p == nil {
			return "nil"
		}
		return fmt.Sprint(*p)
	}
	aerr := "nil"
	if out.aerr != nil {
		aerr = fmt.Sprintf("kind=%d perm=%v status=%d body=%q err=%q cat=%q res=%+v usage=%v inStream=%v",
			out.aerr.kind, out.aerr.permanent, out.aerr.status, out.aerr.body, out.aerr.err, out.aerr.category, out.aerr.res, out.aerr.usage, out.aerr.inStream)
	}
	bytes := "-"
	if withBytes {
		bytes = fmt.Sprint(out.bytes)
	}
	return fmt.Sprintf("err=%v res=%+v aerr={%s} fail=%+v end=%q bytes=%s started=%v hasUsage=%v usage=%+v errorType=%q "+
		"info={missing=%v reasoning=%s cached=%s total=%s} meta={parsed=%v id=%q stop=%q cat=%q usage=%s reasoning=%s text=%d thinking=%d}",
		err, out.res, aerr, out.fail, out.end, bytes, out.started, out.hasUsage, out.usage, out.errorType,
		out.usageInfo.missing, deref(out.usageInfo.reasoningTokens), deref(out.usageInfo.cachedTokens), deref(out.usageInfo.totalTokens),
		out.meta.parsed, out.meta.id, out.meta.stopReason, out.meta.stopCategory, out.meta.usage, deref(out.meta.reasoningTokens),
		out.meta.textChars, out.meta.thinkingChars)
}

// Q2: what the peek inspected reaches the parser unchanged: the same body
// with and without Content-Type parses to the same outcome, event by event
// (text, usage, response id, ending, failure).
func TestReviewP4LosslessReplay(t *testing.T) {
	created := "event: response.created\n" + `data: {"type":"response.created","response":{"id":"resp_rev","status":"in_progress"}}` + "\n\n"
	delta := func(s string) string {
		return `data: {"type":"response.output_text.delta","delta":"` + s + `"}` + "\n\n"
	}
	completed := `data: {"type":"response.completed","response":{"id":"resp_rev","status":"completed","usage":{"input_tokens":5,"input_tokens_details":{"cached_tokens":2},"output_tokens":3,"output_tokens_details":{"reasoning_tokens":1}}}}` + "\n\n"
	big := strings.Repeat("x", 900<<10)
	type stream struct {
		body      string
		same      bool // without Content-Type: the same outcome
		withBytes bool
	}
	streams := []struct {
		name string
		stream
	}{
		{"normal", stream{p4SSE(), true, true}},
		{"normal, CRLF", stream{strings.ReplaceAll(p4SSE(), "\n", "\r\n"), true, true}},
		{"comment first", stream{": ping\n\n" + p4SSE(), true, true}},
		{"data only (no event: lines)", stream{p4DataOnly(), true, true}},
		{"id/retry inside", stream{created + "id: 7\nretry: 1000\n\n" + delta("ok") + completed, true, true}},
		{"failed with usage", stream{created + `data: {"type":"response.failed","response":{"id":"resp_rev","status":"failed","error":{"code":"server_error","message":"m"},"usage":{"input_tokens":7,"output_tokens":0}}}` + "\n\n", true, true}},
		{"incomplete", stream{created + delta("half") + `data: {"type":"response.incomplete","response":{"id":"resp_rev","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":5,"output_tokens":9}}}` + "\n\n", true, true}},
		{"content filter", stream{created + delta("x") + `data: {"type":"response.incomplete","response":{"id":"resp_rev","status":"incomplete","incomplete_details":{"reason":"content_filter"},"usage":{"input_tokens":5,"output_tokens":1}}}` + "\n\n", true, true}},
		{"error event", stream{created + `data: {"type":"error","code":"rate_limit_exceeded","message":"m"}` + "\n\n", true, true}},
		{"refusal", stream{created + `data: {"type":"response.refusal.delta","delta":"no"}` + "\n\n" + completed, true, true}},
		{"no usage", stream{created + delta("ok") + `data: {"type":"response.completed","response":{"id":"resp_rev","status":"completed"}}` + "\n\n", true, true}},
		{"no ending", stream{created + delta("ok"), true, true}},
		{"900 KiB delta", stream{created + delta(big) + completed, true, true}},
		{"900 KiB first event", stream{"event: response.created\n" + `data: {"type":"response.created","response":{"id":"resp_rev","status":"in_progress","pad":"` + big + `"}}` + "\n\n" + delta("ok") + completed, true, true}},
		{"line longer than 1 MiB", stream{created + "data: " + strings.Repeat("L", maxStreamLine+10) + "\n\n", true, false}},
		{"BOM, then a delta first", stream{"\xef\xbb\xbf" + delta("A") + created + delta("B") + completed, true, true}},
		{"BOM + blank line, then a delta", stream{"\xef\xbb\xbf\n" + delta("A") + created + delta("B") + completed, true, true}},
		{"'id:' first", stream{"id: 1\n" + p4SSE(), true, true}},
		{"'retry:' first", stream{"retry: 1000\n" + p4SSE(), true, true}},
		{"unknown field first", stream{"foo: bar\n" + p4SSE(), false, true}},
	}
	for _, codex := range []bool{false, true} {
		for _, s := range streams {
			declared, err := p4Send(codex, &p4Transport{c: p4Case{status: 200, header: http.Header{"Content-Type": {"text/event-stream"}}, body: s.body}})
			a := p4Project(declared, err, s.withBytes)
			missing, err := p4Send(codex, &p4Transport{c: p4Case{status: 200, header: http.Header{}, body: s.body}})
			b := p4Project(missing, err, s.withBytes)
			missing1, err := p4Send(codex, &p4Transport{c: p4Case{status: 200, header: http.Header{}, body: s.body, oneByte: true}})
			c := p4Project(missing1, err, s.withBytes)
			t.Logf("codex=%v %-32s declared=%q missing=%q missing(1-byte)=%q same=%v", codex, s.name, p4Describe(declared, nil), p4Describe(missing, nil), p4Describe(missing1, nil), a == b && b == c)
			if s.same && (a != b || b != c) {
				t.Errorf("codex=%v %s:\n declared %s\n missing  %s\n 1-byte   %s", codex, s.name, a, b, c)
			}
			if !s.same && a == b {
				t.Errorf("codex=%v %s: expected the documented difference", codex, s.name)
			}
		}
	}
	// No byte of a BOM-led first data line is lost: "A" from before
	// response.created is part of the answer.
	for _, h := range []http.Header{{"Content-Type": {"text/event-stream"}}, {}} {
		out, err := p4Send(false, &p4Transport{c: p4Case{status: 200, header: h, body: "\xef\xbb\xbf" + delta("A") + created + delta("B") + completed}})
		if err != nil || out.aerr != nil || out.res.Text != "AB" {
			t.Errorf("BOM %v: %s", h, p4Describe(out, err))
		}
	}
}

// Q2: responsesEventBody hands back every byte it read, for every reader
// shape, accepted or not.
func TestReviewP4EventBodyReplaysEveryByte(t *testing.T) {
	bodies := []string{"", ":", "d", "e", "ev", "event:", "data:", "\xef", "\xef\xbb", "\xef\xbb\xbf", "\xef\xbb\xbfdata: x\n\n",
		"\xefXY", "\xef\xbbX", " \n\r\t", strings.Repeat(" ", 300) + "event: x", strings.Repeat(" ", 250) + "event: x",
		"<html>", "{}", "events: x", "datax", p4SSE()}
	readers := map[string]func(string) io.Reader{
		"whole":    func(s string) io.Reader { return strings.NewReader(s) },
		"one byte": func(s string) io.Reader { return iotest.OneByteReader(strings.NewReader(s)) },
		"half":     func(s string) io.Reader { return iotest.HalfReader(strings.NewReader(s)) },
		"data+EOF": func(s string) io.Reader { return iotest.DataErrReader(strings.NewReader(s)) },
	}
	touches := 0
	for name, mk := range readers {
		for _, b := range bodies {
			resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(mk(b))}
			r, ok, err := responsesEventBody(resp, func() { touches++ })
			if err != nil {
				t.Errorf("%s %.20q: %v", name, b, err)
				continue
			}
			got, rerr := io.ReadAll(r)
			if rerr != nil || string(got) != b {
				t.Errorf("%s %.20q: replayed %.20q (%v), ok %v", name, b, got, rerr, ok)
			}
		}
	}
	// A read error inside the prefix: what was read is still handed back,
	// then the error.
	resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(io.MultiReader(strings.NewReader("ev"), iotest.ErrReader(io.ErrUnexpectedEOF)))}
	r, ok, err := responsesEventBody(resp, nil)
	got, rerr := io.ReadAll(r)
	if ok || !errors.Is(err, io.ErrUnexpectedEOF) || string(got) != "ev" || !errors.Is(rerr, io.ErrUnexpectedEOF) {
		t.Errorf("cut prefix: ok %v err %v replay %q %v", ok, err, got, rerr)
	}
	if touches == 0 {
		t.Error("the peek never touched the idle timer")
	}
}

// p4Chunk is one write of p4Server after its delay.
type p4Chunk struct {
	delay time.Duration
	data  string
}

// p4Server is a loopback server answering every POST with 200, the
// Content-Type ctype ("" = none: the header is suppressed, not sniffed),
// the chunks, then (hang) nothing until the client hangs up.
func p4Server(t *testing.T, ctype string, chunks []p4Chunk, hang bool) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		if ctype == "" {
			w.Header()["Content-Type"] = nil
		} else {
			w.Header().Set("Content-Type", ctype)
		}
		w.Header().Set("X-Request-Id", "req_review_p4_loop")
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		_ = rc.Flush()
		for _, c := range chunks {
			select {
			case <-time.After(c.delay):
			case <-r.Context().Done():
				return
			}
			if _, err := io.WriteString(w, c.data); err != nil {
				return
			}
			_ = rc.Flush()
		}
		if hang {
			select {
			case <-r.Context().Done():
			case <-time.After(30 * time.Second):
			}
		}
	}))
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	return srv, &hits
}

// p4Loopback sends every request to the loopback server instead of its host.
type p4Loopback struct {
	u  *url.URL
	tr *http.Transport
}

func newP4Loopback(t *testing.T, srv *httptest.Server) p4Loopback {
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	return p4Loopback{u: u, tr: tr}
}

func (l p4Loopback) RoundTrip(req *http.Request) (*http.Response, error) {
	r2 := req.Clone(req.Context())
	r2.URL.Scheme, r2.URL.Host, r2.Host = l.u.Scheme, l.u.Host, l.u.Host
	return l.tr.RoundTrip(r2)
}

// The loopback server really sends no Content-Type.
func TestReviewP4LoopbackHasNoContentType(t *testing.T) {
	srv, _ := p4Server(t, "", []p4Chunk{{0, p4SSE()}}, false)
	resp, err := http.Post(srv.URL+"/v1/responses", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if v, has := resp.Header["Content-Type"]; has {
		t.Fatalf("Content-Type %q on the wire", v)
	}
	// And the in-process fakes the author's tests use.
	for name, s := range map[string]*llmtest.ResponsesServer{"official fake": llmtest.NewResponses(t), "codex fake": llmtest.NewCodex(t).ResponsesServer} {
		if name == "official fake" {
			s.Next(llmtest.ResponsesAnswer{OmitContentType: true})
		}
		resp, err := (&http.Client{Transport: s.Transport()}).Post("https://example.invalid/v1/responses", "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if v, has := resp.Header["Content-Type"]; has {
			t.Errorf("%s: Content-Type %q", name, v)
		}
	}
}

// A prefix split over TCP segments (bytes written apart, flushed).
func TestReviewP4PrefixAcrossSegments(t *testing.T) {
	sse := p4SSE()
	for name, chunks := range map[string][]p4Chunk{
		"ev|ent:":         {{0, "ev"}, {60 * time.Millisecond, sse[2:]}},
		"BOM split|data:": {{0, "\xef"}, {30 * time.Millisecond, "\xbb"}, {30 * time.Millisecond, "\xbf"}, {30 * time.Millisecond, "da"}, {30 * time.Millisecond, p4DataFirst()[2:]}},
		"\\r\\n|:":        {{0, "\r\n"}, {30 * time.Millisecond, ": x\n"}, {30 * time.Millisecond, sse}},
	} {
		for _, codex := range []bool{false, true} {
			srv, _ := p4Server(t, "", chunks, false)
			d, body := p4Dialect(codex)
			d.url = srv.URL + "/v1/responses"
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			out, err := d.send(ctx, &http.Client{Transport: newP4Loopback(t, srv)}, body, responsesSendOptions{idle: 5 * time.Second})
			cancel()
			if err != nil || out.aerr != nil || out.res.Text != p4Text {
				t.Errorf("%s codex=%v: %s", name, codex, p4Describe(out, err))
			}
		}
	}
}

// Q3: the server sends the headers, then nothing. The idle timeout, the
// caller's cancel and the caller's deadline end the stand-alone send at
// once, with or without Content-Type.
func TestReviewP4HangAfterHeadersSend(t *testing.T) {
	for _, ctype := range []string{"", "text/event-stream"} {
		for _, codex := range []bool{false, true} {
			srv, hits := p4Server(t, ctype, nil, true)
			d, body := p4Dialect(codex)
			hc := &http.Client{Transport: newP4Loopback(t, srv)}
			start := time.Now()
			_, err := d.send(context.Background(), hc, body, responsesSendOptions{idle: 200 * time.Millisecond})
			idle := time.Since(start)
			if !errors.Is(err, errIdle) || idle > 5*time.Second {
				t.Errorf("ctype=%q codex=%v idle: %v after %s", ctype, codex, err, idle)
			}
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(150*time.Millisecond, cancel)
			start = time.Now()
			_, err = d.send(ctx, hc, body, responsesSendOptions{idle: time.Minute})
			canc := time.Since(start)
			cancel()
			if !errors.Is(err, context.Canceled) || canc > 5*time.Second {
				t.Errorf("ctype=%q codex=%v cancel: %v after %s", ctype, codex, err, canc)
			}
			ctx, cancel = context.WithTimeout(context.Background(), 300*time.Millisecond)
			start = time.Now()
			_, err = d.send(ctx, hc, body, responsesSendOptions{})
			dl := time.Since(start)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || dl > 5*time.Second {
				t.Errorf("ctype=%q codex=%v deadline: %v after %s", ctype, codex, err, dl)
			}
			t.Logf("ctype=%-17q codex=%-5v idle→%s cancel→%s deadline→%s requests=%d", ctype, codex, idle.Round(time.Millisecond), canc.Round(time.Millisecond), dl.Round(time.Millisecond), hits.Load())
		}
	}
}

// Q3: the same through the production attempt (the idle timer, the
// caller's cancel, the attempt timeout); the result must not depend on
// whether the answer declared its type.
func TestReviewP4HangAfterHeadersAttempt(t *testing.T) {
	defer func(d time.Duration) { MaxAttemptTimeout = d }(MaxAttemptTimeout)
	idle := time.Duration(model.DefaultLLMIdleTimeoutS) * time.Second
	type res struct{ idle, cancel, timeout string }
	got := map[string]res{}
	for _, codex := range []bool{false, true} {
		for _, ctype := range []string{"", "text/event-stream"} {
			var r res
			end := func(e *subEnv) string {
				ends := e.ends()
				if len(ends) != 1 {
					return fmt.Sprintf("%d end records", len(ends))
				}
				return fmt.Sprintf("result=%s status=%d request_id=%s", ends[0].Result, ends[0].Status, ends[0].RequestID)
			}
			{ // idle
				e := p4Env(t, codex)
				srv, hits := p4Server(t, ctype, nil, true)
				vt := &virtualIdle{}
				e.c.newIdleTimer = vt.new
				e.c.Backoff = nil
				e.c.http.Transport = newP4Loopback(t, srv)
				done := make(chan struct{})
				go func() {
					defer close(done)
					waitUntil(t, "the headers", func() bool { return hits.Load() >= 1 && vt.resetsOfLatest() >= 1 })
					time.Sleep(50 * time.Millisecond)
					vt.advance(idle)
				}()
				_, err := e.complete(context.Background(), false)
				<-done
				r.idle = p4ErrDescribe(err) + " " + end(e)
				if sched.IsPermanent(err) || !isCode(err, CodeIdleTimeout) {
					t.Errorf("codex=%v ctype=%q idle: %v", codex, ctype, err)
				}
				e.check()
			}
			{ // cancel
				e := p4Env(t, codex)
				srv, hits := p4Server(t, ctype, nil, true)
				vt := &virtualIdle{}
				e.c.newIdleTimer = vt.new
				e.c.Backoff = nil
				e.c.http.Transport = newP4Loopback(t, srv)
				ctx, cancel := context.WithCancel(context.Background())
				go func() {
					waitUntil(t, "the headers", func() bool { return hits.Load() >= 1 && vt.resetsOfLatest() >= 1 })
					time.Sleep(50 * time.Millisecond)
					cancel()
				}()
				start := time.Now()
				_, err := e.complete(ctx, false)
				cancel()
				r.cancel = fmt.Sprintf("canceled=%v usage=%d %s", errors.Is(err, context.Canceled), len(e.usage.all()), end(e))
				if !errors.Is(err, context.Canceled) || time.Since(start) > 10*time.Second {
					t.Errorf("codex=%v ctype=%q cancel: %v", codex, ctype, err)
				}
				e.check()
			}
			{ // attempt timeout
				MaxAttemptTimeout = 800 * time.Millisecond
				e := p4Env(t, codex)
				srv, _ := p4Server(t, ctype, nil, true)
				e.c.newIdleTimer = (&virtualIdle{}).new // never runs out
				e.c.Backoff = nil
				e.c.http.Transport = newP4Loopback(t, srv)
				start := time.Now()
				_, err := e.complete(context.Background(), false)
				r.timeout = p4ErrDescribe(err) + " " + end(e)
				if sched.IsPermanent(err) || !isCode(err, CodeTimeout) || time.Since(start) > 10*time.Second {
					t.Errorf("codex=%v ctype=%q attempt timeout: %v after %s", codex, ctype, err, time.Since(start))
				}
				MaxAttemptTimeout = 30 * time.Minute
				e.check()
			}
			got[fmt.Sprintf("codex=%v ctype=%q", codex, ctype)] = r
			t.Logf("codex=%-5v ctype=%-19q idle: %s | cancel: %s | timeout: %s", codex, ctype, r.idle, r.cancel, r.timeout)
		}
		a, b := got[fmt.Sprintf("codex=%v ctype=%q", codex, "")], got[fmt.Sprintf("codex=%v ctype=%q", codex, "text/event-stream")]
		if a != b {
			t.Errorf("codex=%v: without type %+v, declared %+v", codex, a, b)
		}
	}
}

// Q3 (cancel / idle while the peek is waiting, clean EOF from the
// transport): the production attempt reports the cancel or the idle
// timeout, not a bad response. The author's tests cover only send.
func TestReviewP4AttemptCancelDuringPeekCleanEOF(t *testing.T) {
	for _, body := range []string{"", "ev"} {
		for _, codex := range []bool{false, true} {
			e := p4Env(t, codex)
			e.c.Backoff = nil
			ctx, cancel := context.WithCancel(context.Background())
			sent := make(chan struct{})
			inner := cleanEOFTransport{200, "", body}
			e.c.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				resp, err := inner.RoundTrip(req)
				close(sent) // the headers are back: the peek is about to wait
				return resp, err
			})
			go func() {
				<-sent
				time.Sleep(50 * time.Millisecond)
				cancel()
			}()
			_, err := e.complete(ctx, false)
			cancel()
			ends := e.ends()
			if !errors.Is(err, context.Canceled) || len(ends) != 1 || ends[0].Result != "canceled" {
				t.Errorf("body %q codex=%v cancel: %v %+v", body, codex, err, ends)
			}
			e2 := p4Env(t, codex)
			e2.c.Backoff = nil
			vt := &virtualIdle{}
			e2.c.newIdleTimer = vt.new
			e2.c.http.Transport = cleanEOFTransport{200, "", body}
			done := make(chan struct{})
			go func() {
				defer close(done)
				waitUntil(t, "the headers", func() bool { return vt.resetsOfLatest() >= 1 })
				time.Sleep(50 * time.Millisecond)
				vt.advance(time.Duration(model.DefaultLLMIdleTimeoutS) * time.Second)
			}()
			_, err = e2.complete(context.Background(), false)
			<-done
			if !isCode(err, CodeIdleTimeout) {
				t.Errorf("body %q codex=%v idle: %v", body, codex, err)
			}
		}
	}
}

// Q3: bytes that trickle in while the peek waits keep the idle timer alive
// (each one touches it), as events do afterwards.
func TestReviewP4PeekTouchesIdleTimer(t *testing.T) {
	// 100 blank lines 15 ms apart (about 1.6 s in all) against an idle
	// timeout of 1 s: each gap far below it, the whole well above it.
	var chunks []p4Chunk
	for range 100 {
		chunks = append(chunks, p4Chunk{15 * time.Millisecond, "\n"})
	}
	chunks = append(chunks, p4Chunk{15 * time.Millisecond, p4SSE()})
	for _, codex := range []bool{false, true} {
		srv, _ := p4Server(t, "", chunks, false)
		d, body := p4Dialect(codex)
		start := time.Now()
		out, err := d.send(context.Background(), &http.Client{Transport: newP4Loopback(t, srv)}, body, responsesSendOptions{idle: time.Second})
		if err != nil || out.aerr != nil || out.res.Text != p4Text {
			t.Errorf("codex=%v after %s: %s", codex, time.Since(start), p4Describe(out, err))
		}
	}
}

// p4CutBody gives data, then err.
type p4CutBody struct {
	data string
	err  error
	pos  int
}

func (b *p4CutBody) Read(p []byte) (int, error) {
	if b.pos < len(b.data) {
		n := copy(p, b.data[b.pos:])
		b.pos += n
		return n, nil
	}
	return 0, b.err
}
func (b *p4CutBody) Close() error { return nil }

// Q3: a connection cut inside the peek or after it is classified as it was
// with a declared type (the call log aside).
func TestReviewP4ConnectionCut(t *testing.T) {
	created := strings.SplitAfter(p4SSE(), "\n\n")[0]
	reset := errors.New("wsarecv: An existing connection was forcibly closed by the remote host.")
	for _, tc := range []struct {
		name string
		data string
		err  error
	}{
		{"inside the prefix, unexpected EOF", "ev", io.ErrUnexpectedEOF},
		{"before any byte, reset", "", reset},
		{"after the prefix, unexpected EOF", created + `data: {"type":"response.output_text.delta","delta":"pa`, io.ErrUnexpectedEOF},
		{"inside the prefix, clean EOF", "ev", io.EOF},
	} {
		for _, codex := range []bool{false, true} {
			var sends, attempts, logs [2]string
			for i, ct := range []string{"text/event-stream", ""} {
				mk := func() roundTripFunc {
					return func(req *http.Request) (*http.Response, error) {
						if req.Body != nil {
							req.Body.Close()
						}
						return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {ct}, "X-Request-Id": {"req_review_p4_cut"}},
							Body: &p4CutBody{data: tc.data, err: tc.err}, Request: req}, nil
					}
				}
				out, err := p4Send(codex, mk())
				sends[i] = p4Describe(out, err)
				e := p4Env(t, codex)
				posts := 0
				rt := mk()
				e.c.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) { posts++; return rt(req) })
				_, err = e.complete(context.Background(), false)
				attempts[i] = fmt.Sprintf("%s posts=%d waits=%v", p4ErrDescribe(err), posts, e.rec.waits)
				ends := e.ends()
				if len(ends) > 0 {
					logs[i] = fmt.Sprintf("result=%s status=%d request_id=%s response_bytes=%d", ends[0].Result, ends[0].Status, ends[0].RequestID, ends[0].ResponseBytes)
				}
				e.check()
			}
			t.Logf("codex=%-5v %-36s\n   send:    declared %q | missing %q\n   attempt: declared %q | missing %q\n   log[0]:  declared %q | missing %q",
				codex, tc.name, sends[0], sends[1], attempts[0], attempts[1], logs[0], logs[1])
			if attempts[0] != attempts[1] {
				t.Errorf("codex=%v %s: attempt classification differs", codex, tc.name)
			}
			if logs[0] != logs[1] {
				t.Errorf("codex=%v %s: call log bytes or classification differ: declared %q, missing %q", codex, tc.name, logs[0], logs[1])
			}
		}
	}
}

// Q3: the parser's limits hold for an answer without Content-Type: a line
// over 1 MiB and a stream over 32 MiB fail for good, as declared ones do.
func TestReviewP4LimitsWithoutType(t *testing.T) {
	created := strings.SplitAfter(p4SSE(), "\n\n")[0]
	for _, codex := range []bool{false, true} {
		var proj [2]string
		for i, ct := range []string{"text/event-stream", ""} {
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {ct}},
					Body: io.NopCloser(&padReader{head: []byte(created), line: []byte(": " + strings.Repeat("p", 1000) + "\n")}), Request: req}, nil
			})
			out, err := p4Send(codex, rt)
			proj[i] = p4Project(out, err, true)
			if err != nil || out.aerr == nil || !out.aerr.permanent || out.bytes != maxResponseBytes+1 || !strings.Contains(out.aerr.err.Error(), "stream is longer") {
				t.Errorf("codex=%v ct=%q total cap: %s", codex, ct, p4Describe(out, err))
			}
		}
		if proj[0] != proj[1] {
			t.Errorf("codex=%v total cap differs:\n%s\n%s", codex, proj[0], proj[1])
		}
		long := created + "data: " + strings.Repeat("L", maxStreamLine+10) + "\n\n"
		for _, ct := range []string{"text/event-stream", ""} {
			att := p4Attempt(t, codex, &p4Transport{c: p4Case{status: 200, header: http.Header{"Content-Type": {ct}}, body: long}})
			if att != CodeBadResponse+" permanent=true (posts 1)" {
				t.Errorf("codex=%v ct=%q long line attempt: %s", codex, ct, att)
			}
			t.Logf("codex=%v ct=%q long line attempt: %s", codex, ct, att)
		}
	}
}

// Q4: retries, backoff and the call log's fields do not depend on whether
// the answer declared its type.
func TestReviewP4RetryAndLogParity(t *testing.T) {
	sse := p4SSE()
	for _, codex := range []bool{false, true} {
		run := func(c p4Case) (string, []time.Duration, []callRecord) {
			e := p4Env(t, codex)
			rt := &p4Transport{c: c}
			e.c.http.Transport = rt
			_, err := e.complete(context.Background(), false)
			e.check()
			return fmt.Sprintf("%s posts=%d", p4ErrDescribe(err), rt.posts.Load()), e.rec.waits, e.ends()
		}
		a, wa, ea := run(p4Case{status: 200, header: http.Header{}, body: "<html>blocked</html>"})
		b, wb, eb := run(p4Case{status: 200, header: http.Header{"Content-Type": {"text/html"}}, body: "data: {}\n\n"})
		t.Logf("codex=%v missing-type page: %s waits %v | text/html: %s waits %v", codex, a, wa, b, wb)
		if a != b || fmt.Sprint(wa) != fmt.Sprint(wb) || len(ea) != len(DefaultBackoff)+1 || len(eb) != len(ea) {
			t.Errorf("codex=%v: %s %v / %s %v", codex, a, wa, b, wb)
		}
		for _, r := range ea {
			if r.Result != "bad_response" || r.Status != 200 || r.RequestID != "req_review_p4" || r.FirstEventMS != nil || r.FirstContentMS != nil {
				t.Errorf("codex=%v end %+v", codex, r)
			}
		}
		end := func(r callRecord) string {
			ri, tc := "nil", "nil"
			if r.ReasoningTokens != nil {
				ri = fmt.Sprint(*r.ReasoningTokens)
			}
			if r.TextChars != nil {
				tc = fmt.Sprint(*r.TextChars)
			}
			return fmt.Sprintf("result=%s status=%d request_id=%s response_id=%s bytes=%d stop=%s usage=%s reasoning=%s text=%s missing=%v stream=%v",
				r.Result, r.Status, r.RequestID, r.ResponseID, r.ResponseBytes, r.StopReason, r.Usage, ri, tc, r.UsageMissing, r.Stream)
		}
		x, _, ex := run(p4Case{status: 200, header: http.Header{}, body: sse})
		y, _, ey := run(p4Case{status: 200, header: http.Header{"Content-Type": {"text/event-stream"}}, body: sse})
		if x != y || len(ex) != 1 || len(ey) != 1 || end(ex[0]) != end(ey[0]) {
			t.Errorf("codex=%v ok:\n%s %v\n%s %v", codex, x, ex, y, ey)
		} else {
			t.Logf("codex=%v ok, both: %s | %s", codex, x, end(ex[0]))
		}
	}
}

// The fakes the author's tests use send no Content-Type over a real loopback
// connection too (Go's server would sniff one from the first write; the
// fakes flush the headers before any byte).
func TestReviewP4FakesOverLoopbackOmitType(t *testing.T) {
	off := llmtest.NewResponses(t)
	off.Next(llmtest.ResponsesAnswer{OmitContentType: true})
	cx := llmtest.NewCodex(t)
	for name, u := range map[string]string{"official fake": off.URL + "/v1/responses", "codex fake": cx.URL + "/backend-api/codex/responses"} {
		resp, err := http.Post(u, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if v, has := resp.Header["Content-Type"]; has || resp.StatusCode != 200 || !strings.HasPrefix(string(b), "event: response.created") {
			t.Errorf("%s: status %d Content-Type %q body %.30q", name, resp.StatusCode, v, b)
		}
	}
}

// Only a BOM at byte zero is stripped. A leading space or tab and a BOM
// after a blank line make an unknown SSE field, so its data is ignored.
func TestReviewP4PreambleLeniency(t *testing.T) {
	created := "event: response.created\n" + `data: {"type":"response.created","response":{"id":"resp_rev","status":"in_progress"}}` + "\n\n"
	delta := func(s string) string {
		return `data: {"type":"response.output_text.delta","delta":"` + s + `"}` + "\n\n"
	}
	completed := `data: {"type":"response.completed","response":{"id":"resp_rev","status":"completed","usage":{"input_tokens":5,"output_tokens":3}}}` + "\n\n"
	for _, tc := range []struct{ name, body, got, spec string }{
		{"space before the first data:", " " + delta("A") + created + delta("B") + completed, "B", "B"},
		{"tab before the first data:", "\t" + delta("A") + created + delta("B") + completed, "B", "B"},
		{"BOM after a blank first line", "\n\xef\xbb\xbf" + delta("A") + created + delta("B") + completed, "B", "B"},
		{"BOM first (stripped by the spec too)", "\xef\xbb\xbf" + delta("A") + created + delta("B") + completed, "AB", "AB"},
	} {
		out := respRead(t, tc.body)
		t.Logf("%-38s parser %q, SSE specification %q", tc.name, out.res.Text, tc.spec)
		if out.aerr != nil || out.res.Text != tc.got {
			t.Errorf("%s: %+v %q", tc.name, out.aerr, out.res.Text)
		}
	}
}

// A non-200 answer without Content-Type is never peeked: its whole body
// reaches the error classification on the production path (a plan limit
// stays a plan limit). The helper's status gate is what keeps it so.
func TestReviewP4ErrorBodyWithoutType(t *testing.T) {
	for _, tc := range []struct {
		name   string
		codex  bool
		status int
		body   string
		code   string
	}{
		{"codex 429 usage_limit_reached", true, 429, `{"error":{"code":"usage_limit_reached","resets_at":1764000000}}`, CodeCodexUsageLimit},
		{"codex 403 workspace denied", true, 403, `{"error":{"code":"codex_workspace_access_denied"}}`, CodeCodexWorkspaceDenied},
		{"official 429 plan limit", false, 429, `{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}`, CodeSubPlanLimit},
	} {
		var got [2]string
		for i, ct := range []string{"application/json", ""} {
			h := http.Header{}
			if ct != "" {
				h.Set("Content-Type", ct)
			}
			got[i] = p4Attempt(t, tc.codex, &p4Transport{c: p4Case{status: tc.status, header: h, body: tc.body}})
		}
		t.Logf("%-32s json: %s | no type: %s", tc.name, got[0], got[1])
		if got[0] != got[1] || !strings.HasPrefix(got[1], tc.code+" ") {
			t.Errorf("%s: with type %q, without %q, want %s", tc.name, got[0], got[1], tc.code)
		}
		// The production attempt must never enter prefix inspection for an
		// error status. Its stream-byte count stays zero while the full JSON
		// body still reaches the endpoint error classifier.
		e := p4Env(t, tc.codex)
		e.c.Backoff = nil
		e.c.http.Transport = &p4Transport{c: p4Case{status: tc.status, header: http.Header{}, body: tc.body}}
		_, err := e.complete(context.Background(), false)
		ends := e.ends()
		if !isCode(err, tc.code) || len(ends) != 1 || ends[0].ResponseBytes != 0 {
			t.Errorf("%s: error %v, end records %+v", tc.name, err, ends)
		}
		e.check()
	}
}
