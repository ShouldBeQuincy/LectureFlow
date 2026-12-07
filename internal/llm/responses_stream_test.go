// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
)

// The stream parser of the Responses adapter (responses_stream.go) and its
// send path, against the fake endpoint (llmtest.ResponsesServer) in process
// with the real host name — no network — and over a loopback connection.

// respSend sends one request to srv in process and returns what came back.
func respSend(t *testing.T, srv *llmtest.ResponsesServer, opt responsesSendOptions) (responsesOutcome, error) {
	t.Helper()
	d := respDialect(responsesFields{})
	body, _, err := d.buildBody(responsesRequest{model: "gpt-test-list", instructions: respSystem, input: respUser})
	if err != nil {
		t.Fatal(err)
	}
	return d.send(context.Background(), &http.Client{Transport: srv.Transport()}, body, opt)
}

// respRead parses a stream given as text.
func respRead(t *testing.T, sse string) responsesOutcome {
	t.Helper()
	out, err := readResponsesStream(strings.NewReader(sse), respDialect(responsesFields{}), streamHooks{})
	if err != nil {
		t.Fatalf("read error %v", err)
	}
	return out
}

var respUsage = llmtest.ResponsesUsage{Input: 1200, Cached: 400, Output: 300, Reasoning: 100}

func wantRespUsage(t *testing.T, name string, r Result) {
	t.Helper()
	if r.PromptTokens != 1200 || r.CacheHitTokens != 400 || r.CompletionTokens != 300 {
		t.Errorf("%s: usage %+v", name, r)
	}
}

func TestResponsesStreamCompleted(t *testing.T) {
	const text = "第一句。 The answer, with \"quotes\" and <tags>."
	sse := llmtest.ResponsesSSE(text, &respUsage)
	for name, r := range map[string]func() responsesOutcome{
		"whole":    func() responsesOutcome { return respRead(t, sse) },
		"one byte": func() responsesOutcome { return respReadReader(t, iotest.OneByteReader(strings.NewReader(sse))) },
		"half":     func() responsesOutcome { return respReadReader(t, iotest.HalfReader(strings.NewReader(sse))) },
	} {
		out := r()
		if out.aerr != nil || out.res.Text != text || out.fail.class != respClassNone || !out.meta.parsed {
			t.Fatalf("%s: aerr %+v text %q class %v", name, out.aerr, out.res.Text, out.fail.class)
		}
		wantRespUsage(t, name, out.res)
		if out.usageInfo.missing || out.usageInfo.reasoningTokens == nil || *out.usageInfo.reasoningTokens != 100 ||
			!out.hasUsage || out.meta.reasoningTokens == nil || out.meta.id != "resp_llmtest" || out.meta.stopReason != "completed" ||
			len(out.meta.usage) == 0 {
			t.Errorf("%s: info %+v meta %+v", name, out.usageInfo, out.meta)
		}
	}
	// The fake endpoint, normal and chunked (a delta per rune, written seven
	// bytes at a time).
	srv := llmtest.NewResponses(t)
	srv.Next(llmtest.ResponsesAnswer{Text: text}, llmtest.ResponsesAnswer{Mode: llmtest.ResponsesChunked, Text: text})
	for _, name := range []string{"normal", "chunked"} {
		out, err := respSend(t, srv, responsesSendOptions{})
		if err != nil || out.aerr != nil || out.res.Text != text {
			t.Fatalf("%s: err %v aerr %+v text %q", name, err, out.aerr, out.res.Text)
		}
		wantRespUsage(t, name, out.res)
	}
}

