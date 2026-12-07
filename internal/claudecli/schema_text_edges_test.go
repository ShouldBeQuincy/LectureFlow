// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

// Regression cases for streams outside the exact single-answer, tool-free
// shape in UPSTREAM.md. Each must keep the baseline unexpected_agent result.

import (
	"strings"
	"testing"
	"time"
)

func rvRedCases() []rvCase {
	return []rvCase{
		{name: "R1 input_json_delta of a tool block whose start is missing", change: func(t *testing.T, rows rvRows) rvRows {
			at := rows.afterAnswer(t)
			return rvInsert(rows, at,
				rvObj(t, `{"type":"stream_event","event":{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"ls\"}"}},"parent_tool_use_id":null}`),
				rvBlockStop(t, 2))
		}},
		{name: "R2 web_search_tool_result block in the answer's assistant event", change: func(t *testing.T, rows rvRows) rvRows {
			m := rvMsg(rows[rows.asstText(t)])
			m["content"] = append(m["content"].([]any), map[string]any{"type": "web_search_tool_result", "tool_use_id": "srvtoolu_placeholder", "content": []any{}})
			return rows
		}},
		{name: "R3 mcp_tool_result block only in stream_event", change: func(t *testing.T, rows rvRows) rvRows {
			at := rows.afterAnswer(t)
			return rvInsert(rows, at, rvBlockStart(t, 2, `{"type":"mcp_tool_result","tool_use_id":"mcptoolu_placeholder","content":[]}`), rvBlockStop(t, 2))
		}},
		{name: "R4 message_delta stop_reason tool_use (no tool block seen)", change: func(t *testing.T, rows rvRows) rvRows {
			rvEvent(rows[rows.streamEvent(t, "message_delta")])["delta"].(map[string]any)["stop_reason"] = "tool_use"
			return rows
		}},
		{name: "R5 assistant message stop_reason tool_use (no tool block seen)", change: func(t *testing.T, rows rvRows) rvRows {
			rvMsg(rows[rows.asstText(t)])["stop_reason"] = "tool_use"
			return rows
		}},
		{name: "R6 api_retry after the CLI prompt (a second request was attempted)", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t)+1,
				rvObj(t, `{"type":"system","subtype":"api_retry","attempt":1,"max_retries":10,"retry_delay_ms":500,"error_status":529,"error":"overloaded"}`))
		}},
		{name: "R7 a sub-agent's stream event (parent_tool_use_id set)", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.afterAnswer(t),
				rvObj(t, `{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"sub-agent output"}},"parent_tool_use_id":"toolu_placeholder"}`))
		}},
		{name: "R9 a synthetic API error message (529) without an error name", change: func(t *testing.T, rows rvRows) rvRows {
			e := rvAssistant(t, "placeholder-50", `[{"type":"text","text":"API Error: 529 overloaded"}]`)
			e["is_api_error_message"] = true
			e["api_error_status"] = 529
			rvMsg(e)["model"] = "<synthetic>"
			return rvInsert(rows, rows.user(t), e)
		}},
	}
}

func TestSchemaTextSchemaTextShapeNotExact(t *testing.T) {
	for _, tc := range rvRedCases() {
		t.Run(tc.name, func(t *testing.T) {
			got := rvOutcome(rvRun(t, tc.change(t, rvLoad(t)), rvSchemaTranslate))
			t.Logf("outcome %-70s %s", tc.name, got)
			if got != "unexpected_agent" {
				t.Errorf("%s: got %s, want unexpected_agent", tc.name, got)
			}
		})
	}
}

