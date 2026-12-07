// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Responses API adapter (OpenAI subscription, step 3; design note 4.3,
// shared contract sections 3 and 4). Not wired into HTTPClient yet: the
// dispatch on caps.Wire == "responses" is the lead's.
//
// One request builder and one stream parser (responses_stream.go) serve
// every Responses endpoint; what differs between endpoints is a dialect
// (responsesDialect): the URL, the headers, the optional body fields it may
// send and its table of error codes. The authorization header comes from the
// caller (responsesDialect.header): no token source, client id, account id
// or vendor identity is named in these files, and dialects share none.
//
// The official dialect (newOfficialResponsesDialect; "Sign in with ChatGPT",
// siwc-official-notes sections 3 and 4):
//
//   - POST https://api.openai.com/v1/responses; the request headers are
//     Authorization (the caller's) and Content-Type: application/json, no
//     others (no Accept, no User-Agent of ours: the transport adds its own
//     Host, Content-Length, Accept-Encoding and Go's default User-Agent);
//     a 2026-12-01 real-service 200 SSE answer omitted response Content-Type,
//     so the shared reader recognizes a bounded SSE prefix in that case;
//   - the body holds model, instructions (the system prompt, byte for byte:
//     invalid UTF-8 is refused rather than replaced), input (one user
//     message), stream: true, store: false, and only when the caller switched
//     them on (responsesFields, from its capability table; both off by
//     default, since the official documentation does not say they are
//     accepted): reasoning {effort} with a non-empty effort, text.format with
//     a JSON schema. The fields the documentation lists as unsupported
//     (max_output_tokens, temperature, top_p, metadata, truncation, user,
//     prompt_cache_retention, …) have no field in the request type and never
//     appear (testdata/responses/official_*.golden pin the bytes).
//
// The Codex dialect (newCodexResponsesDialect, responses_codex.go: "Codex
// Compatibility (Experimental)") has its own addresses on chatgpt.com, its
// own headers (fixedAll: originator and User-Agent on every request; the
// account id from the sign-in), "tools": [] in the body, its own error codes
// (codexCodes) and one class more (respClassBlocked); its bytes are pinned
// by testdata/responses/codex_*.golden.
//
// Usage (mapResponsesUsage; the frozen Result's semantics: PromptTokens
// includes the cache hits): usage.input_tokens → PromptTokens,
// input_tokens_details.cached_tokens → CacheHitTokens, output_tokens →
// CompletionTokens; output_tokens_details.reasoning_tokens comes back on the
// side (responsesUsageInfo). An answer without a readable usage is
// usageMissing, never zero tokens.
//
// Failures are classified (responsesErrClass) from the HTTP status, the error
// body — {"error": {"code" | "type", "param", "resets_at", …}} or
// {"detail": "…"} — and, inside a stream, response.failed and error events.
// A used-up plan (respClassPlanLimit) is not throttling (respClassRateLimited):
// they are different classes, and a plan limit is permanent for the
// transport's retries. Nothing of the server's text reaches an error: only
// the status, the class and cleaned identifiers (code, param, reason).

// responsesFields are the optional body fields a dialect may send; the
// caller switches them on from its capability table.
type responsesFields struct {
	// reasoning: "reasoning": {"effort": …} when a request names an effort.
	reasoning bool
	// textFormat: "text": {"format": {"type": "json_schema", …}} when a
	// request carries a schema.
	textFormat bool
}

// dialectKind tells the dialects apart where their rules differ beyond the
// fields of responsesDialect (the body's extra fields, the error texts).
type dialectKind int

const (
	// dialectOfficial: "Use your ChatGPT plan" (the zero value).
	dialectOfficial dialectKind = iota
	// dialectCodex: "Codex Compatibility (Experimental)"
	// (responses_codex.go).
	dialectCodex
)