func TestResponsesSendMissingContentType(t *testing.T) {
	sse := llmtest.ResponsesSSE("first byte kept", &respUsage)
	for _, tc := range []struct {
		name, raw string
		ok        bool
	}{
		{"event", sse, true},
		{"data", strings.Replace(sse, "event: response.created\n", "", 1), true},
		{"comment", ": alive\n" + sse, true},
		{"bom whitespace", "\xef\xbb\xbf \r\n\t" + sse, false},
		{"bom blank lines", "\xef\xbb\xbf\r\n\r\n" + sse, true},
		{"json", `{"error":"no"}`, false},
		{"html", "<html>blocked</html>", false},
		{"empty", "", false},
		{"near event", "events: response.created\n" + sse, false},
		{"near data", "datax: {}\n" + sse, false},
		{"long whitespace", strings.Repeat(" ", 300) + sse, false},
		{"blank lines past the limit", strings.Repeat("\n", 257) + sse, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := llmtest.NewResponses(t)
			srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesRaw, Raw: tc.raw, OmitContentType: true})
			out, err := respSend(t, srv, responsesSendOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.ok {
				if out.aerr != nil || out.res.Text != "first byte kept" || out.bytes != len(tc.raw) {
					t.Fatalf("out %+v", out)
				}
			} else if out.aerr == nil || out.fail.class != respClassBadResponse || out.aerr.err.Error() != "the answer is not an event stream" {
				t.Fatalf("out %+v", out)
			}
		})
	}
	for _, ct := range []string{"text/html", "application/json"} {
		srv := llmtest.NewResponses(t)
		srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 200,
			Body: strings.Replace(sse, "event: response.created\n", "", 1), Header: http.Header{"Content-Type": {ct}}})
		out, err := respSend(t, srv, responsesSendOptions{})
		if err != nil || out.aerr == nil || out.fail.class != respClassBadResponse || out.aerr.err.Error() != "the answer is not an event stream" {
			t.Fatalf("%s: %+v %v", ct, out, err)
		}
	}
}

func TestResponsesEventBodyStatusGate(t *testing.T) {
	const sse = "data: {}\n\n"
	resp := &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(sse))}
	reader, ok, err := responsesEventBody(resp, nil)
	if err != nil || ok {
		t.Fatalf("accepted non-200 stream: %v %v", ok, err)
	}
	b, err := io.ReadAll(reader)
	if err != nil || string(b) != sse {
		t.Fatalf("body %q, err %v", b, err)
	}
}

func respReadReader(t *testing.T, r io.Reader) responsesOutcome {
	t.Helper()
	out, err := readResponsesStream(r, respDialect(responsesFields{}), streamHooks{})
	if err != nil {
		t.Fatalf("read error %v", err)
	}
	return out
}

// The hooks: start on response.created, the phases, activity and the
// timings, as stream.go reports them.
func TestResponsesStreamHooks(t *testing.T) {
	var phases []string
	starts, touches, alive := 0, 0, 0
	sse := strings.Replace(llmtest.ResponsesSSE("text", &respUsage), "event: response.output_text.delta",
		"event: response.reasoning_summary_text.delta\ndata: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"weighing\"}\n\n: keep-alive\n\nevent: response.output_text.delta", 1)
	keep := &bytes.Buffer{}
	out, err := readResponsesStream(strings.NewReader(sse), respDialect(responsesFields{}), streamHooks{
		since: func() time.Duration { return time.Second },
		touch: func() { touches++ }, alive: func() { alive++ },
		phase: func(p string) { phases = append(phases, p) }, start: func() { starts++ }, keep: keep,
	})
	if err != nil || out.aerr != nil || out.res.Text != "text" {
		t.Fatalf("err %v aerr %+v", err, out.aerr)
	}
	if starts != 1 || len(phases) != 2 || phases[0] != model.LLMPhaseThinking || phases[1] != model.LLMPhaseWriting ||
		touches < 10 || touches != alive || out.firstToken != time.Second || out.firstText != time.Second ||
		out.meta.thinkingChars != len("weighing") || out.meta.textChars != 4 || keep.String() != sse {
		t.Errorf("starts %d phases %v touches %d alive %d out %+v", starts, phases, touches, alive, out.streamOutcome)
	}
}

