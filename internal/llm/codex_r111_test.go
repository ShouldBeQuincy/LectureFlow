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
	"time"

	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// The changes of review R111 on the Codex dialect.

// S1: error.type classifies a Codex error whose code the dialect does not
// know; the official dialect still classifies by the code only.
func TestCodexTypeBehindUnknownCode(t *testing.T) {
	e := newCodexEnv(t)
	e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429,
		Body: `{"error":{"code":"some_new_code","type":"usage_not_included"}}`})
	_, err := e.complete(context.Background(), false)
	if !isCode(err, CodeCodexNotIncluded, "provider", codexName) || len(e.posts()) != 1 || e.throttles() != 0 {
		t.Errorf("codex: %v, %d requests, %d throttled", err, len(e.posts()), e.throttles())
	}
	// A known code wins over the type.
	e2 := newCodexEnv(t)
	e2.srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429,
		Body: `{"error":{"code":"rate_limit_exceeded","type":"usage_limit_reached"}}`}, llmtest.ResponsesAnswer{})
	if _, err := e2.complete(context.Background(), false); err != nil || len(e2.posts()) != 2 || e2.throttles() != 1 {
		t.Errorf("known code: %v, %d requests", err, len(e2.posts()))
	}
	// The official dialect: unchanged — an unknown code on 429 is ordinary
	// throttling, retried, whatever the type says.
	o := newSubEnv(t)
	o.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429,
		Body: `{"error":{"code":"some_new_code","type":"usage_limit_reached"}}`})
	_, err = o.complete(context.Background(), false)
	if _, wait := sched.AsProviderWait(err); wait || len(o.posts()) != len(DefaultBackoff)+1 {
		t.Errorf("official: %v, %d requests", err, len(o.posts()))
	}
}

// S2: a sink that panics does not stop the request; one line is logged,
// without the usage or the panic's value.
func TestCodexPlanUsageSinkPanic(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	prevLog := log.Writer()
	opts := &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			// The timestamp can contain the usage percentage checked below.
			if len(groups) == 0 && a.Key == slog.TimeKey && a.Value.Kind() == slog.KindTime {
				return slog.Attr{}
			}
			return a
		},
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, opts)))
	t.Cleanup(func() { slog.SetDefault(prev); log.SetOutput(prevLog) })
	e := newCodexEnv(t)
	e.c.SetPlanUsageSink(func(string, model.PlanUsage) { panic("secret panic value") })
	e.srv.Next(llmtest.ResponsesAnswer{Header: http.Header{"X-Codex-Primary-Used-Percent": {"42"}}})
	res, err := e.complete(context.Background(), false)
	if err != nil || res.Text == "" {
		t.Fatalf("%+v %v", res, err)
	}
	out := logs.String()
	if !strings.Contains(out, "plan usage sink panicked") || strings.Contains(out, "secret") || strings.Contains(out, "42") {
		t.Errorf("log %q", out)
	}
	e.check()
}

