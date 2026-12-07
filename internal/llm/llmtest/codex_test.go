// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llmtest

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func codexGet(t *testing.T, hc *http.Client, url string) (int, http.Header, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer tok_test_a")
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

func codexPost(t *testing.T, hc *http.Client, url, body string) (int, string) {
	t.Helper()
	resp, err := hc.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// The account endpoints answer as scripted, the responses and models
// endpoints as a ResponsesServer, every request recorded with its query —
// in process (never dialling chatgpt.com) and over the loopback server.
func TestCodexServerEndpoints(t *testing.T) {
	s := NewCodex(t)
	for _, base := range []string{"https://chatgpt.com/backend-api", s.URL + "/backend-api"} {
		hc := &http.Client{Transport: s.Transport()}
		if strings.HasPrefix(base, "http://") {
			hc = &http.Client{}
		}
		if st, _, b := codexGet(t, hc, base+"/wham/usage"); st != 200 || b != DefaultCodexUsage {
			t.Errorf("usage %d %s", st, b)
		}
		if st, _, b := codexGet(t, hc, base+"/wham/rate-limit-reset-credits"); st != 200 || b != DefaultCodexResetCredits {
			t.Errorf("credits %d %s", st, b)
		}
		if st, _, b := codexGet(t, hc, base+"/codex/models?client_version=1.2.3"); st != 200 || b != DefaultCodexModels {
			t.Errorf("models %d %s", st, b)
		}
		if st, b := codexPost(t, hc, base+"/codex/responses", `{}`); st != 200 || !strings.Contains(b, "response.completed") {
			t.Errorf("responses %d %.80s", st, b)
		}
	}
	hits := s.Hits()
	if len(hits) != 8 || hits[0].Host != "chatgpt.com" || hits[2].Query != "client_version=1.2.3" || hits[2].Path != "/backend-api/codex/models" {
		t.Errorf("hits %+v", hits)
	}
	s.SetUsage(WhamAnswer{Status: 401, Body: `{"detail":"no"}`, Header: http.Header{"X-Test": {"1"}}})
	if st, h, _ := codexGet(t, &http.Client{Transport: s.Transport()}, "https://chatgpt.com/backend-api/wham/usage"); st != 401 || h.Get("X-Test") != "1" {
		t.Errorf("scripted usage %d", st)
	}
}

// The default consume answer: reset for a new key, already_redeemed for one
// seen before (the same credit); a queued answer wins; no key is a 400.
func TestCodexServerConsume(t *testing.T) {
	s := NewCodex(t)
	hc := &http.Client{Transport: s.Transport()}
	url := "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume"
	read := func(b string) (code, credit string) {
		var r struct {
			Code   string `json:"code"`
			Credit struct {
				ID string `json:"id"`
			} `json:"credit"`
		}
		if err := json.Unmarshal([]byte(b), &r); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		return r.Code, r.Credit.ID
	}
	if st, b := codexPost(t, hc, url, `{"redeem_request_id":"k1","credit_id":"credit-2"}`); st != 200 {
		t.Fatal(st)
	} else if c, id := read(b); c != "reset" || id != "credit-2" {
		t.Errorf("first %s %s", c, id)
	}
	_, b := codexPost(t, hc, url, `{"redeem_request_id":"k1"}`)
	if c, id := read(b); c != "already_redeemed" || id != "credit-2" {
		t.Errorf("again %s %s", c, id)
	}
	s.NextConsume(WhamAnswer{Body: `{"code":"no_credit"}`})
	if _, b := codexPost(t, hc, url, `{"redeem_request_id":"k2"}`); b != `{"code":"no_credit"}` {
		t.Errorf("queued %s", b)
	}
	if st, _ := codexPost(t, hc, url, `{}`); st != 400 {
		t.Errorf("no key %d", st)
	}
	s.SetConsume(&WhamAnswer{Status: 503, Body: `{}`})
	if st, _ := codexPost(t, hc, url, `{"redeem_request_id":"k3"}`); st != 503 {
		t.Errorf("default %d", st)
	}
}

// An HTTP error answer keeps the Content-Type its Header names.
func TestResponsesHTTPErrorContentType(t *testing.T) {
	s := NewCodex(t)
	s.Next(ResponsesAnswer{Mode: ResponsesHTTPError, Status: 403, Body: "<html></html>", Header: http.Header{"Content-Type": {"text/html"}}},
		ResponsesAnswer{Mode: ResponsesHTTPError, Status: 400, Body: `{}`})
	hc := &http.Client{Transport: s.Transport()}
	for _, want := range []string{"text/html", "application/json"} {
		resp, err := hc.Post("https://chatgpt.com/backend-api/codex/responses", "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := resp.Header.Get("Content-Type"); got != want {
			t.Errorf("content type %q, want %q", got, want)
		}
	}
}

func TestCodexUsageLimitBody(t *testing.T) {
	if b := CodexUsageLimitBody(1764000000); !strings.Contains(b, `"resets_at":1764000000`) || !strings.Contains(b, `"type":"usage_limit_reached"`) {
		t.Errorf("%s", b)
	}
	if b := CodexUsageLimitBody(0); strings.Contains(b, "resets_at") {
		t.Errorf("%s", b)
	}
}