func TestResponsesStreamIncomplete(t *testing.T) {
	srv := llmtest.NewResponses(t)
	srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete, Text: "partial"},
		llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete, Text: "partial", Reason: "content_filter"},
		llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete, Text: "partial", Reason: "a reason <with> junk"})
	out, err := respSend(t, srv, responsesSendOptions{})
	if err != nil || out.aerr == nil || out.aerr.kind != failTruncated || out.aerr.res.Text != "partial" || !out.aerr.billed() ||
		out.fail.class != respClassTruncated || out.fail.reason != "max_output_tokens" || !out.meta.parsed || out.meta.stopCategory != "max_output_tokens" {
		t.Fatalf("truncated: err %v aerr %+v fail %+v", err, out.aerr, out.fail)
	}
	wantRespUsage(t, "truncated", out.aerr.res)
	out, err = respSend(t, srv, responsesSendOptions{})
	if err != nil || out.aerr == nil || out.aerr.kind != failRefusal || out.aerr.category != "content_filter" ||
		out.fail.class != respClassRefusal || !out.aerr.billed() {
		t.Fatalf("content filter: err %v aerr %+v fail %+v", err, out.aerr, out.fail)
	}
	out, err = respSend(t, srv, responsesSendOptions{})
	if err != nil || out.aerr == nil || out.aerr.kind != failTruncated || out.fail.reason != "other" || strings.Contains(out.aerr.err.Error(), "junk") {
		t.Fatalf("odd reason: err %v aerr %+v fail %+v", err, out.aerr, out.fail)
	}
	// Without incomplete_details: still truncated.
	sse := strings.Replace(llmtest.ResponsesSSE("p", &respUsage), "event: response.completed", "event: response.incomplete", 1)
	sse = strings.Replace(sse, `"type":"response.completed"`, `"type":"response.incomplete"`, 1)
	if out := respRead(t, sse); out.aerr == nil || out.aerr.kind != failTruncated || out.fail.reason != "" {
		t.Errorf("no details: %+v %+v", out.aerr, out.fail)
	}
	// SEC4 L9: the read ends at response.incomplete, whatever follows.
	if out := respRead(t, sse+"data: {\"type\":\n\n"); out.aerr == nil || out.aerr.kind != failTruncated {
		t.Errorf("after the end: %+v", out.aerr)
	}
	// SEC4 M1: a malformed ending event that reported usage still carries it.
	created := strings.SplitAfter(llmtest.ResponsesSSE("x", nil), "\n\n")[0]
	bad := `data: {"type":"response.incomplete","response":{"usage":{"input_tokens":9,"output_tokens":2},"incomplete_details":"x"}}` + "\n\n"
	if out := respRead(t, created+bad); out.aerr == nil || out.aerr.kind != failEnvelope || !out.aerr.usage ||
		out.aerr.res.PromptTokens != 9 || out.aerr.res.CompletionTokens != 2 || out.usageInfo.missing {
		t.Errorf("malformed with usage: %+v %+v", out.aerr, out.usageInfo)
	}
}

func TestResponsesStreamFailed(t *testing.T) {
	srv := llmtest.NewResponses(t)
	u := respUsage
	srv.Next(
		llmtest.ResponsesAnswer{Mode: llmtest.ResponsesFailed, Code: "subscription_sharing_usage_limit_exceeded", Usage: &u},
		llmtest.ResponsesAnswer{Mode: llmtest.ResponsesFailed, Code: "something_new"},
		llmtest.ResponsesAnswer{Mode: llmtest.ResponsesErrorEvent, Code: "rate_limit_exceeded"},
		llmtest.ResponsesAnswer{Mode: llmtest.ResponsesErrorEvent, Code: "subscription_sharing_unsupported_capability", Param: "reasoning.effort"},
		llmtest.ResponsesAnswer{Mode: llmtest.ResponsesFailed, Code: "subscription_sharing_usage_unavailable"},
	)
	// A plan limit inside the stream: permanent (never the 429 backoff), its
	// usage carried.
	out, err := respSend(t, srv, responsesSendOptions{})
	if err != nil || out.aerr == nil || out.fail.class != respClassPlanLimit || out.aerr.retryable() || !out.aerr.inStream ||
		out.aerr.status != http.StatusTooManyRequests || !out.aerr.usage || !out.aerr.billed() || out.usageInfo.missing ||
		out.fail.code != "subscription_sharing_usage_limit_exceeded" || out.meta.parsed {
		t.Fatalf("plan limit: err %v aerr %+v fail %+v", err, out.aerr, out.fail)
	}
	wantRespUsage(t, "plan limit", out.aerr.res)
	// An unknown failure while answering: the server's, retried; no usage
	// came, which is not zero.
	out, err = respSend(t, srv, responsesSendOptions{})
	if err != nil || out.aerr == nil || out.fail.class != respClassTransient || !out.aerr.retryable() || out.aerr.usage ||
		!out.usageInfo.missing {
		t.Fatalf("unknown: err %v aerr %+v fail %+v info %+v", err, out.aerr, out.fail, out.usageInfo)
	}
	// Ordinary throttling in an error event: retried with the backoff — a
	// class of its own, not the plan limit.
	out, err = respSend(t, srv, responsesSendOptions{})
	if err != nil || out.aerr == nil || out.fail.class != respClassRateLimited || !out.aerr.retryable() || out.aerr.status != http.StatusTooManyRequests {
		t.Fatalf("rate limited: err %v aerr %+v fail %+v", err, out.aerr, out.fail)
	}
	out, err = respSend(t, srv, responsesSendOptions{})
	if err != nil || out.aerr == nil || out.fail.class != respClassUnsupported || out.fail.param != "reasoning.effort" || out.aerr.retryable() {
		t.Fatalf("unsupported: err %v aerr %+v fail %+v", err, out.aerr, out.fail)
	}
	out, err = respSend(t, srv, responsesSendOptions{})
	if err != nil || out.aerr == nil || out.fail.class != respClassTransient || out.aerr.status != http.StatusServiceUnavailable || !out.aerr.retryable() {
		t.Fatalf("unavailable: err %v aerr %+v fail %+v", err, out.aerr, out.fail)
	}
}