// responsesDialect describes one Responses endpoint.
type responsesDialect struct {
	// name names the dialect in messages ("official", "codex").
	name string
	// kind: which dialect this is.
	kind    dialectKind
	session *codexSession // nil outside a login-bound Codex call
	siwc    *siwcSession
	// url: POST, the streamed answer; modelsURL: GET, the model catalog.
	url, modelsURL string
	// fixedAll: the headers the dialect sets itself on every request, GET
	// and POST (the official dialect: none).
	fixedAll http.Header
	// fixed: the headers the dialect sets itself on every POST (the
	// official dialect: Content-Type only).
	fixed http.Header
	// header returns the caller's headers for one request — the
	// Authorization header, required, and whatever else allowHeaders
	// lists. It is called once per request, so a refreshed token is used.
	header func(ctx context.Context) (http.Header, error)
	// allowHeaders: the canonical header names header may return; any other
	// fails the request before it is sent.
	allowHeaders []string
	// fields: the optional body fields switched on.
	fields responsesFields
	// codes: error code (or type) → class; nil = responsesCodes.
	codes map[string]responsesErrClass
	// stampUsage binds the receiver's observation order at transport handoff,
	// after any delay fetching credentials. It sees no request data.
	stampUsage func()
	// observe, when set, is called with an endpoint answer's status and headers
	// (never a redirect, a blocked challenge or an unreadable page; a
	// declared 200 event stream with a challenge header is an R111 answer).
	observe func(status int, h http.Header)
}

// The official dialect's endpoints (siwc-official-notes section 3: never
// ChatGPT's backend-api).
const (
	officialResponsesURL = "https://api.openai.com/v1/responses"
	officialModelsURL    = "https://api.openai.com/v1/models"
)

// newOfficialResponsesDialect returns the official dialect. header returns
// the Authorization header of one request (the caller's sign-in); fields
// switches on the optional body fields its capability table confirmed (the
// zero value: neither reasoning nor text.format is sent).
func newOfficialResponsesDialect(header func(ctx context.Context) (http.Header, error), fields responsesFields) *responsesDialect {
	return &responsesDialect{
		name:         "official",
		url:          officialResponsesURL,
		modelsURL:    officialModelsURL,
		fixed:        http.Header{"Content-Type": {"application/json"}},
		header:       header,
		allowHeaders: []string{"Authorization"},
		fields:       fields,
		codes:        responsesCodes,
	}
}

// errNoAuthorization: the caller's header function gave no Authorization.
var errNoAuthorization = errors.New("responses: no Authorization header")

// requestHeaders returns the headers of one request: the dialect's fixed
// headers (POST only: withBody) and the caller's, which may only be ones
// allowHeaders lists and must include Authorization. Errors never quote a
// header's value.
func (d *responsesDialect) requestHeaders(ctx context.Context, withBody bool) (http.Header, error) {
	h := http.Header{}
	for k, v := range d.fixedAll {
		h[k] = append([]string(nil), v...)
	}
	if withBody {
		for k, v := range d.fixed {
			h[k] = append([]string(nil), v...)
		}
	}
	if d.header == nil {
		return nil, errNoAuthorization
	}
	given, err := d.header(ctx)
	if err != nil {
		return nil, err
	}
	for k, v := range given {
		ck := http.CanonicalHeaderKey(k)
		allowed := false
		for _, a := range d.allowHeaders {
			if ck == a {
				allowed = true
				break
			}
		}
		if !allowed {
			return nil, fmt.Errorf("responses: the %s dialect does not send the header %s", d.name, cleanEventName(ck))
		}
		if _, dup := h[ck]; dup {
			return nil, fmt.Errorf("responses: the header %s is set twice", cleanEventName(ck))
		}
		if len(v) != 1 || v[0] == "" {
			return nil, fmt.Errorf("responses: the header %s needs exactly one non-empty value", cleanEventName(ck))
		}
		h[ck] = []string{v[0]}
	}
	if len(h["Authorization"]) == 0 {
		return nil, errNoAuthorization
	}
	return h, nil
}

