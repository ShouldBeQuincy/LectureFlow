// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// feed writes chunks to a parser as exec would and returns its verdict.
func feed(p *parser, chunks ...string) (Response, error) {
	for _, c := range chunks {
		_, _ = p.Write([]byte(c))
	}
	p.flush()
	resp, err, ok := p.verdict()
	if !ok {
		return Response{}, errors.New("no result")
	}
	return resp, err
}

const (
	unitInit = `{"type":"system","subtype":"init","tools":[],"mcp_servers":[],"model":"claude-haiku-5-5","apiKeySource":"none","claude_code_version":"2.1.330"}`
	unitOK   = `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","stop_reason":"end_turn","num_turns":1,"result":"done"}`
)

func TestParserSplitsChunksAndCRLF(t *testing.T) {
	p := &parser{}
	line := unitInit + "\r\n" + `{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"a"}]}}` + "\r\n" + unitOK // no final newline
	var chunks []string
	for i := 0; i < len(line); i += 7 {
		chunks = append(chunks, line[i:min(i+7, len(line))])
	}
	resp, err := feed(p, chunks...)
	if err != nil || resp.Text != "done" || resp.Model != "claude-haiku-5-5" {
		t.Fatalf("resp %+v, err %v", resp, err)
	}
}

// Thinking blocks and the other ignored events do not disturb a success;
// the text is the result's.
func TestParserIgnoresThinkingAndOtherEvents(t *testing.T) {
	p := &parser{}
	resp, err := feed(p, unitInit+"\n",
		`{"type":"assistant","message":{"id":"m1","model":"claude-haiku-5-5","content":[{"type":"thinking","thinking":"secret plan","signature":"x"}]}}`+"\n",
		`{"type":"assistant","message":{"id":"m1","model":"claude-haiku-5-5","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}}`+"\n",
		`{"type":"user","message":{"content":[{"type":"tool_result","content":"ignored"}]}}`+"\n",
		`{"type":"system","subtype":"thinking_tokens","estimated_tokens":50}`+"\n",
		`{"type":"system","subtype":"status","status":"requesting"}`+"\n",
		`{"type":"system","subtype":"hook_response","outcome":"cancelled"}`+"\n",
		unitOK+"\n")
	if err != nil || resp.Text != "done" || resp.Model != "claude-haiku-5-5" {
		t.Fatalf("resp %+v, err %v", resp, err)
	}
}

// A success needs a result text or a structured output; the assistant's
// text is no stand-in.
func TestParserSuccessNeedsResultText(t *testing.T) {
	p := &parser{}
	_, err := feed(p, unitInit+"\n",
		`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"a"}]}}`+"\n",
		`{"type":"result","is_error":false,"terminal_reason":"completed","stop_reason":"end_turn","num_turns":1}`+"\n")
	mustKind(t, err, KindBadOutput)

	p = &parser{schema: true}
	resp, err := feed(p, unitInit+"\n",
		`{"type":"result","is_error":false,"terminal_reason":"completed","stop_reason":"tool_use","num_turns":2,"structured_output":{"zh":"x"}}`+"\n")
	if err != nil || string(resp.Structured) != `{"zh":"x"}` || resp.Text != "" {
		t.Fatalf("structured only: resp %+v, err %v", resp, err)
	}
}

// An assistant text block whose text is missing or not a string fails.
func TestParserTextBlockOfTheWrongType(t *testing.T) {
	for _, block := range []string{`{"type":"text","text":5}`, `{"type":"text"}`, `{"type":"text","text":null}`} {
		p := &parser{}
		_, err := feed(p, unitInit+"\n", `{"type":"assistant","message":{"id":"m1","content":[`+block+`]}}`+"\n", unitOK+"\n")
		mustKind(t, err, KindBadOutput)
	}
}

