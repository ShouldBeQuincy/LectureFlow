// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"lectureflow/internal/llm/llmtest"
)

// The request of the Responses adapter (responses.go): the official
// dialect's body, byte for byte (testdata/responses/*.golden, written by
// hand from the documented shape and never regenerated: a difference is a
// regression), its headers, and what it refuses.

// respTestToken is the fake sign-in of these tests (no real token).
const respTestToken = "Bearer tok_test_responses_0001"

// respSystem / respUser: a prompt with the characters an encoder could
// change: < > & quotes, a newline, a tab, trailing spaces, CJK.
const (
	respSystem = "SYS PREFIX <rules> & \"quotes\"\n第二行\ttab  "
	respUser   = "USER PART <b>"
	respSchema = `{"type": "object", "properties": {"ok": {"type": "boolean"}}, "required": ["ok"], "additionalProperties": false}`
)

func respAuth(context.Context) (http.Header, error) {
	return http.Header{"Authorization": {respTestToken}}, nil
}

// respInvalidHost: the tests' dialect points here, so that with an ordinary
// http.Client it could never reach the network; tests that need the real
// host name use respOfficial, through a fake server's Transport only.
const respInvalidHost = "responses.invalid"

// respDialect is the official dialect with the test sign-in and fields, on
// respInvalidHost.
func respDialect(fields responsesFields) *responsesDialect {
	d := respOfficial(fields)
	d.url = "https://" + respInvalidHost + "/v1/responses"
	d.modelsURL = "https://" + respInvalidHost + "/v1/models"
	return d
}

// respOfficial is the official dialect as it is, with the test sign-in:
// use it only with llmtest.ResponsesServer.Transport.
func respOfficial(fields responsesFields) *responsesDialect {
	return newOfficialResponsesDialect(respAuth, fields)
}

func respGolden(t *testing.T, name string, body []byte) {
	t.Helper()
	want, err := os.ReadFile(filepath.Join("testdata", "responses", name))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(body) + "\n"; got != string(want) {
		t.Errorf("%s differs:\n got  %s\n want %s", name, got, want)
	}
}

func TestResponsesOfficialBodyGolden(t *testing.T) {
	for _, tc := range []struct {
		golden  string
		fields  responsesFields
		req     responsesRequest
		dropped []string
	}{
		{"official_default.golden", responsesFields{}, responsesRequest{}, nil},
		{"official_effort.golden", responsesFields{reasoning: true}, responsesRequest{effort: "low"}, nil},
		{"official_schema.golden", responsesFields{textFormat: true},
			responsesRequest{format: &responsesFormat{schema: json.RawMessage(respSchema), strict: true}}, nil},
		// The capabilities off (the official default): the fields asked for are
		// left out, the body is the default one, the caller learns which.
		{"official_default.golden", responsesFields{}, responsesRequest{effort: "low"}, []string{droppedReasoning}},
		{"official_default.golden", responsesFields{},
			responsesRequest{effort: "high", format: &responsesFormat{schema: json.RawMessage(respSchema)}},
			[]string{droppedReasoning, droppedTextFormat}},
		{"official_effort.golden", responsesFields{reasoning: true},
			responsesRequest{effort: "low", format: &responsesFormat{schema: json.RawMessage(respSchema)}}, []string{droppedTextFormat}},
	} {
		r := tc.req
		r.model, r.instructions, r.input = "gpt-test-list", respSystem, respUser
		body, dropped, err := respDialect(tc.fields).buildBody(r)
		if err != nil {
			t.Fatalf("%s: %v", tc.golden, err)
		}
		respGolden(t, tc.golden, body)
		if !slices.Equal(dropped, tc.dropped) {
			t.Errorf("%s: dropped %v, want %v", tc.golden, dropped, tc.dropped)
		}
	}
}

// The prompt arrives as it was given, byte for byte, whatever it holds.
func TestResponsesPromptByteForByte(t *testing.T) {
	d := respDialect(responsesFields{reasoning: true, textFormat: true})
	for _, sys := range []string{respSystem, "  leading and trailing \r\n", "   <script>&amp;</script> \x00 \x1f", strings.Repeat("长", 5000)} {
		body, _, err := d.buildBody(responsesRequest{model: "m", instructions: sys, input: sys + "!"})
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Instructions string `json:"instructions"`
			Input        []struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if got.Instructions != sys || len(got.Input) != 1 || len(got.Input[0].Content) != 1 || got.Input[0].Content[0].Text != sys+"!" {
			t.Errorf("prompt %.20q changed: %.60q", sys, got.Instructions)
		}
	}
}

