// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestSchemaTextFixtureSanitized(t *testing.T) {
	b, err := os.ReadFile("testdata/fixtures/schema-text-enforce-2.1.333.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	for _, re := range identifying {
		if re.Match(b) {
			t.Fatalf("fixture contains identifying text matched by %s", re)
		}
	}
	for _, bad := range [][]byte{[]byte(`/Users/`), []byte(`/home/`)} {
		if bytes.Contains(b, bad) {
			t.Fatalf("fixture contains identifying marker %q", bad)
		}
	}
	for _, want := range [][]byte{[]byte(`"example-plugin"`), []byte(`"/placeholder/path"`), []byte(`"placeholder"`), []byte(`"utilization":0`)} {
		if !bytes.Contains(b, want) {
			t.Fatalf("fixture missing neutral value %q", want)
		}
	}
	if !bytes.Equal(sanitizeSample(b), b) {
		t.Fatal("fixture is not a sanitizer fixed point")
	}
}

// The fixture preserves the event order and wire fields of a real 2.1.333
// stream. All paths, identifiers, thinking, source and translation are neutral.
func schemaTextRows(t *testing.T) []map[string]any {
	t.Helper()
	b, err := os.ReadFile("testdata/fixtures/schema-text-enforce-2.1.333.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	if len(rows) != 32 {
		t.Fatalf("got %d wire events", len(rows))
	}
	return rows
}

func schemaTextFeed(t *testing.T, rows []map[string]any, schema bool) (Response, error) {
	t.Helper()
	var stream strings.Builder
	for _, row := range rows {
		b, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		stream.Write(b)
		stream.WriteByte('\n')
	}
	return feed(&parser{schema: schema}, stream.String())
}

func schemaTextEvent(rows []map[string]any, typ string) map[string]any {
	for _, row := range rows {
		if row["type"] == typ {
			return row
		}
	}
	return nil
}

func TestSchemaTextEnforceFixture(t *testing.T) {
	rows := schemaTextRows(t)
	resp, err := schemaTextFeed(t, rows, true)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != `{"idx":38,"zh":"placeholder"}` || len(resp.Structured) != 0 || resp.StopReason != "end_turn" || resp.NumTurns != 2 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if !resp.Usage.Present || resp.Usage.InputTokens != 2 || resp.Usage.CacheCreationInputTokens != 379 || resp.Usage.CacheReadInputTokens != 6815 || resp.Usage.OutputTokens != 441 || resp.Usage.ThinkingTokens != 399 || resp.ReportedCostUSD == nil || *resp.ReportedCostUSD != 0.006611499999999999 {
		t.Fatalf("lost billed usage or cost: %+v", resp)
	}
}

