// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"testing"

	"lectureflow/internal/claudecli"
)

// Schema requests may return text JSON when the CLI did not call its
// StructuredOutput tool. They still pass through the ordinary stage parser.
func TestCLITextJSONFallback(t *testing.T) {
	resp := claudecli.Response{Text: `{"idx":38,"zh":"placeholder"}`, Usage: claudecli.Usage{
		Present: true, InputTokens: 2, CacheCreationInputTokens: 379,
		CacheReadInputTokens: 6815, OutputTokens: 441,
	}}
	got := cliResult(resp)
	if got.Text != resp.Text || got.PromptTokens != 7196 || got.CacheHitTokens != 6815 || got.CompletionTokens != 441 {
		t.Fatalf("CLI text or usage lost: %+v", got)
	}
	var out struct {
		Idx int    `json:"idx"`
		Zh  string `json:"zh"`
	}
	if err := ParseJSON(got.Text, &out); err != nil || out.Idx != 38 || out.Zh != "placeholder" {
		t.Fatalf("same JSON parser failed: %+v, %v", out, err)
	}
}
