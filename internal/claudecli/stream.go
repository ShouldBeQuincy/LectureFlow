// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The CLI's stdout with --output-format stream-json --verbose: one JSON
// object per line. Only "type" and "subtype" are read first; the known
// events are then decoded each into its own shape, so unknown event types
// and unknown fields are ignored (real streams carry system/status,
// system/thinking_tokens, user and more). A field this package relies on
// that has another type than expected fails the run instead of being
// guessed (internal/llm/stream.go, SEC4 / SEC5).
//
// Known events (shapes and their sources: UPSTREAM.md):
//   - system/init: checked at once — apiKeySource must be "none" and
//     served_by_anthropic, when present, true (else KindWrongBilling);
//     tools empty or, with a schema, only "StructuredOutput", mcp_servers
//     empty (else KindUnexpectedAgent).
//   - system/hook_started: a hook runs although --safe-mode was given
//     (KindHooksActive; the hook's event is named).
//   - system/api_retry: counted; the CLI sends the request again, so the
//     messages seen so far no longer count toward "more than one message"
//     and the answer has not begun any more (Error.Answering).
//   - assistant: a tool call other than StructuredOutput (with a schema),
//     a message of a sub-agent or a second message is KindUnexpectedAgent;
//     "error" names the cause of a synthetic error message, api_error /
//     api_error_code whether paid usage credits are needed.
//   - stream_event: restarts the idle timer and fires OnFirstEvent;
//     message_start events are counted (one message per run) and the
//     message_delta's stop_reason is read.
//   - rate_limit_event: read leniently into Limits (one per request); its
//     errorCode "credits_required" is noted (KindModelNeedsCredits or not
//     is decided with the result: modelNeedsCredits).
//   - user: an error tool_result of StructuredOutput, or the exact synthetic
//     schema enforcement prompt after a text answer. Other content is ignored.
//   - result: the outcome (see outcome); a second result is
//     KindUnexpectedAgent.
//   - everything else: ignored for normal classification; the narrow text
//     fallback rejects events outside its allowlist.
//
// Safety failures (the init checks, a tool call, a sub-agent, hooks, a
// second message or result) stop the process and win over a result that
// arrived before them. Limits: a line longer than maxLineBytes or more than
// maxStdoutBytes in all stop the process (KindBadOutput, unless the result
// had already arrived) without reading the excess into memory. Nothing of
// an event's content reaches an error.

const (
	// maxLineBytes caps one line of stdout (the newline not counted).
	maxLineBytes = 1 << 20
	// maxStdoutBytes caps the whole of stdout.
	maxStdoutBytes = 32 << 20
	// maxErrorTexts / maxErrorTextBytes cap the texts of the CLI's synthetic
	// error messages kept for classification.
	maxErrorTexts     = 8
	maxErrorTextBytes = 4 << 10
	// maxWindows caps the windows read from one rate_limit_event.
	maxWindows = 16
	// maxMessageIDs caps the message IDs remembered (two are enough to
	// fail; the cap only bounds memory).
	maxMessageIDs = 8
	// Bound retained assistant text independently of the stdout limit.
	maxFallbackTextBytes = 8 << 20
)

// toolStructuredOutput is the tool through which the CLI delivers
// --json-schema output (verified with 2.1.330).
const toolStructuredOutput = "StructuredOutput"

// stopContextWindow is the Messages API's stop reason (and the CLI's error
// name) of a request larger than the model's context window: sending it
// again cannot help.
const stopContextWindow = "model_context_window_exceeded"

// The CLI's names of a model that needs paid usage credits on the plan
// (verified with 2.1.330, Fable 5.2 on a Team plan): the errorCode of the
// rate_limit_event and the api_error_code of the synthetic assistant
// message and of the result ("credits_required"); their api_error
// ("model_requires_usage_credits").
const (
	errorCodeCreditsRequired  = "credits_required"
	apiErrorModelNeedsCredits = "model_requires_usage_credits"
)

// parser reads the CLI's stdout (an io.Writer for exec.Cmd.Stdout: it is
// called on exec's copying goroutine; the outcome is read after cmd.Wait).
type parser struct {
	schema   bool
	onFirst  func()                                 // Request.OnFirstEvent
	observe  func(typ, subtype string, line []byte) // Request.observe
	activity func()                                 // a line arrived (idle timer)
	resulted func()                                 // the first result line arrived
	stopProc func()                                 // end the process (an abort, a limit)

	mu        sync.Mutex
	buf       []byte // the current, unterminated line
	total     int64  // bytes of stdout seen
	stopped   bool   // no further output is read
	firstDone bool
	junk      int // lines that are not JSON objects

	sawInit      bool
	apiKeySource string
	served       *bool // init served_by_anthropic, when present
	model        string
	version      string

	messageIDs   map[string]bool // distinct message IDs (stream and assistant)
	idlessStarts int             // message_start events without an ID
	deltaStop    string          // the last message_delta's stop_reason
	// The message being streamed (curID, "" for one without an ID;
	// curStarted: a message_start came) and whether it is complete
	// (curDone: its message_delta or message_stop came). doneIDs /
	// doneIdless are the complete messages: an api_retry forgives only the
	// others.
	curID      string
	curStarted bool
	curDone    bool
	doneIDs    map[string]bool
	doneIdless int
	// Sticky stop reasons: seen in any message_delta or assistant message
	// of the run, an api_retry notwithstanding.
	sawRefusal, sawMaxTokens, sawContextWindow bool
	// answering: the answer has begun (a stream event or a message of the
	// model since the last api_retry); lastOutputAt: when the last such
	// line arrived (zero: none since the last api_retry). Other lines
	// (system events, rate_limit_event) are not output of the answer.
	answering    bool
	lastOutputAt time.Time
	// creditsByName: an assistant's or the result's api_error said the
	// model needs paid usage credits; creditsCode: a rate_limit_event's
	// errorCode or an api_error_code said "credits_required"
	// (modelNeedsCredits decides what that means, after the result).
	creditsByName, creditsCode bool

	asstModel     string
	asstStop      string
	asstErr       string // assistant "error" (the last one)
	asstStatus    int    // assistant api_error_status (the last one)
	errorTexts    []string
	retries       int
	lastRetryHTTP int
	limits        *Limits

	// soCalls counts the StructuredOutput tool calls (with a schema), soIDs
	// remembers their IDs (at most maxMessageIDs) and soRejected says that
	// the CLI answered one of them with an error tool_result: the output
	// did not match the schema.
	soCalls    int
	soIDs      map[string]bool
	soRejected bool
	// The CLI's schema enforcement prompt can end a run after one text answer.
	modelText         strings.Builder
	modelTextOverflow bool
	anyToolUse        bool
	enforceSeen       bool
	postEnforceOutput bool
	userEvents        int
	fallbackUnsafe    bool

	result    *resultInfo
	resultErr *Error // a result line that could not be read
	safetyErr *Error // a safety failure: wins over everything else
	abortErr  *Error // why the stream was stopped before a result
}

