// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llmtest

import (
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"
)

// CodexServer is a fake of the Codex-compatible endpoints under
// https://chatgpt.com/backend-api (internal/llm/responses_codex.go,
// internal/codexusage): the ResponsesServer's scripted answers for POST
// …/codex/responses and its catalog for GET …/codex/models (here
// DefaultCodexModels at first), and the account endpoints:
//
//	GET  …/wham/usage                                SetUsage (DefaultCodexUsage at first)
//	GET  …/wham/rate-limit-reset-credits             SetResetCredits (DefaultCodexResetCredits)
//	POST …/wham/rate-limit-reset-credits/consume     NextConsume / SetConsume; by default
//	                                                 {"code":"reset"} for a new redeem_request_id,
//	                                                 already_redeemed for one seen before
//
// Every request is recorded (Hits, with its query); RequireAuth holds for
// all of them. Like ResponsesServer it runs on a loopback test server (URL)
// and in process (Transport), which never dials the request's host.
type CodexServer struct {
	*ResponsesServer

	cmu      sync.Mutex
	usage    WhamAnswer
	credits  WhamAnswer
	consumeQ []WhamAnswer
	consume  *WhamAnswer
	redeemed map[string]string // redeem_request_id → credit id
}

// WhamAnswer is a scripted answer of an account endpoint.
type WhamAnswer struct {
	Status int    // 0 = 200
	Body   string // as sent
	Header http.Header
}

// DefaultCodexModels is a CodexServer's first catalog: listed models whose
// priority is not their order in the list, one hidden, levels that do not go
// on the wire ("ultra", "persistent"), one model without a priority.
const DefaultCodexModels = `{"models":[` +
	`{"slug":"gpt-test-codex","display_name":"GPT Test Codex","visibility":"list","priority":2,"default_reasoning_level":"low",` +
	`"supported_reasoning_levels":[{"effort":"low","description":"llmtest"},{"effort":"medium"},{"effort":"high"},{"effort":"ultra"}],` +
	`"context_window":272000,"upgrade":null,"use_responses_lite":true},` +
	`{"slug":"gpt-test-hidden","display_name":"GPT Hidden","visibility":"hide","priority":0},` +
	`{"slug":"gpt-test-first","display_name":"GPT Test First","visibility":"list","priority":1,"default_reasoning_level":"medium",` +
	`"supported_reasoning_levels":[{"effort":"minimal"},{"effort":"medium"},{"effort":"persistent"}],"context_window":500000},` +
	`{"slug":"gpt-test-noprio","display_name":"No Priority","visibility":"list"}]}`

// DefaultCodexUsage is a CodexServer's first /wham/usage answer.
const DefaultCodexUsage = `{"plan_type":"plus","rate_limit":{"allowed":true,"limit_reached":false,` +
	`"primary_window":{"used_percent":12,"limit_window_seconds":18000,"reset_after_seconds":9000,"reset_at":1764000000},` +
	`"secondary_window":{"used_percent":40,"limit_window_seconds":604800,"reset_after_seconds":99999,"reset_at":1764500000}},` +
	`"credits":{"has_credits":false,"unlimited":false,"balance":"0"},"rate_limit_reset_credits":{"available_count":2}}`

// DefaultCodexResetCredits is a CodexServer's first credits list.
const DefaultCodexResetCredits = `{"credits":[` +
	`{"id":"credit-1","reset_type":"codex_rate_limits","status":"available","granted_at":"2026-06-17T00:00:00Z",` +
	`"expires_at":"2026-07-17T00:00:00Z","title":"Full reset","description":"llmtest"},` +
	`{"id":"credit-2","reset_type":"codex_rate_limits","status":"available","granted_at":"2026-06-18T00:00:00Z","expires_at":null}],` +
	`"available_count":2,"total_earned_count":4}`

// CodexUsageLimitBody is the error body of a used-up plan (HTTP 429), with
// the reset time resetsAt (Unix seconds; 0 = none given).
func CodexUsageLimitBody(resetsAt int64) string {
	e := map[string]any{"type": "usage_limit_reached", "plan_type": "plus", "limit_window_minutes": 300}
	if resetsAt > 0 {
		e["resets_at"] = resetsAt
	}
	b, _ := json.Marshal(map[string]any{"error": e})
	return string(b)
}

