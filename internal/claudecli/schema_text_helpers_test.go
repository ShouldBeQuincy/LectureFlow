// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

// Regression helpers for the schema text fallback. Most mutations feed the
// parser directly; the fixture acceptance test also exercises Run end to end.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// rvSchemaTranslate is ctxbuild.SchemaTranslate (the schema of the recorded run).
const rvSchemaTranslate = `{"type":"object","properties":{"idx":{"type":"integer"},"zh":{"type":"string"}},"required":["idx","zh"],"additionalProperties":false}`

const rvEnforceText = "[structured-output-enforce] You MUST call the StructuredOutput tool to complete this request. Call this tool now."

type rvRows []map[string]any

func rvLoad(t *testing.T) rvRows {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "fixtures", "schema-text-enforce-2.1.333.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var rows rvRows
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		rows = append(rows, rvObj(t, line))
	}
	if len(rows) != 32 {
		t.Fatalf("fixture has %d events", len(rows))
	}
	return rows
}

// rvObj decodes one JSON object, numbers kept exactly.
func rvObj(t *testing.T, s string) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("%v: %s", err, s)
	}
	return m
}

func rvMsg(row map[string]any) map[string]any   { return row["message"].(map[string]any) }
func rvEvent(row map[string]any) map[string]any { return row["event"].(map[string]any) }

// rvFind is the index of the first row pred accepts (fails when none).
func (rows rvRows) find(t *testing.T, what string, pred func(map[string]any) bool) int {
	t.Helper()
	for i, r := range rows {
		if pred(r) {
			return i
		}
	}
	t.Fatalf("fixture has no %s", what)
	return -1
}

func (rows rvRows) result(t *testing.T) map[string]any {
	return rows[rows.find(t, "result", func(r map[string]any) bool { return r["type"] == "result" })]
}

func (rows rvRows) init(t *testing.T) map[string]any {
	return rows[rows.find(t, "init", func(r map[string]any) bool { return r["type"] == "system" && r["subtype"] == "init" })]
}

func (rows rvRows) user(t *testing.T) int {
	return rows.find(t, "user", func(r map[string]any) bool { return r["type"] == "user" })
}

// asstText is the index of the assistant event of the text answer.
func (rows rvRows) asstText(t *testing.T) int {
	return rows.find(t, "assistant text", func(r map[string]any) bool {
		if r["type"] != "assistant" {
			return false
		}
		c := rvMsg(r)["content"].([]any)
		return len(c) > 0 && c[0].(map[string]any)["type"] == "text"
	})
}

func (rows rvRows) streamEvent(t *testing.T, typ string) int {
	return rows.find(t, "stream_event "+typ, func(r map[string]any) bool {
		return r["type"] == "stream_event" && rvEvent(r)["type"] == typ
	})
}

// setText sets the text of the answer's assistant event.
func (rows rvRows) setText(t *testing.T, text string) {
	c := rvMsg(rows[rows.asstText(t)])["content"].([]any)
	c[0].(map[string]any)["text"] = text
}

func rvInsert(rows rvRows, at int, add ...map[string]any) rvRows {
	out := append(rvRows{}, rows[:at]...)
	out = append(out, add...)
	return append(out, rows[at:]...)
}

func rvRemove(rows rvRows, at int) rvRows {
	return append(append(rvRows{}, rows[:at]...), rows[at+1:]...)
}

// rvStream is the rows as stream-json.
func rvStream(t *testing.T, rows rvRows) string {
	t.Helper()
	var sb strings.Builder
	for _, r := range rows {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		sb.Write(b)
		sb.WriteByte('\n')
	}
	return sb.String()
}

// rvRun feeds the rows to the parser in process (no fake CLI process) for a
// request with schema ("" = none).
func rvRun(t *testing.T, rows rvRows, schema string) (Response, error) {
	t.Helper()
	return rvRunText(t, rvStream(t, rows), schema)
}

func rvRunText(t *testing.T, stream, schema string) (Response, error) {
	t.Helper()
	return feed(&parser{schema: schema != ""}, stream)
}

func rvRunCLI(t *testing.T, stream, schema string) (Response, error) {
	t.Helper()
	f := newFakeDirs(t)
	p := filepath.Join(f.dir, "stream.jsonl")
	if err := os.WriteFile(p, []byte(stream), 0o644); err != nil {
		t.Fatal(err)
	}
	f.script = filepath.Join(f.dir, "script.txt")
	if err := os.WriteFile(f.script, []byte("replay "+p+"\nexit 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := f.request()
	r.Model = "sonnet"
	if schema != "" {
		r.Schema = json.RawMessage(schema)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	return Run(ctx, r)
}

// rvOutcome is "ok" or the kind's name.
func rvOutcome(_ Response, err error) string {
	if err == nil {
		return "ok"
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Kind.String()
	}
	return "error " + err.Error()
}
