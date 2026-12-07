// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"testing"

	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// What one CLI request leaves in usage_daily (fake CLI → completeCLI → a
// real sched.Pool → the test's SQLite database), ccli-step4. A request the
// model answered counts, also when its answer is an explicit refusal with
// an incomplete or empty usage (requests 1, usage_missing 1, no
// API-equivalent cost); explicit zero counts are known zeros; a failure
// before inference (a local hook, a CLI that exited before any answer)
// leaves nothing. A usage that does not report both counts is never
// recorded as zeros.
func TestCLIUsageRecordedScenarios(t *testing.T) {
	const (
		init     = "stdout " + cliInitLine + "\n"
		assist   = `stdout {"type":"assistant","message":{"model":"claude-sonnet-5-5","id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":null},"session_id":"00000000-0000-4000-8000-000000000001"}` + "\n"
		complete = `{"input_tokens":7,"output_tokens":11}`
	)
	success := func(usage string) string {
		u := ""
		if usage != "" {
			u = `,"usage":` + usage
		}
		return init + assist + `stdout {"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","num_turns":1,"stop_reason":"end_turn","result":"ok"` + u + "}\nexit 0\n"
	}
	stopped := func(reason, usage string) string {
		u := ""
		if usage != "" {
			u = `,"usage":` + usage
		}
		return init + `stdout {"type":"result","subtype":"success","is_error":false,"num_turns":1,"stop_reason":"` + reason + `","result":""` + u + "}\nexit 0\n"
	}
	refusal := func(usage string) string { return stopped("refusal", usage) }
	truncated := func(usage string) string { return stopped("max_tokens", usage) }
	type want struct {
		rows               bool // a usage_daily row (one request)
		missing            bool
		prompt, completion int64
		cost, zeroCost     bool // an API-equivalent cost (zeroCost: exactly 0)
		code               string
	}
	for _, tc := range []struct {
		name, script string
		want         want
	}{
		{"success, complete usage", success(complete), want{rows: true, prompt: 7, completion: 11, cost: true}},
		{"success, explicit zeros", success(`{"input_tokens":0,"output_tokens":0}`), want{rows: true, cost: true, zeroCost: true}},
		{"success, no usage", success(""), want{rows: true, missing: true}},
		{"success, input only", success(`{"input_tokens":7}`), want{rows: true, missing: true}},
		{"success, output only", success(`{"output_tokens":11}`), want{rows: true, missing: true}},
		{"refusal, complete usage", refusal(complete), want{rows: true, prompt: 7, completion: 11, cost: true, code: CodeRefusal}},
		{"refusal, explicit zeros", refusal(`{"input_tokens":0,"output_tokens":0}`), want{rows: true, cost: true, zeroCost: true, code: CodeRefusal}},
		{"refusal, empty usage", refusal(`{}`), want{rows: true, missing: true, code: CodeRefusal}},
		{"refusal, input only", refusal(`{"input_tokens":7}`), want{rows: true, missing: true, code: CodeRefusal}},
		{"refusal, output only", refusal(`{"output_tokens":11}`), want{rows: true, missing: true, code: CodeRefusal}},
		{"truncated, complete usage", truncated(complete), want{rows: true, prompt: 7, completion: 11, cost: true, code: CodeTruncated}},
		{"truncated, explicit zeros", truncated(`{"input_tokens":0,"output_tokens":0}`), want{rows: true, cost: true, zeroCost: true, code: CodeTruncated}},
		{"truncated, no usage", truncated(""), want{rows: true, missing: true, code: CodeTruncated}},
		{"truncated, empty usage", truncated(`{}`), want{rows: true, missing: true, code: CodeTruncated}},
		{"truncated, input only", truncated(`{"input_tokens":7}`), want{rows: true, missing: true, code: CodeTruncated}},
		{"truncated, output only", truncated(`{"output_tokens":11}`), want{rows: true, missing: true, code: CodeTruncated}},
		{"local hook before inference", init + `stdout {"type":"system","subtype":"hook_started","hook_event":"SessionStart"}` + "\nexit 0\n", want{code: CodeCLIHooksActive}},
		{"exited before any answer", init + "stderr something went wrong\nexit 1\n", want{code: CodeCLICrashed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := useFakeCLI(t)
			c := newCLITestClient(t)
			c.c.Backoff = nil
			pool := sched.NewPoolWithSettings(c.st, c.set, sched.PoolOptions{})
			c.c.SetSubscriptionRecorder(poolRecorder{pool})
			f.script("run", tc.script)
			ctx := c.ctx("sonnet", "high")
			if tc.want.code == CodeTruncated {
				ctx = WithNoTruncationRetry(ctx) // attribute the SQLite row to exactly one result
			}
			_, err := c.c.Complete(ctx, model.RoleSummary, "s", "u", false)
			if tc.want.code == CodeTruncated && len(f.runs()) != 1 {
				t.Fatalf("got %d fake inferences, want one", len(f.runs()))
			}
			if tc.want.code == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if !isCode(err, tc.want.code) {
				t.Fatalf("error %v, want %s", err, tc.want.code)
			}
			rows, err := c.st.ListUsageDaily(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			var got []model.UsageDaily
			for _, r := range rows {
				if r.ProviderID == c.p.ID {
					got = append(got, r)
				}
			}
			if !tc.want.rows {
				if len(got) != 0 {
					t.Fatalf("a failure before inference was recorded: %+v", got)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("usage_daily rows %+v, want one", got)
			}
			r := got[0]
			missing := int64(0)
			if tc.want.missing {
				missing = 1
			}
			if tc.want.code == CodeTruncated {
				t.Logf("max_tokens: 1 fake inference; SQLite requests=%d missing=%d input=%d cache_hit=%d output=%d equivalent_present=%t estimated_cost=%g", r.Requests, r.UsageMissingRequests, r.PromptTokens, r.CacheHitTokens, r.CompletionTokens, r.EquivCost != nil, r.EstimatedCost)
			}
			if r.Requests != 1 || r.UsageMissingRequests != missing || r.PromptTokens != tc.want.prompt || r.CacheHitTokens != 0 || r.CompletionTokens != tc.want.completion || r.EstimatedCost != 0 {
				t.Errorf("usage_daily %+v", r)
			}
			switch {
			case !tc.want.cost && r.EquivCost != nil:
				t.Errorf("an API-equivalent cost %v for a request whose usage is missing", *r.EquivCost)
			case tc.want.cost && r.EquivCost == nil:
				t.Errorf("no API-equivalent cost: %+v", r)
			case tc.want.zeroCost && *r.EquivCost != 0, tc.want.cost && !tc.want.zeroCost && *r.EquivCost <= 0:
				t.Errorf("API-equivalent cost %v", *r.EquivCost)
			}
		})
	}
}