func TestSchemaTextEnforceMutations(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema bool
		kind   Kind
		change func([]map[string]any)
	}{
		{"not JSON", true, 0, func(rows []map[string]any) {
			for _, r := range rows {
				if r["type"] == "assistant" {
					for _, b := range r["message"].(map[string]any)["content"].([]any) {
						v := b.(map[string]any)
						if v["type"] == "text" {
							v["text"] = "not JSON"
						}
					}
				}
			}
		}},
		{"missing schema field", true, 0, func(rows []map[string]any) {
			for _, r := range rows {
				if r["type"] == "assistant" {
					for _, b := range r["message"].(map[string]any)["content"].([]any) {
						v := b.(map[string]any)
						if v["type"] == "text" {
							v["text"] = `{"idx":38}`
						}
					}
				}
			}
		}},
		{"extra schema field", true, 0, func(rows []map[string]any) {
			for _, r := range rows {
				if r["type"] == "assistant" {
					for _, b := range r["message"].(map[string]any)["content"].([]any) {
						v := b.(map[string]any)
						if v["type"] == "text" {
							v["text"] = `{"idx":38,"zh":"placeholder","extra":1}`
						}
					}
				}
			}
		}},
		{"wrong schema type", true, 0, func(rows []map[string]any) {
			for _, r := range rows {
				if r["type"] == "assistant" {
					for _, b := range r["message"].(map[string]any)["content"].([]any) {
						v := b.(map[string]any)
						if v["type"] == "text" {
							v["text"] = `{"idx":"38","zh":"placeholder"}`
						}
					}
				}
			}
		}},
		{"tool use", true, KindUnexpectedAgent, func(rows []map[string]any) {
			for _, r := range rows {
				if r["type"] == "assistant" {
					r["message"].(map[string]any)["content"] = append(r["message"].(map[string]any)["content"].([]any), map[string]any{"type": "tool_use", "name": "Bash", "id": "tool-placeholder"})
				}
			}
		}},
		{"no schema", false, KindUnexpectedAgent, func(rows []map[string]any) { schemaTextEvent(rows, "system")["tools"] = []any{} }},
		{"stream tool use", true, KindUnexpectedAgent, func(rows []map[string]any) {
			for _, row := range rows {
				if row["type"] == "stream_event" {
					ev := row["event"].(map[string]any)
					if ev["type"] == "content_block_start" && ev["content_block"].(map[string]any)["type"] == "text" {
						ev["content_block"].(map[string]any)["type"] = "tool_use"
						break
					}
				}
			}
		}},
		{"wrong provider", true, KindWrongBilling, func(rows []map[string]any) {
			schemaTextEvent(rows, "result")["modelUsage"].(map[string]any)["claude-sonnet-5-5"].(map[string]any)["provider"] = "thirdParty"
		}},
		{"missing enforce message", true, KindUnexpectedAgent, func(rows []map[string]any) {
			schemaTextEvent(rows, "user")["message"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] = "another user message"
		}},
		{"not synthetic", true, KindUnexpectedAgent, func(rows []map[string]any) { schemaTextEvent(rows, "user")["isSynthetic"] = false }},
		{"wrong subtype", true, KindCrashed, func(rows []map[string]any) { schemaTextEvent(rows, "result")["subtype"] = "error_other" }},
		{"wrong terminal", true, KindUnexpectedAgent, func(rows []map[string]any) { schemaTextEvent(rows, "result")["terminal_reason"] = "other" }},
		{"not error", true, KindUnexpectedAgent, func(rows []map[string]any) { schemaTextEvent(rows, "result")["is_error"] = false }},
		{"wrong stop", true, KindUnexpectedAgent, func(rows []map[string]any) { schemaTextEvent(rows, "result")["stop_reason"] = "tool_use" }},
		{"extra turn", true, KindUnexpectedAgent, func(rows []map[string]any) { schemaTextEvent(rows, "result")["num_turns"] = float64(3) }},
		{"no init", true, KindUnexpectedAgent, func(rows []map[string]any) { rows[0]["subtype"] = "status" }},
		{"empty model text", true, KindUnexpectedAgent, func(rows []map[string]any) {
			for _, r := range rows {
				if r["type"] == "assistant" {
					for _, b := range r["message"].(map[string]any)["content"].([]any) {
						v := b.(map[string]any)
						if v["type"] == "text" {
							v["text"] = ""
						}
					}
				}
			}
		}},
		{"whitespace model text", true, KindUnexpectedAgent, func(rows []map[string]any) {
			for _, r := range rows {
				if r["type"] == "assistant" {
					for _, b := range r["message"].(map[string]any)["content"].([]any) {
						v := b.(map[string]any)
						if v["type"] == "text" {
							v["text"] = "  \n  "
						}
					}
				}
			}
		}},
		{"result has text", true, KindUnexpectedAgent, func(rows []map[string]any) { schemaTextEvent(rows, "result")["result"] = `{"idx":38}` }},
		{"result has structured", true, KindUnexpectedAgent, func(rows []map[string]any) {
			schemaTextEvent(rows, "result")["structured_output"] = map[string]any{"idx": 38}
		}},
		{"API error status", true, KindUnexpectedAgent, func(rows []map[string]any) { schemaTextEvent(rows, "result")["api_error_status"] = float64(429) }},
		{"paid credits", true, KindUnexpectedAgent, func(rows []map[string]any) {
			schemaTextEvent(rows, "result")["api_error"] = "model_requires_usage_credits"
		}},
		{"permission denial", true, KindUnexpectedAgent, func(rows []map[string]any) {
			schemaTextEvent(rows, "result")["permission_denials"] = []any{map[string]any{"tool_name": "Bash"}}
		}},
		{"structured call", true, KindBadOutput, func(rows []map[string]any) {
			for _, r := range rows {
				if r["type"] == "assistant" {
					r["message"].(map[string]any)["content"] = append(r["message"].(map[string]any)["content"].([]any), map[string]any{"type": "tool_use", "name": "StructuredOutput", "id": "tool-placeholder"})
				}
			}
		}},
		{"second model output", true, KindUnexpectedAgent, func(rows []map[string]any) {
			pos := len(rows) - 1
			extra := map[string]any{"type": "assistant", "message": map[string]any{"id": "second-message", "model": "claude-sonnet-5-5", "content": []any{map[string]any{"type": "text", "text": "again"}}}}
			rows[pos] = extra
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := schemaTextRows(t)
			tc.change(rows)
			resp, err := schemaTextFeed(t, rows, tc.schema)
			if tc.kind == 0 {
				if err != nil || resp.Text == "" || !resp.Usage.Present {
					t.Fatalf("text fallback: resp %+v, err %v", resp, err)
				}
				return
			}
			if e := mustKind(t, err, tc.kind); e.Kind == KindBadOutput && !e.Usage.Present {
				t.Fatal("billed usage lost")
			}
		})
	}
}

func TestSchemaTextEnforceNoOutputAfterPrompt(t *testing.T) {
	rows := schemaTextRows(t)
	firstID := schemaTextEvent(rows, "assistant")["message"].(map[string]any)["id"]
	last := len(rows) - 1
	result := rows[last]
	rows[last] = map[string]any{"type": "assistant", "message": map[string]any{
		"id": firstID, "model": "claude-sonnet-5-5", "content": []any{map[string]any{"type": "text", "text": "again"}},
	}}
	rows = append(rows, result)
	_, err := schemaTextFeed(t, rows, true)
	mustKind(t, err, KindUnexpectedAgent)
}

func TestSchemaTextEnforceOnlyOneInjectedUser(t *testing.T) {
	rows := schemaTextRows(t)
	last := len(rows) - 1
	result := rows[last]
	rows[last] = schemaTextEvent(rows, "user")
	rows = append(rows, result)
	_, err := schemaTextFeed(t, rows, true)
	mustKind(t, err, KindUnexpectedAgent)
}