// resultInfo is what the result event said.
type resultInfo struct {
	subtype        string
	isError        bool
	terminalReason string
	text           string
	hasText        bool
	structured     json.RawMessage
	usage          Usage
	cost           *float64
	stopReason     string
	numTurns       int
	apiErrorStatus int
	denials        int
	errors         []string
	model          string   // the first key of modelUsage
	models         int      // the number of modelUsage keys
	providers      []string // modelUsage.*.provider values
}

// Write splits p into lines. It never fails (exec would stop copying and
// the CLI could block on a full pipe); once the stream is stopped the rest
// is discarded.
func (p *parser) Write(b []byte) (int, error) {
	n := len(b)
	var calls []func()
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return n, nil
	}
	p.total += int64(n)
	if p.total > maxStdoutBytes {
		calls = p.stop(&Error{Kind: KindBadOutput, Detail: fmt.Sprintf("the CLI wrote more than %d bytes to stdout", maxStdoutBytes)}, false, calls)
		p.mu.Unlock()
		runAll(calls)
		return n, nil
	}
	for len(b) > 0 && !p.stopped {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			if len(p.buf)+len(b) > maxLineBytes {
				calls = p.stop(lineTooLong(), false, calls)
				break
			}
			p.buf = append(p.buf, b...)
			break
		}
		if len(p.buf)+i > maxLineBytes {
			calls = p.stop(lineTooLong(), false, calls)
			break
		}
		line := b[:i]
		if len(p.buf) > 0 {
			p.buf = append(p.buf, line...)
			line = p.buf
		}
		calls = p.line(line, calls)
		p.buf = p.buf[:0]
		b = b[i+1:]
	}
	p.mu.Unlock()
	runAll(calls)
	return n, nil
}

func runAll(calls []func()) {
	for _, f := range calls {
		f()
	}
}

func lineTooLong() *Error {
	return &Error{Kind: KindBadOutput, Detail: fmt.Sprintf("a line of the CLI's output is longer than %d bytes", maxLineBytes)}
}

// flush reads the last, unterminated line (after cmd.Wait).
func (p *parser) flush() {
	p.mu.Lock()
	var calls []func()
	if !p.stopped && len(bytes.TrimSpace(p.buf)) > 0 {
		calls = p.line(p.buf, calls)
	}
	p.buf = nil
	p.mu.Unlock()
	runAll(calls)
}

// stop ends the reading and the process. A safety failure is the outcome
// whatever arrived before it (the first one counts); any other failure only
// when no result arrived. The callbacks are returned to be run outside the
// lock.
func (p *parser) stop(e *Error, safety bool, calls []func()) []func() {
	switch {
	case safety:
		if p.safetyErr == nil {
			p.safetyErr = e
		}
	case p.result == nil && p.resultErr == nil && p.abortErr == nil && p.safetyErr == nil:
		p.abortErr = e
	}
	if p.stopped {
		return calls
	}
	p.stopped = true
	p.buf = nil
	if p.stopProc != nil {
		calls = append(calls, p.stopProc)
	}
	return calls
}

// line handles one line of stdout.
func (p *parser) line(line []byte, calls []func()) []func() {
	if p.activity != nil {
		calls = append(calls, p.activity)
	}
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		if p.schema {
			p.fallbackUnsafe = true
		}
		return calls
	}
	if line[0] != '{' {
		p.junk++
		p.fallbackUnsafe = true
		return calls
	}
	var head struct {
		Type    string `json:"type"`
		Subtype string `json:"subtype"`
	}
	if err := json.Unmarshal(line, &head); err != nil {
		p.junk++
		p.fallbackUnsafe = true
		return calls
	}
	if p.observe != nil {
		cp := append([]byte(nil), line...)
		typ, sub := head.Type, head.Subtype
		calls = append(calls, func() { p.observe(typ, sub, cp) })
	}
	if p.schema {
		var fields map[string]json.RawMessage
		if json.Unmarshal(line, &fields) != nil || fields == nil {
			p.fallbackUnsafe = true
		} else {
			if !isNullOrMissing(fields["parent_tool_use_id"]) {
				p.fallbackUnsafe = true
			}
			if synthetic, exists := fields["isSynthetic"]; head.Type != "user" && exists && !isJSONFalse(synthetic) {
				p.fallbackUnsafe = true
			}
		}
		allowed := false
		if p.enforceSeen {
			allowed = head.Type == "result" || head.Type == "rate_limit_event" || head.Type == "system" && (head.Subtype == "status" || head.Subtype == "thinking_tokens")
		} else {
			switch head.Type {
			case "system":
				allowed = head.Subtype == "status" || head.Subtype == "thinking_tokens" || head.Subtype == "init" && !p.sawInit
			case "rate_limit_event", "stream_event", "assistant", "user":
				allowed = true
			}
		}
		if !allowed {
			p.fallbackUnsafe = true
		}
	}
	switch head.Type {
	case "system":
		switch head.Subtype {
		case "init":
			if e := p.onInit(line); e != nil {
				return p.stop(e, true, calls)
			}
		case "hook_started":
			return p.stop(p.onHook(line), true, calls)
		case "api_retry":
			p.onRetry(line)
		}
	case "user":
		p.userEvents++
		p.onUser(line)
	case "assistant":
		if p.enforceSeen {
			p.postEnforceOutput = true
		}
		first, e, safety := p.onAssistant(line)
		if e != nil {
			return p.stop(e, safety, calls)
		}
		if first {
			p.output()
			calls = p.first(calls)
		}
	case "stream_event":
		if p.enforceSeen {
			p.postEnforceOutput = true
		}
		answer, e := p.onStreamEvent(line)
		if e != nil {
			return p.stop(e, true, calls)
		}
		// Stream transport activity still feeds the timeout policy. Only
		// a model event may announce inference and incur a usage record.
		p.output()
		if answer {
			calls = p.first(calls)
		}
	case "rate_limit_event":
		if l := parseLimits(line); l != nil {
			// These events are updates within this one answer. A window-only
			// update does not retract its explicit billing disposition, but a
			// later explicit true or false always supersedes the earlier one.
			if old := p.limits; old != nil {
				if !l.Overage.Known {
					l.Overage.Known, l.Overage.InUse = old.Overage.Known, old.Overage.InUse
				}
				if l.Overage.Status == "" {
					l.Overage.Status = old.Overage.Status
				}
				if l.Overage.DisabledReason == "" {
					l.Overage.DisabledReason = old.Overage.DisabledReason
				}
				if l.Type == "" && l.Status == "" && l.ResetsAt == nil && len(l.Windows) > 0 {
					l.Type, l.Status, l.ResetsAt = old.Type, old.Status, old.ResetsAt
				}
			}
			p.limits = l
			if l.ErrorCode == errorCodeCreditsRequired {
				p.creditsCode = true
			}
		}
	case "result":
		if p.result != nil || p.resultErr != nil {
			return p.stop(p.errf(KindUnexpectedAgent, "the CLI sent a second result (more than one turn)"), true, calls)
		}
		p.onResult(line)
		if p.resulted != nil {
			calls = append(calls, p.resulted)
		}
	}
	return calls
}

