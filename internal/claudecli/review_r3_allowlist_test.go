// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

// Third review of task/p4-cli (evidence only, behind the review3 tag; file review_r3_allowlist_test.go):
//
//	go test -tags review3 -run TestReview3 -count=1 -v ./internal/claudecli/
//
// New shapes the earlier rounds did not try. want "unexpected_agent" = the
// parser of 33787eae's outcome (the allowlist must exclude the fallback);
// want "ok" = a variation inside what the allowlist lists (recorded for the
// lead: field values of listed events are not validated).

import (
	"testing"
)

func rv3Cases() []rvCase {
	asst := func(t *testing.T, rows rvRows) map[string]any { return rows[rows.asstText(t)] }
	before := func(line string) func(t *testing.T, rows rvRows) rvRows {
		return func(t *testing.T, rows rvRows) rvRows { return rvInsert(rows, rows.user(t), rvObj(t, line)) }
	}
	after := func(line string) func(t *testing.T, rows rvRows) rvRows {
		return func(t *testing.T, rows rvRows) rvRows { return rvInsert(rows, rows.user(t)+1, rvObj(t, line)) }
	}
	return []rvCase{
		// not listed: must exclude the fallback
		{name: "T1 an event without a type", change: before(`{"foo":1}`), want: "unexpected_agent"},
		{name: "T2 a system event without a subtype", change: before(`{"type":"system"}`), want: "unexpected_agent"},
		{name: "T3 type Assistant (capitalised)", change: before(`{"type":"Assistant","message":{"id":"placeholder-4","model":"claude-sonnet-5-5","content":[{"type":"text","text":"x"}]}}`), want: "unexpected_agent"},
		{name: "T4 system/init after the prompt", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t)+1, rows.init(t))
		}, want: "unexpected_agent"},
		{name: "T5 stream_event whose event type is a number", change: before(`{"type":"stream_event","event":{"type":7}}`), want: "unexpected_agent"},
		{name: "T6 parent_tool_use_id empty string on the answer", change: func(t *testing.T, rows rvRows) rvRows {
			asst(t, rows)["parent_tool_use_id"] = ""
			return rows
		}, want: "unexpected_agent"},
		{name: "T7 isSynthetic null on the answer", change: func(t *testing.T, rows rvRows) rvRows {
			asst(t, rows)["isSynthetic"] = nil
			return rows
		}, want: "unexpected_agent"},
		{name: "T8 isSynthetic 0 on a stream event", change: func(t *testing.T, rows rvRows) rvRows {
			rows[rows.streamEvent(t, "message_start")]["isSynthetic"] = 0
			return rows
		}, want: "unexpected_agent"},
		{name: "T9 another synthetic user message before the prompt", change: before(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[system-reminder] x"}]},"isSynthetic":true,"parent_tool_use_id":null}`), want: "unexpected_agent"},
		{name: "T10 another synthetic user message after the prompt", change: after(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[system-reminder] x"}]},"isSynthetic":true,"parent_tool_use_id":null}`), want: "unexpected_agent"},
		{name: "T21 a stray result before the prompt", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t), rows.result(t))
		}, want: "unexpected_agent"},
		{name: "T22 the prompt with a parent_tool_use_id", change: func(t *testing.T, rows rvRows) rvRows {
			rows[rows.user(t)]["parent_tool_use_id"] = "toolu_placeholder"
			return rows
		}, want: "unexpected_agent"},
		{name: "T25 a second init with Bash", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t), rvObj(t, `{"type":"system","subtype":"init","tools":["StructuredOutput","Bash"],"mcp_servers":[],"model":"claude-sonnet-5-5","apiKeySource":"none","claude_code_version":"2.1.333"}`))
		}, want: "unexpected_agent"},
		{name: "T28 stream_event content_block_stop with a parent_tool_use_id", change: func(t *testing.T, rows rvRows) rvRows {
			rows[rows.afterAnswer(t)-1]["parent_tool_use_id"] = "toolu_placeholder"
			return rows
		}, want: "unexpected_agent"},
		{name: "T29 system/thinking_tokens with isSynthetic true", change: before(`{"type":"system","subtype":"thinking_tokens","estimated_tokens":1,"isSynthetic":true}`), want: "unexpected_agent"},

		// listed events with other field values (recorded, not judged here)
		{name: "V1 rate_limit_event before the message", change: func(t *testing.T, rows rvRows) rvRows {
			rl := rows[rows.find(t, "rate_limit_event", func(r map[string]any) bool { return r["type"] == "rate_limit_event" })]
			return rvInsert(rows, rows.streamEvent(t, "message_start"), rl)
		}, want: "ok"},
		{name: "V2 system/status compacting before the prompt", change: before(`{"type":"system","subtype":"status","status":"compacting"}`), want: "ok"},
		{name: "V3 message_start with role user", change: func(t *testing.T, rows rvRows) rvRows {
			rvEvent(rows[rows.streamEvent(t, "message_start")])["message"].(map[string]any)["role"] = "user"
			return rows
		}, want: "ok"},
		{name: "V4 the answer's assistant message with role user", change: func(t *testing.T, rows rvRows) rvRows {
			rvMsg(asst(t, rows))["role"] = "user"
			return rows
		}, want: "ok"},
		{name: "V5 a text block with a citations field", change: func(t *testing.T, rows rvRows) rvRows {
			rvMsg(asst(t, rows))["content"].([]any)[0].(map[string]any)["citations"] = []any{map[string]any{"type": "web_search_result_location", "url": "https://example.invalid/"}}
			return rows
		}, want: "ok"},
		{name: "V6 isSynthetic false on the answer", change: func(t *testing.T, rows rvRows) rvRows {
			asst(t, rows)["isSynthetic"] = false
			return rows
		}, want: "ok"},
		{name: "V7 message_delta stop_reason empty string", change: func(t *testing.T, rows rvRows) rvRows {
			rvEvent(rows[rows.streamEvent(t, "message_delta")])["delta"].(map[string]any)["stop_reason"] = ""
			return rows
		}, want: "ok"},
		{name: "V8 an assistant event with empty content (same id)", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.asstText(t)+1, rvAssistant(t, "placeholder-4", `[]`))
		}, want: "ok"},
		{name: "V9 the prompt with an extra isMeta field", change: func(t *testing.T, rows rvRows) rvRows {
			rows[rows.user(t)]["isMeta"] = true
			return rows
		}, want: "ok"},
	}
}

