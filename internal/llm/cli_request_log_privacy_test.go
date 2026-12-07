// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"errors"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/claudecli"
	"lectureflow/internal/model"
)

func TestCLIRequestLogPrivacyAtWriters(t *testing.T) {
	const answer = "LF_FIXTURE_ANSWER_BODY"
	const stderrBody = "LF_FIXTURE_STDERR_BODY"
	const installPath = "C:/lf-fixture/offline-tools/claude.exe"

	dataDir := t.TempDir()
	calls := newCallLog(callLogDir(dataDir))
	calls.now = func() time.Time { return time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC) }
	client := &HTTPClient{calls: calls}
	t.Cleanup(func() {
		if err := client.CloseLogs(); err != nil {
			t.Error("could not close the fixture call log")
		}
	})
	warnings := captureLog(t)
	ctx := t.Context()
	call := callInfo{id: "fixture-success", role: model.RoleTranslate, providerName: "fixture", api: model.ProviderClaudeCLI, model: "sonnet", stream: true}
	calls.start(ctx, call, 0, "", 12, 0)
	client.cliEnd(ctx, call, 0, time.Millisecond, claudecli.Response{
		Text: answer, StopReason: "end_turn", Usage: claudecli.Usage{Present: true, OutputTokens: 3},
	}, nil)

	// Supply the classified error at the same boundary as a finished CLI
	// attempt. The final-failure writer receives the wire's coded error.
	call.id = "fixture-crash"
	crash := &claudecli.Error{Kind: claudecli.KindCrashed, Detail: "the CLI exited with code 7 without a result; stderr: " + stderrBody + " " + installPath}
	calls.start(ctx, call, 0, "", 12, 0)
	client.cliEnd(ctx, call, 0, time.Millisecond, claudecli.Response{}, crash)
	calls.failed(ctx, call, 0, errors.Join(cliCrashedError(call.role, call.providerName, 0), crash))

	raw, records := readCalls(t, dataDir)
	if events(records) != "start end start end failed" {
		t.Fatalf("unexpected call log events: %s", events(records))
	}
	t.Run("metadata", func(t *testing.T) {
		success, failure := records[1], records[3]
		if success.Result != "ok" || success.TextChars == nil || *success.TextChars != len(answer) {
			t.Error("a successful record must report the answer length")
		}
		if strings.Contains(raw, answer) || strings.Contains(warnings.String(), answer) {
			t.Error("the logs contain the successful answer text")
		}
		if failure.Result != "cli_crashed" || !failure.UsageMissing || records[4].Call != failure.Call {
			t.Error("the crash and final failure must identify the same call and preserve the outcome")
		}
		if !strings.Contains(warnings.String(), "llm attempt failed") || !strings.Contains(warnings.String(), "llm call failed") {
			t.Error("missing attempt or final failure warning")
		}
	})
	for _, sink := range []struct{ name, output string }{{"call JSONL", raw}, {"service warnings", warnings.String()}} {
		t.Run(sink.name, func(t *testing.T) {
			if strings.Contains(sink.output, stderrBody) {
				t.Error("the log contains the synthetic stderr body")
			}
			if strings.Contains(sink.output, installPath) {
				t.Error("the log contains the complete synthetic install path")
			}
		})
	}
}
