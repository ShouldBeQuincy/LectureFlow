// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package stages

// Regression for the schema text fallback: what the translate stage does with the two outcomes
// the claude_cli text fallback can give for a text its schema gate refuses
// (llm.cli.bad_output after the wire's billed retries), compared with the
// same text arriving as an answer (every other provider's path).

import (
	"context"
	"errors"
	"testing"

	"lectureflow/internal/config"
	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

func TestSchemaTextStageCLIBadOutputVersusText(t *testing.T) {
	type answer struct {
		Idx *int    `json:"idx"`
		Zh  *string `json:"zh"`
	}
	check := func(a *answer) error {
		if a.Idx == nil || *a.Idx != 38 || a.Zh == nil {
			return errors.New("answer idx does not match target #38")
		}
		return nil
	}

	// The wire's error after its billed retries: not retried here, not
	// permanent, not an unusable answer: the stage fails (the job is retried
	// automatically), the sentence is not left pending.
	badOut := model.Errorf(llm.CodeCLIBadOutput, map[string]any{"retries": 2}, errors.New("Claude Code CLI 的输出无法读取"))
	s := &scriptLLM{fn: func(context.Context, int, llmCall) (string, error) { return "", badOut }}
	_, err := askJSON(context.Background(), s, config.RoleTranslate, "sys", "user", check)
	_, pending := pendingTranslation(err, "h")
	t.Logf("llm.cli.bad_output: %d call(s), permanent %v, unusable %v, pending sentence %v", len(s.Calls()), sched.IsPermanent(err), isUnusable(err), pending)
	if len(s.Calls()) != 1 || sched.IsPermanent(err) || isUnusable(err) || pending {
		t.Errorf("bad_output: calls %d, err %v", len(s.Calls()), err)
	}

	// Text returned by the CLI follows the shared parser and feedback retry.
	for _, c := range []struct {
		name, text string
		calls      int
		ok         bool
	}{
		{"fenced", "```json\n{\"idx\":38,\"zh\":\"x\"}\n```", 1, true},
		{"BOM", "\ufeff{\"idx\":38,\"zh\":\"x\"}", 1, true},
		{"text after", "{\"idx\":38,\"zh\":\"x\"}\nHere is the translation.", 1, true},
		{"text before", "Translation: {\"idx\":38,\"zh\":\"x\"}", 1, true},
		{"not JSON", "I cannot translate this.", 3, false},
	} {
		s := &scriptLLM{fn: func(context.Context, int, llmCall) (string, error) { return c.text, nil }}
		_, err := askJSON(context.Background(), s, config.RoleTranslate, "sys", "user", check)
		_, pending := pendingTranslation(err, "h")
		t.Logf("%-10s as text: %d call(s), err %v, pending sentence %v", c.name, len(s.Calls()), err != nil, pending)
		if len(s.Calls()) != c.calls || (err == nil) != c.ok || (!c.ok && !pending) {
			t.Errorf("%s: calls %d, err %v, pending %v", c.name, len(s.Calls()), err, pending)
		}
	}
}