func TestReview3Allowlist(t *testing.T) {
	for _, c := range rv3Cases() {
		got := rvOutcome(rvRun(t, c.change(t, rvLoad(t)), rvSchemaTranslate))
		t.Logf("table\tr3\t%s\t%s", c.name, got)
		if got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
	// Two of them end to end, through Run and the fake CLI.
	for _, c := range rv3Cases() {
		if c.name[:2] != "T1" && c.name[:3] != "T29" {
			continue
		}
		got := rvOutcome(rvRunCLI(t, rvStream(t, c.change(t, rvLoad(t))), rvSchemaTranslate))
		t.Logf("table\tr3-e2e\t%s\t%s", c.name, got)
		if got != c.want {
			t.Errorf("end to end %s: got %s, want %s", c.name, got, c.want)
		}
	}
}

// The tables of the earlier rounds (author's names), printed for the
// before/after comparison with the parser of 33787eae.
func TestReview3Table(t *testing.T) {
	groups := []struct {
		name  string
		cases []rvCase
	}{
		{"bypass", rvBypassCases()},
		{"red", rvRedCases()},
		{"allowlist", rv2AllowlistCases()},
		{"new", rv2NewCases()},
		{"r3", rv3Cases()},
	}
	for _, g := range groups {
		for _, c := range g.cases {
			got := rvOutcome(rvRun(t, c.change(t, rvLoad(t)), rv2Schema(c)))
			t.Logf("table\t%s\t%s\t%s", g.name, c.name, got)
		}
	}
	for _, text := range []string{"not JSON", "```json\n{\"idx\":38,\"zh\":\"x\"}\n```", "  {\"idx\":38,\"zh\":\"x\"}  "} {
		rows := rvLoad(t)
		rows.setText(t, text)
		t.Logf("table\ttext\t%q\t%s", text, rvOutcome(rvRun(t, rows, rvSchemaTranslate)))
	}
	t.Logf("table\tfixture\trecorded\t%s", rvOutcome(rvRun(t, rvLoad(t), rvSchemaTranslate)))
}

// Malformed lines and nested values (TASK3 item 5) put before the prompt.
// Each must exclude the fallback (the parser of 33787eae: unexpected_agent).
func TestReview3TableMalformed(t *testing.T) {
	nl := string(rune(10))
	withLine := func(raw string) string {
		rows := rvLoad(t)
		u := rows.user(t)
		return rvStream(t, rows[:u]) + raw + nl + rvStream(t, rows[u:])
	}
	asstNoIDs := func() string {
		rows := rvLoad(t)
		rvEvent(rows[rows.streamEvent(t, "message_start")])["message"] = "x"
		for _, r := range rows {
			if r["type"] == "assistant" {
				delete(rvMsg(r), "id")
			}
		}
		return rvStream(t, rows)
	}
	for _, c := range []struct{ name, stream string }{
		{"M1 an invalid JSON line starting with a brace", withLine(`{"type":"system"`)},
		{"M2 a blank line", withLine(``)},
		{"M3 message_delta with a null delta", withLine(`{"type":"stream_event","event":{"type":"message_delta","delta":null}}`)},
		{"M4 content_block_start with a null block", withLine(`{"type":"stream_event","event":{"type":"content_block_start","index":3,"content_block":null}}`)},
		{"M5 content_block_delta with a null delta", withLine(`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":null}}`)},
		{"M6 message_start whose message is a string, ids removed", asstNoIDs()},
	} {
		got := rvOutcome(rvRunText(t, c.stream, rvSchemaTranslate))
		t.Logf("table\tmal\t%s\t%s", c.name, got)
		if got != "unexpected_agent" {
			t.Errorf("%s: got %s, want unexpected_agent", c.name, got)
		}
	}
}