// output records a line of the answer (a stream event, a message of the
// model) for Error.Answering and Error.SinceOutput.
func (p *parser) output() {
	p.answering, p.lastOutputAt = true, time.Now()
}

// first fires OnFirstEvent once.
func (p *parser) first(calls []func()) []func() {
	if p.firstDone {
		return calls
	}
	p.firstDone = true
	if p.onFirst != nil {
		calls = append(calls, p.onFirst)
	}
	return calls
}

// ---- system/init ----

func (p *parser) onInit(line []byte) *Error {
	var w struct {
		Tools        json.RawMessage `json:"tools"`
		MCPServers   json.RawMessage `json:"mcp_servers"`
		APIKeySource json.RawMessage `json:"apiKeySource"`
		Served       json.RawMessage `json:"served_by_anthropic"`
		Model        json.RawMessage `json:"model"`
		Version      json.RawMessage `json:"claude_code_version"`
	}
	if err := json.Unmarshal(line, &w); err != nil {
		return &Error{Kind: KindIncompatible, Detail: "the CLI's init event could not be read"}
	}
	p.sawInit = true
	if v, ok := rawString(w.Version); ok {
		p.version = cleanVersion(v)
	}
	if m, ok := rawString(w.Model); ok {
		p.model = m
	}
	src, ok := rawString(w.APIKeySource)
	if !ok {
		return p.errf(KindIncompatible, "the CLI's init event has no apiKeySource: its billing cannot be checked")
	}
	p.apiKeySource = src
	if !isNullOrMissing(w.Served) {
		b, ok := rawBool(w.Served)
		if !ok {
			return p.errf(KindIncompatible, "the CLI's init event has a served_by_anthropic that is not true or false")
		}
		p.served = &b
	}
	var tools []string
	if isNullOrMissing(w.Tools) || json.Unmarshal(w.Tools, &tools) != nil {
		return p.errf(KindIncompatible, "the CLI's init event has no list of tools: its tools cannot be checked")
	}
	var servers []json.RawMessage
	if isNullOrMissing(w.MCPServers) || json.Unmarshal(w.MCPServers, &servers) != nil {
		return p.errf(KindIncompatible, "the CLI's init event has no list of MCP servers: they cannot be checked")
	}
	if src != "none" {
		return p.errf(KindWrongBilling, "the CLI is not using the subscription (apiKeySource %s)", token(src))
	}
	if p.served != nil && !*p.served {
		return p.errf(KindWrongBilling, "the CLI is not served by Anthropic (a cloud provider), so not by the subscription")
	}
	for _, t := range tools {
		if !(p.schema && t == toolStructuredOutput) {
			return p.errf(KindUnexpectedAgent, "the CLI offers %d tool(s) to the model (%s)", len(tools), toolNames(tools))
		}
	}
	if len(servers) > 0 {
		return p.errf(KindUnexpectedAgent, "the CLI connected %d MCP server(s)", len(servers))
	}
	return nil
}

// toolNames lists up to five tool names (enum-like ones only).
func toolNames(tools []string) string {
	var names []string
	for i, t := range tools {
		if i == 5 {
			names = append(names, "…")
			break
		}
		names = append(names, token(t))
	}
	return strings.Join(names, ", ")
}

func (p *parser) errf(k Kind, format string, a ...any) *Error {
	return &Error{Kind: k, Detail: fmt.Sprintf(format, a...), CLIVersion: p.version}
}

// ---- system/hook_started ----

// onHook is the failure of a hook that ran: KindHooksActive, naming the
// hook's event when it is an enum-like value (the hook's name is not
// quoted: it is the user's or the organization's configuration).
func (p *parser) onHook(line []byte) *Error {
	var w struct {
		Event json.RawMessage `json:"hook_event"`
	}
	event := "?"
	if json.Unmarshal(line, &w) == nil {
		if s, ok := rawString(w.Event); ok {
			event = token(s)
		}
	}
	return p.errf(KindHooksActive, "a Claude Code hook ran (event %s) although --safe-mode was given; a hook can change the prompt", event)
}

// ---- system/api_retry ----

// onRetry counts an api_retry. The CLI sends the request again: a message
// of the failed attempt that never completed (no message_delta or
// message_stop) is not a second turn, so the count of messages goes back to
// the complete ones. A complete message stays counted, and a refusal or a
// truncation seen before stays seen (the sticky flags). The answer has not
// begun any more: what the retried request sends is the answer.
func (p *parser) onRetry(line []byte) {
	p.retries++
	p.answering, p.lastOutputAt = false, time.Time{}
	p.messageIDs = nil
	for id := range p.doneIDs {
		if p.messageIDs == nil {
			p.messageIDs = map[string]bool{}
		}
		p.messageIDs[id] = true
	}
	p.idlessStarts = p.doneIdless
	p.curID, p.curStarted, p.curDone = "", false, false
	var w map[string]json.RawMessage
	if json.Unmarshal(line, &w) != nil {
		return
	}
	if s := httpStatus(w["error_status"]); s > 0 {
		p.lastRetryHTTP = s
	}
}

// ---- messages ----

// sawMessage records a message ID (or a message_start without one); more
// than one message in a run is a second turn.
func (p *parser) sawMessage(id string) *Error {
	if id == "" {
		p.idlessStarts++
	} else if !p.messageIDs[id] && len(p.messageIDs) < maxMessageIDs {
		if p.messageIDs == nil {
			p.messageIDs = map[string]bool{}
		}
		p.messageIDs[id] = true
	}
	if n := len(p.messageIDs) + p.idlessStarts; n > 1 {
		return p.errf(KindUnexpectedAgent, "the CLI streamed %d messages (more than one turn)", n)
	}
	return nil
}

// hasEventUsage reports whether the event supplied a nonnegative token
// count. An explicit zero is evidence too. Final accounting still uses the
// result's usage and its own completeness checks.
func hasEventUsage(raw json.RawMessage) bool {
	var u wireUsage
	if len(raw) == 0 || json.Unmarshal(raw, &u) != nil {
		return false
	}
	reported := func(v *int64) bool { return v != nil && *v >= 0 }
	return reported(u.InputTokens) || reported(u.OutputTokens) || reported(u.CacheReadInputTokens) || reported(u.CacheCreationInputTokens) ||
		u.CacheCreation != nil && (reported(u.CacheCreation.Ephemeral1h) || reported(u.CacheCreation.Ephemeral5m)) ||
		u.OutputTokensDetails != nil && reported(u.OutputTokensDetails.ThinkingTokens)
}

// A delta with a real payload counts even when the CLI omitted its type.
// A type or an empty text field alone is only a transport notification.
func hasContentPayload(raw json.RawMessage) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	for name, value := range fields {
		if name == "type" || isNullOrMissing(value) {
			continue
		}
		if text, ok := rawString(value); ok {
			if text != "" {
				return true
			}
		} else if fieldString(fields, "type") != "" {
			return true
		} // e.g. a citation object
	}
	return false
}

