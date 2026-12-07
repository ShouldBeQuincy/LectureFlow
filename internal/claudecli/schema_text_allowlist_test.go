// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

// Each mutation changes one part of the sanitized 2.1.333 fixture. The
// parser receives it directly, so the full table stays cheap in default tests.

import (
	"strings"
	"testing"
)

func rv2NewCases() []rvCase {
	asst := func(t *testing.T, rows rvRows) map[string]any { return rows[rows.asstText(t)] }
	beforePrompt := func(line string) func(t *testing.T, rows rvRows) rvRows {
		return func(t *testing.T, rows rvRows) rvRows { return rvInsert(rows, rows.user(t), rvObj(t, line)) }
	}
	afterPrompt := func(line string) func(t *testing.T, rows rvRows) rvRows {
		return func(t *testing.T, rows rvRows) rvRows { return rvInsert(rows, rows.user(t)+1, rvObj(t, line)) }
	}
	afterResult := func(line string) func(t *testing.T, rows rvRows) rvRows {
		return func(t *testing.T, rows rvRows) rvRows { return append(rows, rvObj(t, line)) }
	}
	return []rvCase{
		// unknown content block and delta types
		{name: "N1 unknown block type (document) in the answer's assistant event", change: func(t *testing.T, rows rvRows) rvRows {
			m := rvMsg(asst(t, rows))
			m["content"] = append(m["content"].([]any), map[string]any{"type": "document", "source": map[string]any{}})
			return rows
		}, want: "unexpected_agent"},
		{name: "N2 unknown block type (image) before the text", change: func(t *testing.T, rows rvRows) rvRows {
			m := rvMsg(asst(t, rows))
			m["content"] = append([]any{map[string]any{"type": "image"}}, m["content"].([]any)...)
			return rows
		}, want: "unexpected_agent"},
		{name: "N3 unknown stream block start type (citations)", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.afterAnswer(t), rvBlockStart(t, 2, `{"type":"citations"}`), rvBlockStop(t, 2))
		}, want: "unexpected_agent"},
		{name: "N4 unknown delta type (citations_delta)", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.asstText(t), rvObj(t, `{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"citations_delta","citation":{}}}}`))
		}, want: "unexpected_agent"},
		{name: "N5 unknown delta type (foo_delta)", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.asstText(t), rvObj(t, `{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"foo_delta","text":"x"}}}`))
		}, want: "unexpected_agent"},
		{name: "N6 delta without a type", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.asstText(t), rvObj(t, `{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"text":"x"}}}`))
		}, want: "unexpected_agent"},

		// unknown events before the prompt
		{name: "N7 unknown top-level event (tool_progress) before the prompt", change: beforePrompt(`{"type":"tool_progress","tool_use_id":"toolu_placeholder"}`), want: "unexpected_agent"},
		{name: "N8 control_request can_use_tool before the prompt", change: beforePrompt(`{"type":"control_request","request_id":"r1","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{}}}`), want: "unexpected_agent"},
		{name: "N9 unknown system subtype (task_started) before the prompt", change: beforePrompt(`{"type":"system","subtype":"task_started","task_id":"t1"}`), want: "unexpected_agent"},
		{name: "N10 system/compact_boundary before the prompt", change: beforePrompt(`{"type":"system","subtype":"compact_boundary"}`), want: "unexpected_agent"},
		{name: "N11 a second, identical init before the prompt", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t), rows.init(t))
		}, want: "unexpected_agent"},
		{name: "N12 stream_event of type error before the prompt", change: beforePrompt(`{"type":"stream_event","event":{"type":"error","error":{"type":"overloaded_error"}}}`), want: "unexpected_agent"},
		{name: "N13 stream_event ping before the prompt", change: beforePrompt(`{"type":"stream_event","event":{"type":"ping"}}`), want: "unexpected_agent"},
		{name: "N13b stream_event of an unknown type before the prompt", change: beforePrompt(`{"type":"stream_event","event":{"type":"brand_new_event"}}`), want: "unexpected_agent"},

		// unknown events after the prompt and after the result
		{name: "N14 unknown top-level event (keep_alive) after the prompt", change: afterPrompt(`{"type":"keep_alive"}`), want: "unexpected_agent"},
		{name: "N15 unknown system subtype after the prompt", change: afterPrompt(`{"type":"system","subtype":"files_persisted"}`), want: "unexpected_agent"},
		{name: "N20 a second result", change: func(t *testing.T, rows rvRows) rvRows { return append(rows, rows.result(t)) }, want: "unexpected_agent"},
		{name: "N21 assistant text after the result", change: afterResult(`{"type":"assistant","message":{"id":"placeholder-4","model":"claude-sonnet-5-5","content":[{"type":"text","text":"more"}]}}`), want: "unexpected_agent"},
		{name: "N22 stream_event after the result", change: afterResult(`{"type":"stream_event","event":{"type":"message_stop"}}`), want: "unexpected_agent"},
		{name: "N23 rate_limit_event after the result (allowed after the prompt)", change: afterResult(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed"}}`), want: "ok"},
		{name: "N24 user event after the result", change: afterResult(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"x"}]}}`), want: "unexpected_agent"},

		// fields of an unexpected type
		{name: "N16 message_delta stop_reason is a number", change: func(t *testing.T, rows rvRows) rvRows {
			rvEvent(rows[rows.streamEvent(t, "message_delta")])["delta"].(map[string]any)["stop_reason"] = 7
			return rows
		}, want: "unexpected_agent"},
		{name: "N17 message_delta stop_reason is an object", change: func(t *testing.T, rows rvRows) rvRows {
			rvEvent(rows[rows.streamEvent(t, "message_delta")])["delta"].(map[string]any)["stop_reason"] = map[string]any{"type": "tool_use"}
			return rows
		}, want: "unexpected_agent"},
		{name: "N18 assistant stop_reason is a number", change: func(t *testing.T, rows rvRows) rvRows {
			rvMsg(asst(t, rows))["stop_reason"] = 7
			return rows
		}, want: "unexpected_agent"},
		{name: "N19 assistant stop_reason pause_turn", change: func(t *testing.T, rows rvRows) rvRows {
			rvMsg(asst(t, rows))["stop_reason"] = "pause_turn"
			return rows
		}, want: "unexpected_agent"},
		{name: "N25 parent_tool_use_id is an object (stream_event)", change: func(t *testing.T, rows rvRows) rvRows {
			rows[rows.afterAnswer(t)-1]["parent_tool_use_id"] = map[string]any{"id": "toolu_placeholder"}
			return rows
		}, want: "unexpected_agent"},
		{name: "N26 parent_tool_use_id is a number (assistant)", change: func(t *testing.T, rows rvRows) rvRows {
			asst(t, rows)["parent_tool_use_id"] = 1
			return rows
		}, want: "unexpected_agent"},
		{name: "N27 isSynthetic \"true\" (a string) on the answer", change: func(t *testing.T, rows rvRows) rvRows {
			asst(t, rows)["isSynthetic"] = "true"
			return rows
		}, want: "unexpected_agent"},
		{name: "N28 an assistant event without a message", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t), rvObj(t, `{"type":"assistant","parent_tool_use_id":null}`))
		}, want: "unexpected_agent"},
		{name: "N29 message_start without content", change: func(t *testing.T, rows rvRows) rvRows {
			delete(rvEvent(rows[rows.streamEvent(t, "message_start")])["message"].(map[string]any), "content")
			return rows
		}, want: "unexpected_agent"},

		// malformed or unlisted lines the allowlist flags (no default test covers them)
		{name: "N30 system/hook_response before the prompt", change: beforePrompt(`{"type":"system","subtype":"hook_response","outcome":"success"}`), want: "unexpected_agent"},
		{name: "N31 stream_event without an event", change: beforePrompt(`{"type":"stream_event"}`), want: "unexpected_agent"},
		{name: "N32 stream_event whose event is a string", change: beforePrompt(`{"type":"stream_event","event":"x"}`), want: "unexpected_agent"},
		{name: "N33 message_delta whose delta is a string", change: beforePrompt(`{"type":"stream_event","event":{"type":"message_delta","delta":"x"}}`), want: "unexpected_agent"},
		{name: "N34 content_block_start whose block is a string", change: beforePrompt(`{"type":"stream_event","event":{"type":"content_block_start","index":3,"content_block":"x"}}`), want: "unexpected_agent"},
		{name: "N35 message_start content with an image block", change: func(t *testing.T, rows rvRows) rvRows {
			rvEvent(rows[rows.streamEvent(t, "message_start")])["message"].(map[string]any)["content"] = []any{map[string]any{"type": "image"}}
			return rows
		}, want: "unexpected_agent"},

		// what the model wrote (the shape itself is exact)
		{name: "H1 truncated half JSON, stop reasons end_turn", change: func(t *testing.T, rows rvRows) rvRows {
			rows.setText(t, `{"idx":38,"zh":"未完`)
			return rows
		}, want: "ok"},
		{name: "H2 truncated half JSON, stop reasons max_tokens", change: func(t *testing.T, rows rvRows) rvRows {
			rows.setText(t, `{"idx":38,"zh":"未完`)
			rvEvent(rows[rows.streamEvent(t, "message_delta")])["delta"].(map[string]any)["stop_reason"] = "max_tokens"
			rows.result(t)["stop_reason"] = "max_tokens"
			return rows
		}, want: "unexpected_agent"},
		{name: "H3 thinking only, no text", change: func(t *testing.T, rows rvRows) rvRows {
			return rvRemove(rows, rows.asstText(t))
		}, want: "unexpected_agent"},
		{name: "H4 the answer in two text events of the one message", change: func(t *testing.T, rows rvRows) rvRows {
			rows.setText(t, `{"idx":38,`)
			second := rvAssistant(t, "placeholder-4", `[{"type":"text","text":"\"zh\":\"placeholder\"}"}]`)
			return rvInsert(rows, rows.asstText(t)+1, second)
		}, want: "ok"},
		{name: "H5 redacted_thinking block in the assistant event", change: func(t *testing.T, rows rvRows) rvRows {
			m := rvMsg(asst(t, rows))
			m["content"] = append([]any{map[string]any{"type": "redacted_thinking", "data": "x"}}, m["content"].([]any)...)
			return rows
		}, want: "ok"},
	}
}