// Suggestion 4: a challenge is blocked except a declared 200 event stream,
// which R111 treats as the endpoint's answer.
func TestCodexChallengeHeaderAnyStatus(t *testing.T) {
	challenge := http.Header{"Cf-Mitigated": {"challenge"}}
	for _, a := range []llmtest.ResponsesAnswer{
		{Mode: llmtest.ResponsesHTTPError, Status: 503, Body: `{"error":{"code":"server_is_overloaded"}}`, Header: challenge},
		{Mode: llmtest.ResponsesHTTPError, Status: 429, Body: `{}`, Header: challenge},
		{Mode: llmtest.ResponsesHTTPError, Status: 403, Body: `<html></html>`, Header: challenge},
		// 200 that is not an event stream: the challenge page.
		{Mode: llmtest.ResponsesHTTPError, Status: 200, Body: `<html>Just a moment...</html>`,
			Header: http.Header{"Cf-Mitigated": {"challenge"}, "Content-Type": {"text/html"}}},
		{Mode: llmtest.ResponsesRaw, Raw: llmtest.ResponsesSSE("answer", nil), OmitContentType: true, Header: challenge},
	} {
		e := newCodexEnv(t)
		e.srv.SetDefault(a)
		_, err := e.complete(context.Background(), false)
		status := a.Status
		if status == 0 {
			status = http.StatusOK
		}
		if !sched.IsPermanent(err) || !isCode(err, CodeCodexBlocked, "status", status) || len(e.posts()) != 1 || e.throttles() != 0 || len(e.rec.waits) != 0 {
			t.Errorf("%d: %v %+v, %d requests, %d throttled", a.Status, err, infoOf(err), len(e.posts()), e.throttles())
		}
		if got := e.usage.all(); len(got) != 0 {
			t.Errorf("%d: usage recorded %+v", a.Status, got)
		}
		e.check()
	}
	// A declared 200 event stream with the challenge header is the answer.
	e := newCodexEnv(t)
	e.srv.SetDefault(llmtest.ResponsesAnswer{Header: http.Header{"Cf-Mitigated": {"challenge"}, "Content-Type": {"text/event-stream"}}})
	res, err := e.complete(context.Background(), false)
	u := llmtest.DefaultResponsesUsage
	if err != nil || res.Text != llmtest.ResponsesDefaultText || res.PromptTokens != u.Input || len(e.posts()) != 1 {
		t.Errorf("200 stream with the header: %+v %v", res, err)
	}
	if got := e.usage.all(); len(got) != 1 || got[0].UsageMissing || got[0].PromptTokens != u.Input {
		t.Errorf("200 stream with the header: usage %+v", got)
	}
	e.check()
	// The stand-alone send: the same two 200s.
	cs := llmtest.NewCodex(t)
	hc := &http.Client{Transport: cs.Transport()}
	d0 := codexTestDialect(responsesFields{})
	body, _, _ := d0.buildBody(responsesRequest{model: "gpt-test-codex", input: respUser})
	cs.Next(llmtest.ResponsesAnswer{Header: http.Header{"Cf-Mitigated": {"challenge"}, "Content-Type": {"text/event-stream"}}},
		llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 200, Body: `<html></html>`, Header: http.Header{"Cf-Mitigated": {"challenge"}, "Content-Type": {"text/html"}}})
	if out, err := d0.send(context.Background(), hc, body, responsesSendOptions{}); err != nil || out.aerr != nil || !out.hasUsage {
		t.Errorf("send, stream: %v %+v", err, out.aerr)
	}
	if out, err := d0.send(context.Background(), hc, body, responsesSendOptions{}); err != nil || out.fail.class != respClassBlocked {
		t.Errorf("send, page: %v %s", err, out.fail.class)
	}
	cs.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesRaw, Raw: llmtest.ResponsesSSE("answer", nil), OmitContentType: true, Header: challenge})
	if out, err := d0.send(context.Background(), hc, body, responsesSendOptions{}); err != nil || out.fail.class != respClassBlocked {
		t.Errorf("send, missing type: %v %s", err, out.fail.class)
	}
	cs.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesRaw, Raw: llmtest.ResponsesSSE("answer", nil), OmitContentType: true})
	if out, err := d0.send(context.Background(), hc, body, responsesSendOptions{}); err != nil || out.aerr != nil || out.res.Text != "answer" {
		t.Errorf("send, codex without type: %v %s", err, out.fail.class)
	}
	// The catalog: a 200 catalog with the header is taken; a 200 page with
	// it is blocked.
	for _, tc := range []struct {
		body    string
		blocked bool
	}{{llmtest.DefaultCodexModels, false}, {`<html>Just a moment...</html>`, true}} {
		rt := fixedAnswer{status: 200, header: http.Header{"Cf-Mitigated": {"challenge"}}, body: tc.body}
		models, _, err := d0.fetchModels(context.Background(), &http.Client{Transport: rt})
		var re *responsesError
		switch {
		case tc.blocked && (!errors.As(err, &re) || re.f.class != respClassBlocked):
			t.Errorf("catalog page: %v", err)
		case !tc.blocked && (err != nil || len(models) != 3):
			t.Errorf("catalog: %v %v", models, err)
		}
	}
	o := newSubEnv(t)
	o.srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 503, Body: `{}`, Header: challenge}, llmtest.ResponsesAnswer{})
	if _, err := o.complete(context.Background(), false); err != nil || len(o.posts()) != 2 {
		t.Errorf("official: %v, %d requests", err, len(o.posts()))
	}
	// The catalog: the same, through httpFailure.
	d := codexTestDialect(responsesFields{})
	if _, f := d.httpFailure(503, challenge, nil); f.class != respClassBlocked {
		t.Errorf("catalog class %s", f.class)
	}
	if _, f := respDialect(responsesFields{}).httpFailure(503, challenge, nil); f.class != respClassTransient {
		t.Errorf("official catalog class %s", f.class)
	}
}

