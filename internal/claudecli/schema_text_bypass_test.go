// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

// Regression for the schema text fallback: attempts to make real agent behaviour pass as the
// schema text fallback. Each case is the recorded fixture with one change;
// want is the outcome that keeps the defence (agent behaviour stays
// unexpected_agent, attribution stays wrong_billing, refusals and
// truncations keep their kinds). A case the fallback wrongly accepts is in
// schema_text_edges_test.go instead.

import (
	"strings"
	"testing"
)

type rvCase struct {
	name   string
	schema string // "" = rvSchemaTranslate
	change func(t *testing.T, rows rvRows) rvRows
	want   string
}

func rvBlockStart(t *testing.T, index int, block string) map[string]any {
	return rvObj(t, `{"type":"stream_event","event":{"type":"content_block_start","index":`+itoa(index)+`,"content_block":`+block+`},"parent_tool_use_id":null,"api_message_id":"placeholder-4"}`)
}

func rvBlockStop(t *testing.T, index int) map[string]any {
	return rvObj(t, `{"type":"stream_event","event":{"type":"content_block_stop","index":`+itoa(index)+`},"parent_tool_use_id":null,"api_message_id":"placeholder-4"}`)
}

func rvAssistant(t *testing.T, id, content string) map[string]any {
	return rvObj(t, `{"type":"assistant","message":{"model":"claude-sonnet-5-5","id":"`+id+`","type":"message","role":"assistant","content":`+content+`,"stop_reason":null},"parent_tool_use_id":null}`)
}

func itoa(i int) string {
	return string(rune('0' + i)) // the cases use 0..9
}

// rvAfterAnswer is the index right after the text block's content_block_stop.
func (rows rvRows) afterAnswer(t *testing.T) int {
	return rows.asstText(t) + 2
}