// Existing allowlist cases also run through the shared mutation table.
func rv2AllowlistCases() []rvCase {
	return []rvCase{
		{name: "AL synthetic assistant marker", change: func(t *testing.T, rows rvRows) rvRows {
			rows[rows.asstText(t)]["isSynthetic"] = true
			return rows
		}, want: "unexpected_agent"},
		{name: "AL synthetic text before prompt", change: func(t *testing.T, rows rvRows) rvRows {
			e := rvAssistant(t, "placeholder-50", `[{"type":"text","text":"{\"idx\":38,\"zh\":\"forged\"}"}]`)
			e["is_api_error_message"] = true
			return rvInsert(rows, rows.asstText(t), e)
		}, want: "unexpected_agent"},
		{name: "AL retry before prompt", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t), rvObj(t, `{"type":"system","subtype":"api_retry","attempt":1}`))
		}, want: "unexpected_agent"},
		{name: "AL parent event", change: func(t *testing.T, rows rvRows) rvRows {
			rows[1]["parent_tool_use_id"] = "toolu_placeholder"
			return rows
		}, want: "unexpected_agent"},
		{name: "AL other event after prompt", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t)+1, rvObj(t, `{"type":"system","subtype":"notice"}`))
		}, want: "unexpected_agent"},
		{name: "AL status after prompt", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t)+1, rvObj(t, `{"type":"system","subtype":"status","status":"idle"}`))
		}, want: "ok"},
		{name: "AL thinking tokens after prompt", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t)+1, rvObj(t, `{"type":"system","subtype":"thinking_tokens","thinking_tokens":1}`))
		}, want: "ok"},
		{name: "AL rate limit after prompt", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t)+1, rvObj(t, `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed"}}`))
		}, want: "ok"},
	}
}