func TestCodexMissingContentType(t *testing.T) {
	sse := llmtest.ResponsesSSE("codex answer", nil)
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
		{"long whitespace", strings.Repeat(" ", 300) + sse, false},
		{"blank lines past the limit", strings.Repeat("\n", 257) + sse, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := llmtest.NewCodex(t)
			cs.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesRaw, Raw: tc.raw, OmitContentType: true})
			d := codexTestDialect(responsesFields{})
			body, _, _ := d.buildBody(responsesRequest{model: "gpt-test-codex", input: respUser})
			out, err := d.send(context.Background(), &http.Client{Transport: cs.Transport()}, body, responsesSendOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.ok {
				if out.aerr != nil || out.res.Text != "codex answer" || out.bytes != len(tc.raw) {
					t.Fatalf("out %+v", out)
				}
			} else if out.aerr == nil || out.fail.class != respClassBadResponse || out.aerr.err.Error() != "the answer is not an event stream" {
				t.Fatalf("out %+v", out)
			}
		})
	}
	for _, ct := range []string{"text/html", "application/json"} {
		cs := llmtest.NewCodex(t)
		cs.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 200,
			Body: "data: {}\n\n", Header: http.Header{"Content-Type": {ct}}})
		d := codexTestDialect(responsesFields{})
		body, _, _ := d.buildBody(responsesRequest{model: "gpt-test-codex", input: respUser})
		out, err := d.send(context.Background(), &http.Client{Transport: cs.Transport()}, body, responsesSendOptions{})
		if err != nil || out.aerr == nil || out.fail.class != respClassBadResponse || out.aerr.err.Error() != "the answer is not an event stream" {
			t.Fatalf("%s: %+v %v", ct, out, err)
		}
	}
	e := newCodexEnv(t)
	e.srv.SetDefault(llmtest.ResponsesAnswer{Text: "codex answer", OmitContentType: true})
	res, err := e.complete(context.Background(), false)
	if err != nil || res.Text != "codex answer" || res.PromptTokens != llmtest.DefaultResponsesUsage.Input || len(e.posts()) != 1 {
		t.Fatalf("attempt result %+v, err %v, posts %d", res, err, len(e.posts()))
	}
	for _, tc := range []struct{ name, raw string }{
		{"json", `{"error":"no"}`},
		{"html", "<html>blocked</html>"},
		{"empty", ""},
	} {
		t.Run("attempt "+tc.name, func(t *testing.T) {
			e := newCodexEnv(t)
			e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesRaw, Raw: tc.raw, OmitContentType: true})
			_, err := e.complete(context.Background(), false)
			if !isCode(err, CodeBadResponse) || isCode(err, CodeCodexBlocked) || len(e.posts()) != len(DefaultBackoff)+1 {
				t.Fatalf("err %v posts %d", err, len(e.posts()))
			}
		})
	}
}

func TestCodexMissingContentTypeCancelAndIdle(t *testing.T) {
	created := strings.SplitAfter(llmtest.ResponsesSSE("x", nil), "\n\n")[0]
	d := codexTestDialect(responsesFields{})
	body, _, _ := d.buildBody(responsesRequest{model: "gpt-test-codex", input: respUser})
	for name, raw := range map[string]string{
		"stream": created + "data: {\"type\":\"response.output_text.delta\",\"delta\":\"par",
		"prefix": "ev",
	} {
		t.Run(name, func(t *testing.T) {
			hc := &http.Client{Transport: cleanEOFTransport{200, "", raw}}
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(50*time.Millisecond, cancel)
			if _, err := d.send(ctx, hc, body, responsesSendOptions{idle: time.Minute}); !errors.Is(err, context.Canceled) {
				t.Errorf("cancel: %v", err)
			}
			cancel()
			if _, err := d.send(context.Background(), hc, body, responsesSendOptions{idle: 100 * time.Millisecond}); !errors.Is(err, errIdle) {
				t.Errorf("idle: %v", err)
			}
		})
	}
}

