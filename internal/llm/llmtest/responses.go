// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llmtest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// ResponsesServer is a fake Responses endpoint (internal/llm/responses*.go):
// POST …/responses answers with server-sent events as scripted, GET
// …/models with a model catalog. It runs on a loopback test server (URL)
// and, without any connection, in process (Transport), which streams: the
// answer's events reach the client as the handler writes them, so idle
// timeouts and cancellation behave as over a connection. With Transport the
// request's host is ignored, so a client may use the real endpoint's URL and
// never reach the network.
//
// Every request is recorded (Hits). Answers come from the queue (Next), else
// the default (SetDefault; ResponsesNormal at first).
type ResponsesServer struct {
	URL string

	srv       *httptest.Server
	done      chan struct{}
	closeOnce sync.Once

	mu                    sync.Mutex
	queue                 []ResponsesAnswer
	def                   ResponsesAnswer
	hits                  []ResponsesHit
	models                string
	modelsStatus          int
	requireAuth           string
	omitStreamContentType bool // Codex fake defaults to the observed headerless SSE response
}

// ResponsesMode is the kind of a scripted answer.
type ResponsesMode int

const (
	// ResponsesNormal: response.created, response.in_progress, the output
	// item and content part, the text in three output_text.delta events,
	// output_text.done, response.completed with the usage.
	ResponsesNormal ResponsesMode = iota
	// ResponsesChunked: the normal stream with one delta per rune, written
	// in pieces of ResponsesChunkBytes bytes (lines split across writes).
	ResponsesChunked
	// ResponsesIncomplete: the normal stream ending with response.incomplete
	// (incomplete_details.reason = Reason, default max_output_tokens) and
	// the usage.
	ResponsesIncomplete
	// ResponsesFailed: response.created, then response.failed with
	// response.error {code: Code, message} and the usage only when Usage is
	// set.
	ResponsesFailed
	// ResponsesErrorEvent: response.created, then an error event {code:
	// Code, message, param: Param}.
	ResponsesErrorEvent
	// ResponsesHTTPError: HTTP Status with Body (application/json).
	ResponsesHTTPError
	// ResponsesNoUsage: the normal stream whose response.completed has no
	// usage.
	ResponsesNoUsage
	// ResponsesLongLine: response.created, then a delta event whose data
	// line is ResponsesLongLineBytes long.
	ResponsesLongLine
	// ResponsesHang: the headers and response.created, then nothing until
	// the client hangs up (or the server closes).
	ResponsesHang
	// ResponsesHangHeaders: no headers until the client hangs up.
	ResponsesHangHeaders
	// ResponsesNoEnding: the normal stream without its response.completed.
	ResponsesNoEnding
	// ResponsesRaw: Raw is the stream, sent as it is.
	ResponsesRaw
)

// ResponsesChunkBytes is the size of the writes of ResponsesChunked.
const ResponsesChunkBytes = 7

// ResponsesLongLineBytes is the length of ResponsesLongLine's data line:
// longer than the client's line cap (1 MiB).
const ResponsesLongLineBytes = 1<<20 + 64

// ResponsesDefaultText is the text of a scripted answer without its own.
const ResponsesDefaultText = "llmtest: the answer of the Responses endpoint."

// ResponsesUsage is the usage a scripted answer reports.
type ResponsesUsage struct {
	Input, Cached, Output, Reasoning int64
}

// DefaultResponsesUsage is the usage of a scripted answer without its own.
var DefaultResponsesUsage = ResponsesUsage{Input: 1200, Cached: 400, Output: 300, Reasoning: 100}

// ResponsesAnswer is one scripted answer.
type ResponsesAnswer struct {
	Mode            ResponsesMode
	Text            string          // the answer ("" = ResponsesDefaultText)
	Usage           *ResponsesUsage // nil = DefaultResponsesUsage (ResponsesFailed: none)
	Reason          string          // ResponsesIncomplete
	Code            string          // ResponsesFailed, ResponsesErrorEvent
	Param           string          // ResponsesErrorEvent
	Status          int             // ResponsesHTTPError
	Body            string          // ResponsesHTTPError
	Raw             string          // ResponsesRaw
	Header          http.Header     // added to the answer's headers (any mode)
	OmitContentType bool            // stream answer without Content-Type, as observed on both endpoints
	// Gap: the wait before each event after the first (0 = none).
	Gap time.Duration
}

// ResponsesHit is one request as it arrived.
type ResponsesHit struct {
	Method, Path string
	Query        string // the raw query ("" = none)
	Host         string // the request's host (in process: the URL's, never dialled)
	Header       http.Header
	Body         []byte
}