// responsesRequest is what one request asks for.
type responsesRequest struct {
	model string
	// instructions: the system prompt (the fixed prefix of SPEC §12), sent
	// byte for byte; "" = the field is left out.
	instructions string
	// input: the user message.
	input string
	// effort: the reasoning effort as the model names it; "" = the model's
	// default (not sent).
	effort       string
	fastResponse bool
	// format: structured output; nil = none.
	format *responsesFormat
}

// responsesFormat asks for an answer of a JSON schema (text.format).
type responsesFormat struct {
	name   string          // "" = "answer"
	schema json.RawMessage // a JSON Schema object
	strict bool
}

// The request body. The field order is the order of the bytes sent; the
// optional fields are pointers left out when nil.
type (
	responsesBody struct {
		Model        string              `json:"model"`
		Instructions string              `json:"instructions,omitempty"`
		Input        []responsesInputMsg `json:"input"`
		Stream       bool                `json:"stream"`
		Store        bool                `json:"store"`
		// Tools: the Codex dialect's "tools": [] (no tools); nil = left
		// out, as the official dialect always does.
		Tools       *[]struct{}         `json:"tools,omitempty"`
		ServiceTier string              `json:"service_tier,omitempty"`
		Reasoning   *responsesReasoning `json:"reasoning,omitempty"`
		Text        *responsesText      `json:"text,omitempty"`
	}
	responsesInputMsg struct {
		Type    string               `json:"type"`
		Role    string               `json:"role"`
		Content []responsesInputPart `json:"content"`
	}
	responsesInputPart struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	responsesReasoning struct {
		Effort string `json:"effort"`
	}
	responsesText struct {
		Format *responsesTextFormat `json:"format"`
	}
	responsesTextFormat struct {
		Type   string          `json:"type"`
		Name   string          `json:"name"`
		Schema json.RawMessage `json:"schema"`
		Strict bool            `json:"strict"`
	}
)

// Optional fields a request asked for that its dialect does not send
// (buildBody's dropped).
const (
	droppedReasoning  = "reasoning"
	droppedTextFormat = "text.format"
)

// maxEffortLen bounds an effort name (an identifier like "low" or "xhigh").
const maxEffortLen = 32