type watchedReadCloser struct {
	io.ReadCloser
	reads int
}

func (w *watchedReadCloser) Read(p []byte) (int, error) {
	w.reads++
	return w.ReadCloser.Read(p)
}

func TestCodexChallengeSkipsBody(t *testing.T) {
	calls := 0
	answer := func(w *watchedReadCloser) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Cf-Mitigated": {"challenge"}}, Body: w, Request: req}, nil
		})
	}
	sse := llmtest.ResponsesSSE("must not read", nil)
	w := &watchedReadCloser{ReadCloser: io.NopCloser(strings.NewReader(sse))}
	d := codexTestDialect(responsesFields{})
	body, _, _ := d.buildBody(responsesRequest{model: "gpt-test-codex", input: respUser})
	out, err := d.send(context.Background(), &http.Client{Transport: answer(w)}, body, responsesSendOptions{})
	if err != nil || out.fail.class != respClassBlocked || w.reads != 0 || calls != 1 {
		t.Fatalf("send: err %v class %s reads %d calls %d", err, out.fail.class, w.reads, calls)
	}
	e := newCodexEnv(t)
	w = &watchedReadCloser{ReadCloser: io.NopCloser(strings.NewReader(sse))}
	e.c.http.Transport = answer(w)
	_, err = e.complete(context.Background(), false)
	if !sched.IsPermanent(err) || !isCode(err, CodeCodexBlocked) || w.reads != 0 || calls != 2 {
		t.Fatalf("attempt: err %v reads %d calls %d", err, w.reads, calls)
	}
}

// resets_at: an integral float counts on the Codex dialect; the official
// dialect reads it as before.
func TestCodexLenientResetsAt(t *testing.T) {
	body := []byte(`{"error":{"type":"usage_limit_reached","resets_at":1764000000.0}}`)
	if f := codexTestDialect(responsesFields{}).failure(429, readResponsesError(body)); !f.resetsAt.Equal(time.Unix(1764000000, 0)) {
		t.Errorf("codex %v", f.resetsAt)
	}
	if f := respDialect(responsesFields{}).failure(429, readResponsesError(body)); !f.resetsAt.IsZero() {
		t.Errorf("official %v", f.resetsAt)
	}
	for _, raw := range []string{`"1764000000"`, `1764000000.5`, `0`, `-5`, `1e300`, `null`, ``} {
		if got := lenientResetsAt([]byte(raw)); !got.IsZero() {
			t.Errorf("%s: %v", raw, got)
		}
	}
	if got := lenientResetsAt([]byte(`1.764e9`)); !got.Equal(time.Unix(1764000000, 0)) {
		t.Errorf("exponent form: %v", got)
	}
}

// Suggestion 6: the texts shared by both tracks do not name the official
// track; they name the provider.
func TestSharedTextsNameNoTrack(t *testing.T) {
	call := callInfo{role: model.RoleTranslate, providerName: codexName, model: subModel, timeout: 240 * time.Second}
	for _, err := range []error{
		subTimeLimitError(call, 1, &attemptErr{kind: failTimeLimit, err: errors.New("still streaming")}),
		invalidRequestError(call, errors.New("the prompt is not valid UTF-8")),
	} {
		d := infoOf(err).Detail
		if strings.Contains(d, "套餐的") || strings.Contains(d, "ChatGPT 套餐") || !strings.Contains(d, "提供商「"+codexName+"」") {
			t.Errorf("%s: %q", codeOf(err), d)
		}
	}
	if q := codexPlanLimit(map[string]any{"provider": codexName}, codexName, responsesFailure{class: respClassPlanLimit, code: "insufficient_quota"}); codeOf(q) != CodeCodexQuotaExhausted ||
		!strings.Contains(infoOf(q).Detail, "没有给出恢复时间") || !strings.Contains(infoOf(q).Detail, "不会自动改用") {
		t.Errorf("quota %v", q)
	}
}

// fixedAnswer is an http.RoundTripper that answers every request with the
// same status, headers and body, without a connection.
type fixedAnswer struct {
	status int
	header http.Header
	body   string
}

func (f fixedAnswer) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		r.Body.Close()
	}
	return &http.Response{StatusCode: f.status, Header: f.header.Clone(), Body: io.NopCloser(strings.NewReader(f.body)), Request: r}, nil
}