// A stream that ends without an ending event is a failure, retried like a
// stream without message_stop; so is a 200 that is no event stream.
func TestResponsesStreamWithoutEnding(t *testing.T) {
	srv := llmtest.NewResponses(t)
	srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesNoEnding},
		llmtest.ResponsesAnswer{Mode: llmtest.ResponsesRaw, Raw: ""},
		llmtest.ResponsesAnswer{Mode: llmtest.ResponsesRaw, Raw: "data: [DONE]\n\n"})
	for _, name := range []string{"no completed", "empty", "done only"} {
		out, err := respSend(t, srv, responsesSendOptions{})
		if err != nil || out.aerr == nil || out.aerr.kind != failEnvelope || !out.aerr.retryable() || out.fail.class != respClassBadResponse || out.meta.parsed {
			t.Fatalf("%s: err %v aerr %+v", name, err, out.aerr)
		}
		if out.usageInfo.missing != (name == "no completed") {
			t.Errorf("%s: missing %v", name, out.usageInfo.missing)
		}
	}
	// An ending event without its response object.
	if out := respRead(t, "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"); out.aerr == nil || out.aerr.kind != failEnvelope {
		t.Errorf("no response: %+v", out.aerr)
	}
	// A 200 answer that is JSON, not events.
	srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: http.StatusOK, Body: `{"output_text":"x"}`})
	out, err := respSend(t, srv, responsesSendOptions{})
	if err != nil || out.aerr == nil || out.aerr.kind != failEnvelope || out.fail.class != respClassBadResponse {
		t.Errorf("not a stream: err %v aerr %+v", err, out.aerr)
	}
}

// response.completed without usage: the answer stands, its usage is
// missing — not zero.
func TestResponsesStreamNoUsage(t *testing.T) {
	srv := llmtest.NewResponses(t)
	srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesNoUsage, Text: "ok"})
	out, err := respSend(t, srv, responsesSendOptions{})
	if err != nil || out.aerr != nil || out.res.Text != "ok" || !out.usageInfo.missing || out.hasUsage || out.meta.usage != nil ||
		out.res.PromptTokens != 0 || out.usageInfo.reasoningTokens != nil {
		t.Fatalf("err %v aerr %+v info %+v", err, out.aerr, out.usageInfo)
	}
	created := strings.SplitAfter(llmtest.ResponsesSSE("x", nil), "\n\n")[0]
	for name, usage := range map[string]string{"null": `null`, "string": `"1200"`, "partial": `{"input_tokens":5}`} {
		sse := created + `data: {"type":"response.output_text.delta","delta":"ok"}` + "\n\n" +
			`data: {"type":"response.completed","response":{"id":"resp_x","status":"completed","usage":` + usage + `}}` + "\n\n"
		if out := respRead(t, sse); out.aerr != nil || out.res.Text != "ok" || !out.usageInfo.missing || out.hasUsage {
			t.Errorf("%s: aerr %+v info %+v", name, out.aerr, out.usageInfo)
		}
	}
}

// SEC4 L2: a line, or the data of one event, longer than maxStreamLine
// fails for good with nothing of it in the error.
func TestResponsesStreamLineLimits(t *testing.T) {
	srv := llmtest.NewResponses(t)
	srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesLongLine})
	out, err := respSend(t, srv, responsesSendOptions{})
	if err != nil || out.aerr == nil || out.aerr.kind != failEnvelope || out.aerr.retryable() || len(out.aerr.err.Error()) > 200 ||
		strings.Contains(out.aerr.err.Error(), "LLLL") || out.fail.class != respClassBadResponse {
		t.Fatalf("long line: err %v aerr %+v", err, out.aerr)
	}
	created := strings.SplitAfter(llmtest.ResponsesSSE("x", nil), "\n\n")[0]
	manyLines := strings.Repeat("data: "+strings.Repeat("B", 4096)+"\n", maxStreamLine/4096+1)
	out = respRead(t, created+"event: response.output_text.delta\n"+manyLines+"\n")
	if out.aerr == nil || out.aerr.kind != failEnvelope || out.aerr.retryable() || strings.Contains(out.aerr.err.Error(), "BBBB") {
		t.Fatalf("long data: %+v", out.aerr)
	}
	// A 200 KB event name is cut when read, matches no event and its data is
	// not looked at; names reach messages cleaned.
	sse := strings.Replace(llmtest.ResponsesSSE("ok", &respUsage), "event: response.in_progress",
		"event: "+strings.Repeat("n", 200<<10)+"\ndata: {\"type\":\n\nevent: response.in_progress", 1)
	if out := respRead(t, sse); out.aerr != nil || out.res.Text != "ok" {
		t.Errorf("big name: %+v", out.aerr)
	}
}

