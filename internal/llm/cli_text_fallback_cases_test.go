// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

// Regression cases for the claude_cli schema text fallback:
// the recorded 2.1.333 stream (internal/claudecli/testdata/fixtures) with
// the model's text changed, sent through Complete with the fake CLI (no
// real CLI runs). For each text: what the wire returns, how many runs it
// made, the usage records, and what the shared parser ParseJSON (the path
// of every other provider's text JSON) says of the same text.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/ctxbuild"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

const rvFixture = "schema-text-enforce-2.1.333.jsonl"

// rvStreamWith is the fixture with the answer's text replaced (text "" keeps
// it) and change applied to every row, written to a file of its own.
func rvStreamWith(t *testing.T, text string, change func(row map[string]any)) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "claudecli", "testdata", "fixtures", rvFixture))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		dec := json.NewDecoder(strings.NewReader(line))
		dec.UseNumber()
		var row map[string]any
		if err := dec.Decode(&row); err != nil {
			t.Fatal(err)
		}
		if row["type"] == "assistant" && text != "" {
			for _, c := range row["message"].(map[string]any)["content"].([]any) {
				if blk := c.(map[string]any); blk["type"] == "text" {
					blk["text"] = text
				}
			}
		}
		if change != nil {
			change(row)
		}
		enc, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		out.Write(enc)
		out.WriteByte('\n')
	}
	p := filepath.Join(t.TempDir(), "stream.jsonl")
	if err := os.WriteFile(p, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

type rvAnswer struct {
	Idx *int    `json:"idx"`
	Zh  *string `json:"zh"`
}

// rvUpper is what the translate stage's parse and check (translateCheck for
// idx 38) say of text: "ok" or the reason.
func rvUpper(text string) string {
	var a rvAnswer
	if err := ParseJSON(text, &a); err != nil {
		return "parse error"
	}
	if a.Idx == nil || *a.Idx != 38 || a.Zh == nil {
		return "check error"
	}
	return "ok"
}

type rvOut struct {
	outcome string // "ok" or the error's code (+ " permanent")
	runs    int
	subs    []SubscriptionUsage
	text    string
}

func rvComplete(t *testing.T, stream string) rvOut {
	t.Helper()
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	tc.c.Backoff = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond}
	f.script("run", "replay "+stream+"\nexit 1\n")
	ctx := WithJSONSchema(tc.ctx("sonnet", ""), ctxbuild.SchemaTranslate)
	res, err := tc.c.Complete(ctx, model.RoleTranslate, "Translate.", "The lecture starts at nine.", true)
	o := rvOut{runs: len(f.runs()), subs: tc.subs(), text: res.Text}
	tc.noBudget(t)
	switch {
	case err == nil:
		o.outcome = "ok"
	default:
		o.outcome = infoOf(err).Code
		if sched.IsPermanent(err) {
			o.outcome += " permanent"
		}
	}
	return o
}