// NewCodex starts a CodexServer; it is closed by tb.Cleanup.
func NewCodex(tb testing.TB) *CodexServer {
	tb.Helper()
	c := &CodexServer{ResponsesServer: newResponsesServer(DefaultCodexModels),
		usage: WhamAnswer{Body: DefaultCodexUsage}, credits: WhamAnswer{Body: DefaultCodexResetCredits}, redeemed: map[string]string{}}
	c.omitStreamContentType = true
	c.start(tb, c.handle)
	return c
}

// Transport is ResponsesServer.Transport for all the Codex endpoints.
func (c *CodexServer) Transport() http.RoundTripper {
	return responsesInProcess{s: c.ResponsesServer, h: c.handle}
}

// SetUsage sets the answer of GET …/wham/usage.
func (c *CodexServer) SetUsage(a WhamAnswer) {
	c.cmu.Lock()
	c.usage = a
	c.cmu.Unlock()
}

// SetResetCredits sets the answer of GET …/wham/rate-limit-reset-credits.
func (c *CodexServer) SetResetCredits(a WhamAnswer) {
	c.cmu.Lock()
	c.credits = a
	c.cmu.Unlock()
}

// NextConsume queues answers for the next consume requests.
func (c *CodexServer) NextConsume(a ...WhamAnswer) {
	c.cmu.Lock()
	c.consumeQ = append(c.consumeQ, a...)
	c.cmu.Unlock()
}

// SetConsume sets the answer of a consume request when the queue is empty
// (nil = the default: reset, or already_redeemed for a key seen before).
func (c *CodexServer) SetConsume(a *WhamAnswer) {
	c.cmu.Lock()
	c.consume = a
	c.cmu.Unlock()
}

const (
	codexUsagePath   = "/backend-api/wham/usage"
	codexCreditsPath = "/backend-api/wham/rate-limit-reset-credits"
	codexConsumePath = "/backend-api/wham/rate-limit-reset-credits/consume"
)

func (c *CodexServer) handle(w http.ResponseWriter, r *http.Request) {
	body, ok := c.admit(w, r)
	if !ok {
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == codexUsagePath:
		c.cmu.Lock()
		a := c.usage
		c.cmu.Unlock()
		writeWham(w, a)
	case r.Method == http.MethodGet && r.URL.Path == codexCreditsPath:
		c.cmu.Lock()
		a := c.credits
		c.cmu.Unlock()
		writeWham(w, a)
	case r.Method == http.MethodPost && r.URL.Path == codexConsumePath:
		writeWham(w, c.consumeAnswer(body))
	default:
		c.route(w, r)
	}
}

// consumeAnswer is the scripted answer of a consume request, or the
// default one.
func (c *CodexServer) consumeAnswer(body []byte) WhamAnswer {
	c.cmu.Lock()
	defer c.cmu.Unlock()
	if len(c.consumeQ) > 0 {
		a := c.consumeQ[0]
		c.consumeQ = c.consumeQ[1:]
		return a
	}
	if c.consume != nil {
		return *c.consume
	}
	var req struct {
		Key    string `json:"redeem_request_id"`
		Credit string `json:"credit_id"`
	}
	if json.Unmarshal(body, &req) != nil || req.Key == "" {
		return WhamAnswer{Status: http.StatusBadRequest, Body: `{"error":{"code":"invalid_request","message":"llmtest: no redeem_request_id"}}`}
	}
	code := "reset"
	if prev, seen := c.redeemed[req.Key]; seen {
		code, req.Credit = "already_redeemed", prev
	} else {
		if req.Credit == "" {
			req.Credit = "credit-1"
		}
		c.redeemed[req.Key] = req.Credit
	}
	b, _ := json.Marshal(map[string]any{"code": code, "credit": map[string]any{"id": req.Credit}, "windows_reset": 2})
	return WhamAnswer{Body: string(b)}
}

func writeWham(w http.ResponseWriter, a WhamAnswer) {
	for k, v := range a.Header {
		w.Header()[k] = append([]string(nil), v...)
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	status := a.Status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, a.Body)
}