// SEC4 L3: a stream longer than maxResponseBytes fails for good.
func TestResponsesStreamTotalCap(t *testing.T) {
	created := strings.SplitAfter(llmtest.ResponsesSSE("x", nil), "\n\n")[0]
	pr := &padReader{head: []byte(created), line: []byte(": " + strings.Repeat("p", 1000) + "\n")}
	out, err := readResponsesStream(pr, respDialect(responsesFields{}), streamHooks{})
	if err != nil || out.aerr == nil || out.aerr.kind != failEnvelope || out.aerr.retryable() || out.bytes != maxResponseBytes+1 ||
		!strings.Contains(out.aerr.err.Error(), "stream is longer") {
		t.Fatalf("err %v aerr %+v bytes %d", err, out.aerr, out.bytes)
	}
}

// SEC4 M2: unknown events, unknown fields, comments and [DONE] are ignored.
func TestResponsesStreamUnknownTolerated(t *testing.T) {
	extra := "event: response.metadata\ndata: {\"type\":\"response.metadata\",\"headers\":{\"x\":1}}\n\n" +
		"event: codex.rate_limits\ndata: not json at all\n\n" +
		"event: brand.new\ndata: {\"type\":5,\"delta\":{\"a\":1}}\n\n" +
		"data: {\"type\":5}\n\n" + // a type that is not a string, no name: ignored (stream.go)
		"data: {\"type\":[\"response.completed\"],\"response\":7}\n\n" +
		": a comment\n\n" +
		"data: {\"type\":\"response.output_item.added\",\"item\":\"a string now\"}\n\n" +
		"data: [DONE]\n\n" +
		"id: 7\nretry: 1000\n\n"
	sse := strings.Replace(llmtest.ResponsesSSE("ok", &respUsage), "event: response.in_progress", extra+"event: response.in_progress", 1)
	if !strings.Contains(sse, `"delta":"o"`) {
		t.Fatal("no delta to extend")
	}
	sse = strings.Replace(sse, `"delta":"o"`, `"delta":"o","obfuscation":{"x":[1,2]},"logprobs":[]`, 1)
	out := respRead(t, sse)
	if out.aerr != nil || out.res.Text != "ok" {
		t.Fatalf("aerr %+v text %q", out.aerr, out.res.Text)
	}
	wantRespUsage(t, "unknown", out.res)
	// Without "event:" lines (a proxy that keeps only data): the data's type.
	var b strings.Builder
	for _, line := range strings.Split(llmtest.ResponsesSSE("ok", &respUsage), "\n") {
		if !strings.HasPrefix(line, "event:") {
			b.WriteString(line + "\n")
		}
	}
	if out := respRead(t, b.String()); out.aerr != nil || out.res.Text != "ok" {
		t.Errorf("data only: %+v %q", out.aerr, out.res.Text)
	}
}