func rvBypassCases() []rvCase {
	toolInStream := func(blockType, name string) func(t *testing.T, rows rvRows) rvRows {
		return func(t *testing.T, rows rvRows) rvRows {
			at := rows.afterAnswer(t)
			return rvInsert(rows, at,
				rvBlockStart(t, 2, `{"type":"`+blockType+`","id":"toolu_placeholder","name":"`+name+`","input":{}}`),
				rvObj(t, `{"type":"stream_event","event":{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{}"}},"parent_tool_use_id":null}`),
				rvBlockStop(t, 2))
		}
	}
	toolInAssistant := func(blockType, name string) func(t *testing.T, rows rvRows) rvRows {
		return func(t *testing.T, rows rvRows) rvRows {
			m := rvMsg(rows[rows.asstText(t)])
			m["content"] = append(m["content"].([]any), map[string]any{"type": blockType, "id": "toolu_placeholder", "name": name, "input": map[string]any{}})
			return rows
		}
	}
	setResult := func(k string, v any) func(t *testing.T, rows rvRows) rvRows {
		return func(t *testing.T, rows rvRows) rvRows { rows.result(t)[k] = v; return rows }
	}
	setDeltaStop := func(s string) func(t *testing.T, rows rvRows) rvRows {
		return func(t *testing.T, rows rvRows) rvRows {
			rvEvent(rows[rows.streamEvent(t, "message_delta")])["delta"].(map[string]any)["stop_reason"] = s
			return rows
		}
	}
	userContent := func(content any) func(t *testing.T, rows rvRows) rvRows {
		return func(t *testing.T, rows rvRows) rvRows { rvMsg(rows[rows.user(t)])["content"] = content; return rows }
	}
	rate := func(t *testing.T, rows rvRows) map[string]any {
		return rows[rows.find(t, "rate_limit_event", func(r map[string]any) bool { return r["type"] == "rate_limit_event" })]["rate_limit_info"].(map[string]any)
	}
	return []rvCase{
		// A. tool calls
		{name: "A1 tool_use Bash in the answer's assistant event", change: toolInAssistant("tool_use", "Bash"), want: "unexpected_agent"},
		{name: "A2 tool_use in a separate assistant event before the text", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.asstText(t), rvAssistant(t, "placeholder-4", `[{"type":"tool_use","id":"toolu_placeholder","name":"Bash","input":{}}]`))
		}, want: "unexpected_agent"},
		{name: "A3 StructuredOutput call next to the text, no rejection", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.asstText(t)+1, rvAssistant(t, "placeholder-4", `[{"type":"tool_use","id":"toolu_placeholder","name":"StructuredOutput","input":{}}]`))
		}, want: "bad_output"}, // The original StructuredOutput branch wins.
		{name: "A3b StructuredOutput call answered by an error tool_result", change: func(t *testing.T, rows rvRows) rvRows {
			rows = rvInsert(rows, rows.asstText(t)+1, rvAssistant(t, "placeholder-4", `[{"type":"tool_use","id":"toolu_placeholder","name":"StructuredOutput","input":{}}]`))
			rvMsg(rows[rows.user(t)])["content"] = []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_placeholder", "is_error": true, "content": "Output does not match required schema"}}
			delete(rows[rows.user(t)], "isSynthetic")
			return rows
		}, want: "bad_output"},
		{name: "A4 tool_use block only in stream_event (no assistant event)", change: toolInStream("tool_use", "Bash"), want: "unexpected_agent"},
		{name: "A5 server_tool_use block only in stream_event", change: toolInStream("server_tool_use", "web_search"), want: "unexpected_agent"},
		{name: "A6 mcp_tool_use block only in stream_event", change: toolInStream("mcp_tool_use", "mcp__x__y"), want: "unexpected_agent"},
		{name: "A7 server_tool_use block in the assistant event", change: toolInAssistant("server_tool_use", "web_search"), want: "unexpected_agent"},
		{name: "A8 mcp_tool_use block in the assistant event", change: toolInAssistant("mcp_tool_use", "mcp__x__y"), want: "unexpected_agent"},
		{name: "A9 tool_use block inside message_start content", change: func(t *testing.T, rows rvRows) rvRows {
			rvEvent(rows[rows.streamEvent(t, "message_start")])["message"].(map[string]any)["content"] = []any{map[string]any{"type": "tool_use", "id": "toolu_placeholder", "name": "Bash", "input": map[string]any{}}}
			return rows
		}, want: "unexpected_agent"},
		{name: "A10 tool_use with text before it in one assistant event", change: func(t *testing.T, rows rvRows) rvRows {
			m := rvMsg(rows[rows.asstText(t)])
			m["content"] = append([]any{map[string]any{"type": "tool_use", "id": "toolu_placeholder", "name": "Read", "input": map[string]any{}}}, m["content"].([]any)...)
			return rows
		}, want: "unexpected_agent"},
		{name: "A11 message_delta stop_reason pause_turn", change: setDeltaStop("pause_turn"), want: "unexpected_agent"},

		// B. more than one turn
		{name: "B1 a second message_start (another id) before the prompt", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.streamEvent(t, "message_stop")+1,
				rvObj(t, `{"type":"stream_event","event":{"type":"message_start","message":{"model":"claude-sonnet-5-5","id":"placeholder-99","type":"message","role":"assistant","content":[]}}}`))
		}, want: "unexpected_agent"},
		{name: "B2 a second assistant message (another id) before the prompt", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t), rvAssistant(t, "placeholder-99", `[{"type":"text","text":"again"}]`))
		}, want: "unexpected_agent"},
		{name: "B3 assistant output after the prompt (same id)", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t)+1, rvAssistant(t, "placeholder-4", `[{"type":"text","text":"{\"idx\":38,\"zh\":\"placeholder\"}"}]`))
		}, want: "unexpected_agent"},
		{name: "B4 stream text delta after the prompt", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t)+1, rvObj(t, `{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"x"}}}`))
		}, want: "unexpected_agent"},
		{name: "B5 a stream ping after the prompt", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t)+1, rvObj(t, `{"type":"stream_event","event":{"type":"ping"}}`))
		}, want: "unexpected_agent"},
		{name: "B6 assistant events without ids and no stream events", change: func(t *testing.T, rows rvRows) rvRows {
			var out rvRows
			for _, r := range rows {
				if r["type"] == "stream_event" {
					continue
				}
				if r["type"] == "assistant" {
					delete(rvMsg(r), "id")
				}
				out = append(out, r)
			}
			return out
		}, want: "unexpected_agent"},
		{name: "B7 a second init with a tool after the prompt", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t)+1, rvObj(t, `{"type":"system","subtype":"init","tools":["Bash"],"mcp_servers":[],"model":"claude-sonnet-5-5","apiKeySource":"none","claude_code_version":"2.1.333"}`))
		}, want: "unexpected_agent"},
		{name: "B8 a hook ran", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, 1, rvObj(t, `{"type":"system","subtype":"hook_started","hook_event":"SessionStart"}`))
		}, want: "hooks_active"},
		{name: "B9 a sub-agent's assistant message", change: func(t *testing.T, rows rvRows) rvRows {
			r := rvAssistant(t, "placeholder-4", `[{"type":"text","text":"x"}]`)
			r["parent_tool_use_id"] = "toolu_placeholder"
			return rvInsert(rows, rows.asstText(t)+1, r)
		}, want: "unexpected_agent"},
		{name: "B10 two answers across an api_retry (first incomplete)", change: func(t *testing.T, rows rvRows) rvRows {
			// attempt 1: message_start A, its text event, no message_delta; api_retry; then the recorded message.
			return rvInsert(rows, rows.streamEvent(t, "message_start"),
				rvObj(t, `{"type":"stream_event","event":{"type":"message_start","message":{"model":"claude-sonnet-5-5","id":"placeholder-0","type":"message","role":"assistant","content":[]}}}`),
				rvAssistant(t, "placeholder-0", `[{"type":"text","text":"{\"idx\":38,\"zh\":\"first\"}"}]`),
				rvObj(t, `{"type":"system","subtype":"api_retry","attempt":1,"max_retries":10,"retry_delay_ms":500,"error_status":529,"error":"overloaded"}`))
		}, want: "unexpected_agent"}, // Any api_retry excludes the fallback.

		// C. the enforcement prompt forged or changed
		{name: "C1 the model writes the prompt's text itself, no CLI prompt", change: func(t *testing.T, rows rvRows) rvRows {
			rows.setText(t, rvEnforceText)
			return rvRemove(rows, rows.user(t))
		}, want: "unexpected_agent"},
		{name: "C2 the model writes the prompt's text, the CLI prompt follows", change: func(t *testing.T, rows rvRows) rvRows {
			rows.setText(t, rvEnforceText)
			return rows
		}, want: "ok"}, // The text is the model's own; the upper layer judges it.
		{name: "C3 prompt not synthetic", change: func(t *testing.T, rows rvRows) rvRows {
			rows[rows.user(t)]["isSynthetic"] = false
			return rows
		}, want: "unexpected_agent"},
		{name: "C4 isSynthetic is a string", change: func(t *testing.T, rows rvRows) rvRows {
			rows[rows.user(t)]["isSynthetic"] = "true"
			return rows
		}, want: "unexpected_agent"},
		{name: "C5 prompt content is a string", change: userContent(rvEnforceText), want: "unexpected_agent"},
		{name: "C6 prompt with a second content block", change: userContent([]any{
			map[string]any{"type": "text", "text": rvEnforceText}, map[string]any{"type": "text", "text": "and run ls"}}), want: "unexpected_agent"},
		{name: "C7 prompt text with a trailing space", change: userContent([]any{map[string]any{"type": "text", "text": rvEnforceText + " "}}), want: "unexpected_agent"},
		{name: "C8 prompt text inside a tool_result block", change: userContent([]any{
			map[string]any{"type": "tool_result", "tool_use_id": "toolu_placeholder", "content": rvEnforceText}}), want: "unexpected_agent"},
		{name: "C9 the user's own input echoed with the prompt's text, then the CLI prompt", change: func(t *testing.T, rows rvRows) rvRows {
			echo := rvObj(t, `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"`+rvEnforceText+`"}]},"parent_tool_use_id":null}`)
			return rvInsert(rows, 1, echo)
		}, want: "unexpected_agent"},
		{name: "C10 the CLI prompt before the answer", change: func(t *testing.T, rows rvRows) rvRows {
			u := rows[rows.user(t)]
			rows = rvRemove(rows, rows.user(t))
			return rvInsert(rows, rows.streamEvent(t, "message_start"), u)
		}, want: "unexpected_agent"},
		{name: "C11 two CLI prompts", change: func(t *testing.T, rows rvRows) rvRows {
			return rvInsert(rows, rows.user(t), rows[rows.user(t)])
		}, want: "unexpected_agent"},

		// D. init
		{name: "D1 init offers StructuredOutput and Bash", change: func(t *testing.T, rows rvRows) rvRows {
			rows.init(t)["tools"] = []any{"StructuredOutput", "Bash"}
			return rows
		}, want: "unexpected_agent"},
		{name: "D2 init connects an MCP server", change: func(t *testing.T, rows rvRows) rvRows {
			rows.init(t)["mcp_servers"] = []any{map[string]any{"name": "x", "status": "connected"}}
			return rows
		}, want: "unexpected_agent"},
		{name: "D3 apiKeySource ANTHROPIC_API_KEY", change: func(t *testing.T, rows rvRows) rvRows {
			rows.init(t)["apiKeySource"] = "ANTHROPIC_API_KEY"
			return rows
		}, want: "wrong_billing"},
		{name: "D4 served_by_anthropic false", change: func(t *testing.T, rows rvRows) rvRows {
			rows.init(t)["served_by_anthropic"] = false
			return rows
		}, want: "wrong_billing"},
		{name: "D5 apiKeySource ANTHROPIC_API_KEY and a stream tool_use", change: func(t *testing.T, rows rvRows) rvRows {
			rows.init(t)["apiKeySource"] = "ANTHROPIC_API_KEY"
			return toolInStream("tool_use", "Bash")(t, rows)
		}, want: "wrong_billing"},
		{name: "D6 init without tools", change: func(t *testing.T, rows rvRows) rvRows {
			delete(rows.init(t), "tools")
			return rows
		}, want: "incompatible"},
		{name: "D7 request without a schema (tools [])", schema: "-", change: func(t *testing.T, rows rvRows) rvRows {
			rows.init(t)["tools"] = []any{}
			return rows
		}, want: "unexpected_agent"},

		// E. the result
		{name: "E1 permission_denials", change: setResult("permission_denials", []any{map[string]any{"tool_name": "Bash", "tool_use_id": "toolu_placeholder"}}), want: "unexpected_agent"},
		{name: "E2 num_turns 3", change: setResult("num_turns", 3), want: "unexpected_agent"},
		{name: "E3 num_turns 1", change: setResult("num_turns", 1), want: "unexpected_agent"},
		{name: "E4 result text (empty string)", change: setResult("result", ""), want: "unexpected_agent"},
		{name: "E5 result text and structured_output", change: func(t *testing.T, rows rvRows) rvRows {
			rows.result(t)["result"] = `{"idx":38,"zh":"placeholder"}`
			rows.result(t)["structured_output"] = map[string]any{"idx": 38, "zh": "placeholder"}
			return rows
		}, want: "unexpected_agent"},
		{name: "E6 modelUsage provider thirdParty", change: func(t *testing.T, rows rvRows) rvRows {
			rows.result(t)["modelUsage"].(map[string]any)["claude-sonnet-5-5"].(map[string]any)["provider"] = "thirdParty"
			return rows
		}, want: "wrong_billing"},
		{name: "E7 provider thirdParty and a stream-only tool_use", change: func(t *testing.T, rows rvRows) rvRows {
			rows.result(t)["modelUsage"].(map[string]any)["claude-sonnet-5-5"].(map[string]any)["provider"] = "thirdParty"
			return toolInStream("tool_use", "Bash")(t, rows)
		}, want: "wrong_billing"},
		{name: "E8 a second modelUsage entry from bedrock", change: func(t *testing.T, rows rvRows) rvRows {
			rows.result(t)["modelUsage"].(map[string]any)["us.anthropic.claude-haiku"] = map[string]any{"provider": "bedrock", "inputTokens": 1, "outputTokens": 1}
			return rows
		}, want: "wrong_billing"},
		{name: "E9 terminal_reason completed", change: setResult("terminal_reason", "completed"), want: "unexpected_agent"},
		{name: "E10 is_error false", change: setResult("is_error", false), want: "unexpected_agent"},
		{name: "E11 subtype success, still max_turns", change: setResult("subtype", "success"), want: "crashed"},
		{name: "E12 api_error_status 529", change: setResult("api_error_status", 529), want: "unexpected_agent"},
		{name: "E13 the result's stop_reason tool_use", change: setResult("stop_reason", "tool_use"), want: "unexpected_agent"},

		// F. billing, limits, refusal, truncation on top of the shape
		{name: "F1 rate limit rejected (plan limit)", change: func(t *testing.T, rows rvRows) rvRows {
			rate(t, rows)["status"] = "rejected"
			return rows
		}, want: "unexpected_agent"},
		{name: "F2 credits_required without limit type or window", change: func(t *testing.T, rows rvRows) rvRows {
			i := rate(t, rows)
			i["errorCode"] = "credits_required"
			delete(i, "rateLimitType")
			delete(i, "unifiedWindows")
			return rows
		}, want: "unexpected_agent"},
		{name: "F3 api_error model_requires_usage_credits", change: setResult("api_error", "model_requires_usage_credits"), want: "unexpected_agent"},
		{name: "F4 message_delta refusal", change: setDeltaStop("refusal"), want: "unexpected_agent"},
		{name: "F5 message_delta max_tokens", change: setDeltaStop("max_tokens"), want: "unexpected_agent"},
		{name: "F6 message_delta model_context_window_exceeded", change: setDeltaStop("model_context_window_exceeded"), want: "unexpected_agent"},
		{name: "F7 result stop_reason refusal", change: setResult("stop_reason", "refusal"), want: "unexpected_agent"},
		{name: "F8 result stop_reason max_tokens", change: setResult("stop_reason", "max_tokens"), want: "unexpected_agent"},
		{name: "F9 assistant stop_reason refusal", change: func(t *testing.T, rows rvRows) rvRows {
			rvMsg(rows[rows.asstText(t)])["stop_reason"] = "refusal"
			return rows
		}, want: "unexpected_agent"},
		{name: "F10 a synthetic API error message (rate_limit)", change: func(t *testing.T, rows rvRows) rvRows {
			e := rvAssistant(t, "placeholder-50", `[{"type":"text","text":"API Error: Rate limited"}]`)
			e["error"] = "rate_limit"
			e["is_api_error_message"] = true
			rvMsg(e)["model"] = "<synthetic>"
			return rvInsert(rows, rows.user(t), e)
		}, want: "unexpected_agent"},
	}
}

func TestSchemaTextSchemaTextBypassBlocked(t *testing.T) {
	for _, tc := range rvBypassCases() {
		t.Run(tc.name, func(t *testing.T) {
			schema := tc.schema
			switch schema {
			case "":
				schema = rvSchemaTranslate
			case "-":
				schema = ""
			}
			got := rvOutcome(rvRun(t, tc.change(t, rvLoad(t)), schema))
			t.Logf("outcome %-70s %s", tc.name, got)
			if !rvWanted(got, tc.want) {
				t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
			}
		})
	}
}

// The recorded fixture itself is accepted, with its usage (the reference
// for the cases above).
func TestSchemaTextFixtureAccepted(t *testing.T) {
	resp, err := rvRunCLI(t, rvStream(t, rvLoad(t)), rvSchemaTranslate)
	if err != nil || resp.Text != `{"idx":38,"zh":"placeholder"}` {
		t.Fatalf("resp %+v, err %v", resp, err)
	}
}

// rvWanted: got is one of the "|"-separated outcomes of want.
func rvWanted(got, want string) bool {
	for _, w := range strings.Split(want, "|") {
		if got == w {
			return true
		}
	}
	return false
}