// responsesUnsupported: the fields the official documentation lists as not
// supported (siwc-official-notes 3).
var responsesUnsupported = []string{"background", "conversation", "max_output_tokens", "max_tool_calls", "metadata",
	"moderation", "multi_agent", "prompt", "prompt_cache_retention", "safety_identifier", "temperature",
	"top_logprobs", "top_p", "truncation", "user", "previous_response_id", "tools", "include", "prompt_cache_key"}

// keysOf collects every object key of a JSON value, at any depth, except
// inside a schema (whose property names are the caller's).
func keysOf(v any, into map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		for k, vv := range x {
			into[k] = true
			if k != "schema" {
				keysOf(vv, into)
			}
		}
	case []any:
		for _, vv := range x {
			keysOf(vv, into)
		}
	}
}

func TestResponsesOfficialBodyFields(t *testing.T) {
	allowedTop := map[string]bool{"model": true, "instructions": true, "input": true, "stream": true, "store": true, "reasoning": true, "text": true}
	for _, fields := range []responsesFields{{}, {reasoning: true}, {textFormat: true}, {true, true}} {
		for _, r := range []responsesRequest{
			{model: "m", instructions: "s", input: "u"},
			{model: "m", instructions: "s", input: "u", effort: "xhigh", format: &responsesFormat{schema: json.RawMessage(respSchema), name: "x_1", strict: false}},
			{model: "m", input: "u"},
		} {
			body, _, err := respDialect(fields).buildBody(r)
			if err != nil {
				t.Fatal(err)
			}
			var top map[string]any
			if err := json.Unmarshal(body, &top); err != nil {
				t.Fatal(err)
			}
			for k := range top {
				if !allowedTop[k] {
					t.Errorf("fields %+v: top-level field %q", fields, k)
				}
			}
			if top["stream"] != true || top["store"] != false {
				t.Errorf("stream %v store %v", top["stream"], top["store"])
			}
			if _, ok := top["reasoning"]; ok != (fields.reasoning && r.effort != "") {
				t.Errorf("fields %+v effort %q: reasoning sent %v", fields, r.effort, ok)
			}
			if _, ok := top["text"]; ok != (fields.textFormat && r.format != nil) {
				t.Errorf("fields %+v: text sent %v", fields, ok)
			}
			if _, ok := top["instructions"]; ok != (r.instructions != "") {
				t.Errorf("instructions sent %v for %q", ok, r.instructions)
			}
			keys := map[string]bool{}
			keysOf(top, keys)
			for _, k := range responsesUnsupported {
				if keys[k] {
					t.Errorf("fields %+v: unsupported field %q sent", fields, k)
				}
			}
			// No message with the system role: system text goes in instructions.
			if strings.Contains(string(body), `"role":"system"`) || strings.Contains(string(body), `"role":"developer"`) {
				t.Errorf("a system or developer message: %s", body)
			}
		}
	}
}

func TestResponsesBodyRefusals(t *testing.T) {
	d := respDialect(responsesFields{reasoning: true, textFormat: true})
	for name, r := range map[string]responsesRequest{
		"no model":              {model: " ", input: "u"},
		"invalid UTF-8 system":  {model: "m", instructions: "a\xffb", input: "u"},
		"invalid UTF-8 user":    {model: "m", input: "\xc3"},
		"effort with a space":   {model: "m", input: "u", effort: "very high"},
		"effort too long":       {model: "m", input: "u", effort: strings.Repeat("x", 33)},
		"schema not an object":  {model: "m", input: "u", format: &responsesFormat{schema: json.RawMessage(`["x"]`)}},
		"schema not JSON":       {model: "m", input: "u", format: &responsesFormat{schema: json.RawMessage(`{"a":`)}},
		"schema empty":          {model: "m", input: "u", format: &responsesFormat{}},
		"schema name not ident": {model: "m", input: "u", format: &responsesFormat{name: "a b", schema: json.RawMessage(`{}`)}},
	} {
		if body, _, err := d.buildBody(r); err == nil {
			t.Errorf("%s: built %s", name, body)
		}
	}
	// A refused effort or schema is refused even when the capability is off.
	if _, _, err := respDialect(responsesFields{}).buildBody(responsesRequest{model: "m", input: "u", effort: "a b"}); err == nil {
		t.Error("a bad effort passed with reasoning off")
	}
}