// SEC5 N2: a field the answer is read from of another type fails the
// stream; the message names the field, never the data.
func TestResponsesStreamWrongTypes(t *testing.T) {
	created := strings.SplitAfter(llmtest.ResponsesSSE("x", nil), "\n\n")[0]
	for name, ev := range map[string]string{
		"delta number":        `event: response.output_text.delta` + "\n" + `data: {"type":"response.output_text.delta","delta":12345,"secret":"SECRETDATA"}`,
		"delta object":        `data: {"type":"response.output_text.delta","delta":{"text":"SECRETDATA"}}`,
		"type number, named":  `event: response.completed` + "\n" + `data: {"type":7,"response":"SECRETDATA"}`,
		"done text number":    `data: {"type":"response.output_text.done","text":7,"x":"SECRETDATA"}`,
		"status number":       `data: {"type":"response.completed","response":{"status":5,"usage":{"input_tokens":1,"output_tokens":1},"x":"SECRETDATA"}}`,
		"response string":     `event: response.completed` + "\n" + `data: {"type":"response.completed","response":"SECRETDATA"}`,
		"details string":      `data: {"type":"response.incomplete","response":{"incomplete_details":"SECRETDATA"}}`,
		"reason number":       `data: {"type":"response.incomplete","response":{"incomplete_details":{"reason":5},"x":"SECRETDATA"}}`,
		"known not JSON":      `event: response.output_text.delta` + "\n" + `data: SECRETDATA`,
		"unnamed not JSON":    `data: {SECRETDATA`,
		"completed bad JSON":  `event: response.completed` + "\n" + `data: {"type":"response.completed","response":{"usage":SECRETDATA}}`,
		"data array":          `event: response.completed` + "\n" + `data: ["SECRETDATA"]`,
		"delta array no name": `data: {"type":"response.output_text.delta","delta":["SECRETDATA"]}`,
	} {
		out := respRead(t, created+ev+"\n\n")
		if out.aerr == nil || out.aerr.kind != failEnvelope || out.fail.class != respClassBadResponse || out.meta.parsed {
			t.Errorf("%s: aerr %+v", name, out.aerr)
			continue
		}
		if strings.Contains(out.aerr.err.Error(), "SECRET") || strings.Contains(out.aerr.body, "SECRET") || strings.Contains(out.fail.describe(), "SECRET") {
			t.Errorf("%s: data in the error: %v / %s", name, out.aerr.err, out.aerr.body)
		}
	}
}