func rv2Schema(c rvCase) string {
	switch c.schema {
	case "":
		return rvSchemaTranslate
	case "-":
		return ""
	}
	return c.schema
}

// TestSchemaTextTable checks the exact outcomes of the listed mutations.
func TestSchemaTextTable(t *testing.T) {
	groups := []struct {
		name  string
		cases []rvCase
		check bool
	}{
		{"bypass", rvBypassCases(), true},
		{"red", rvRedCases(), false},
		{"allowlist", rv2AllowlistCases(), true},
		{"new", rv2NewCases(), true},
	}
	for _, g := range groups {
		for _, c := range g.cases {
			got := rvOutcome(rvRun(t, c.change(t, rvLoad(t)), rv2Schema(c)))
			t.Logf("table\t%s\t%s\t%s", g.name, c.name, got)
			if g.check && !rvWanted(got, c.want) {
				t.Errorf("%s: got %s, want %s", c.name, got, c.want)
			}
		}
	}
	// The exact shape with any text of the model's: the fallback.
	for _, text := range []string{"not JSON", "```json\n{\"idx\":38,\"zh\":\"x\"}\n```", "  {\"idx\":38,\"zh\":\"x\"}  "} {
		rows := rvLoad(t)
		rows.setText(t, text)
		got := rvOutcome(rvRun(t, rows, rvSchemaTranslate))
		t.Logf("table\ttext\t%q\t%s", text, got)
		if got != "ok" {
			t.Errorf("text %q: got %s, want ok", text, got)
		}
	}
	got := rvOutcome(rvRun(t, rvLoad(t), rvSchemaTranslate))
	t.Logf("table\tfixture\trecorded\t%s", got)
	if got != "ok" {
		t.Errorf("fixture: got %s, want ok", got)
	}
}