func TestParserUsagePresence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		usage string // JSON value, or empty to omit the field
		want  Usage
	}{
		{"missing usage", "", Usage{}},
		{"null usage", `null`, Usage{}},
		{"empty object", `{}`, Usage{}},
		{"both null", `{"input_tokens":null,"output_tokens":null}`, Usage{}},
		{"input alone", `{"input_tokens":7}`, Usage{InputTokens: 7}},
		{"output alone", `{"output_tokens":11}`, Usage{OutputTokens: 11}},
		{"null input with zero output", `{"input_tokens":null,"output_tokens":0}`, Usage{}},
		{"null output with zero input", `{"input_tokens":0,"output_tokens":null}`, Usage{}},
		{"negative input", `{"input_tokens":-1,"output_tokens":11}`, Usage{OutputTokens: 11}},
		{"negative output", `{"input_tokens":7,"output_tokens":-1}`, Usage{InputTokens: 7}},
		{"explicit zero pair", `{"input_tokens":0,"output_tokens":0}`, Usage{Present: true}},
		{"complete counts", `{"input_tokens":7,"output_tokens":11}`, Usage{Present: true, InputTokens: 7, OutputTokens: 11}},
		{"details only", `{"cache_read_input_tokens":5,"cache_creation_input_tokens":10,` +
			`"cache_creation":{"ephemeral_1h_input_tokens":3,"ephemeral_5m_input_tokens":7},"output_tokens_details":{"thinking_tokens":2}}`,
			Usage{CacheReadInputTokens: 5, CacheCreationInputTokens: 10, CacheWrite1hTokens: 3, CacheWrite5mTokens: 7, ThinkingTokens: 2, ThinkingTokensKnown: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			field := ""
			if tc.usage != "" {
				field = `,"usage":` + tc.usage
			}
			resp, err := feed(&parser{}, unitInit+"\n", `{"type":"result","is_error":false,"stop_reason":"end_turn","result":"done"`+field+`}`)
			if err != nil || resp.Usage != tc.want {
				t.Fatalf("success: usage %+v, err %v, want %+v", resp.Usage, err, tc.want)
			}
			_, err = feed(&parser{}, unitInit+"\n", `{"type":"result","is_error":true,"stop_reason":"refusal"`+field+`}`)
			if got := mustKind(t, err, KindRefusal).Usage; got != tc.want {
				t.Errorf("refusal: usage %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Model activity may be reported by content or usage even without public
// identifiers. An empty transport event cannot mark the first model answer.
func TestParserModelActivityEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		want       int
	}{
		{"empty delta", `{"type":"stream_event","event":{"type":"content_block_delta","delta":{}}}`, 0},
		{"empty text delta", `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":""}}}`, 0},
		{"text delta", `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"fixture"}}}`, 1},
		{"text delta without identifiers", `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"text":"fixture"}}}`, 1},
		{"empty assistant identifiers", `{"type":"assistant","message":{"id":"","model":"","stop_reason":"","content":[],"usage":{}}}`, 0},
		{"assistant text without identifiers", `{"type":"assistant","message":{"id":"","model":"","content":[{"type":"text","text":"fixture"}]}}`, 1},
		{"message start text without identifiers", `{"type":"stream_event","event":{"type":"message_start","message":{"content":[{"type":"text","text":"fixture"}]}}}`, 1},
		{"only a reported count", `{"type":"assistant","message":{"usage":{"output_tokens":3}}}`, 1},
		{"only reported zero counts", `{"type":"assistant","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`, 1},
		{"null counts", `{"type":"assistant","message":{"usage":{"input_tokens":null,"output_tokens":null}}}`, 0},
		{"message delta with reported zero", `{"type":"stream_event","event":{"type":"message_delta","delta":{},"usage":{"output_tokens":0}}}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := 0
			p := &parser{onFirst: func() { first++ }}
			_, err := p.Write([]byte(unitInit + "\n" + tc.line + "\n"))
			if err != nil || p.abortErr != nil || p.safetyErr != nil || first != tc.want {
				t.Errorf("model events=%d, want %d; write=%v, parse=%v, safety=%v", first, tc.want, err, p.abortErr, p.safetyErr)
			}
		})
	}
	for _, tc := range []struct {
		name, usage string
		want        Usage
	}{
		{"final zero counts", `{"input_tokens":0,"output_tokens":0}`, Usage{Present: true}},
		{"final positive counts", `{"input_tokens":7,"output_tokens":3}`, Usage{Present: true, InputTokens: 7, OutputTokens: 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &parser{}
			resp, err := feed(p, unitInit+"\n", `{"type":"assistant","message":{"id":"","model":"","content":[]}}`+"\n", `{"type":"result","is_error":false,"stop_reason":"end_turn","result":"fixture","usage":`+tc.usage+"}")
			if err != nil || resp.Text != "fixture" || resp.Usage != tc.want {
				t.Fatalf("final answer and usage: got text %q, usage %+v, err %v", resp.Text, resp.Usage, err)
			}
		})
	}
}

// A terminal refusal proves that the model answered even when there was no
// first stream event. An init or local CLI failure supplies no such evidence.
func TestParserTerminalRefusalWithoutStreamEvent(t *testing.T) {
	refusal := func(usage string) string {
		return `{"type":"result","is_error":false,"stop_reason":"refusal","usage":` + usage + `}`
	}
	for _, tc := range []struct {
		name  string
		line  string
		kind  Kind // zero when the stream has no verdict
		usage Usage
	}{
		{"empty usage", refusal(`{}`), KindRefusal, Usage{}},
		{"input only", refusal(`{"input_tokens":7}`), KindRefusal, Usage{InputTokens: 7}},
		{"output only", refusal(`{"output_tokens":11}`), KindRefusal, Usage{OutputTokens: 11}},
		{"known zeros", refusal(`{"input_tokens":0,"output_tokens":0}`), KindRefusal, Usage{Present: true}},
		{"init only", "", 0, Usage{}},
		{"local hook before inference", `{"type":"system","subtype":"hook_started","hook_event":"SessionStart"}`, KindHooksActive, Usage{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &parser{onFirst: func() { t.Error("unexpected first model event") }}
			_, _ = p.Write([]byte(unitInit + "\n" + tc.line + "\n"))
			_, err, ok := p.verdict()
			if tc.kind == 0 {
				if ok || err != nil {
					t.Fatalf("init alone produced a verdict: ok=%v err=%v", ok, err)
				}
				return
			}
			if !ok {
				t.Fatal("missing verdict")
			}
			if got := mustKind(t, err, tc.kind).Usage; got != tc.usage {
				t.Errorf("usage %+v, want %+v", got, tc.usage)
			}
		})
	}
}

func TestParserModelPrefersModelUsage(t *testing.T) {
	p := &parser{}
	resp, err := feed(p, `{"type":"system","subtype":"init","tools":[],"mcp_servers":[],"model":"haiku","apiKeySource":"none"}`+"\n",
		`{"type":"result","is_error":false,"stop_reason":"end_turn","result":"x","modelUsage":{"claude-haiku-5-5":{"provider":"firstParty"},"claude-other":{}}}`+"\n")
	if err != nil || resp.Model != "claude-haiku-5-5" {
		t.Fatalf("resp %+v, err %v", resp, err)
	}
	if !resp.MultiModel {
		t.Fatal("two models in modelUsage, MultiModel false")
	}
	p = &parser{}
	resp, err = feed(p, `{"type":"system","subtype":"init","tools":[],"mcp_servers":[],"model":"claude-x","apiKeySource":"none"}`+"\n",
		`{"type":"result","is_error":false,"stop_reason":"end_turn","result":"x"}`+"\n")
	if err != nil || resp.Model != "claude-x" || resp.MultiModel {
		t.Fatalf("init fallback: resp %+v, err %v", resp, err)
	}
	p = &parser{}
	resp, err = feed(p, unitInit+"\n",
		`{"type":"result","is_error":false,"stop_reason":"end_turn","result":"x","modelUsage":{"claude-haiku-5-5":{}}}`+"\n")
	if err != nil || resp.MultiModel {
		t.Fatalf("one model: resp %+v, err %v", resp, err)
	}
	// A failure says it too.
	p = &parser{}
	_, err = feed(p, unitInit+"\n",
		`{"type":"result","is_error":false,"stop_reason":"refusal","num_turns":1,"result":"x","usage":{"input_tokens":1,"output_tokens":1},"modelUsage":{"claude-haiku-5-5":{},"claude-sonnet-5-5":{}}}`+"\n")
	if e := mustKind(t, err, KindRefusal); !e.MultiModel || e.Model != "claude-haiku-5-5" {
		t.Fatalf("refusal %+v", e)
	}
	p = &parser{}
	_, err = feed(p, unitInit+"\n",
		`{"type":"result","is_error":true,"terminal_reason":"api_error","api_error_status":529,"num_turns":1,"result":"x","modelUsage":{"claude-haiku-5-5":{},"claude-sonnet-5-5":{}}}`+"\n")
	if e := mustKind(t, err, KindThrottled); !e.MultiModel {
		t.Fatalf("throttled %+v", e)
	}
}

// A model that needs paid usage credits on the plan: the assistant's or the
// result's api_error "model_requires_usage_credits", or the code
// "credits_required" (the rate_limit_event's errorCode, an api_error_code)
// with a rate limit event that names no limit type and no window — then
// KindModelNeedsCredits, before a rejecting limit (no reset time: waiting
// does not help) and before the text of a limit. The code with a limit
// type or a window, or without any rate limit event, is not enough: a plan
// limit (with the reset time of C1) or what the rest of the result says.
func TestParserModelNeedsCredits(t *testing.T) {
	limit := func(info string) string { return `{"type":"rate_limit_event","rate_limit_info":` + info + "}\n" }
	asst := func(extra string) string {
		return `{"type":"assistant","message":{"id":"x","model":"<synthetic>","content":[{"type":"text","text":"You've hit your session limit"}]},` +
			`"error":"rate_limit","is_api_error_message":true,"api_error_status":429` + extra + "}\n"
	}
	result := func(extra string) string {
		return `{"type":"result","is_error":true,"terminal_reason":"api_error","api_error_status":429,"num_turns":1,"result":"r"` + extra + "}\n"
	}
	rejecting := limit(`{"status":"rejected","resetsAt":1800000000,"rateLimitType":"five_hour"}`)
	creditsShape := limit(`{"status":"rejected","resetsAt":1800000000,"errorCode":"credits_required"}`) // no type, no window
	weekly := limit(`{"status":"allowed","rateLimitType":"seven_day","errorCode":"credits_required",` +
		`"unifiedWindows":{"seven_day":{"status":"rejected","resetsAt":1800500000},"five_hour":{"status":"allowed","resetsAt":1800000000}}}`)
	for _, c := range []struct {
		name, stream string
		kind         Kind
		why          string     // the name in the detail (KindModelNeedsCredits)
		resets       *time.Time // the reset time (KindPlanLimit)
	}{
		// the code with an event of the real shape (no limit type, no window)
		{"rate_limit_event errorCode", creditsShape + asst("") + result(""), KindModelNeedsCredits, "credits_required", nil},
		{"rate_limit_event error_code", limit(`{"status":"rejected","error_code":"credits_required"}`) + result(""), KindModelNeedsCredits, "credits_required", nil},
		{"assistant api_error_code, event of the real shape", creditsShape + asst(`,"api_error_code":"credits_required"`) + result(""), KindModelNeedsCredits, "credits_required", nil},
		{"result api_error_code, event of the real shape", creditsShape + result(`,"api_error_code":"credits_required"`), KindModelNeedsCredits, "credits_required", nil},
		// the API error's name, whatever the event
		{"assistant api_error", rejecting + asst(`,"api_error":"model_requires_usage_credits"`) + result(""), KindModelNeedsCredits, "model_requires_usage_credits", nil},
		{"result api_error only", result(`,"api_error":"model_requires_usage_credits"`), KindModelNeedsCredits, "model_requires_usage_credits", nil},
		{"weekly limit with the code and the name", weekly + asst(`,"api_error":"model_requires_usage_credits","api_error_code":"credits_required"`) + result(""), KindModelNeedsCredits, "model_requires_usage_credits", nil},
		// the code with a limit type or a window: a plan limit
		{"assistant api_error_code, five-hour limit", rejecting + asst(`,"api_error_code":"credits_required"`) + result(""), KindPlanLimit, "", unix(1800000000)},
		{"result api_error_code, five-hour limit", rejecting + result(`,"api_error_code":"credits_required"`), KindPlanLimit, "", unix(1800000000)},
		{"weekly limit with the code everywhere", weekly + asst(`,"api_error_code":"credits_required"`) + result(`,"api_error_code":"credits_required"`), KindPlanLimit, "", unix(1800500000)},
		{"windows without a type", limit(`{"status":"rejected","errorCode":"credits_required","unifiedWindows":{"five_hour":{"status":"rejected","resetsAt":1800000000}}}`) + result(""), KindPlanLimit, "", nil},
		// the code without any rate limit event: what the rest says (429)
		{"api_error_code without an event", result(`,"api_error_code":"credits_required"`), KindThrottled, "", nil},
		// another error code is not it
		{"another errorCode", limit(`{"status":"rejected","resetsAt":1800000000,"errorCode":"something_else"}`) + result(""), KindPlanLimit, "", unix(1800000000)},
		{"another api_error", result(`,"api_error":"rate_limit_exceeded","api_error_code":"x"`), KindThrottled, "", nil},
	} {
		p := &parser{}
		_, err := feed(p, unitInit+"\n"+c.stream)
		if KindOf(err) != c.kind {
			t.Errorf("%s: %v, want %s", c.name, err, c.kind)
			continue
		}
		e := mustKind(t, err, c.kind)
		switch c.kind {
		case KindModelNeedsCredits:
			if e.ResetsAt != nil || e.Model != "claude-haiku-5-5" || e.Status != 429 || !strings.Contains(e.Detail, "("+c.why+")") {
				t.Errorf("%s: %+v", c.name, e)
			}
		case KindPlanLimit:
			if (e.ResetsAt == nil) != (c.resets == nil) || e.ResetsAt != nil && !e.ResetsAt.Equal(*c.resets) {
				t.Errorf("%s: resets at %v, want %v", c.name, e.ResetsAt, c.resets)
			}
		}
	}
	// The shape counts as the last event has it: a later event of a plan
	// limit makes the code a plan limit; the API error's name stays.
	p := &parser{}
	_, err := feed(p, unitInit+"\n"+creditsShape+rejecting+result(""))
	mustKind(t, err, KindPlanLimit)
	p = &parser{}
	_, err = feed(p, unitInit+"\n"+creditsShape+rejecting+asst(`,"api_error":"model_requires_usage_credits"`)+result(""))
	mustKind(t, err, KindModelNeedsCredits)
}

// ---- safety failures win over an earlier result ----

func TestParserBadInitAfterResultFails(t *testing.T) {
	badInits := map[string]Kind{
		`{"type":"system","subtype":"init","tools":[],"mcp_servers":[],"apiKeySource":"ANTHROPIC_API_KEY"}`:                    KindWrongBilling,
		`{"type":"system","subtype":"init","tools":[],"mcp_servers":[],"apiKeySource":"none","served_by_anthropic":false}`:     KindWrongBilling,
		`{"type":"system","subtype":"init","tools":["Bash"],"mcp_servers":[],"apiKeySource":"none"}`:                           KindUnexpectedAgent,
		`{"type":"system","subtype":"init","tools":[],"mcp_servers":[{"name":"x"}],"apiKeySource":"none"}`:                     KindUnexpectedAgent,
		`{"type":"system","subtype":"init","tools":[],"mcp_servers":[],"apiKeySource":"none","served_by_anthropic":"yes"}`:     KindIncompatible,
		`{"type":"system","subtype":"init","tools":[],"mcp_servers":[]}`:                                                       KindIncompatible,
		`{"type":"assistant","message":{"id":"m9","content":[{"type":"tool_use","name":"Bash","input":{}}]}}`:                  KindUnexpectedAgent,
		`{"type":"assistant","message":{"id":"m9","content":[{"type":"text","text":"x"}]},"parent_tool_use_id":"toolu_PLACE"}`: KindUnexpectedAgent,
		`{"type":"system","subtype":"hook_started","hook_name":"SessionStart:startup"}`:                                        KindHooksActive,
	}
	for bad, kind := range badInits {
		// The result first, in a Write of its own.
		p := &parser{}
		_, err := feed(p, unitOK+"\n", bad+"\n")
		if KindOf(err) != kind {
			t.Errorf("result, then %s: %v, want %s", bad, err, kind)
		}
		// Both in one Write, either order.
		p = &parser{}
		if _, err := feed(p, unitOK+"\n"+bad+"\n"); KindOf(err) != kind {
			t.Errorf("one chunk, result first, %s: %v, want %s", bad, err, kind)
		}
		p = &parser{}
		if _, err := feed(p, bad+"\n"+unitOK+"\n"); KindOf(err) != kind {
			t.Errorf("one chunk, result last, %s: %v, want %s", bad, err, kind)
		}
	}
}

// A size limit after the result only ends the process: the result stands.
func TestParserLimitAfterResultKeepsResult(t *testing.T) {
	p := &parser{}
	resp, err := feed(p, unitInit+"\n"+unitOK+"\n", strings.Repeat("x", maxLineBytes+10))
	if err != nil || resp.Text != "done" || !p.stopped {
		t.Fatalf("resp %+v, err %v, stopped %v", resp, err, p.stopped)
	}
}

func TestParserBillingChecksOnSuccess(t *testing.T) {
	cases := map[string]string{
		"served_by_anthropic false": `{"type":"system","subtype":"init","tools":[],"mcp_servers":[],"apiKeySource":"none","served_by_anthropic":false}` + "\n" + unitOK,
		"provider bedrock": unitInit + "\n" +
			`{"type":"result","is_error":false,"terminal_reason":"completed","stop_reason":"end_turn","num_turns":1,"result":"x","modelUsage":{"m":{"provider":"firstParty"},"n":{"provider":"bedrock"}}}`,
	}
	for name, stream := range cases {
		p := &parser{}
		if _, err := feed(p, stream+"\n"); KindOf(err) != KindWrongBilling {
			t.Errorf("%s: %v, want wrong_billing", name, err)
		}
	}
	p := &parser{}
	ok := `{"type":"system","subtype":"init","tools":[],"mcp_servers":[],"apiKeySource":"none","served_by_anthropic":true}` + "\n" +
		`{"type":"result","is_error":false,"terminal_reason":"completed","stop_reason":"end_turn","num_turns":1,"result":"x","modelUsage":{"m":{"provider":"firstParty"}}}` + "\n"
	if _, err := feed(p, ok); err != nil {
		t.Fatalf("first-party success: %v", err)
	}
}

// ---- stop reasons and the success whitelist ----

func TestParserStopReasons(t *testing.T) {
	delta := func(stop string) string {
		return `{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"` + stop + `"},"usage":{"output_tokens":4}}}` + "\n"
	}
	result := func(stop string) string {
		return `{"type":"result","is_error":false,"terminal_reason":"completed","stop_reason":"` + stop + `","num_turns":1,"result":"x"}` + "\n"
	}
	asstStop := func(stop string) string {
		return `{"type":"assistant","message":{"id":"m1","stop_reason":"` + stop + `","content":[{"type":"text","text":"x"}]}}` + "\n"
	}
	cases := []struct {
		name   string
		schema bool
		stream string
		kind   Kind // 0 = success
	}{
		// A refusal, a truncation or a context overflow said by any of the
		// stop reasons decides.
		{"delta refusal, result end_turn", false, delta("refusal") + result("end_turn"), KindRefusal},
		{"delta max_tokens, result end_turn", false, delta("max_tokens") + result("end_turn"), KindTruncated},
		{"delta end_turn, result max_tokens", false, delta("end_turn") + result("max_tokens"), KindTruncated},
		{"delta end_turn, result refusal", false, delta("end_turn") + result("refusal"), KindRefusal},
		{"the message's max_tokens", false, asstStop("max_tokens") + delta("end_turn") + result("end_turn"), KindTruncated},
		{"refusal wins over max_tokens", false, delta("max_tokens") + result("refusal"), KindRefusal},
		{"delta context window exceeded", false, delta("model_context_window_exceeded") + result("end_turn"), KindRejected},
		{"result context window exceeded", false, result("model_context_window_exceeded"), KindRejected},
		{"end_turn", false, result("end_turn"), 0},
		{"tool_use without a schema", false, result("tool_use"), KindBadOutput},
		{"tool_use with a schema", true, result("tool_use"), 0},
		{"stop_sequence", false, result("stop_sequence"), KindBadOutput},
		{"pause_turn", false, result("pause_turn"), KindBadOutput},
		{"no stop reason", false, `{"type":"result","is_error":false,"terminal_reason":"completed","num_turns":1,"result":"x"}` + "\n", KindBadOutput},
		{"terminal_reason max_turns", false, `{"type":"result","is_error":false,"terminal_reason":"max_turns","stop_reason":"end_turn","num_turns":1,"result":"x"}` + "\n", KindCrashed},
		{"terminal_reason api_error", false, `{"type":"result","is_error":false,"terminal_reason":"api_error","stop_reason":"end_turn","num_turns":1,"result":"x"}` + "\n", KindCrashed},
		{"subtype error_during_execution", false, `{"type":"result","subtype":"error_during_execution","is_error":false,"stop_reason":"end_turn","num_turns":1,"result":"x"}` + "\n", KindCrashed},
		{"terminal_reason missing", false, `{"type":"result","is_error":false,"stop_reason":"end_turn","num_turns":1,"result":"x"}` + "\n", 0},
	}
	for _, c := range cases {
		p := &parser{schema: c.schema}
		_, err := feed(p, unitInit+"\n"+c.stream)
		if c.kind == 0 && err != nil || c.kind != 0 && KindOf(err) != c.kind {
			t.Errorf("%s: %v, want %s", c.name, err, c.kind)
		}
	}
	p := &parser{}
	_, err := feed(p, unitInit+"\n"+result("pause_turn"))
	if e := mustKind(t, err, KindBadOutput); !strings.Contains(e.Detail, "pause_turn") {
		t.Fatalf("detail %q", e.Detail)
	}
}

// ---- structured output that does not match the schema ----

// With --json-schema and --max-turns 1, an output the CLI's schema check
// refuses ends the run at the turn limit (the shape of 2.1.330, the real
// sample h-schema-violation-turns1): an unusable answer with its usage, the
// check's message (which quotes the model's output) not in the detail.
// The same result without a StructuredOutput call, or without a schema,
// is an agent that took more turns than asked.
func TestParserSchemaViolation(t *testing.T) {
	soInit := `{"type":"system","subtype":"init","tools":["StructuredOutput"],"mcp_servers":[],"model":"claude-haiku-5-5","apiKeySource":"none","claude_code_version":"2.1.330"}` + "\n"
	call := `{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"toolu_A","name":"StructuredOutput","input":{"x":"SECRET-OUTPUT"}}]}}` + "\n"
	refused := func(id string) string {
		return `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"Output does not match required schema: SECRET-OUTPUT","is_error":true,"tool_use_id":"` + id + `"}]}}` + "\n"
	}
	maxTurns := `{"type":"result","subtype":"error_max_turns","is_error":true,"terminal_reason":"max_turns","stop_reason":"tool_use","num_turns":2,` +
		`"usage":{"input_tokens":2,"cache_creation_input_tokens":1224,"cache_read_input_tokens":0,"output_tokens":51}}` + "\n"
	cases := []struct {
		name   string
		schema bool
		stream string
		kind   Kind
	}{
		{"refused call, turn limit", true, soInit + call + refused("toolu_A") + maxTurns, KindBadOutput},
		{"turn limit after a call, no tool result seen", true, soInit + call + maxTurns, KindBadOutput},
		{"refused call, terminal_reason only", true, soInit + call + refused("toolu_A") +
			`{"type":"result","is_error":true,"terminal_reason":"max_turns","stop_reason":"tool_use","num_turns":2,"usage":{"input_tokens":1,"output_tokens":1}}` + "\n", KindBadOutput},
		{"turn limit without a StructuredOutput call", true, soInit + maxTurns, KindUnexpectedAgent},
		{"a tool result of another call does not count", true, soInit + refused("toolu_B") + maxTurns, KindUnexpectedAgent},
		{"no schema", false, unitInit + "\n" + maxTurns, KindUnexpectedAgent},
		{"no valid output after the CLI's retries", true, soInit + call +
			`{"type":"result","subtype":"error_max_structured_output_retries","is_error":true,"terminal_reason":"completed","stop_reason":"tool_use","num_turns":2,"usage":{"input_tokens":1,"output_tokens":1}}` + "\n", KindBadOutput},
	}
	for _, c := range cases {
		p := &parser{schema: c.schema}
		_, err := feed(p, c.stream)
		if KindOf(err) != c.kind {
			t.Errorf("%s: %v, want %s", c.name, err, c.kind)
			continue
		}
		var e *Error
		errors.As(err, &e)
		if strings.Contains(e.Detail, "SECRET") || strings.Contains(e.Detail, "Output does not match") {
			t.Errorf("%s: the detail quotes the output: %q", c.name, e.Detail)
		}
		if c.kind == KindBadOutput && !e.Usage.Present {
			t.Errorf("%s: no usage", c.name)
		}
	}
	p := &parser{schema: true}
	_, err := feed(p, soInit+call+refused("toolu_A")+maxTurns)
	if e := mustKind(t, err, KindBadOutput); e.Usage.InputTokens != 2 || e.Usage.CacheCreationInputTokens != 1224 || e.Usage.OutputTokens != 51 {
		t.Fatalf("usage %+v", e.Usage)
	}
}

// A hook that runs is KindHooksActive, naming its event when it is an
// enum-like value.
func TestParserHooksActive(t *testing.T) {
	for event, want := range map[string]string{`"SessionStart"`: "event SessionStart", `"Pre Tool Use!"`: "event ?", `null`: "event ?"} {
		p := &parser{}
		_, err := feed(p, unitInit+"\n"+`{"type":"system","subtype":"hook_started","hook_id":"h1","hook_name":"secret-hook-name","hook_event":`+event+`}`+"\n"+unitOK+"\n")
		e := mustKind(t, err, KindHooksActive)
		if !strings.Contains(e.Detail, want) || strings.Contains(e.Detail, "secret-hook-name") {
			t.Errorf("%s: detail %q", event, e.Detail)
		}
	}
}

// ---- more than one turn ----

func TestParserDetectsMoreThanOneTurn(t *testing.T) {
	start := func(id string) string {
		return `{"type":"stream_event","event":{"type":"message_start","message":{"id":"` + id + `","content":[]}}}` + "\n"
	}
	asst := func(id string) string {
		return `{"type":"assistant","message":{"id":"` + id + `","content":[{"type":"text","text":"x"}]}}` + "\n"
	}
	turns := func(n int) string {
		return fmt.Sprintf(`{"type":"result","is_error":false,"terminal_reason":"completed","stop_reason":"end_turn","num_turns":%d,"result":"x"}`, n) + "\n"
	}
	retry := `{"type":"system","subtype":"api_retry","attempt":1,"max_retries":10,"retry_delay_ms":500,"error_status":529,"error":"overloaded_error"}` + "\n"
	delta := func(s string) string {
		return `{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"` + s + `"}}}` + "\n"
	}
	stop := `{"type":"stream_event","event":{"type":"message_stop"}}` + "\n"
	cases := []struct {
		name   string
		schema bool
		stream string
		kind   Kind // 0 = success
	}{
		{"one message, streamed and complete", false, start("m1") + asst("m1") + asst("m1") + turns(1), 0},
		{"the same message started twice", false, start("m1") + start("m1") + turns(1), 0},
		{"two message_starts", false, start("m1") + start("m2") + turns(1), KindUnexpectedAgent},
		{"two message_starts without IDs", false, `{"type":"stream_event","event":{"type":"message_start"}}` + "\n" + `{"type":"stream_event","event":{"type":"message_start"}}` + "\n" + turns(1), KindUnexpectedAgent},
		{"two assistant messages", false, asst("m1") + asst("m2") + turns(1), KindUnexpectedAgent},
		{"two turns without a schema", false, turns(2), KindUnexpectedAgent},
		{"two turns with a schema", true, turns(2), 0},
		{"three turns with a schema", true, turns(3), KindUnexpectedAgent},
		{"a second result", false, turns(1) + turns(1), KindUnexpectedAgent},
		{"synthetic messages do not count", false,
			`{"type":"assistant","message":{"id":"u1","model":"<synthetic>","content":[{"type":"text","text":"x"}]},"error":"unknown"}` + "\n" + asst("m1") + turns(1), 0},
		// The CLI sent the request again: the new attempt's message is not a
		// second turn.
		{"a new message after api_retry", false, start("m1") + retry + start("m2") + asst("m2") + turns(1), 0},
		{"two message_starts without IDs around api_retry", false,
			`{"type":"stream_event","event":{"type":"message_start"}}` + "\n" + retry + `{"type":"stream_event","event":{"type":"message_start"}}` + "\n" + turns(1), 0},
		{"two messages after api_retry", false, start("m1") + retry + start("m2") + start("m3") + turns(1), KindUnexpectedAgent},
		// A message that completed (its message_delta or message_stop came)
		// before the api_retry stays counted.
		{"a complete message, api_retry, a new one", false, start("m1") + delta("end_turn") + retry + start("m2") + turns(1), KindUnexpectedAgent},
		{"a stopped message, api_retry, a new one", false, start("m1") + stop + retry + start("m2") + turns(1), KindUnexpectedAgent},
		{"a complete message without an ID, api_retry, a new one", false,
			`{"type":"stream_event","event":{"type":"message_start"}}` + "\n" + stop + retry + start("m2") + turns(1), KindUnexpectedAgent},
		// A truncation seen in a message the retry forgave still decides.
		{"max_tokens before api_retry is sticky", false,
			`{"type":"assistant","message":{"id":"m1","stop_reason":"max_tokens","content":[{"type":"text","text":"x"}]}}` + "\n" + retry +
				start("m2") + asst("m2") + delta("end_turn") + turns(1), KindTruncated},
	}
	for _, c := range cases {
		p := &parser{schema: c.schema}
		_, err := feed(p, unitInit+"\n"+c.stream)
		if c.kind == 0 && err != nil || c.kind != 0 && KindOf(err) != c.kind {
			t.Errorf("%s: %v, want %s", c.name, err, c.kind)
		}
	}
}

// ---- classification of error results ----

func TestParserFailureClassification(t *testing.T) {
	asst := func(errName, text string, status int) string {
		s := `{"type":"assistant","message":{"id":"u1","model":"<synthetic>","content":[{"type":"text","text":"` + text + `"}]},"is_api_error_message":true`
		if errName != "" {
			s += `,"error":"` + errName + `"`
		}
		if status > 0 {
			s += fmt.Sprintf(`,"api_error_status":%d`, status)
		}
		return s + "}\n"
	}
	res := func(text string, status int) string {
		st := "null"
		if status > 0 {
			st = fmt.Sprint(status)
		}
		return `{"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error","stop_reason":"stop_sequence","num_turns":1,"api_error_status":` + st + `,"result":"` + text + `"}` + "\n"
	}
	cases := []struct {
		name   string
		stream string
		kind   Kind
	}{
		{"not logged in", asst("authentication_failed", "Not logged in · Please run /login", 0) + res("Not logged in · Please run /login", 0), KindSignedOut},
		{"authentication_failed without a known text", asst("authentication_failed", "OAuth token revoked", 0) + res("OAuth token revoked", 0), KindLoginExpired},
		{"HTTP 401", res("Failed to authenticate. API Error: 401 Invalid bearer token", 401), KindLoginExpired},
		{"API Error: 401 in the text only is not wrong billing", res("API Error: 401", 0), KindCrashed},
		{"Invalid API key in the text only is not wrong billing", res("Invalid API key", 0), KindCrashed},
		{"model_not_found", asst("model_not_found", "There's an issue with the selected model (x).", 404) + res("There's an issue with the selected model (x).", 404), KindBadModel},
		{"HTTP 404 alone", res("not found", 404), KindBadModel},
		{"max_output_tokens", asst("max_output_tokens", "too long", 0) + res("too long", 0), KindTruncated},
		{"server_error", asst("server_error", "oops", 0) + res("oops", 0), KindThrottled},
		{"rate_limit", asst("rate_limit", "slow down", 0) + res("slow down", 0), KindThrottled},
		{"billing_error", asst("billing_error", "credit", 0) + res("credit", 0), KindWrongBilling},
		{"invalid_request", asst("invalid_request", "bad", 0) + res("bad", 0), KindRejected},
		{"model_context_window_exceeded", asst("model_context_window_exceeded", "too long", 400) + res("too long", 400), KindRejected},
		{"plan limit text wins over the error name", asst("rate_limit", "You've hit your weekly limit", 429) + res("You've hit your weekly limit", 429), KindPlanLimit},
		{"HTTP 503", res("unavailable", 503), KindThrottled},
		{"unknown", res("strange", 0), KindCrashed},
	}
	for _, c := range cases {
		p := &parser{}
		_, err := feed(p, unitInit+"\n"+c.stream)
		if KindOf(err) != c.kind {
			t.Errorf("%s: %v, want %s", c.name, err, c.kind)
		}
	}
	// A plan limit known by its text only carries a reset time only when the
	// binding limit does reject: an allowed binding window's time is not
	// when this limit ends.
	allowedLimit := `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1800000000,"rateLimitType":"five_hour",` +
		`"unifiedWindows":{"five_hour":{"status":"allowed","resetsAt":1800000000},"seven_day":{"status":"allowed","resetsAt":1800500000}}}}` + "\n"
	p := &parser{}
	_, err := feed(p, unitInit+"\n"+allowedLimit+asst("rate_limit", "You've hit your weekly limit", 429)+res("You've hit your weekly limit", 429))
	if e := mustKind(t, err, KindPlanLimit); e.ResetsAt != nil {
		t.Errorf("a text-only plan limit has the reset time %v of an allowed window", e.ResetsAt)
	}
	// Error.Status is the HTTP status the CLI reported (0 when none): the
	// result's, else the assistant's, else the last api_retry's.
	retry := `{"type":"system","subtype":"api_retry","attempt":10,"max_retries":10,"retry_delay_ms":8000,"error_status":529,"error":"overloaded_error"}` + "\n"
	for _, c := range []struct {
		name   string
		stream string
		status int
	}{
		{"result", res("unavailable", 503), 503},
		{"assistant", asst("rate_limit", "slow down", 429) + res("slow down", 0), 429},
		{"api_retry", retry + res("strange", 0), 529},
		{"none", asst("server_error", "oops", 0) + res("oops", 0), 0},
		{"a plan limit", asst("rate_limit", "You've hit your weekly limit", 429) + res("You've hit your weekly limit", 429), 429},
	} {
		p := &parser{}
		_, err := feed(p, unitInit+"\n"+c.stream)
		var e *Error
		if !errors.As(err, &e) || e.Status != c.status {
			t.Errorf("%s: status of %v, want %d", c.name, err, c.status)
		}
	}
}

// Only the binding limit decides a rejection.
func TestParserRejectionUsesTheBindingLimit(t *testing.T) {
	fail := `{"type":"result","is_error":true,"terminal_reason":"api_error","num_turns":1,"result":"strange"}` + "\n"
	limit := func(info string) string { return `{"type":"rate_limit_event","rate_limit_info":` + info + "}\n" }
	cases := []struct {
		name string
		info string
		kind Kind
	}{
		{"top-level rejected", `{"status":"rejected","rateLimitType":"five_hour","resetsAt":1800000000}`, KindPlanLimit},
		{"binding window rejected", `{"status":"allowed","rateLimitType":"five_hour","unifiedWindows":{"five_hour":{"status":"rejected","resetsAt":1800000100},"seven_day":{"status":"allowed"}}}`, KindPlanLimit},
		{"another window rejected", `{"status":"allowed","rateLimitType":"five_hour","unifiedWindows":{"five_hour":{"status":"allowed"},"seven_day":{"status":"rejected"}}}`, KindCrashed},
		{"an unknown non-allowed status", `{"status":"blocked","rateLimitType":"five_hour"}`, KindPlanLimit},
		// the shape of a model that needs credits, without its code: a limit
		{"rejected without a type", `{"status":"rejected","resetsAt":1800000000}`, KindPlanLimit},
		{"allowed_warning", `{"status":"allowed_warning","rateLimitType":"five_hour"}`, KindCrashed},
	}
	for _, c := range cases {
		p := &parser{}
		_, err := feed(p, unitInit+"\n"+limit(c.info)+fail)
		if KindOf(err) != c.kind {
			t.Errorf("%s: %v, want %s", c.name, err, c.kind)
		}
	}
	p := &parser{}
	_, err := feed(p, unitInit+"\n"+limit(`{"rateLimitType":"five_hour","unifiedWindows":{"five_hour":{"status":"rejected","resetsAt":1800000100}}}`)+fail)
	if e := mustKind(t, err, KindPlanLimit); e.ResetsAt == nil || !e.ResetsAt.Equal(*unix(1800000100)) {
		t.Fatalf("resets at %v", e.ResetsAt)
	}
}

func TestParserTypeOfHeadIsJunk(t *testing.T) {
	p := &parser{}
	_, err := feed(p, unitInit+"\n", `{"type":7}`+"\n", "[1,2]\n", "\n", "   \n")
	if err == nil || p.junk != 2 {
		t.Fatalf("junk %d, err %v", p.junk, err)
	}
}

func TestParseLimitsShapes(t *testing.T) {
	camel := `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","resetsAt":1800000000,"rateLimitType":"seven_day",` +
		`"overageStatus":"allowed","isUsingOverage":true,"unifiedWindows":{"seven_day":{"utilization":0.91,"resetsAt":1800500000,"status":"allowed_warning"},` +
		`"five_hour":{"utilization":0.2,"resetsAt":"1800000000","status":"allowed"}}}}`
	l := parseLimits([]byte(camel))
	want := &Limits{Status: "allowed_warning", Type: "seven_day", ResetsAt: unix(1800000000),
		Windows: []Window{
			{ID: "five_hour", Utilization: f64(0.2), ResetsAt: unix(1800000000), Status: "allowed"},
			{ID: "seven_day", Utilization: f64(0.91), ResetsAt: unix(1800500000), Status: "allowed_warning"},
		},
		Overage: Overage{Status: "allowed", InUse: true, Known: true}}
	if !reflect.DeepEqual(l, want) {
		t.Fatalf("camel %+v, want %+v", l, want)
	}
	if l.rejected() {
		t.Fatal("allowed_warning counted as rejected")
	}

	snake := `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resets_at":1800000000000,"rate_limit_type":"five_hour","utilization":1}}`
	l = parseLimits([]byte(snake))
	if l == nil || !l.rejected() || l.Type != "five_hour" || !l.ResetsAt.Equal(*unix(1800000000)) || l.Overage.Known ||
		len(l.Windows) != 1 || l.Windows[0].ID != "five_hour" || *l.Windows[0].Utilization != 1 {
		t.Fatalf("snake %+v", l)
	}
	if r := l.resetsAt(); r == nil || !r.Equal(*unix(1800000000)) {
		t.Fatalf("resetsAt %v", r)
	}

	// The shape of a model that needs credits (real 2.1.330): no type, no
	// windows, an errorCode.
	credits := `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1800000000,"overageDisabledReason":"org_level_disabled",` +
		`"isUsingOverage":false,"errorCode":"credits_required","canUserPurchaseCredits":true,"hasChargeableSavedPaymentMethod":true}}`
	l = parseLimits([]byte(credits))
	want = &Limits{Status: "rejected", ResetsAt: unix(1800000000), ErrorCode: "credits_required",
		Overage: Overage{DisabledReason: "org_level_disabled", Known: true}}
	if !reflect.DeepEqual(l, want) {
		t.Fatalf("credits %+v, want %+v", l, want)
	}
	if l = parseLimits([]byte(`{"type":"rate_limit_event","rate_limit_info":{"errorCode":"credits_required"}}`)); l == nil || l.ErrorCode != "credits_required" {
		t.Fatalf("an errorCode alone: %+v", l)
	}

	for _, bad := range []string{
		`{"type":"rate_limit_event"}`,
		`{"type":"rate_limit_event","rate_limit_info":null}`,
		`{"type":"rate_limit_event","rate_limit_info":[1]}`,
		`{"type":"rate_limit_event","rate_limit_info":{"status":1,"resetsAt":false}}`,
	} {
		if l := parseLimits([]byte(bad)); l != nil {
			t.Errorf("parseLimits(%s) = %+v, want nil", bad, l)
		}
	}
}