// buildBody returns the body of r for this dialect. dropped names the
// optional fields r asked for that the dialect does not send (its
// capability is off): they are left out, not an error, so a snapshot made
// when the capability was on still runs; the caller may log them once.
// An empty model, invalid UTF-8 in the prompt (it would be changed on the
// way, not sent byte for byte), an effort that is not an identifier or a
// schema that is not a JSON object is an error.
func (d *responsesDialect) buildBody(r responsesRequest) (body []byte, dropped []string, err error) {
	if strings.TrimSpace(r.model) == "" {
		return nil, nil, errors.New("responses: no model")
	}
	if !utf8.ValidString(r.instructions) || !utf8.ValidString(r.input) {
		return nil, nil, errors.New("responses: the prompt is not valid UTF-8")
	}
	b := responsesBody{
		Model:        r.model,
		Instructions: r.instructions,
		Input: []responsesInputMsg{{Type: "message", Role: "user",
			Content: []responsesInputPart{{Type: "input_text", Text: r.input}}}},
		Stream: true,
		Store:  false,
	}
	if d.kind == dialectCodex {
		b.Tools = &[]struct{}{}
	}
	if r.fastResponse {
		b.ServiceTier = "priority"
	}
	if r.effort != "" {
		if !identifier(r.effort, maxEffortLen) {
			return nil, nil, errors.New("responses: the reasoning effort is not an identifier")
		}
		if d.kind == dialectCodex && codexEffortNotOnWire[r.effort] {
			return nil, nil, errors.New("responses: the reasoning effort is not one the Codex dialect sends")
		}
		if d.fields.reasoning {
			b.Reasoning = &responsesReasoning{Effort: r.effort}
		} else {
			dropped = append(dropped, droppedReasoning)
		}
	}
	if f := r.format; f != nil {
		schema := bytes.TrimSpace(f.schema)
		if len(schema) == 0 || schema[0] != '{' || !json.Valid(schema) {
			return nil, nil, errors.New("responses: the schema is not a JSON object")
		}
		name := f.name
		if name == "" {
			name = "answer"
		}
		if !identifier(name, 64) {
			return nil, nil, errors.New("responses: the schema name is not an identifier")
		}
		if d.fields.textFormat {
			b.Text = &responsesText{Format: &responsesTextFormat{Type: "json_schema", Name: name, Schema: schema, Strict: f.strict}}
		} else {
			dropped = append(dropped, droppedTextFormat)
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // the prompt's < > & stay as they are (decoded the same either way)
	if err := enc.Encode(b); err != nil {
		return nil, nil, fmt.Errorf("responses: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), dropped, nil
}

// identifier reports whether s is 1..limit bytes of ASCII letters, digits,
// "_", "-" and ".".
func identifier(s string, limit int) bool {
	if s == "" || len(s) > limit {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

// ---------- usage ----------

// responsesUsageInfo is what an answer's usage says beyond Result.
type responsesUsageInfo struct {
	// reasoningTokens: output_tokens_details.reasoning_tokens, the part of
	// CompletionTokens spent reasoning (for the call log's ReasoningTokens);
	// nil = not given.
	reasoningTokens *int64
	// Only present, validated counters may go into the ordinary call log.
	// Keep the raw *number* for a reported inconsistency, never the raw JSON.
	cachedTokens, totalTokens *int64
	// missing: the answer carried no readable usage — its tokens are not
	// known, which is not zero (shared contract 3: usage_missing).
	missing bool
	// inconsistent: the usage did not add up — cached_tokens was larger than
	// input_tokens, and CacheHitTokens was cut to PromptTokens. Reported, not
	// taken silently.
	inconsistent bool
}

// mapResponsesUsage maps a usage object to Result (PromptTokens includes the
// cache hits). The usage counts only when input_tokens and output_tokens are
// both non-negative integers; otherwise (absent, null, not an object, a
// count missing, null or of another type) it is missing and Result stays
// zero. The details are optional: an absent, null or unreadable
// cached_tokens counts no cache hit, one above input_tokens is cut to it
// (inconsistent); an absent, null or unreadable reasoning_tokens is nil.
func mapResponsesUsage(raw json.RawMessage) (Result, responsesUsageInfo) {
	var u struct {
		Input  json.RawMessage `json:"input_tokens"`
		Output json.RawMessage `json:"output_tokens"`
		Total  json.RawMessage `json:"total_tokens"`
		InDet  json.RawMessage `json:"input_tokens_details"`
		OutDet json.RawMessage `json:"output_tokens_details"`
	}
	if !object(raw, &u) {
		return Result{}, responsesUsageInfo{missing: true}
	}
	in, okIn := tokenCount(u.Input)
	out, okOut := tokenCount(u.Output)
	if !okIn || !okOut {
		return Result{}, responsesUsageInfo{missing: true}
	}
	res := Result{PromptTokens: in, CompletionTokens: out}
	var info responsesUsageInfo
	if n, ok := tokenCount(u.Total); ok {
		info.totalTokens = &n
	}
	var id struct {
		Cached json.RawMessage `json:"cached_tokens"`
	}
	if object(u.InDet, &id) {
		if n, ok := tokenCount(id.Cached); ok {
			info.cachedTokens = &n
			res.CacheHitTokens = min(n, in)
			info.inconsistent = n > in
		}
	}
	var od struct {
		Reasoning json.RawMessage `json:"reasoning_tokens"`
	}
	if object(u.OutDet, &od) {
		if n, ok := tokenCount(od.Reasoning); ok {
			info.reasoningTokens = &n
		}
	}
	return res, info
}

// logUsage serializes only the five counters defined for the Responses wire.
// Absent or malformed details stay absent; an explicit zero is retained.
func (u responsesUsageInfo) logUsage(r Result) json.RawMessage {
	fields := map[string]any{"input_tokens": r.PromptTokens, "output_tokens": r.CompletionTokens}
	if u.totalTokens != nil {
		fields["total_tokens"] = *u.totalTokens
	}
	if u.cachedTokens != nil {
		fields["input_tokens_details"] = map[string]int64{"cached_tokens": *u.cachedTokens}
	}
	if u.reasoningTokens != nil {
		fields["output_tokens_details"] = map[string]int64{"reasoning_tokens": *u.reasoningTokens}
	}
	b, _ := json.Marshal(fields) // constant keys, integers only
	return b
}

// tokenCount reads a non-negative integer token count; absent and null are
// no count (json.Unmarshal leaves an int64 alone for null, without error).
func tokenCount(raw json.RawMessage) (int64, bool) {
	var n int64
	if len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null" || json.Unmarshal(raw, &n) != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// ---------- failures ----------

// responsesErrClass is the class of a failed answer of a Responses endpoint.
type responsesErrClass int

const (
	// respClassNone: no failure.
	respClassNone responsesErrClass = iota
	// respClassReauth: the sign-in is no longer valid (HTTP 401 and the
	// codes of an invalid user or authorization context): refresh once, then
	// ask the user to sign in again (waiting_for provider_auth).
	respClassReauth
	// respClassPlanLimit: the plan's usage is used up
	// (subscription_sharing_usage_limit_exceeded; the second dialect's
	// usage_limit_reached, with resets_at). Not throttling: no backoff, no
	// lower concurrency; waiting_for plan_limit.
	respClassPlanLimit
	// respClassUnsupported: the request has a field or value the endpoint
	// does not take (subscription_sharing_unsupported_capability; param says
	// which). The same body must not be sent again.
	respClassUnsupported
	// respClassNotEligible: the account may not use its plan here
	// (subscription_sharing_user_not_eligible).
	respClassNotEligible
	// respClassTransient: a temporary failure of the service (5xx, a code
	// ending in _unavailable, an unknown failure inside a stream): bounded
	// backoff.
	respClassTransient
	// respClassRateLimited: ordinary throttling (HTTP 429 without a plan
	// limit code, rate_limit_exceeded): the usual backoff.
	respClassRateLimited
	// respClassPermanent: any other rejection: not sent again.
	respClassPermanent
	// respClassTruncated: response.incomplete (failTruncated).
	respClassTruncated
	// respClassRefusal: response.incomplete for content_filter (failRefusal).
	respClassRefusal
	// respClassBadResponse: a malformed or incomplete stream, or a 200
	// answer that is not one (failEnvelope).
	respClassBadResponse
	// respClassBlocked: the service's bot protection stopped the request
	// before the endpoint saw it (the Codex dialect: a Cloudflare block or
	// challenge page, HTTP 403). Permanent; nothing tries to get around it.
	respClassBlocked
)

var respClassNames = [...]string{
	respClassNone: "none", respClassReauth: "reauth", respClassPlanLimit: "plan_limit",
	respClassUnsupported: "unsupported", respClassNotEligible: "not_eligible", respClassTransient: "transient",
	respClassRateLimited: "rate_limited", respClassPermanent: "permanent", respClassTruncated: "truncated",
	respClassRefusal: "refusal", respClassBadResponse: "bad_response", respClassBlocked: "blocked",
}

func (c responsesErrClass) String() string {
	if c >= 0 && int(c) < len(respClassNames) {
		return respClassNames[c]
	}
	return "unknown"
}

// permanent reports a class the transport must not retry as it is
// (attemptErr.permanent): everything but temporary failures, throttling and
// a bad response.
func (c responsesErrClass) permanent() bool {
	switch c {
	case respClassTransient, respClassRateLimited, respClassBadResponse, respClassNone:
		return false
	}
	return true
}

// responsesCodes maps the error codes (error.code, error.type, an error
// event's code) of the Responses endpoints to their class. HTTP 401 is
// respClassReauth whatever the code; a code not listed falls back on the
// status (classify).
var responsesCodes = map[string]responsesErrClass{
	// Sign in with ChatGPT, errors and recovery (siwc-official-notes 4)
	"subscription_sharing_usage_limit_exceeded":   respClassPlanLimit,
	"subscription_sharing_unsupported_capability": respClassUnsupported,
	"subscription_sharing_user_not_eligible":      respClassNotEligible,
	"subscription_sharing_usage_unavailable":      respClassTransient,
	"subscription_sharing_user_unavailable":       respClassTransient,
	"subscription_sharing_invalid_user":           respClassReauth,
	"subscription_sharing_route_not_supported":    respClassPermanent,
	// 403 without documented handling: the authorization (its scope or
	// context) is not what the endpoint needs; only a new sign-in can
	// change that (an assumption, see the report of step 3).
	"chatpass_v2_scope_not_authorized":          respClassReauth,
	"chatpass_v2_invalid_authorization_context": respClassReauth,
	// the second dialect's plan limit (codex-subscription-protocol 2.7),
	// recognised by the shared classifier
	"usage_limit_reached": respClassPlanLimit,
	// a used-up quota (the Responses API in general; the second dialect does
	// not retry it): not throttling. Whether this channel sends it is not
	// known — to be confirmed in the joint test.
	"insufficient_quota": respClassPlanLimit,
	// codes of the Responses API in general (response.failed, error events)
	"rate_limit_exceeded":     respClassRateLimited,
	"slow_down":               respClassRateLimited,
	"server_error":            respClassTransient,
	"server_is_overloaded":    respClassTransient,
	"context_length_exceeded": respClassPermanent,
	"invalid_prompt":          respClassPermanent,
	"model_not_found":         respClassPermanent,
}

// classify returns the class of a failure: status is the HTTP status (0 = a
// failure inside a 200 stream), code the error's code or type as sent ("" =
// none).
func (d *responsesDialect) classify(status int, code string) responsesErrClass {
	if status == http.StatusUnauthorized {
		return respClassReauth
	}
	codes := d.codes
	if codes == nil {
		codes = responsesCodes
	}
	if c, ok := codes[code]; ok {
		return c
	}
	if strings.HasSuffix(code, "_unavailable") {
		return respClassTransient
	}
	switch {
	case status == 0:
		return respClassTransient // the server failed while answering
	case status == http.StatusTooManyRequests:
		return respClassRateLimited
	case status >= 500:
		return respClassTransient
	}
	return respClassPermanent
}

// responsesFailure is a failed answer: its class and what of the error may
// be shown — never the server's text.
type responsesFailure struct {
	class  responsesErrClass
	status int    // HTTP status; 0 = inside a 200 stream
	code   string // the error's code or type, cleaned (cleanCode); "" = none
	param  string // error.param, cleaned (cleanParam): the unsupported field
	reason string // response.incomplete's incomplete_details.reason, cleaned
	// resetsAt: when the plan limit resets (error.resets_at, the second
	// dialect); zero = not given. Never inferred.
	resetsAt   time.Time
	retryAfter time.Duration
	hasRA      bool
}

// describe is the failure for an error's text or a log line: class and
// cleaned identifiers only.
func (f responsesFailure) describe() string {
	var b strings.Builder
	b.WriteString(f.class.String())
	if f.code != "" {
		b.WriteString(", code " + f.code)
	}
	if f.param != "" {
		b.WriteString(", param " + f.param)
	}
	if f.reason != "" {
		b.WriteString(", reason " + f.reason)
	}
	if !f.resetsAt.IsZero() {
		b.WriteString(", resets at " + f.resetsAt.UTC().Format(time.RFC3339))
	}
	return b.String()
}

// responsesError is a failure of a Responses endpoint returned as an error
// (fetchModels): errors.As finds its class.
type responsesError struct{ f responsesFailure }

func (e *responsesError) Error() string {
	if e.f.status > 0 {
		return fmt.Sprintf("responses: HTTP %d (%s)", e.f.status, e.f.describe())
	}
	return "responses: " + e.f.describe()
}

// lowerIdent reports whether s is 1..limit bytes of lower-case ASCII
// letters, digits and extra (the identifiers the API sends: codes, reasons,
// field paths, ids). Like CleanRefusalCategory it lets no token (mixed case,
// long) and no message (spaces) through.
func lowerIdent(s string, limit int, extra string) bool {
	if s == "" || len(s) > limit {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte(extra, c) >= 0) {
			return false
		}
	}
	return true
}

// cleanCode keeps an error code or reason that is a short lower-case
// identifier (letters, digits, "_", ".", "-"; at most 64 bytes), else
// "other"; "" stays "".
func cleanCode(s string) string {
	if s == "" {
		return ""
	}
	if !lowerIdent(s, 64, "_.-") {
		return "other"
	}
	return s
}

// cleanParam keeps error.param when it is a short lower-case field path
// ("[" and "]" allowed too), else "other"; "" stays "".
func cleanParam(s string) string {
	if s == "" {
		return ""
	}
	if !lowerIdent(s, 64, "_.-[]") {
		return "other"
	}
	return s
}

// maxResetsAt: a resets_at past this (year 9999) is not a time.
const maxResetsAt = 253402300799

// responsesErrorFields are the fields of an error a failure is classified
// by, as sent (code unclean: it is looked up, not shown).
type responsesErrorFields struct {
	code, param string
	detail      string // {"detail": "…"} as a string; only ever looked up as a code
	resetsAt    time.Time
	// typ: error.type as sent, also when error.code was given (the Codex
	// dialect classifies by it when the code is one it does not know).
	typ string
	// resetsAtRaw: error.resets_at as sent (the Codex dialect also takes an
	// integral number written as a float).
	resetsAtRaw json.RawMessage
}

// readResponsesError reads the error of an error body, of a failed response
// (response.failed's response object holds "error") or of an error event:
// {"error": {"code" | "type", "param", "resets_at"}}, {"error": "…"} (a
// gateway's: nothing to classify by), {"detail": "…" | {…}}, or the code and
// param at the top (an error event). Fields of another type are ignored.
func readResponsesError(raw []byte) responsesErrorFields {
	var out responsesErrorFields
	var top struct {
		Error  json.RawMessage `json:"error"`
		Detail json.RawMessage `json:"detail"`
		Code   json.RawMessage `json:"code"`
		Param  json.RawMessage `json:"param"`
	}
	if json.Unmarshal(raw, &top) != nil {
		return out
	}
	var e struct {
		Code     json.RawMessage `json:"code"`
		Type     json.RawMessage `json:"type"`
		Param    json.RawMessage `json:"param"`
		ResetsAt json.RawMessage `json:"resets_at"`
	}
	if !object(top.Error, &e) {
		_ = object(top.Detail, &e)
	}
	out.code = rawString(e.Code)
	if out.code == "" {
		out.code = rawString(e.Type)
	}
	if out.code == "" {
		out.code = rawString(top.Code)
	}
	out.param = rawString(e.Param)
	if out.param == "" {
		out.param = rawString(top.Param)
	}
	out.detail = rawString(top.Detail)
	out.typ = rawString(e.Type)
	out.resetsAtRaw = e.ResetsAt
	var secs int64
	if len(e.ResetsAt) > 0 && json.Unmarshal(e.ResetsAt, &secs) == nil && secs > 0 && secs <= maxResetsAt {
		out.resetsAt = time.Unix(secs, 0).UTC()
	}
	return out
}

// lenientResetsAt reads resets_at as Unix seconds written as an integer or
// as a float with an integral value (1764000000.0), as codexusage reads
// the times of /wham/usage; a string, a fraction, 0 or less, or a time past
// maxResetsAt is none.
func lenientResetsAt(raw json.RawMessage) time.Time {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || !(raw[0] >= '0' && raw[0] <= '9') {
		return time.Time{}
	}
	f, err := strconv.ParseFloat(string(raw), 64)
	if err != nil || f != math.Trunc(f) || f <= 0 || f > maxResetsAt {
		return time.Time{}
	}
	return time.Unix(int64(f), 0).UTC()
}

// failure classifies the error fields of a failed answer with status (0 =
// inside a stream).
func (d *responsesDialect) failure(status int, ef responsesErrorFields) responsesFailure {
	code := ef.code
	if code == "" && ef.detail != "" {
		codes := d.codes
		if codes == nil {
			codes = responsesCodes
		}
		if _, known := codes[ef.detail]; known {
			code = ef.detail // a {"detail": "<code>"} admission error
		}
	}
	if d.kind == dialectCodex && ef.typ != "" && ef.typ != code {
		// The Codex endpoint's errors carry their kind in error.type
		// (usage_limit_reached with resets_at): when error.code is one this
		// dialect does not know and the type is, the type classifies it.
		if _, known := d.codes[code]; !known {
			if _, known := d.codes[ef.typ]; known {
				code = ef.typ
			}
		}
	}
	f := responsesFailure{status: status, code: cleanCode(code), param: cleanParam(ef.param)}
	f.class = d.classify(status, code)
	if f.class == respClassPlanLimit {
		f.resetsAt = ef.resetsAt
		if d.kind == dialectCodex && f.resetsAt.IsZero() {
			f.resetsAt = lenientResetsAt(ef.resetsAtRaw)
		}
	}
	return f
}

// maxErrorBody caps the bytes of an error answer read.
const maxErrorBody = 64 << 10

// httpFailure classifies a non-200 answer (status, headers, at most
// maxErrorBody of its body) into the transport's attemptErr — failStatus with
// the status, permanent unless the class is retried — and the failure. The
// body is read for its code and param only; none of it is kept.
func (d *responsesDialect) httpFailure(status int, h http.Header, body []byte) (*attemptErr, responsesFailure) {
	if d.challenged(h) {
		// The bot protection's challenge, whatever the status: a 429 or 503
		// with it is not the service being busy, and is not tried again.
		return blockedFailure(status)
	}
	ef := readResponsesError(body)
	f := d.failure(status, ef)
	if d.kind == dialectCodex && f.class == respClassPermanent && codexBlocked(status, h, body, ef) {
		// No error code the endpoint knows, and the page of the service's
		// bot protection (codex-subscription-protocol 2.7, 8.1).
		f = responsesFailure{class: respClassBlocked, status: status}
	}
	f.retryAfter, f.hasRA = parseRetryAfter(h.Get("Retry-After"))
	ae := &attemptErr{kind: failStatus, status: status, body: f.describe(), retryAfter: f.retryAfter, hasRA: f.hasRA,
		permanent: f.class.permanent(), err: fmt.Errorf("responses: HTTP %d (%s)", status, f.class)}
	return ae, f
}

// streamFailure is the attemptErr of a failure inside a 200 stream
// (response.failed, an error event): failStatus with the status the same
// failure has without a stream (SEC4 L1), so retries and messages follow it.
func streamFailure(f responsesFailure) *attemptErr {
	status := http.StatusInternalServerError
	switch f.class {
	case respClassReauth:
		status = http.StatusUnauthorized
	case respClassPlanLimit, respClassRateLimited:
		status = http.StatusTooManyRequests
	case respClassUnsupported, respClassPermanent:
		status = http.StatusBadRequest
	case respClassNotEligible:
		status = http.StatusForbidden
	case respClassTransient:
		if strings.HasSuffix(f.code, "_unavailable") {
			status = http.StatusServiceUnavailable
		}
	}
	return &attemptErr{kind: failStatus, status: status, inStream: true, body: f.describe(), permanent: f.class.permanent(),
		err: fmt.Errorf("responses: failure in the stream (%s)", f.class)}
}