// onStreamEvent tracks turn boundaries and whether this event contains
// evidence of a model response. Other stream traffic is transport activity.
func (p *parser) onStreamEvent(line []byte) (bool, *Error) {
	var w struct {
		Event json.RawMessage `json:"event"`
	}
	if json.Unmarshal(line, &w) != nil || isNullOrMissing(w.Event) {
		p.fallbackUnsafe = true
		return false, nil
	}
	var ev map[string]json.RawMessage
	if json.Unmarshal(w.Event, &ev) != nil {
		p.fallbackUnsafe = true
		return false, nil
	}
	if ev == nil {
		p.fallbackUnsafe = true
		return false, nil
	}
	if typ := fieldString(ev, "type"); typ != "message_start" && typ != "content_block_start" && typ != "content_block_delta" && typ != "content_block_stop" && typ != "message_delta" && typ != "message_stop" {
		p.fallbackUnsafe = true
	}
	switch typ, _ := rawString(ev["type"]); typ {
	case "message_start":
		var msg map[string]json.RawMessage
		id := ""
		if json.Unmarshal(ev["message"], &msg) == nil && msg != nil {
			id, _ = rawString(msg["id"])
			var blocks []map[string]json.RawMessage
			if !isNullOrMissing(msg["content"]) && json.Unmarshal(msg["content"], &blocks) == nil {
				for _, b := range blocks {
					if !fallbackBlockType(fieldString(b, "type")) {
						p.fallbackUnsafe = true
					}
					if strings.Contains(fieldString(b, "type"), "tool_use") {
						p.anyToolUse = true
					}
				}
			} else {
				p.fallbackUnsafe = true
			}
		} else {
			p.fallbackUnsafe = true
		}
		p.curID, p.curStarted, p.curDone = id, true, false
		hasModel := id != "" || fieldString(msg, "model") != "" || fieldString(msg, "type") == "message" || hasEventUsage(msg["usage"])
		if !hasModel && len(msg["content"]) != 0 {
			var blocks []json.RawMessage
			if json.Unmarshal(msg["content"], &blocks) == nil {
				for _, block := range blocks {
					if hasContentPayload(block) {
						hasModel = true
						break
					}
				}
			}
		}
		return hasModel, p.sawMessage(id)
	case "message_delta":
		var delta map[string]json.RawMessage
		if json.Unmarshal(ev["delta"], &delta) == nil && delta != nil {
			if !fallbackStopReason(delta["stop_reason"]) {
				p.fallbackUnsafe = true
			}
			if s, ok := rawString(delta["stop_reason"]); ok && s != "" {
				p.deltaStop = s
				p.markStop(s)
			}
		} else {
			p.fallbackUnsafe = true
		}
		p.messageDone()
		return fieldString(delta, "stop_reason") != "" || fieldString(delta, "stop_sequence") != "" || hasEventUsage(ev["usage"]), nil
	case "content_block_start":
		var block map[string]json.RawMessage
		if json.Unmarshal(ev["content_block"], &block) == nil && block != nil {
			if !fallbackBlockType(fieldString(block, "type")) {
				p.fallbackUnsafe = true
			}
			if strings.Contains(fieldString(block, "type"), "tool_use") {
				p.anyToolUse = true
			}
			return fieldString(block, "type") != "", nil
		}
		p.fallbackUnsafe = true
		return false, nil
	case "content_block_delta":
		var delta map[string]json.RawMessage
		if json.Unmarshal(ev["delta"], &delta) != nil || delta == nil || !fallbackDeltaType(fieldString(delta, "type")) {
			p.fallbackUnsafe = true
		}
		return hasContentPayload(ev["delta"]), nil
	case "message_stop":
		p.messageDone()
	}
	return false, nil
}

func fallbackBlockType(typ string) bool {
	switch typ {
	case "text", "thinking", "redacted_thinking":
		return true
	}
	return false
}

func fallbackDeltaType(typ string) bool {
	switch typ {
	case "text_delta", "thinking_delta", "signature_delta":
		return true
	}
	return false
}

// A missing or null stop reason is allowed; a present value must have the
// wire type and value of the one-turn text answer.
func fallbackStopReason(raw json.RawMessage) bool {
	if isNullOrMissing(raw) {
		return true
	}
	s, ok := rawString(raw)
	return ok && (s == "" || s == "end_turn")
}

func isJSONFalse(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("false"))
}

// messageDone records that the message being streamed is complete (its
// message_delta or message_stop came): an api_retry no longer forgives it.
func (p *parser) messageDone() {
	if !p.curStarted || p.curDone {
		return
	}
	p.curDone = true
	if p.curID == "" {
		p.doneIdless++
		return
	}
	if len(p.doneIDs) < maxMessageIDs {
		if p.doneIDs == nil {
			p.doneIDs = map[string]bool{}
		}
		p.doneIDs[p.curID] = true
	}
}

// markStop records a stop reason that decides the outcome whenever it was
// seen (sticky).
func (p *parser) markStop(s string) {
	switch s {
	case "refusal":
		p.sawRefusal = true
	case "max_tokens":
		p.sawMaxTokens = true
	case stopContextWindow:
		p.sawContextWindow = true
	}
}