// The official dialect sends Authorization (the caller's) and Content-Type,
// nothing else; any other header from the caller, a missing Authorization
// or an empty value fails before anything is sent, and the error never
// quotes a value.
func TestResponsesOfficialHeaders(t *testing.T) {
	srv := llmtest.NewResponses(t)
	hc := &http.Client{Transport: srv.Transport()} // in process: the real host name is never dialled
	d := respOfficial(responsesFields{})
	body, _, err := d.buildBody(responsesRequest{model: "gpt-test-list", instructions: respSystem, input: respUser})
	if err != nil {
		t.Fatal(err)
	}
	out, err := d.send(context.Background(), hc, body, responsesSendOptions{})
	if err != nil || out.aerr != nil {
		t.Fatalf("err %v aerr %+v", err, out.aerr)
	}
	hits := srv.Hits()
	if len(hits) != 1 {
		t.Fatalf("%d requests", len(hits))
	}
	h := hits[0]
	want := http.Header{"Authorization": {respTestToken}, "Content-Type": {"application/json"}}
	if h.Method != http.MethodPost || h.Host != "api.openai.com" || h.Path != "/v1/responses" || !reflect.DeepEqual(h.Header, want) {
		t.Errorf("request %s %s%s %v", h.Method, h.Host, h.Path, h.Header)
	}
	if string(h.Body) != string(body) {
		t.Errorf("body sent %s", h.Body)
	}

	for name, hdr := range map[string]http.Header{
		"another header":     {"Authorization": {respTestToken}, "Chatgpt-Account-Id": {"acct_test_secret"}},
		"a user agent":       {"Authorization": {respTestToken}, "User-Agent": {"ua_test_secret"}},
		"content type twice": {"Authorization": {respTestToken}, "Content-Type": {"text/plain_secret"}},
		"no authorization":   {},
		"empty value":        {"Authorization": {""}},
		"two values":         {"Authorization": {respTestToken, "Bearer tok_test_secret"}},
	} {
		d := newOfficialResponsesDialect(func(context.Context) (http.Header, error) { return hdr, nil }, responsesFields{})
		_, err := d.send(context.Background(), hc, body, responsesSendOptions{})
		if err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "tok_test") {
			t.Errorf("%s: err %v", name, err)
		}
	}
	if n := len(srv.Hits()); n != 1 {
		t.Errorf("%d requests sent, want the first only", n)
	}
	// The caller's failure to give a token is its error, nothing is sent.
	errSignIn := errors.New("not signed in")
	d = newOfficialResponsesDialect(func(context.Context) (http.Header, error) { return nil, errSignIn }, responsesFields{})
	if _, err := d.send(context.Background(), hc, body, responsesSendOptions{}); !errors.Is(err, errSignIn) || len(srv.Hits()) != 1 {
		t.Errorf("err %v", err)
	}
	// The catalog is a GET: Authorization only.
	if _, _, err := respOfficial(responsesFields{}).fetchModels(context.Background(), hc); err != nil {
		t.Fatal(err)
	}
	hits = srv.Hits()
	if g := hits[len(hits)-1]; g.Method != http.MethodGet || g.Host != "api.openai.com" || g.Path != "/v1/models" ||
		!reflect.DeepEqual(g.Header, http.Header{"Authorization": {respTestToken}}) {
		t.Errorf("catalog request %s %s%s %v", g.Method, g.Host, g.Path, g.Header)
	}
	// The tests' own dialect points at a host that cannot resolve.
	if _, err := respDialect(responsesFields{}).send(context.Background(), hc, body, responsesSendOptions{}); err != nil {
		t.Fatal(err)
	}
	hits = srv.Hits()
	if g := hits[len(hits)-1]; g.Host != respInvalidHost {
		t.Errorf("test dialect host %s", g.Host)
	}
}

