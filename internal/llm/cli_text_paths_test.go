// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

// The wire's outcome, its runs and its usage records for the three ways out
// of a schema request whose model answered in text (the fallback's answer,
// a StructuredOutput call refused at the turn limit: bad_output, a shape the
// fallback does not take: unexpected_agent), and what ParseJSON says of the
// texts the fallback now hands up unchanged.

import (
	"testing"
)

func TestSchemaTextCLIPathsUsage(t *testing.T) {
	soCall := func(row map[string]any) {
		if row["type"] == "assistant" {
			m := row["message"].(map[string]any)
			c := m["content"].([]any)
			if len(c) > 0 && c[0].(map[string]any)["type"] == "text" {
				m["content"] = append(c, map[string]any{"type": "tool_use", "id": "toolu_placeholder", "name": "StructuredOutput", "input": map[string]any{}})
			}
		}
	}
	threeTurns := func(row map[string]any) {
		if row["type"] == "result" {
			row["num_turns"] = 3
		}
	}
	halfMaxTokens := func(row map[string]any) {
		switch row["type"] {
		case "stream_event":
			if ev := row["event"].(map[string]any); ev["type"] == "message_delta" {
				ev["delta"].(map[string]any)["stop_reason"] = "max_tokens"
			}
		case "result":
			row["stop_reason"] = "max_tokens"
		}
	}
	for _, c := range []struct {
		name, text string
		change     func(map[string]any)
		wire       string
		runs       int
		parse      string // ParseJSON + translateCheck of the text the wire returned
	}{
		{"fallback answer", "", nil, "ok", 1, "ok"},
		{"half JSON, end_turn", `{"idx":38,"zh":"未完`, nil, "ok", 1, "parse error"},
		{"only the prompt's text", "[structured-output-enforce] You MUST call the StructuredOutput tool to complete this request. Call this tool now.", nil, "ok", 1, "parse error"},
		{"half JSON, max_tokens", `{"idx":38,"zh":"未完`, halfMaxTokens, CodeCLIUnexpectedAgent + " permanent", 1, ""},
		{"StructuredOutput call at the turn limit", "", soCall, CodeCLIBadOutput, 3, ""},
		{"num_turns 3", "", threeTurns, CodeCLIUnexpectedAgent + " permanent", 1, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := rvComplete(t, rvStreamWith(t, c.text, c.change))
			parse := ""
			if o.outcome == "ok" {
				parse = rvUpper(o.text)
			}
			t.Logf("%-40s wire %-34s runs %d usage records %d | ParseJSON+check %s", c.name, o.outcome, o.runs, len(o.subs), parse)
			if o.outcome != c.wire || o.runs != c.runs || parse != c.parse {
				t.Errorf("wire %s after %d runs (parse %q), want %s after %d (parse %q)", o.outcome, o.runs, parse, c.wire, c.runs, c.parse)
			}
			if len(o.subs) != o.runs {
				t.Errorf("%d usage records for %d runs", len(o.subs), o.runs)
			}
			for _, s := range o.subs {
				if s.UsageMissing || s.PromptTokens != 2+6815+379 || s.CacheHitTokens != 6815 || s.CompletionTokens != 441 || s.EquivCost == nil {
					t.Errorf("usage record %+v", s)
				}
			}
		})
	}
}
