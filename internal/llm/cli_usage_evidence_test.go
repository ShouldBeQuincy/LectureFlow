// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

func TestCLIPartialUsageOnUnusableAnswer(t *testing.T) {
	// Positive final output proves inference even when the input count or the
	// preceding assistant event is missing. The API-equivalent cost is unknown.
	for _, tc := range []struct {
		name, assistant, usage string
		missing                bool
	}{
		{"terminal event only", "", `{"output_tokens":11}`, true},
		{"assistant before terminal event", cliMessageStart + "\n", `{"output_tokens":11}`, true},
		{"complete counts control", "", `{"input_tokens":7,"output_tokens":11}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := useFakeCLI(t)
			client := newCLITestClient(t)
			pool := sched.NewPoolWithSettings(client.st, client.set, sched.PoolOptions{})
			client.c.SetSubscriptionRecorder(poolRecorder{pool})
			result := `stdout {"type":"result","is_error":false,"stop_reason":"end_turn","num_turns":1,"usage":` + tc.usage + `}`
			f.script("run", "stdout "+cliInitLine+"\n"+tc.assistant+result+"\nexit 0\n")
			ctx, cancel := context.WithTimeout(client.ctx("sonnet", "high"), 30*time.Second)
			defer cancel()
			_, err := client.c.Complete(ctx, model.RoleSummary, "s", "u", false)
			mustCode(t, err, CodeCLIBadOutput, false)
			const wantRuns = 1 + cliBilledBadOutputRetries
			runs := len(f.runs())
			if runs != wantRuns {
				t.Errorf("started %d inference processes, want %d", runs, wantRuns)
			}
			var ends, missingEnds int
			for _, rec := range client.records(t) {
				if rec.Event == "end" {
					ends++
					if rec.UsageMissing {
						missingEnds++
					}
				}
			}
			if ends != runs || (tc.missing && missingEnds != runs) || (!tc.missing && missingEnds != 0) {
				t.Errorf("%d end records, %d with missing usage, for %d attempts (missing=%v)", ends, missingEnds, runs, tc.missing)
			}
			var requests, missingRequests int64
			for _, day := range cliUsageDays(t, client) {
				requests += day.Requests
				missingRequests += day.UsageMissingRequests
				if (day.EquivCost == nil) != tc.missing {
					t.Errorf("unexpected equivalent cost for the reported usage: %+v", day)
				}
			}
			t.Logf("inference=%d end=%d usage_missing_end=%d database_requests=%d database_missing=%d", runs, ends, missingEnds, requests, missingRequests)
			if requests != int64(runs) || (tc.missing && missingRequests != requests) || (!tc.missing && missingRequests != 0) {
				t.Errorf("recorded %d requests, %d missing, for %d attempts", requests, missingRequests, runs)
			}
		})
	}
}

func cliUsageDays(t *testing.T, client *cliTestClient) []model.UsageDaily {
	t.Helper()
	rows, err := client.st.ListUsageDaily(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	var days []model.UsageDaily
	for _, row := range rows {
		if row.ProviderID == client.p.ID {
			days = append(days, row)
		}
	}
	return days
}

func TestCLINonSubscriptionResultAttribution(t *testing.T) {
	for _, stop := range []string{"end_turn", "refusal", "max_tokens"} {
		t.Run(stop, func(t *testing.T) {
			f := useFakeCLI(t)
			client := newCLITestClient(t)
			pool := sched.NewPoolWithSettings(client.st, client.set, sched.PoolOptions{})
			client.c.SetSubscriptionRecorder(poolRecorder{pool})
			result := `stdout {"type":"result","is_error":false,"stop_reason":"` + stop + `","result":"x","usage":{"input_tokens":7,"output_tokens":11},"modelUsage":{"claude-sonnet-5-5":{"provider":"bedrock"}}}`
			f.script("run", "stdout "+cliInitLine+"\n"+result+"\nexit 0\n")
			ctx, cancel := context.WithTimeout(client.ctx("sonnet", "high"), 30*time.Second)
			defer cancel()
			_, err := client.c.Complete(ctx, model.RoleSummary, "s", "u", false)
			if !isCode(err, CodeCLIWrongBilling) {
				t.Errorf("got %v, want %s", err, CodeCLIWrongBilling)
			}
			if n := len(f.runs()); n != 1 {
				t.Errorf("started %d inference processes after the first result identified another provider", n)
			}
			for _, day := range cliUsageDays(t, client) {
				t.Errorf("non-subscription result in subscription usage_daily: requests=%d input=%d output=%d API-equivalent priced=%t", day.Requests, day.PromptTokens, day.CompletionTokens, day.EquivCost != nil)
			}
		})
	}
}

func TestCLINonModelEventsAreNotUsage(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		want         int
	}{
		{"init only control", "", 0},
		{"model message control", cliMessageStart + "\n", 1},
		{"stream heartbeat", `stdout {"type":"stream_event","event":{"type":"ping"}}` + "\n", 0},
		{"missing stream payload", `stdout {"type":"stream_event"}` + "\n", 0},
		{"missing assistant message", `stdout {"type":"assistant","message":null}` + "\n", 0},
		{"empty content delta", `stdout {"type":"stream_event","event":{"type":"content_block_delta","delta":{}}}` + "\n", 0},
		{"empty assistant identifiers", `stdout {"type":"assistant","message":{"id":"","model":"","content":[]}}` + "\n", 0},
		{"idless assistant text", `stdout {"type":"assistant","message":{"content":[{"type":"text","text":"fixture"}]}}` + "\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := useFakeCLI(t)
			client := newCLITestClient(t)
			client.c.Backoff = nil
			pool := sched.NewPoolWithSettings(client.st, client.set, sched.PoolOptions{})
			client.c.SetSubscriptionRecorder(poolRecorder{pool})
			f.script("run", "stdout "+cliInitLine+"\n"+tc.script+"exit 7\n")
			first := 0
			ctx := WithFirstEventHook(client.ctx("sonnet", "low"), func() { first++ })
			_, err := client.c.Complete(ctx, model.RoleSummary, "s", "u", false)
			mustCode(t, err, CodeCLICrashed, false)
			var requests, missing int64
			for _, day := range cliUsageDays(t, client) {
				requests += day.Requests
				missing += day.UsageMissingRequests
			}
			t.Logf("first-answer=%d database_requests=%d database_missing=%d", first, requests, missing)
			if first != tc.want || requests != int64(tc.want) || missing != int64(tc.want) {
				t.Errorf("want %d first-answer events, counted requests and missing-usage requests", tc.want)
			}
		})
	}
}

func TestCLIUsageCacheWriteTotalFromReportedLifetimes(t *testing.T) {
	f := useFakeCLI(t)
	client := newCLITestClient(t)
	const fields = `"input_tokens":100,"output_tokens":20,"cache_creation":{"ephemeral_1h_input_tokens":50,"ephemeral_5m_input_tokens":0}`
	for _, u := range []string{`{"cache_creation_input_tokens":50,` + fields + `}`, `{` + fields + `}`} {
		f.script("run", cliSuccessScript("ok", "", u))
		if _, err := client.c.Complete(client.ctx("sonnet", "low"), model.RoleSummary, "s", "u", false); err != nil {
			t.Fatal(err)
		}
	}
	rows := client.subs()
	if len(rows) != 2 {
		t.Fatalf("got %d usage records, want two", len(rows))
	}
	if rows[0].EquivCost == nil || rows[1].EquivCost == nil {
		t.Fatalf("an API-equivalent cost is missing: %+v", rows)
	}
	if rows[0].PromptTokens != 150 || rows[1].PromptTokens != 150 || *rows[0].EquivCost != *rows[1].EquivCost {
		t.Errorf("with total: prompt=%d equivalent USD=%.8f; without total: prompt=%d equivalent USD=%.8f", rows[0].PromptTokens, *rows[0].EquivCost, rows[1].PromptTokens, *rows[1].EquivCost)
	}
}

func TestCLIReportedCostOfRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		want       float64
	}{
		{"success control", "", 0.01},
		{"refusal", CodeRefusal, 0.003},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := useFakeCLI(t)
			client := newCLITestClient(t)
			if tc.code == "" {
				f.script("run", cliSuccessScript("ok", "", cliUsage))
			} else {
				f.scriptFile("run", "refusal.txt")
			}
			_, err := client.c.Complete(client.ctx("sonnet", "low"), model.RoleSummary, "s", "u", false)
			if tc.code != "" {
				mustCode(t, err, tc.code, true)
			} else if err != nil {
				t.Fatal(err)
			}
			for _, rec := range client.records(t) {
				if rec.Event == "end" {
					if rec.ReportedCostUSD == nil {
						t.Fatalf("%s end has no reported_cost_usd, want %g", rec.Result, tc.want)
					}
					t.Logf("%s end.reported_cost_usd=%g", rec.Result, *rec.ReportedCostUSD)
					if *rec.ReportedCostUSD != tc.want {
						t.Errorf("got %g, want %g", *rec.ReportedCostUSD, tc.want)
					}
					return
				}
			}
			t.Fatal("no end record")
		})
	}
}

func TestCLIReasoningTokensPresenceInCallLog(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		present     bool
		want        int64
	}{
		{"no reasoning field", `{"input_tokens":7,"output_tokens":11}`, false, 0},
		{"explicit zero", `{"input_tokens":7,"output_tokens":11,"output_tokens_details":{"thinking_tokens":0}}`, true, 0},
		{"reasoning reported without input", `{"output_tokens":11,"output_tokens_details":{"thinking_tokens":4}}`, true, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := useFakeCLI(t)
			client := newCLITestClient(t)
			f.script("run", cliSuccessScript("ok", "", tc.usage))
			if _, err := client.c.Complete(client.ctx("sonnet", "low"), model.RoleSummary, "s", "u", false); err != nil {
				t.Fatal(err)
			}
			for _, rec := range client.records(t) {
				if rec.Event == "end" {
					got := rec.ReasoningTokens
					if got == nil {
						if tc.present {
							t.Errorf("reasoning_tokens is absent, want %d", tc.want)
						}
					} else {
						t.Logf("end.reasoning_tokens=%d", *got)
						if !tc.present || *got != tc.want {
							t.Errorf("reasoning_tokens=%d, want present=%t value=%d", *got, tc.present, tc.want)
						}
					}
					return
				}
			}
			t.Fatal("no end record")
		})
	}
}