func TestSchemaTextCLITextFallbackVsParseJSON(t *testing.T) {
	bom := string(rune(0xFEFF))
	for _, c := range []struct {
		name, text string
		wire       string // the wire's outcome
		runs       int
		upper      string // ParseJSON + translateCheck on the same text
	}{
		{"recorded text", "", "ok", 1, "ok"},
		{"JSON whitespace around", "\n{\"idx\":38,\"zh\":\"x\"}\n", "ok", 1, "ok"},
		{"fenced", "```json\n{\"idx\":38,\"zh\":\"x\"}\n```", "ok", 1, "ok"},
		{"BOM", bom + `{"idx":38,"zh":"x"}`, "ok", 1, "ok"},
		{"text after", "{\"idx\":38,\"zh\":\"x\"}\nHere is the translation.", "ok", 1, "ok"},
		{"text before", "Translation: {\"idx\":38,\"zh\":\"x\"}", "ok", 1, "ok"},
		{"two equal values", `{"idx":38,"zh":"x"}{"idx":38,"zh":"x"}`, "ok", 1, "ok"},
		{"integer written 38.0", `{"idx":38.0,"zh":"x"}`, "ok", 1, "parse error"},
		{"integer beyond int64", `{"idx":123456789012345678901234567890,"zh":"x"}`, "ok", 1, "parse error"},
		{"duplicate idx, valid last", `{"idx":"38","idx":38,"zh":"x"}`, "ok", 1, "parse error"},
		{"wrong idx", `{"idx":7,"zh":"x"}`, "ok", 1, "check error"},
		{"not JSON", "I cannot translate this.", "ok", 1, "parse error"},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := rvComplete(t, rvStreamWith(t, c.text, nil))
			t.Logf("%-28s wire %-22s runs %d usage records %d | ParseJSON+check %s", c.name, o.outcome, o.runs, len(o.subs), rvUpper(firstNonEmpty(c.text, `{"idx":38,"zh":"placeholder"}`)))
			if o.outcome != c.wire || o.runs != c.runs {
				t.Errorf("wire %s after %d runs, want %s after %d", o.outcome, o.runs, c.wire, c.runs)
			}
			if got := rvUpper(firstNonEmpty(c.text, `{"idx":38,"zh":"placeholder"}`)); got != c.upper {
				t.Errorf("ParseJSON+check %s, want %s", got, c.upper)
			}
			// one usage record per run, each with the result's tokens and an API-equivalent cost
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

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// The usage of the recorded run on its way through the wire: the answer, the
// subscription record and the call log's end record (reported cost kept).
func TestSchemaTextCLITextFallbackUsageAndLog(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.script("run", "replay "+rvStreamWith(t, "", nil)+"\nexit 1\n")
	ctx := WithJSONSchema(tc.ctx("sonnet", ""), ctxbuild.SchemaTranslate)
	res, err := tc.c.Complete(ctx, model.RoleTranslate, "Translate.", "The lecture starts at nine.", true)
	if err != nil || res.Text != `{"idx":38,"zh":"placeholder"}` || res.PromptTokens != 7196 || res.CacheHitTokens != 6815 || res.CompletionTokens != 441 {
		t.Fatalf("Complete = %+v, %v", res, err)
	}
	subs := tc.subs()
	if len(subs) != 1 || subs[0].EquivCost == nil {
		t.Fatalf("usage records %+v", subs)
	}
	t.Logf("subscription record: prompt %d cache hit %d completion %d equiv cost %v %s", subs[0].PromptTokens, subs[0].CacheHitTokens, subs[0].CompletionTokens, *subs[0].EquivCost, subs[0].EquivCurrency)
	var ends []callRecord
	for _, r := range tc.records(t) {
		if r.Event == "end" {
			ends = append(ends, r)
		}
	}
	if len(ends) != 1 || ends[0].Result != "ok" || ends[0].Usage == nil || ends[0].UsageMissing || ends[0].ReportedCostUSD == nil || *ends[0].ReportedCostUSD != 0.006611499999999999 {
		t.Fatalf("end records %+v", ends)
	}
	t.Logf("call log end: result %s usage %s reported_cost_usd %v stop %s", ends[0].Result, ends[0].Usage, *ends[0].ReportedCostUSD, ends[0].StopReason)
	if strings.Contains(tc.logText(t), "placeholder\"") {
		t.Error("the call log holds the answer's text")
	}
}

// A stream with a tool call is still the permanent unexpected_agent after
// one run, with its billed usage recorded once.
func TestSchemaTextCLITextFallbackToolUseStaysPermanent(t *testing.T) {
	stream := rvStreamWith(t, "", func(row map[string]any) {
		if row["type"] == "assistant" {
			m := row["message"].(map[string]any)
			c := m["content"].([]any)
			if len(c) > 0 && c[0].(map[string]any)["type"] == "text" {
				m["content"] = append(c, map[string]any{"type": "tool_use", "id": "toolu_placeholder", "name": "Bash", "input": map[string]any{}})
			}
		}
	})
	o := rvComplete(t, stream)
	t.Logf("tool_use: wire %s runs %d usage records %d", o.outcome, o.runs, len(o.subs))
	if o.outcome != CodeCLIUnexpectedAgent+" permanent" || o.runs != 1 {
		t.Fatalf("wire %s after %d runs", o.outcome, o.runs)
	}
}