// DefaultResponsesModels is the catalog of a new server: one listed model,
// one hidden.
const DefaultResponsesModels = `{"models":[` +
	`{"slug":"gpt-test-list","display_name":"GPT Test","visibility":"list"},` +
	`{"slug":"gpt-test-hidden","display_name":"GPT Hidden","visibility":"hide"}]}`

// NewResponses starts a ResponsesServer; it is closed by tb.Cleanup.
func NewResponses(tb testing.TB) *ResponsesServer {
	tb.Helper()
	s := newResponsesServer(DefaultResponsesModels)
	s.start(tb, s.handle)
	return s
}

// newResponsesServer is a ResponsesServer not started yet.
func newResponsesServer(models string) *ResponsesServer {
	return &ResponsesServer{done: make(chan struct{}), models: models, modelsStatus: http.StatusOK}
}

// start serves h on a loopback test server, closed by tb.Cleanup.
func (s *ResponsesServer) start(tb testing.TB, h http.HandlerFunc) {
	s.srv = httptest.NewServer(h)
	s.URL = s.srv.URL
	tb.Cleanup(s.Close)
}

// Close stops the server (idempotent); hanging answers return at once.
func (s *ResponsesServer) Close() {
	s.closeOnce.Do(func() {
		close(s.done)
		s.srv.CloseClientConnections()
		s.srv.Close()
	})
}

// Next queues answers for the next POST requests.
func (s *ResponsesServer) Next(a ...ResponsesAnswer) {
	s.mu.Lock()
	s.queue = append(s.queue, a...)
	s.mu.Unlock()
}

// SetDefault sets the answer of a POST request when the queue is empty.
func (s *ResponsesServer) SetDefault(a ResponsesAnswer) {
	s.mu.Lock()
	s.def = a
	s.mu.Unlock()
}

// SetModels sets the catalog's status and body (raw).
func (s *ResponsesServer) SetModels(status int, body string) {
	s.mu.Lock()
	s.modelsStatus, s.models = status, body
	s.mu.Unlock()
}

// RequireAuth answers a request whose Authorization header is not v with
// HTTP 401 {"detail": …}; "" = any.
func (s *ResponsesServer) RequireAuth(v string) {
	s.mu.Lock()
	s.requireAuth = v
	s.mu.Unlock()
}

// Hits returns the requests so far.
func (s *ResponsesServer) Hits() []ResponsesHit {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ResponsesHit(nil), s.hits...)
}

func (s *ResponsesServer) handle(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.admit(w, r); !ok {
		return
	}
	s.route(w, r)
}

// admit records the request and answers HTTP 401 when RequireAuth is set
// and its Authorization differs; ok false = answered. body is the
// request's body.
func (s *ResponsesServer) admit(w http.ResponseWriter, r *http.Request) (body []byte, ok bool) {
	body, _ = io.ReadAll(io.LimitReader(r.Body, 64<<20))
	s.mu.Lock()
	s.hits = append(s.hits, ResponsesHit{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Host: r.Host, Header: r.Header.Clone(), Body: body})
	auth := s.requireAuth
	s.mu.Unlock()
	if auth != "" && r.Header.Get("Authorization") != auth {
		writeJSON(w, http.StatusUnauthorized, `{"detail":"llmtest: not signed in"}`)
		return body, false
	}
	return body, true
}

// route answers an admitted request: the catalog, a scripted answer, or 404.
func (s *ResponsesServer) route(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	models, modelsStatus := s.models, s.modelsStatus
	s.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models"):
		writeJSON(w, modelsStatus, models)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/responses"):
		s.mu.Lock()
		a := s.def
		if len(s.queue) > 0 {
			a, s.queue = s.queue[0], s.queue[1:]
		}
		s.mu.Unlock()
		s.answer(w, r, a)
	default:
		writeJSON(w, http.StatusNotFound, `{"error":{"code":"not_found","message":"llmtest: no such endpoint"}}`)
	}
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// ResponsesSSE returns the stream of a normal answer with text and usage
// (nil = no usage in response.completed).
func ResponsesSSE(text string, u *ResponsesUsage) string {
	return string(encodeResponsesEvents(responsesEvents(text, u, 3)))
}

// responsesEvent is one event: its type and its data (the type is added).
type responsesEvent struct {
	typ  string
	data map[string]any
}

func usageJSON(u *ResponsesUsage) any {
	if u == nil {
		return nil
	}
	return map[string]any{
		"input_tokens":          u.Input,
		"input_tokens_details":  map[string]any{"cached_tokens": u.Cached},
		"output_tokens":         u.Output,
		"output_tokens_details": map[string]any{"reasoning_tokens": u.Reasoning},
		"total_tokens":          u.Input + u.Output,
	}
}