func TestLimitsCloneIsDeep(t *testing.T) {
	l := parseLimits([]byte(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1800000000,"unifiedWindows":{"a":{"utilization":0.5}}}}`))
	c := l.clone()
	*c.ResetsAt = time.Time{}
	*c.Windows[0].Utilization = 9
	if l.ResetsAt.IsZero() || *l.Windows[0].Utilization != 0.5 {
		t.Fatal("clone shares memory")
	}
	if (*Limits)(nil).clone() != nil {
		t.Fatal("nil clone")
	}
}

func TestRawTime(t *testing.T) {
	for in, want := range map[string]*time.Time{
		`1800000000`:                  unix(1800000000),
		`1800000000000`:               unix(1800000000),
		`"1800000000"`:                unix(1800000000),
		`"2027-01-15T08:00:00Z"`:      func() *time.Time { t := time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC); return &t }(),
		`"2027-01-15T09:00:00+01:00"`: func() *time.Time { t := time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC); return &t }(),
		`0`:                           nil,
		`-5`:                          nil,
		`"soon"`:                      nil,
		`true`:                        nil,
		`null`:                        nil,
		`1e300`:                       nil,
	} {
		got := rawTime([]byte(in))
		if (got == nil) != (want == nil) || got != nil && !got.Equal(*want) {
			t.Errorf("rawTime(%s) = %v, want %v", in, got, want)
		}
	}
}

func TestFirstKey(t *testing.T) {
	for in, want := range map[string]string{`{"z":1,"a":2}`: "z", `{}`: "", `[1]`: "", `null`: "", ``: "", `{"k":{"x":1}}`: "k"} {
		if got := firstKey([]byte(in)); got != want {
			t.Errorf("firstKey(%s) = %q, want %q", in, got, want)
		}
	}
}

func TestClassifyText(t *testing.T) {
	for in, want := range map[string]Kind{
		"Not logged in · Please run /login":                        KindSignedOut,
		"You’ve hit your session limit · resets 3pm":               KindPlanLimit,
		"YOU'VE HIT YOUR SESSION LIMIT":                            KindPlanLimit,
		"There's an issue with the selected model (x).":            KindBadModel,
		"API Error: 401 {\"error\":\"authentication_error\"}":      0, // no longer wrong billing (see classify.go)
		"Invalid API key · Fix external API key":                   0,
		"Request rejected (429)":                                   KindThrottled,
		"something else":                                           0,
		"Login expired · Please run /login (weekly limit reached)": KindLoginExpired,
	} {
		if got := classifyText(in); got != want {
			t.Errorf("classifyText(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestStderrDetail(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || len(home) <= 3 {
		t.Fatalf("no usable home directory (%q, %v)", home, err)
	}
	raw := "line one\r\n\tat " + filepath.Join(home, "x", "cli.js") + ":1\x00\x1b[31m\n" + strings.Repeat("é", 600) + "\nlast line"
	d := stderrDetail(raw)
	if strings.Contains(d, home) || strings.ContainsAny(d, "\r\n\x00\x1b") {
		t.Fatalf("detail keeps the home directory or control characters: %q", d)
	}
	if n := utf8.RuneCountInString(d); n != detailMaxRunes+1 || !strings.HasPrefix(d, "…") || !strings.HasSuffix(d, "last line") {
		t.Fatalf("detail of %d runes: %q", n, d)
	}
	short := stderrDetail("at " + filepath.Join(home, "x"))
	if !strings.Contains(short, "~") || strings.Contains(short, home) {
		t.Fatalf("home not replaced: %q", short)
	}
	if got := stderrDetail(strings.Repeat("ab", 20) + " task-force sk-abcdefgh"); !strings.Contains(got, "task-force") || !strings.Contains(got, "sk-[redacted]") {
		t.Fatalf("redaction %q", got)
	}

	// Other people's (and made-up) user directories in every spelling, and
	// personal data or secrets in the usual forms.
	in := `C:\Users\someone\a C:\\Users\\someone\\b C:/Users/someone/c file:///C:/Users/someone/d /home/someone/e /Users/someone/f ` +
		`mail someone@example.invalid id 0123abcd-0123-4abc-8def-0123456789ab api_key=abc123 token: xyz secret="s p" ` +
		`{"access_token":"tok123"} password=hunter2`
	got := stderrDetail(in)
	for _, bad := range []string{"someone", "example.invalid", "0123abcd", "abc123", "xyz", "s p", "tok123", "hunter2"} {
		if strings.Contains(got, bad) {
			t.Errorf("redacted detail keeps %q: %q", bad, got)
		}
	}
	for _, want := range []string{`C:\Users\[user]\a`, `C:\\Users\\[user]\\b`, `C:/Users/[user]/c`, `file:///C:/Users/[user]/d`,
		"/home/[user]/e", "/Users/[user]/f", "[email]", "[uuid]", "api_key=[redacted]", "token: [redacted]", `"access_token":"[redacted]"`} {
		if !strings.Contains(got, want) {
			t.Errorf("redacted detail lacks %q: %q", want, got)
		}
	}
	// The home directory JSON-escaped and with forward slashes.
	for _, h := range []string{strings.ReplaceAll(home, `\`, `\\`), strings.ReplaceAll(home, `\`, "/")} {
		if got := stderrDetail("at " + h + "/x"); strings.Contains(strings.ToLower(got), strings.ToLower(h)) {
			t.Errorf("home %q kept: %q", h, got)
		}
	}
}

func TestTailBuffer(t *testing.T) {
	b := &tailBuffer{n: 10}
	for i := 0; i < 100; i++ {
		fmt.Fprintf(b, "%d,", i)
	}
	if got := b.String(); got != ",97,98,99," {
		t.Fatalf("tail %q", got)
	}
	_, _ = b.Write([]byte(strings.Repeat("x", 25) + "END"))
	if got := b.String(); got != "xxxxxxxEND" {
		t.Fatalf("tail %q", got)
	}
}

func TestUnknownOption(t *testing.T) {
	for in, want := range map[string]string{
		"error: unknown option '--safe-mode'\n": "--safe-mode",
		`error: unknown option "--tools"`:       "--tools",
		"error: unknown option --x-y\n":         "--x-y",
		"error: unknown option ''":              "",
	} {
		got, ok := unknownOption(in)
		if !ok || got != want {
			t.Errorf("unknownOption(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	if _, ok := unknownOption("all fine"); ok {
		t.Error("found an unknown option in text without one")
	}
}

func TestKinds(t *testing.T) {
	seen := map[string]bool{}
	for k := KindNotInstalled; k <= KindModelNeedsCredits; k++ {
		s := k.String()
		if s == "unknown" || seen[s] {
			t.Fatalf("kind %d has name %q", k, s)
		}
		seen[s] = true
	}
	if Kind(0).String() != "unknown" || (KindModelNeedsCredits+1).String() != "unknown" || len(seen) != 22 {
		t.Fatalf("%d kinds", len(seen))
	}
	if KindRejected.String() != "rejected" || KindStartFailed.String() != "start_failed" || KindHooksActive.String() != "hooks_active" ||
		KindModelNeedsCredits.String() != "model_needs_credits" {
		t.Fatal("names of the new kinds")
	}
	err := fmt.Errorf("wrapped: %w", &Error{Kind: KindPlanLimit, Detail: "d"})
	if KindOf(err) != KindPlanLimit || KindOf(errors.New("x")) != 0 {
		t.Fatal("KindOf")
	}
	if got := (&Error{Kind: KindTimeout}).Error(); got != "claudecli: timeout" {
		t.Fatalf("Error() = %q", got)
	}
}