// onAssistant reads an assistant event. first: it counts for OnFirstEvent
// (a synthetic error message of the CLI does not); safety: e is a safety
// failure.
func (p *parser) onAssistant(line []byte) (first bool, e *Error, safety bool) {
	var w struct {
		Message *struct {
			ID         json.RawMessage `json:"id"`
			Model      json.RawMessage `json:"model"`
			StopReason json.RawMessage `json:"stop_reason"`
			Usage      json.RawMessage `json:"usage"`
			Content    []struct {
				Type string          `json:"type"`
				Text json.RawMessage `json:"text"`
				Name json.RawMessage `json:"name"`
				ID   json.RawMessage `json:"id"`
			} `json:"content"`
		} `json:"message"`
		Error             json.RawMessage `json:"error"`
		IsAPIErrorMessage json.RawMessage `json:"is_api_error_message"`
		APIErrorStatus    json.RawMessage `json:"api_error_status"`
		APIError          json.RawMessage `json:"api_error"`
		APIErrorCode      json.RawMessage `json:"api_error_code"`
		ParentToolUseID   json.RawMessage `json:"parent_tool_use_id"`
	}
	if err := json.Unmarshal(line, &w); err != nil {
		return false, p.errf(KindBadOutput, "an assistant event of the CLI could not be read"), false
	}
	p.noteCredits(w.APIErrorCode, w.APIError)
	if id, ok := rawString(w.ParentToolUseID); ok && id != "" {
		return false, p.errf(KindUnexpectedAgent, "the CLI ran a sub-agent"), true
	}
	errName, _ := rawString(w.Error)
	apiErr, _ := rawBool(w.IsAPIErrorMessage)
	synthetic := errName != "" || apiErr
	if synthetic {
		p.fallbackUnsafe = true
	}
	if errName != "" {
		p.asstErr = errName
	}
	if s := httpStatus(w.APIErrorStatus); s > 0 {
		p.asstStatus = s
	}
	if w.Message == nil {
		p.fallbackUnsafe = true
		return false, nil, false
	}
	if !fallbackStopReason(w.Message.StopReason) {
		p.fallbackUnsafe = true
	}
	var modelEvent bool
	for _, b := range w.Message.Content {
		if !fallbackBlockType(b.Type) {
			p.fallbackUnsafe = true
		}
		if b.Type != "" && b.Type != "text" {
			modelEvent = true
		}
		switch {
		case b.Type == "text":
			t, ok := rawString(b.Text)
			if !ok { // missing, null or not a string: not dropped silently
				return false, p.errf(KindBadOutput, "an assistant text block of the CLI has no text"), false
			}
			if t != "" {
				modelEvent = true
				if p.schema && !synthetic && !p.enforceSeen {
					if p.modelText.Len()+len(t) > maxFallbackTextBytes {
						p.modelTextOverflow = true
					} else if !p.modelTextOverflow {
						p.modelText.WriteString(t)
					}
				}
			}
			if synthetic && len(p.errorTexts) < maxErrorTexts {
				if len(t) > maxErrorTextBytes {
					t = t[:maxErrorTextBytes]
				}
				p.errorTexts = append(p.errorTexts, t)
			}
		case strings.Contains(b.Type, "tool_use"):
			p.anyToolUse = true
			name, _ := rawString(b.Name)
			if !(p.schema && b.Type == "tool_use" && name == toolStructuredOutput) {
				// The tool's name is the model's output: not quoted.
				return false, p.errf(KindUnexpectedAgent, "the model called a tool (%s block)", token(b.Type)), true
			}
			p.soCalls++
			if id, ok := rawString(b.ID); ok && id != "" && len(p.soIDs) < maxMessageIDs {
				if p.soIDs == nil {
					p.soIDs = map[string]bool{}
				}
				p.soIDs[id] = true
			}
		}
	}
	if !synthetic {
		if id, ok := rawString(w.Message.ID); ok && id != "" {
			modelEvent = true
			if e := p.sawMessage(id); e != nil {
				return false, e, true
			}
		}
		if m, ok := rawString(w.Message.Model); ok && m != "" && !strings.HasPrefix(m, "<") {
			modelEvent = true
			p.asstModel = m
		}
	}
	if s, ok := rawString(w.Message.StopReason); ok && s != "" {
		if s != "end_turn" {
			p.fallbackUnsafe = true
		}
		modelEvent = true
		p.asstStop = s
		p.markStop(s)
	}
	return !synthetic && (modelEvent || hasEventUsage(w.Message.Usage)), nil, false
}

// ---- user ----

// onUser reads the CLI's exact synthetic schema enforcement prompt, or an
// error tool_result of a StructuredOutput call of this run (the CLI's schema
// check refused the output; verified with 2.1.330: the result then says
// error_max_turns). The tool result's content quotes the model's output
// and is never read.
func (p *parser) onUser(line []byte) {
	if p.schema && p.soCalls == 0 {
		var w struct {
			Synthetic bool `json:"isSynthetic"`
			Message   struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &w) == nil && w.Synthetic && len(w.Message.Content) == 1 &&
			w.Message.Content[0].Type == "text" && w.Message.Content[0].Text == "[structured-output-enforce] You MUST call the StructuredOutput tool to complete this request. Call this tool now." {
			p.enforceSeen = true
		}
	}
	if !p.schema || p.soCalls == 0 {
		return
	}
	var w struct {
		Message *struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &w) != nil || w.Message == nil {
		return
	}
	var blocks []struct {
		Type      string          `json:"type"`
		IsError   json.RawMessage `json:"is_error"`
		ToolUseID json.RawMessage `json:"tool_use_id"`
	}
	if json.Unmarshal(w.Message.Content, &blocks) != nil { // a string content is no tool result
		return
	}
	for _, b := range blocks {
		if b.Type != "tool_result" {
			continue
		}
		isErr, _ := rawBool(b.IsError)
		id, _ := rawString(b.ToolUseID)
		if isErr && (p.soIDs[id] || len(p.soIDs) == 0) {
			p.soRejected = true
		}
	}
}

// ---- rate_limit_event ----

// parseLimits reads a rate_limit_event leniently (nil when it holds nothing
// usable). Verified shape (2.1.330):
//
//	{"type":"rate_limit_event","rate_limit_info":{"status":"allowed",
//	 "resetsAt":1795486800,"rateLimitType":"five_hour","overageStatus":"rejected",
//	 "overageDisabledReason":"org_level_disabled","isUsingOverage":false,
//	 "unifiedWindows":{"five_hour":{"utilization":0,"resetsAt":1795486800,
//	 "status":"allowed"},"seven_day":{...}}}}
//
// The Agent SDK's snake_case spelling (rate_limit_info.{status, resets_at,
// rate_limit_type, utilization, overage_status, is_using_overage}) is
// accepted too; its top-level utilization becomes a window named after the
// limit type.
func parseLimits(line []byte) *Limits {
	var w map[string]json.RawMessage
	if json.Unmarshal(line, &w) != nil {
		return nil
	}
	m := w
	if raw, ok := firstOf(w, "rate_limit_info", "rateLimitInfo"); ok {
		var info map[string]json.RawMessage
		if json.Unmarshal(raw, &info) != nil || info == nil {
			return nil
		}
		m = info
	}
	var l Limits
	l.Status = fieldString(m, "status")
	l.Type = fieldString(m, "rateLimitType", "rate_limit_type")
	if raw, ok := firstOf(m, "resetsAt", "resets_at"); ok {
		l.ResetsAt = rawTime(raw)
	}
	l.Overage.Status = fieldString(m, "overageStatus", "overage_status")
	l.Overage.DisabledReason = fieldString(m, "overageDisabledReason", "overage_disabled_reason")
	l.ErrorCode = fieldString(m, "errorCode", "error_code")
	if raw, ok := firstOf(m, "isUsingOverage", "is_using_overage"); ok {
		if b, ok := rawBool(raw); ok {
			l.Overage.InUse, l.Overage.Known = b, true
		}
	}
	if raw, ok := firstOf(m, "unifiedWindows", "unified_windows"); ok {
		var wins map[string]json.RawMessage
		if json.Unmarshal(raw, &wins) == nil {
			ids := make([]string, 0, len(wins))
			for id := range wins {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			for _, id := range ids {
				if len(l.Windows) == maxWindows {
					break
				}
				var wm map[string]json.RawMessage
				if json.Unmarshal(wins[id], &wm) != nil || wm == nil {
					continue
				}
				win := Window{ID: id, Status: fieldString(wm, "status")}
				if raw, ok := firstOf(wm, "utilization"); ok {
					if f, ok := rawNumber(raw); ok {
						win.Utilization = &f
					}
				}
				if raw, ok := firstOf(wm, "resetsAt", "resets_at"); ok {
					win.ResetsAt = rawTime(raw)
				}
				l.Windows = append(l.Windows, win)
			}
		}
	}
	if len(l.Windows) == 0 {
		if raw, ok := firstOf(m, "utilization"); ok {
			if f, ok := rawNumber(raw); ok {
				l.Windows = []Window{{ID: l.Type, Utilization: &f, ResetsAt: cloneTime(l.ResetsAt), Status: l.Status}}
			}
		}
	}
	if l.Status == "" && l.Type == "" && l.ResetsAt == nil && len(l.Windows) == 0 &&
		l.Overage.Status == "" && !l.Overage.Known && l.ErrorCode == "" {
		return nil
	}
	return &l
}

// ---- result ----

type wireUsage struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreation            *struct {
		Ephemeral1h *int64 `json:"ephemeral_1h_input_tokens"`
		Ephemeral5m *int64 `json:"ephemeral_5m_input_tokens"`
	} `json:"cache_creation"`
	OutputTokensDetails *struct {
		ThinkingTokens *int64 `json:"thinking_tokens"`
	} `json:"output_tokens_details"`
}