// responsesEvents is the normal stream of text split into n deltas, ending
// with response.completed (with usage u unless nil).
func responsesEvents(text string, u *ResponsesUsage, n int) []responsesEvent {
	const id, item = "resp_llmtest", "msg_llmtest"
	resp := func(status string, extra map[string]any) map[string]any {
		m := map[string]any{"id": id, "object": "response", "status": status, "model": "gpt-test-list", "usage": nil}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	msg := func(status string, content []any) map[string]any {
		return map[string]any{"id": item, "type": "message", "role": "assistant", "status": status, "content": content}
	}
	part := map[string]any{"type": "output_text", "text": text, "annotations": []any{}}
	evs := []responsesEvent{
		{"response.created", map[string]any{"response": resp("in_progress", nil)}},
		{"response.in_progress", map[string]any{"response": resp("in_progress", nil)}},
		{"response.output_item.added", map[string]any{"output_index": 0, "item": msg("in_progress", []any{})}},
		{"response.content_part.added", map[string]any{"item_id": item, "output_index": 0, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}}},
	}
	for _, c := range chunks(text, n) {
		evs = append(evs, responsesEvent{"response.output_text.delta",
			map[string]any{"item_id": item, "output_index": 0, "content_index": 0, "delta": c}})
	}
	evs = append(evs,
		responsesEvent{"response.output_text.done", map[string]any{"item_id": item, "output_index": 0, "content_index": 0, "text": text}},
		responsesEvent{"response.content_part.done", map[string]any{"item_id": item, "output_index": 0, "content_index": 0, "part": part}},
		responsesEvent{"response.output_item.done", map[string]any{"output_index": 0, "item": msg("completed", []any{part})}},
	)
	final := resp("completed", map[string]any{"output": []any{msg("completed", []any{part})}})
	if u != nil {
		final["usage"] = usageJSON(u)
	} else {
		delete(final, "usage")
	}
	return append(evs, responsesEvent{"response.completed", map[string]any{"response": final}})
}

func encodeResponsesEvents(evs []responsesEvent) []byte {
	var b bytes.Buffer
	for i, ev := range evs {
		b.Write(encodeResponsesEventAt(ev, i))
	}
	return b.Bytes()
}