func TestSchemaTextFallbackEventAllowlist(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, rvRows) rvRows
		want   string
	}{
		{"synthetic assistant marker", func(t *testing.T, rows rvRows) rvRows {
			rows[rows.asstText(t)]["isSynthetic"] = true
			return rows
		}, "unexpected_agent"},
		{"synthetic text before prompt", func(t *testing.T, rows rvRows) rvRows {
			e := rvAssistant(t, "placeholder-50", `[{"type":"text","text":"{\"idx\":38,\"zh\":\"forged\"}"}]`)
			e["is_api_error_message"] = true
			return rvInsert(rows, rows.asstText(t), e)
		}, "unexpected_agent"},
		{"retry before prompt", func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t), rvObj(t, `{"type":"system","subtype":"api_retry","attempt":1}`))
		}, "unexpected_agent"},
		{"parent event", func(t *testing.T, rows rvRows) rvRows {
			rows[1]["parent_tool_use_id"] = "toolu_placeholder"
			return rows
		}, "unexpected_agent"},
		{"other event after prompt", func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t)+1, rvObj(t, `{"type":"system","subtype":"notice"}`))
		}, "unexpected_agent"},
		{"status after prompt", func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t)+1, rvObj(t, `{"type":"system","subtype":"status","status":"idle"}`))
		}, "ok"},
		{"thinking tokens after prompt", func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t)+1, rvObj(t, `{"type":"system","subtype":"thinking_tokens","thinking_tokens":1}`))
		}, "ok"},
		{"rate limit after prompt", func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t)+1, rvObj(t, `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed"}}`))
		}, "ok"},
		{"redacted thinking block", func(t *testing.T, rows rvRows) rvRows {
			at := rows.find(t, "thinking block", func(r map[string]any) bool {
				if r["type"] != "stream_event" {
					return false
				}
				ev := rvEvent(r)
				return ev["type"] == "content_block_start" && ev["content_block"].(map[string]any)["type"] == "thinking"
			})
			rvEvent(rows[at])["content_block"].(map[string]any)["type"] = "redacted_thinking"
			return rows
		}, "ok"},
		{"signature delta", func(t *testing.T, rows rvRows) rvRows {
			at := rows.find(t, "thinking delta", func(r map[string]any) bool {
				if r["type"] != "stream_event" {
					return false
				}
				ev := rvEvent(r)
				return ev["type"] == "content_block_delta" && ev["delta"].(map[string]any)["type"] == "thinking_delta"
			})
			rvEvent(rows[at])["delta"].(map[string]any)["type"] = "signature_delta"
			return rows
		}, "ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := rvOutcome(rvRun(t, tc.change(t, rvLoad(t)), rvSchemaTranslate))
			if got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

// The existing rule (TestParserSchemaViolation, "turn limit after a call, no
// tool result seen"): a StructuredOutput call that ends at the turn limit is
// an unusable answer (bad_output, retried), not an agent. A text preamble
// before the call must not turn it into the permanent unexpected_agent.
func TestSchemaTextMixedPreambleKeepsBadOutput(t *testing.T) {
	soInit := `{"type":"system","subtype":"init","tools":["StructuredOutput"],"mcp_servers":[],"model":"claude-haiku-5-5","apiKeySource":"none","claude_code_version":"2.1.330"}` + "\n"
	text := `{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"Here is the answer."}]}}` + "\n"
	call := `{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"toolu_A","name":"StructuredOutput","input":{"x":"y"}}]}}` + "\n"
	maxTurns := `{"type":"result","subtype":"error_max_turns","is_error":true,"terminal_reason":"max_turns","stop_reason":"tool_use","num_turns":2,` +
		`"usage":{"input_tokens":2,"cache_creation_input_tokens":1224,"cache_read_input_tokens":0,"output_tokens":51}}` + "\n"
	without := rvOutcome(rvRunText(t, soInit+call+maxTurns, rvSchemaTranslate))
	with := rvOutcome(rvRunText(t, soInit+text+call+maxTurns, rvSchemaTranslate))
	t.Logf("call, turn limit, no tool result: %s; the same with a text preamble: %s", without, with)
	if without != "bad_output" || with != "bad_output" {
		t.Errorf("without preamble %s, with preamble %s; want bad_output for both", without, with)
	}
}

// The builder gathers many small text events in linear time. A regression to
// repeated string concatenation makes this case much slower. The ratio is
// logged but not asserted because it varies with the collector.
func TestSchemaTextModelTextGatheringLinear(t *testing.T) {
	soInit := `{"type":"system","subtype":"init","tools":["StructuredOutput"],"mcp_servers":[],"model":"claude-haiku-5-5","apiKeySource":"none","claude_code_version":"2.1.330"}` + "\n"
	ok := `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","stop_reason":"tool_use","num_turns":2,"structured_output":{"x":1},"usage":{"input_tokens":1,"output_tokens":1}}` + "\n"
	piece := `{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"` + strings.Repeat("a", 1024) + `"}]}}` + "\n"
	run := func(n int) time.Duration {
		stream := soInit + strings.Repeat(piece, n) + ok
		start := time.Now()
		_, err := feed(&parser{schema: true}, stream)
		d := time.Since(start)
		t.Logf("%5d text events of 1 KiB (%d MiB of stdout): %v (err %v)", n, len(stream)>>20, d, err)
		return d
	}
	run(500) // warm-up
	small, big := run(2000), run(8000)
	t.Logf("time ratio for 4x the events: %.1f", float64(big)/float64(small))
	limit := time.Second
	if raceDetectorBudget {
		limit = 5 * time.Second // the race detector makes the gathering about 4x slower
	}
	if big > limit {
		t.Errorf("8000 text events took %v, over %v (quadratic gathering; 4x the events took %.1fx the time)", big, limit, float64(big)/float64(small))
	}
}

// raceDetectorBudget is set by race_budget_test.go under -race.
var raceDetectorBudget bool