func (u *wireUsage) usage() Usage {
	if u == nil {
		return Usage{}
	}
	valid := func(p *int64) bool { return p != nil && *p >= 0 }
	v := func(p *int64) int64 {
		if !valid(p) {
			return 0
		}
		return *p
	}
	out := Usage{
		// Downstream pricing needs both counts. Keep any reported details even when one is missing.
		Present:                  valid(u.InputTokens) && valid(u.OutputTokens),
		InputTokens:              v(u.InputTokens),
		OutputTokens:             v(u.OutputTokens),
		CacheCreationInputTokens: v(u.CacheCreationInputTokens),
		CacheReadInputTokens:     v(u.CacheReadInputTokens),
	}
	if u.CacheCreation != nil {
		out.CacheWrite1hTokens = v(u.CacheCreation.Ephemeral1h)
		out.CacheWrite5mTokens = v(u.CacheCreation.Ephemeral5m)
		if !valid(u.CacheCreationInputTokens) {
			out.CacheCreationInputTokens = out.CacheWrite1hTokens + out.CacheWrite5mTokens
		}
	}
	if u.OutputTokensDetails != nil {
		out.ThinkingTokens = v(u.OutputTokensDetails.ThinkingTokens)
		out.ThinkingTokensKnown = valid(u.OutputTokensDetails.ThinkingTokens)
	}
	return out
}

func (p *parser) onResult(line []byte) {
	var w struct {
		Subtype           *string         `json:"subtype"`
		IsError           *bool           `json:"is_error"`
		TerminalReason    *string         `json:"terminal_reason"`
		Result            *string         `json:"result"`
		StructuredOutput  json.RawMessage `json:"structured_output"`
		Usage             *wireUsage      `json:"usage"`
		TotalCostUSD      *float64        `json:"total_cost_usd"`
		StopReason        *string         `json:"stop_reason"`
		NumTurns          *int            `json:"num_turns"`
		APIErrorStatus    json.RawMessage `json:"api_error_status"`
		APIError          json.RawMessage `json:"api_error"`
		APIErrorCode      json.RawMessage `json:"api_error_code"`
		PermissionDenials json.RawMessage `json:"permission_denials"`
		Errors            json.RawMessage `json:"errors"`
		ModelUsage        json.RawMessage `json:"modelUsage"`
	}
	if err := json.Unmarshal(line, &w); err != nil {
		p.result, p.resultErr = nil, p.errf(KindBadOutput, "the CLI's result event could not be read (a field has an unexpected type)")
		return
	}
	if w.IsError == nil {
		p.result, p.resultErr = nil, p.errf(KindIncompatible, "the CLI's result event has no is_error")
		return
	}
	r := &resultInfo{isError: *w.IsError, usage: w.Usage.usage(), cost: w.TotalCostUSD}
	if w.Subtype != nil {
		r.subtype = *w.Subtype
	}
	if w.TerminalReason != nil {
		r.terminalReason = *w.TerminalReason
	}
	if w.Result != nil {
		r.text, r.hasText = *w.Result, true
	}
	if !isNullOrMissing(w.StructuredOutput) {
		r.structured = append(json.RawMessage(nil), w.StructuredOutput...)
	}
	if w.StopReason != nil {
		r.stopReason = *w.StopReason
	}
	if w.NumTurns != nil {
		r.numTurns = *w.NumTurns
	}
	r.apiErrorStatus = httpStatus(w.APIErrorStatus)
	p.noteCredits(w.APIErrorCode, w.APIError)
	if !isNullOrMissing(w.PermissionDenials) {
		var d []json.RawMessage
		if json.Unmarshal(w.PermissionDenials, &d) != nil {
			p.result, p.resultErr = nil, p.errf(KindBadOutput, "the CLI's result event could not be read (permission_denials)")
			return
		}
		r.denials = len(d)
	}
	if !isNullOrMissing(w.Errors) {
		var list []json.RawMessage
		if json.Unmarshal(w.Errors, &list) == nil {
			for _, raw := range list {
				if s, ok := rawString(raw); ok && len(r.errors) < maxErrorTexts {
					if len(s) > maxErrorTextBytes {
						s = s[:maxErrorTextBytes]
					}
					r.errors = append(r.errors, s)
				}
			}
		}
	}
	r.model = firstKey(w.ModelUsage)
	var usage map[string]json.RawMessage
	if json.Unmarshal(w.ModelUsage, &usage) == nil {
		r.models = len(usage)
		for _, raw := range usage {
			var entry map[string]json.RawMessage
			if json.Unmarshal(raw, &entry) == nil {
				if prov, ok := rawString(entry["provider"]); ok {
					r.providers = append(r.providers, prov)
				}
			}
		}
	}
	p.result, p.resultErr = r, nil
}

// firstKey returns the first key of a JSON object in document order ("" when
// raw is not an object or has no key).
func firstKey(raw json.RawMessage) string {
	if isNullOrMissing(raw) {
		return ""
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return ""
	}
	t, err := dec.Token()
	if err != nil {
		return ""
	}
	k, _ := t.(string)
	return k
}

// verdict is the outcome of the stream after the process ended: a safety
// failure, else a failure that stopped the stream before a result, else the
// result's outcome. ok false: none of them (the CLI ended without a result;
// the caller classifies that).
func (p *parser) verdict() (resp Response, err error, ok bool) {
	withLimits := func(e *Error) error {
		c := *e
		c.Limits = p.limits.clone()
		return &c
	}
	switch {
	case p.safetyErr != nil:
		return Response{}, withLimits(p.safetyErr), true
	case p.abortErr != nil:
		return Response{}, withLimits(p.abortErr), true
	case p.resultErr != nil:
		return Response{}, withLimits(p.resultErr), true
	case p.result != nil:
		resp, err := p.outcome()
		return resp, err, true
	}
	return Response{}, nil, false
}