// SEC4 M3: nothing of an event's data — the answer, the server's messages —
// reaches an error or a log line, whatever fails.
func TestResponsesNoEventDataInErrorsOrLogs(t *testing.T) {
	var logs bytes.Buffer
	prevSlog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	prevLog := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { slog.SetDefault(prevSlog); log.SetOutput(prevLog) })

	const secret = "SECRET_ANSWER_TEXT"
	created := strings.SplitAfter(llmtest.ResponsesSSE("x", nil), "\n\n")[0]
	delta := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"" + secret + "\"}\n\n"
	streams := map[string]string{
		"failed":      created + delta + `data: {"type":"response.failed","response":{"error":{"code":"server_error","message":"` + secret + `"},"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n",
		"error event": created + delta + `data: {"type":"error","code":"` + secret + `","message":"` + secret + `","param":"` + secret + ` x"}` + "\n\n",
		"unreadable":  created + delta + `event: response.output_text.delta` + "\ndata: {\"delta\":\"" + secret + "\n\n",
		"wrong type":  created + delta + `data: {"type":"response.output_text.delta","delta":["` + secret + `"]}` + "\n\n",
		"no ending":   created + delta,
		"incomplete":  created + delta + `data: {"type":"response.incomplete","response":{"incomplete_details":{"reason":"` + secret + ` x"}}}` + "\n\n",
	}
	srv := llmtest.NewResponses(t)
	for name, sse := range streams {
		srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesRaw, Raw: sse})
		out, err := respSend(t, srv, responsesSendOptions{})
		if err != nil || out.aerr == nil {
			t.Fatalf("%s: err %v aerr %+v", name, err, out.aerr)
		}
		for what, s := range map[string]string{"err": out.aerr.err.Error(), "body": out.aerr.body, "fail": out.fail.describe(),
			"errorType": out.errorType, "category": out.aerr.category, "stop": out.meta.stopReason + out.meta.stopCategory + out.meta.id} {
			if strings.Contains(s, secret) {
				t.Errorf("%s: the event's data in %s: %q", name, what, s)
			}
		}
	}
	// HTTP error bodies: read for their code, never quoted.
	for _, body := range []string{
		`{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"` + secret + `"}}`,
		`{"detail":"` + secret + `"}`,
		`{"error":"` + secret + `"}`,
		secret,
	} {
		srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: http.StatusTooManyRequests, Body: body})
		out, err := respSend(t, srv, responsesSendOptions{})
		if err != nil || out.aerr == nil || strings.Contains(out.aerr.err.Error()+out.aerr.body+out.fail.describe(), secret) {
			t.Errorf("HTTP body %.30q: err %v aerr %+v", body, err, out.aerr)
		}
	}
	if strings.Contains(logs.String(), secret) {
		t.Errorf("logged: %s", logs.String())
	}
}

// The idle timeout: no event within it after the request was sent (no
// headers, or a stall after response.created) fails with errIdle; events
// that keep coming within it keep the request alive however long it runs.
func TestResponsesIdleTimeout(t *testing.T) {
	srv := llmtest.NewResponses(t)
	for _, mode := range []llmtest.ResponsesMode{llmtest.ResponsesHangHeaders, llmtest.ResponsesHang} {
		srv.Next(llmtest.ResponsesAnswer{Mode: mode})
		start := time.Now()
		out, err := respSend(t, srv, responsesSendOptions{idle: 200 * time.Millisecond})
		if !errors.Is(err, errIdle) || time.Since(start) > 5*time.Second {
			t.Fatalf("mode %d: err %v after %s", mode, err, time.Since(start))
		}
		if started := mode == llmtest.ResponsesHang; out.started != started || out.usageInfo.missing != started {
			t.Errorf("mode %d: started %v info %+v", mode, out.started, out.usageInfo)
		}
	}
	// Eleven events 150 ms apart (1.5 s in all) against an idle timeout of
	// 1.2 s: room for a loaded machine between two events.
	srv.Next(llmtest.ResponsesAnswer{Gap: 150 * time.Millisecond, Text: "slow but steady"})
	start := time.Now()
	out, err := respSend(t, srv, responsesSendOptions{idle: 1200 * time.Millisecond})
	if err != nil || out.aerr != nil || out.res.Text != "slow but steady" || time.Since(start) < 1200*time.Millisecond {
		t.Fatalf("steady: err %v aerr %+v after %s", err, out.aerr, time.Since(start))
	}
	// Over a loopback connection too.
	srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHang})
	d := respDialect(responsesFields{})
	d.url = srv.URL + "/v1/responses"
	body, _, _ := d.buildBody(responsesRequest{model: "m", input: "u"})
	start = time.Now()
	if _, err := d.send(context.Background(), &http.Client{}, body, responsesSendOptions{idle: 200 * time.Millisecond}); !errors.Is(err, errIdle) || time.Since(start) > 5*time.Second {
		t.Fatalf("loopback: err %v after %s", err, time.Since(start))
	}
}

// Cancelling the caller's context ends the request at once — waiting for
// headers or reading the stream — with the context's error.
func TestResponsesCancel(t *testing.T) {
	srv := llmtest.NewResponses(t)
	d := respDialect(responsesFields{})
	body, _, _ := d.buildBody(responsesRequest{model: "m", input: "u"})
	loop := *d
	loop.url = srv.URL + "/v1/responses"
	for _, tc := range []struct {
		name string
		d    *responsesDialect
		hc   *http.Client
		mode llmtest.ResponsesMode
	}{
		{"in_process_headers", d, &http.Client{Transport: srv.Transport()}, llmtest.ResponsesHangHeaders},
		{"in_process_stream", d, &http.Client{Transport: srv.Transport()}, llmtest.ResponsesHang},
		{"loopback_headers", &loop, &http.Client{}, llmtest.ResponsesHangHeaders},
		{"loopback_stream", &loop, &http.Client{}, llmtest.ResponsesHang},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv.Next(llmtest.ResponsesAnswer{Mode: tc.mode})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			time.AfterFunc(100*time.Millisecond, cancel)
			start := time.Now()
			_, err := tc.d.send(ctx, tc.hc, body, responsesSendOptions{idle: time.Minute})
			if !errors.Is(err, context.Canceled) || time.Since(start) > 5*time.Second {
				t.Errorf("err %v after %s", err, time.Since(start))
			}
		})
	}
}

// cleanEOFTransport answers with status and body, then waits for the
// request's context to end and ends the body with a clean EOF — a transport
// that does not report the cancel as an error.
type cleanEOFTransport struct {
	status int
	ctype  string
	body   string
}

func (c cleanEOFTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		req.Body.Close()
	}
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte(c.body))
		<-req.Context().Done()
		pw.Close()
	}()
	return &http.Response{StatusCode: c.status, Header: http.Header{"Content-Type": {c.ctype}}, Body: pr, Request: req}, nil
}

// A stream (or an error body) that stops cleanly after the request was
// cancelled or timed out idle is that cancel or idle timeout, not a
// malformed answer.
func TestResponsesSendCancelWithCleanEOF(t *testing.T) {
	created := strings.SplitAfter(llmtest.ResponsesSSE("x", nil), "\n\n")[0]
	d := respDialect(responsesFields{})
	body, _, _ := d.buildBody(responsesRequest{model: "m", input: "u"})
	for name, tr := range map[string]cleanEOFTransport{
		"stream":         {200, "text/event-stream", created + "data: {\"type\":\"response.output_text.delta\",\"delta\":\"par"},
		"stream no type": {200, "", created + "data: {\"type\":\"response.output_text.delta\",\"delta\":\"par"},
		"prefix no type": {200, "", "ev"},
		"error body":     {429, "application/json", `{"error":{"code":"rate_`},
	} {
		hc := &http.Client{Transport: tr}
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(50*time.Millisecond, cancel)
		if _, err := d.send(ctx, hc, body, responsesSendOptions{idle: time.Minute}); !errors.Is(err, context.Canceled) {
			t.Errorf("%s, cancel: %v", name, err)
		}
		cancel()
		if _, err := d.send(context.Background(), hc, body, responsesSendOptions{idle: 100 * time.Millisecond}); !errors.Is(err, errIdle) {
			t.Errorf("%s, idle: %v", name, err)
		}
	}
}