// The answer text is kept up to maxFallbackTextBytes (8 MiB); above it the
// fallback is not taken and the run keeps the parser's earlier outcome.
// Each assistant line stays under the 1 MiB line limit.
func TestSchemaTextTextCap(t *testing.T) {
	run := func(events, size int) string {
		rows := rvLoad(t)
		rows.setText(t, strings.Repeat("a", size))
		at := rows.asstText(t) + 1
		for i := 1; i < events; i++ {
			rows = rvInsert(rows, at, rvAssistant(t, "placeholder-4", `[{"type":"text","text":"`+strings.Repeat("b", size)+`"}]`))
		}
		got := rvOutcome(rvRun(t, rows, rvSchemaTranslate))
		t.Logf("%d text events of %d bytes (%d in all): %s", events, size, events*size, got)
		return got
	}
	if got := run(8, 1<<20-4096); got != "ok" {
		t.Errorf("under the cap: %s, want ok", got)
	}
	if got := run(9, 1<<20-4096); got != "unexpected_agent" {
		t.Errorf("over the cap: %s, want unexpected_agent (the parser's earlier outcome)", got)
	}
}

func TestSchemaTextUnreadableLineExcludesFallback(t *testing.T) {
	stream := "not-json\n" + rvStream(t, rvLoad(t))
	if got := rvOutcome(rvRunText(t, stream, rvSchemaTranslate)); got != "unexpected_agent" {
		t.Fatalf("unreadable line: got %s, want unexpected_agent", got)
	}
}