// outcome turns the result into the Response or the *Error. Success is a
// whitelist: is_error false, terminal_reason "completed" (or missing), a
// stop reason of end_turn (tool_use with a schema), a subtype that does
// not start with "error", a turn count the request allows, the init checks
// passed (apiKeySource "none", served by Anthropic, every modelUsage
// provider "firstParty"), and a result text or structured output. The
// exact schema enforcement fallback supplies its assistant text as the result.
func (p *parser) outcome() (Response, error) {
	r := p.result
	fail := func(k Kind, detail string) error {
		return &Error{Kind: k, Detail: detail, Usage: r.usage, ReportedCostUSD: r.cost, CLIVersion: p.version, Limits: p.limits.clone(), Model: p.modelOf(r),
			MultiModel: r.models > 1}
	}

	// Check attribution before interpreting stop reasons or choosing a retry.
	for _, prov := range r.providers {
		if prov != "firstParty" {
			return Response{}, fail(KindWrongBilling, fmt.Sprintf("the answer came from provider %s, not the subscription", token(prov)))
		}
	}
	// A single text answer followed only by the CLI's own enforcement prompt
	// is not a second model turn. The result has no text, so use the assistant
	// text after the existing billing and safety checks.
	credits, _ := p.modelNeedsCredits()
	textEnforced := p.schema && p.sawInit && !p.anyToolUse && p.soCalls == 0 && !p.fallbackUnsafe && !p.modelTextOverflow &&
		len(p.messageIDs)+p.idlessStarts == 1 && p.enforceSeen && p.userEvents == 1 && !p.postEnforceOutput &&
		strings.TrimSpace(p.modelText.String()) != "" && r.subtype == "error_max_turns" && r.terminalReason == "max_turns" &&
		r.isError && !r.hasText && r.structured == nil && r.stopReason == "end_turn" && r.numTurns == 2 && r.denials == 0 &&
		r.apiErrorStatus == 0 && p.asstErr == "" && !credits && !p.limits.rejected()
	// The structured output did not match the schema: with --max-turns 1
	// the CLI's check answers the only StructuredOutput call with an error
	// tool result and stops at the turn limit (verified with 2.1.330:
	// subtype error_max_turns, terminal_reason max_turns, is_error true,
	// stop_reason tool_use, usage billed). An unusable answer, not an agent:
	// the check's message quotes the model's output and is not kept.
	if p.schema && p.soCalls > 0 && (p.soRejected || r.subtype == "error_max_turns" || r.terminalReason == "max_turns") {
		return Response{}, fail(KindBadOutput, "the structured output did not match the JSON schema")
	}
	// Agent behaviour fails the run whatever is_error says.
	switch r.subtype {
	case "error_max_turns":
		if !textEnforced {
			return Response{}, fail(KindUnexpectedAgent, fmt.Sprintf("the CLI stopped at the turn limit after %d turn(s) (error_max_turns)", r.numTurns))
		}
	case "error_max_structured_output_retries":
		return Response{}, fail(KindBadOutput, "the CLI found no valid structured output (error_max_structured_output_retries)")
	}
	if r.denials > 0 {
		return Response{}, fail(KindUnexpectedAgent, fmt.Sprintf("the CLI denied %d permission request(s)", r.denials))
	}
	if want := p.turnsAllowed(); r.numTurns > want {
		return Response{}, fail(KindUnexpectedAgent, fmt.Sprintf("the CLI took %d turns; this request needs %d", r.numTurns, want))
	}

	// A refusal, a truncation or an overflow of the context window said by
	// any of the stop reasons (any message_delta's or assistant message's of
	// the run, sticky across an api_retry, and the result's) decides;
	// otherwise the last message_delta's stop reason wins over the result's,
	// the result's over the message's.
	switch {
	case p.sawRefusal || r.stopReason == "refusal":
		return Response{}, fail(KindRefusal, "the model refused to answer (stop_reason refusal)")
	case p.sawMaxTokens || r.stopReason == "max_tokens":
		return Response{}, fail(KindTruncated, "the answer reached the output limit (stop_reason max_tokens)")
	case p.sawContextWindow || r.stopReason == stopContextWindow:
		return Response{}, fail(KindRejected, "the request does not fit the model's context window ("+stopContextWindow+")")
	}
	stop := p.deltaStop
	if stop == "" {
		stop = r.stopReason
	}
	if stop == "" {
		stop = p.asstStop
	}

	if !textEnforced && (r.isError || (r.terminalReason != "" && r.terminalReason != "completed") || strings.HasPrefix(r.subtype, "error")) {
		return Response{}, p.failure(r)
	}
	if !(stop == "end_turn" || p.schema && stop == "tool_use") {
		if stop == "" {
			return Response{}, fail(KindBadOutput, "the CLI reported no stop reason")
		}
		return Response{}, fail(KindBadOutput, fmt.Sprintf("the CLI reported the stop reason %s, which LectureFlow does not accept", token(stop)))
	}

	if !p.sawInit {
		return Response{}, fail(KindIncompatible, "the CLI sent no init event: its tools and billing could not be checked")
	}
	if p.apiKeySource != "none" {
		return Response{}, fail(KindWrongBilling, fmt.Sprintf("the CLI is not using the subscription (apiKeySource %s)", token(p.apiKeySource)))
	}
	if p.served != nil && !*p.served {
		return Response{}, fail(KindWrongBilling, "the CLI is not served by Anthropic (a cloud provider), so not by the subscription")
	}
	if textEnforced {
		r.text, r.hasText = p.modelText.String(), true
	}
	if !r.hasText && r.structured == nil {
		return Response{}, fail(KindBadOutput, "the CLI's result has neither a text nor a structured output")
	}

	resp := Response{
		Text:            r.text,
		Structured:      r.structured,
		Usage:           r.usage,
		ReportedCostUSD: r.cost,
		StopReason:      stop,
		NumTurns:        r.numTurns,
		Limits:          p.limits.clone(),
		APIKeySource:    p.apiKeySource,
		APIRetries:      p.retries,
		CLIVersion:      p.version,
		Model:           p.modelOf(r),
		MultiModel:      r.models > 1,
	}
	return resp, nil
}

// modelOf is the full model ID that answered: the first key of the
// result's modelUsage (an alias resolved by the CLI), else the assistant
// message's model, else the init event's.
func (p *parser) modelOf(r *resultInfo) string {
	switch {
	case r != nil && r.model != "":
		return r.model
	case p.asstModel != "":
		return p.asstModel
	}
	return p.model
}

// turnsAllowed is the most turns a run may take: 1, or 2 with a schema (the
// StructuredOutput call and its tool result count as a turn).
func (p *parser) turnsAllowed() int {
	if p.schema {
		return 2
	}
	return 1
}

// noteCredits notes an api_error_code / api_error (of an assistant event or
// the result) that says paid usage credits are needed.
func (p *parser) noteCredits(code, name json.RawMessage) {
	if c, _ := rawString(code); c == errorCodeCreditsRequired {
		p.creditsCode = true
	}
	if n, _ := rawString(name); n == apiErrorModelNeedsCredits {
		p.creditsByName = true
	}
}

