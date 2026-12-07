// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llmtest

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The fake Responses endpoint: reached in process with the real host name
// (no network) and over loopback, its scripted answers, its catalog and the
// recorded requests.

func respPost(t *testing.T, hc *http.Client, url string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Authorization", "Bearer tok_test_fake")
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// sseTypes reads a stream's event types from its data lines.
func sseTypes(t *testing.T, r io.Reader) []string {
	t.Helper()
	var types []string
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var ev struct {
			Type string `json:"type"`
		}
		if json.Unmarshal([]byte(data), &ev) != nil {
			t.Fatalf("not JSON: %.80s", data)
		}
		types = append(types, ev.Type)
	}
	return types
}

func TestResponsesServerModes(t *testing.T) {
	s := NewResponses(t)
	inProc := &http.Client{Transport: s.Transport()}
	const url = "https://api.openai.com/v1/responses" // in process: never dialled
	for _, tc := range []struct {
		a     ResponsesAnswer
		first string
		last  string
		n     int // events; 0 = do not check
	}{
		{ResponsesAnswer{}, "response.created", "response.completed", 0},
		{ResponsesAnswer{Mode: ResponsesChunked, Text: "abcd"}, "response.created", "response.completed", 4 + 4 + 3 + 1},
		{ResponsesAnswer{Mode: ResponsesIncomplete}, "response.created", "response.incomplete", 0},
		{ResponsesAnswer{Mode: ResponsesFailed, Code: "server_error"}, "response.created", "response.failed", 2},
		{ResponsesAnswer{Mode: ResponsesErrorEvent, Code: "rate_limit_exceeded"}, "response.created", "error", 2},
		{ResponsesAnswer{Mode: ResponsesNoUsage}, "response.created", "response.completed", 0},
		{ResponsesAnswer{Mode: ResponsesNoEnding}, "response.created", "response.output_item.done", 0},
		{ResponsesAnswer{Mode: ResponsesRaw, Raw: "data: {\"type\":\"x\"}\n\n"}, "x", "x", 1},
	} {
		s.Next(tc.a)
		resp := respPost(t, inProc, url)
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
			t.Fatalf("mode %d: %d %v", tc.a.Mode, resp.StatusCode, resp.Header)
		}
		types := sseTypes(t, resp.Body)
		resp.Body.Close()
		if len(types) == 0 || types[0] != tc.first || types[len(types)-1] != tc.last || tc.n > 0 && len(types) != tc.n {
			t.Errorf("mode %d: %v", tc.a.Mode, types)
		}
	}
	// Usage in response.completed, none with ResponsesNoUsage.
	s.Next(ResponsesAnswer{}, ResponsesAnswer{Mode: ResponsesNoUsage})
	for _, want := range []bool{true, false} {
		resp := respPost(t, inProc, url)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		last := string(b[strings.LastIndex(string(b), "data: "):])
		if strings.Contains(last, `"usage":{"input_tokens":1200`) != want {
			t.Errorf("usage %v: %s", want, last)
		}
	}
	// An HTTP error with the scripted headers.
	s.Next(ResponsesAnswer{Mode: ResponsesHTTPError, Status: 429, Body: `{"error":{"code":"x"}}`, Header: http.Header{"Retry-After": {"3"}}})
	resp := respPost(t, inProc, url)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 429 || string(b) != `{"error":{"code":"x"}}` || resp.Header.Get("Retry-After") != "3" {
		t.Errorf("http error: %d %s %v", resp.StatusCode, b, resp.Header)
	}
	// Over loopback the same.
	resp = respPost(t, &http.Client{}, s.URL+"/v1/responses")
	if types := sseTypes(t, resp.Body); len(types) == 0 || types[len(types)-1] != "response.completed" {
		t.Errorf("loopback: %v", types)
	}
	resp.Body.Close()

	hits := s.Hits()
	if len(hits) != 12 || hits[0].Path != "/v1/responses" || hits[0].Header.Get("Authorization") != "Bearer tok_test_fake" || string(hits[0].Body) != `{"model":"m"}` {
		t.Errorf("%d hits, first %+v", len(hits), hits[0])
	}
}

func TestResponsesServerModelsAndAuth(t *testing.T) {
	s := NewResponses(t)
	hc := &http.Client{Transport: s.Transport()}
	resp, err := hc.Get("https://api.openai.com/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != DefaultResponsesModels {
		t.Errorf("%d %s", resp.StatusCode, b)
	}
	s.RequireAuth("Bearer tok_test_right")
	s.Next(ResponsesAnswer{Text: "kept for the right token"})
	resp = respPost(t, hc, "https://api.openai.com/v1/responses")
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 401 || !strings.Contains(string(b), "detail") {
		t.Errorf("auth: %d %s", resp.StatusCode, b)
	}
	// The refused request did not use up the queued answer.
	req, _ := http.NewRequest(http.MethodPost, "https://api.openai.com/v1/responses", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer tok_test_right")
	resp, err = hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), "kept for the right token") {
		t.Errorf("queued answer lost: %.200s", b)
	}
}

// In process, a hanging answer ends when the request is cancelled — while
// waiting for the headers or reading the body — and closing the body stops
// the handler.
func TestResponsesServerInProcessCancel(t *testing.T) {
	s := NewResponses(t)
	hc := &http.Client{Transport: s.Transport()}
	s.Next(ResponsesAnswer{Mode: ResponsesHangHeaders}, ResponsesAnswer{Mode: ResponsesHang})
	for _, stage := range []string{"headers", "body"} {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.openai.com/v1/responses", strings.NewReader("{}"))
		start := time.Now()
		resp, err := hc.Do(req)
		if stage == "body" {
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
			t.Errorf("%s: %v after %s", stage, err, time.Since(start))
		}
		cancel()
	}
	// However the cancel and the handler's return interleave, a cancelled
	// body never ends with a clean EOF (review R101: the handler's own close
	// once won the race and the reader saw io.EOF).
	for i := range 200 {
		s.Next(ResponsesAnswer{Mode: ResponsesHang})
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(time.Duration(1+i%3)*time.Millisecond, cancel)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.openai.com/v1/responses", strings.NewReader("{}"))
		resp, err := hc.Do(req)
		if err == nil {
			_, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("round %d: %v", i, err)
		}
	}
	// The body closed early: the handler's writes fail and it returns.
	s.Next(ResponsesAnswer{Mode: ResponsesChunked, Text: strings.Repeat("x", 2000)})
	resp := respPost(t, hc, "https://api.openai.com/v1/responses")
	buf := make([]byte, 10)
	if _, err := io.ReadFull(resp.Body, buf); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if _, err := resp.Body.Read(buf); err == nil {
		t.Error("read after close")
	}
}