// Over a real (loopback) connection the transport adds its own headers;
// the dialect's are still the two.
func TestResponsesOfficialHeadersOverConnection(t *testing.T) {
	srv := llmtest.NewResponses(t)
	d := respDialect(responsesFields{})
	d.url = srv.URL + "/v1/responses"
	body, _, _ := d.buildBody(responsesRequest{model: "gpt-test-list", input: respUser})
	out, err := d.send(context.Background(), &http.Client{}, body, responsesSendOptions{})
	if err != nil || out.aerr != nil {
		t.Fatalf("err %v aerr %+v", err, out.aerr)
	}
	h := srv.Hits()[0].Header.Clone()
	for _, k := range []string{"User-Agent", "Accept-Encoding", "Content-Length"} {
		h.Del(k)
	}
	if want := (http.Header{"Authorization": {respTestToken}, "Content-Type": {"application/json"}}); !reflect.DeepEqual(h, want) {
		t.Errorf("headers %v", h)
	}
}

func TestResponsesUsageMapping(t *testing.T) {
	i64 := func(n int64) *int64 { return &n }
	for name, tc := range map[string]struct {
		raw          string
		res          Result
		reasoning    *int64
		missing      bool
		inconsistent bool
	}{
		"full": {`{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":10,"output_tokens_details":{"reasoning_tokens":5},"total_tokens":110}`,
			Result{PromptTokens: 100, CacheHitTokens: 40, CompletionTokens: 10}, i64(5), false, false},
		"no details":            {`{"input_tokens":7,"output_tokens":3}`, Result{PromptTokens: 7, CompletionTokens: 3}, nil, false, false},
		"zeros are counts":      {`{"input_tokens":0,"output_tokens":0}`, Result{}, nil, false, false},
		"details of other type": {`{"input_tokens":7,"output_tokens":3,"input_tokens_details":"x","output_tokens_details":[1]}`, Result{PromptTokens: 7, CompletionTokens: 3}, nil, false, false},
		"cached not a number":   {`{"input_tokens":7,"output_tokens":3,"input_tokens_details":{"cached_tokens":"4"}}`, Result{PromptTokens: 7, CompletionTokens: 3}, nil, false, false},
		"cached null":           {`{"input_tokens":7,"output_tokens":3,"input_tokens_details":{"cached_tokens":null}}`, Result{PromptTokens: 7, CompletionTokens: 3}, nil, false, false},
		"reasoning null":        {`{"input_tokens":7,"output_tokens":3,"output_tokens_details":{"reasoning_tokens":null}}`, Result{PromptTokens: 7, CompletionTokens: 3}, nil, false, false},
		// cached above input: cut to it and reported
		"cached above input": {`{"input_tokens":7,"output_tokens":3,"input_tokens_details":{"cached_tokens":999}}`, Result{PromptTokens: 7, CacheHitTokens: 7, CompletionTokens: 3}, nil, false, true},
		"cached equal input": {`{"input_tokens":7,"output_tokens":3,"input_tokens_details":{"cached_tokens":7}}`, Result{PromptTokens: 7, CacheHitTokens: 7, CompletionTokens: 3}, nil, false, false},
		"absent":             {``, Result{}, nil, true, false},
		"null":               {`null`, Result{}, nil, true, false},
		"not an object":      {`"100"`, Result{}, nil, true, false},
		"empty object":       {`{}`, Result{}, nil, true, false},
		"no output":          {`{"input_tokens":7}`, Result{}, nil, true, false},
		"input a string":     {`{"input_tokens":"7","output_tokens":3}`, Result{}, nil, true, false},
		"negative":           {`{"input_tokens":-1,"output_tokens":3}`, Result{}, nil, true, false},
		"fractional":         {`{"input_tokens":7.5,"output_tokens":3}`, Result{}, nil, true, false},
		// null is no count, never 0
		"both null":   {`{"input_tokens":null,"output_tokens":null}`, Result{}, nil, true, false},
		"input null":  {`{"input_tokens":null,"output_tokens":5}`, Result{}, nil, true, false},
		"output null": {`{"input_tokens":5,"output_tokens":null}`, Result{}, nil, true, false},
	} {
		res, info := mapResponsesUsage(json.RawMessage(tc.raw))
		if res != tc.res || info.missing != tc.missing || info.inconsistent != tc.inconsistent || !reflect.DeepEqual(info.reasoningTokens, tc.reasoning) {
			t.Errorf("%s: %+v %+v", name, res, info)
		}
	}
}