// answer writes the scripted answer a.
func (s *ResponsesServer) answer(w http.ResponseWriter, r *http.Request, a ResponsesAnswer) {
	hang := func() {
		select {
		case <-r.Context().Done():
		case <-s.done:
		case <-time.After(time.Minute):
		}
	}
	for k, v := range a.Header {
		w.Header()[k] = append([]string(nil), v...)
	}
	text := a.Text
	if text == "" {
		text = ResponsesDefaultText
	}
	usage := a.Usage
	if usage == nil && a.Mode != ResponsesFailed {
		u := DefaultResponsesUsage
		usage = &u
	}
	switch a.Mode {
	case ResponsesHangHeaders:
		hang()
		return
	case ResponsesHTTPError:
		// application/json unless the answer's Header names another type
		// (an HTML page of a proxy, say).
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(a.Status)
		_, _ = io.WriteString(w, a.Body)
		return
	}
	var stream []byte
	n := 3
	if a.Mode == ResponsesChunked {
		n = len([]rune(text))
	}
	evs := responsesEvents(text, usage, n)
	switch a.Mode {
	case ResponsesIncomplete:
		reason := a.Reason
		if reason == "" {
			reason = "max_output_tokens"
		}
		final := evs[len(evs)-1].data["response"].(map[string]any)
		final["status"] = "incomplete"
		final["incomplete_details"] = map[string]any{"reason": reason}
		evs[len(evs)-1].typ = "response.incomplete"
	case ResponsesFailed:
		final := map[string]any{"id": "resp_llmtest", "object": "response", "status": "failed",
			"error": map[string]any{"code": a.Code, "message": "llmtest: the request failed"}}
		if usage != nil {
			final["usage"] = usageJSON(usage)
		}
		evs = []responsesEvent{evs[0], {"response.failed", map[string]any{"response": final}}}
	case ResponsesErrorEvent:
		evs = []responsesEvent{evs[0], {"error", map[string]any{"code": a.Code, "message": "llmtest: an error event", "param": a.Param}}}
	case ResponsesNoUsage:
		delete(evs[len(evs)-1].data["response"].(map[string]any), "usage")
	case ResponsesNoEnding:
		evs = evs[:len(evs)-1]
	case ResponsesHang:
		evs = evs[:1]
	case ResponsesLongLine:
		evs = evs[:1]
	}
	if a.Mode == ResponsesRaw {
		stream = []byte(a.Raw)
	}
	rc := http.NewResponseController(w)
	if a.OmitContentType || (s.omitStreamContentType && a.Header.Get("Content-Type") == "") {
		w.Header().Del("Content-Type")
	} else {
		w.Header().Set("Content-Type", "text/event-stream")
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Request-Id", "req_llmtest_responses")
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()
	write := func(b []byte) bool {
		if a.Mode == ResponsesChunked {
			for len(b) > 0 {
				k := min(ResponsesChunkBytes, len(b))
				if _, err := w.Write(b[:k]); err != nil {
					return false
				}
				_ = rc.Flush()
				b = b[k:]
			}
			return true
		}
		if _, err := w.Write(b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	if stream != nil {
		write(stream)
		return
	}
	for i, ev := range evs {
		if i > 0 && a.Gap > 0 {
			select {
			case <-time.After(a.Gap):
			case <-r.Context().Done():
				return
			case <-s.done:
				return
			}
		}
		if !write(encodeResponsesEventAt(ev, i)) {
			return
		}
	}
	switch a.Mode {
	case ResponsesLongLine:
		line := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"" + strings.Repeat("L", ResponsesLongLineBytes) + "\"}\n\n"
		write([]byte("event: response.output_text.delta\n" + line))
	case ResponsesHang:
		hang()
	}
}

func encodeResponsesEventAt(ev responsesEvent, seq int) []byte {
	ev.data["type"] = ev.typ
	ev.data["sequence_number"] = seq
	d, _ := json.Marshal(ev.data)
	return []byte(fmt.Sprintf("event: %s\ndata: %s\n\n", ev.typ, d))
}

// ---------- in process ----------

// Transport returns an http.RoundTripper that answers every request with the
// server's handler, without a connection: the handler runs in its own
// goroutine and writes into a pipe the response body reads, so the answer
// streams. The request's host is ignored. Cancelling the request ends the
// wait for the headers and the read of the body with the context's error, as
// over a connection; closing the body ends the handler's writes.
func (s *ResponsesServer) Transport() http.RoundTripper { return responsesInProcess{s: s, h: s.handle} }

// responsesInProcess answers with h; s is the server whose Close ends a
// hanging answer.
type responsesInProcess struct {
	s *ResponsesServer
	h http.HandlerFunc
}

func (p responsesInProcess) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		req.Body.Close() // a RoundTripper always closes the body
	}
	ctx := req.Context()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sr := req.Clone(ctx)
	sr.Body = io.NopCloser(bytes.NewReader(body))
	sr.RequestURI = req.URL.RequestURI()
	sr.RemoteAddr = "127.0.0.1:1"
	sr.Proto, sr.ProtoMajor, sr.ProtoMinor = "HTTP/1.1", 1, 1
	if sr.Host == "" {
		sr.Host = req.URL.Host
	}
	pr, pw := io.Pipe()
	w := &pipeResponse{header: http.Header{}, pw: pw, ready: make(chan struct{})}
	go func() {
		defer func() {
			w.WriteHeader(http.StatusOK) // a handler that wrote nothing: 200, empty
			// A handler that returned because the request was cancelled ends
			// the body with the context's error, never a clean EOF: it may
			// get here before the AfterFunc below (review R101).
			if err := ctx.Err(); err != nil {
				pw.CloseWithError(err)
			} else {
				pw.Close()
			}
		}()
		p.h(w, sr)
	}()
	// A cancel ends the body's reads with the context's error (the writer's
	// error is what the reader sees; the first close of either side stays).
	stop := context.AfterFunc(ctx, func() { pw.CloseWithError(ctx.Err()) })
	select {
	case <-w.ready:
	case <-ctx.Done():
		stop()
		pr.CloseWithError(ctx.Err())
		return nil, ctx.Err()
	}
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", w.status, http.StatusText(w.status)),
		StatusCode:    w.status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        w.sent,
		Body:          &pipeBody{r: pr, stop: stop},
		ContentLength: -1,
		Request:       req,
	}, nil
}

// pipeResponse is the http.ResponseWriter of an in-process answer.
type pipeResponse struct {
	header http.Header
	pw     *io.PipeWriter
	once   sync.Once
	ready  chan struct{} // closed when the headers are written
	status int
	sent   http.Header // the headers as written
}

func (w *pipeResponse) Header() http.Header { return w.header }

func (w *pipeResponse) WriteHeader(code int) {
	w.once.Do(func() {
		w.status, w.sent = code, w.header.Clone()
		close(w.ready)
	})
}

func (w *pipeResponse) Write(b []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.pw.Write(b)
}

// Flush: every write already reaches the reader.
func (w *pipeResponse) Flush() {}

type pipeBody struct {
	r    *io.PipeReader
	stop func() bool
}

func (b *pipeBody) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b *pipeBody) Close() error {
	b.stop()
	return b.r.Close()
}