// modelNeedsCredits decides, once the result is in, whether the run failed
// because the model needs paid usage credits on the plan
// (KindModelNeedsCredits): the API error's name says so; or the code
// "credits_required" came with a rate limit event that names no limit type
// and no window (the shape of the real stream, i-fable-credits). The code
// with a limit type or a window, or with no rate limit event at all, is not
// enough: it might also mean a used-up plan that more credits would extend
// (not verified), and that has to wait (a plan limit), not fail for good.
func (p *parser) modelNeedsCredits() (bool, string) {
	if p.creditsByName {
		return true, apiErrorModelNeedsCredits
	}
	if l := p.limits; p.creditsCode && l != nil && l.Type == "" && len(l.Windows) == 0 {
		return true, errorCodeCreditsRequired
	}
	return false, ""
}

// failure classifies a result that reports an error. Order: a model that
// needs paid usage credits on the plan (modelNeedsCredits: the CLI also
// says "rejected" with a reset time then, but waiting does not help); a
// rejecting binding rate limit; an unknown model (the assistant's "model_not_found",
// HTTP 404); "Not logged in"; an authentication failure (the assistant's
// "authentication_failed", HTTP 401: the subscription's sign-in, since the
// billing checks passed); the CLI's other messages (errorPhrases); the
// assistant's other error names; 429 / 529 / 5xx; else KindCrashed.
func (p *parser) failure(r *resultInfo) error {
	e := &Error{Usage: r.usage, ReportedCostUSD: r.cost, CLIVersion: p.version, Limits: p.limits.clone(), Model: p.modelOf(r), MultiModel: r.models > 1}
	status := r.apiErrorStatus
	if status == 0 {
		status = p.asstStatus
	}
	if status == 0 {
		status = p.lastRetryHTTP
	}
	e.Status = status
	if ok, why := p.modelNeedsCredits(); ok {
		e.Kind = KindModelNeedsCredits
		e.Detail = "the model needs paid usage credits on this plan (" + why + ")"
		return e
	}
	if p.limits.rejected() {
		e.Kind, e.ResetsAt = KindPlanLimit, p.limits.resetsAt()
		e.Detail = "the subscription's usage limit is reached (rate limit rejected"
		if t := token(p.limits.Type); p.limits.Type != "" && t != "?" {
			e.Detail += ", " + t
		}
		e.Detail += ")"
		return e
	}
	texts := append([]string{r.text}, r.errors...)
	texts = append(texts, p.errorTexts...)
	text := classifyText(texts...)
	var k Kind
	switch {
	case p.asstErr == "model_not_found" || status == 404:
		k = KindBadModel
	case text == KindSignedOut:
		k = KindSignedOut
	case p.asstErr == "authentication_failed" || status == 401:
		k = KindLoginExpired
	case text != 0:
		k = text
	case p.asstErr == "max_output_tokens":
		k = KindTruncated
	case p.asstErr == "billing_error":
		k = KindWrongBilling
	case p.asstErr == "invalid_request", p.asstErr == stopContextWindow:
		k = KindRejected
	case p.asstErr == "server_error" || p.asstErr == "rate_limit":
		k = KindThrottled
	case status == 429 || status == 529 || status >= 500:
		k = KindThrottled
	}
	e.Kind = k
	switch k {
	case KindSignedOut:
		e.Detail = "the CLI is not signed in; run `claude auth login` in a terminal"
	case KindLoginExpired:
		e.Detail = "the CLI's sign-in was rejected or has expired; run `claude auth login` in a terminal"
	case KindPlanLimit:
		e.Detail = "the subscription's usage limit is reached"
		// Known by its text only: a reset time only from a binding limit
		// that does reject (else none; the caller tries again later).
		if p.limits.rejected() {
			e.ResetsAt = p.limits.resetsAt()
		}
	case KindThrottled:
		e.Detail = "the service is limiting or rejecting requests for now"
		if status > 0 {
			e.Detail += fmt.Sprintf(" (HTTP %d)", status)
		}
	case KindBadModel:
		e.Detail = "the CLI does not recognise the model name, or the account has no access to it"
	case KindTruncated:
		e.Detail = "the answer reached the output limit (max_output_tokens)"
	case KindWrongBilling:
		e.Detail = "the API reported a billing error: the CLI is not using the subscription as expected"
	case KindRejected:
		e.Detail = "the API rejected the request as invalid (invalid_request)"
		if p.asstErr == stopContextWindow {
			e.Detail = "the request does not fit the model's context window (" + stopContextWindow + ")"
		}
	default:
		e.Kind = KindCrashed
		st := "none"
		if status > 0 {
			st = strconv.Itoa(status)
		}
		reason := "none"
		if r.terminalReason != "" {
			reason = token(r.terminalReason)
		}
		e.Detail = fmt.Sprintf("the CLI reported an error it did not explain (terminal_reason %s, api_error_status %s)", reason, st)
	}
	return e
}

// ---- lenient field readers ----

func isNullOrMissing(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || bytes.Equal(raw, []byte("null"))
}

func firstOf(m map[string]json.RawMessage, keys ...string) (json.RawMessage, bool) {
	for _, k := range keys {
		if raw, ok := m[k]; ok && !isNullOrMissing(raw) {
			return raw, true
		}
	}
	return nil, false
}

// fieldString is the first of keys that holds a string ("" when none).
func fieldString(m map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		if s, ok := rawString(m[k]); ok {
			return s
		}
	}
	return ""
}

func rawString(raw json.RawMessage) (string, bool) {
	if isNullOrMissing(raw) {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

func rawBool(raw json.RawMessage) (bool, bool) {
	if isNullOrMissing(raw) {
		return false, false
	}
	var b bool
	if json.Unmarshal(raw, &b) != nil {
		return false, false
	}
	return b, true
}

func rawNumber(raw json.RawMessage) (float64, bool) {
	if isNullOrMissing(raw) {
		return 0, false
	}
	var f float64
	if json.Unmarshal(raw, &f) != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// httpStatus reads an HTTP status code (0 when raw is not one).
func httpStatus(raw json.RawMessage) int {
	f, ok := rawNumber(raw)
	if !ok || f < 100 || f > 999 || f != math.Trunc(f) {
		return 0
	}
	return int(f)
}

// rawTime reads a time as Unix seconds (verified for resetsAt), Unix
// milliseconds (values that only make sense as such), a numeric string, or
// an RFC 3339 string.
func rawTime(raw json.RawMessage) *time.Time {
	if f, ok := rawNumber(raw); ok {
		return unixTime(f)
	}
	s, ok := rawString(raw)
	if !ok || s == "" {
		return nil
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return unixTime(f)
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			t = t.UTC()
			return &t
		}
	}
	return nil
}

func unixTime(f float64) *time.Time {
	if f <= 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	if f > 1e12 { // milliseconds
		if f > 1e14 { // beyond year 5000: not a time
			return nil
		}
		t := time.UnixMilli(int64(math.Round(f))).UTC()
		return &t
	}
	if f > 1e11 { // beyond year 5000: not a time
		return nil
	}
	sec, frac := math.Modf(f)
	t := time.Unix(int64(sec), int64(frac*1e9)).UTC()
	return &t
}