// The answer's text: only from output text events, never an empty success.
func TestResponsesStreamAnswerText(t *testing.T) {
	created := strings.SplitAfter(llmtest.ResponsesSSE("x", nil), "\n\n")[0]
	const usage = `"usage":{"input_tokens":5,"output_tokens":2}`
	completed := func(fields string) string {
		return `data: {"type":"response.completed","response":{"id":"resp_x"` + fields + `,` + usage + `}}` + "\n\n"
	}
	delta := func(s string) string {
		return `data: {"type":"response.output_text.delta","delta":"` + s + `"}` + "\n\n"
	}
	done := func(s string) string {
		return `data: {"type":"response.output_text.done","text":"` + s + `"}` + "\n\n"
	}
	const secret = "SECRET_REFUSAL_TEXT"
	refusal := `data: {"type":"response.refusal.delta","delta":"` + secret + `"}` + "\n\n" +
		`data: {"type":"response.refusal.done","refusal":"` + secret + `"}` + "\n\n"
	for name, tc := range map[string]struct {
		sse   string
		kind  failKind // -1 = success
		class responsesErrClass
		text  string
	}{
		"deltas":                   {created + delta("a") + delta("b") + completed(`,"status":"completed"`), -1, respClassNone, "ab"},
		"no status":                {created + delta("ok") + completed(""), -1, respClassNone, "ok"},
		"deltas and done agree":    {created + delta("a") + delta("b") + done("ab") + completed(""), -1, respClassNone, "ab"},
		"done only":                {created + done("FULL ") + done("TEXT") + completed(""), -1, respClassNone, "FULL TEXT"},
		"deltas and done differ":   {created + delta("a") + done("b") + completed(""), failEnvelope, respClassBadResponse, "a"},
		"refusal only":             {created + refusal + completed(""), failRefusal, respClassRefusal, ""},
		"refusal and text":         {created + delta("I ") + refusal + completed(""), failRefusal, respClassRefusal, "I "},
		"no text":                  {created + completed(""), failEnvelope, respClassBadResponse, ""},
		"empty deltas":             {created + delta("") + done("") + completed(""), failEnvelope, respClassBadResponse, ""},
		"delta null":               {created + "event: response.output_text.delta\ndata: null\n\n" + completed(""), failEnvelope, respClassBadResponse, ""},
		"completed, status failed": {created + delta("x") + completed(`,"status":"failed","error":{"code":"server_error"}`), failEnvelope, respClassBadResponse, "x"},
		"completed, status incomplete": {created + delta("half") + completed(`,"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}`),
			failEnvelope, respClassBadResponse, "half"},
	} {
		out := respRead(t, tc.sse)
		if tc.kind < 0 {
			if out.aerr != nil || out.res.Text != tc.text || out.res.PromptTokens != 5 {
				t.Errorf("%s: aerr %+v text %q", name, out.aerr, out.res.Text)
			}
			continue
		}
		if out.aerr == nil || out.aerr.kind != tc.kind || out.fail.class != tc.class {
			t.Errorf("%s: aerr %+v fail %+v", name, out.aerr, out.fail)
			continue
		}
		// The usage the stream reported is carried; a refusal has its text.
		if !out.aerr.billed() || out.aerr.res.PromptTokens != 5 || out.usageInfo.missing {
			t.Errorf("%s: usage %+v %+v", name, out.aerr, out.usageInfo)
		}
		if tc.kind == failRefusal && (out.aerr.res.Text != tc.text || out.aerr.category != refusalCategory) {
			t.Errorf("%s: refusal %+v", name, out.aerr)
		}
		if strings.Contains(out.aerr.err.Error()+out.aerr.body+out.fail.describe()+out.aerr.res.Text, secret) {
			t.Errorf("%s: the refusal's text kept: %+v", name, out.aerr)
		}
	}
}
