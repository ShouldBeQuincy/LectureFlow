// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"
	"unicode/utf8"

	"lectureflow/internal/claudecli"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// The call log and the request events of a Claude Code CLI attempt (one
// `claude -p` run; cli.go). The start record is the HTTP wires' own
// (callLog.start: api "claude_cli", effort_sent the --effort level, stream
// true with the idle timeout). The end record has the fields that mean the
// same for a CLI run — result, duration, stop reason, usage, reasoning
// tokens, the answer's length, the error's detail — plus reported_cost_usd
// (the CLI's own estimate) and usage_missing (the run ended without a
// result: its tokens are not known). Like every record of the call log it
// holds no prompt, no answer and no thinking text.

// cliEnd writes the end record of attempt n of call, which ran for d and
// gave resp or err, and returns it.
func (c *HTTPClient) cliEnd(ctx context.Context, call callInfo, n int, d time.Duration, resp claudecli.Response, err error) callRecord {
	l := c.calls
	r := l.base(ctx, "end", call, n)
	r.Stream = true
	ms := d.Milliseconds()
	r.DurationMS = &ms
	var usage claudecli.Usage
	var ce *claudecli.Error
	switch {
	case err == nil:
		r.Result = "ok"
		usage = resp.Usage
		r.StopReason = resp.StopReason
		r.ReportedCostUSD = cloneFloat(resp.ReportedCostUSD)
		chars := utf8.RuneCountInString(cliResultText(resp))
		r.TextChars = &chars
		r.EmptyText = chars == 0
	case errors.As(err, &ce):
		r.Result = cliAttemptResult(ctx, ce)
		usage = ce.Usage
		r.ReportedCostUSD = cloneFloat(ce.ReportedCostUSD)
		switch ce.Kind {
		case claudecli.KindTruncated:
			r.StopReason = "max_tokens"
		case claudecli.KindRefusal:
			r.StopReason = "refusal"
		case claudecli.KindThrottled:
			r.Status = cliThrottleStatus(ce)
		}
		r.Error = ce.Kind.String() // CLI diagnostics may include arbitrary text and paths
	default:
		r.Result = "canceled"
		if ctx.Err() == nil {
			r.Result = "cli_error"
		}
		r.Error = r.Result
	}
	if usage.Present {
		r.Usage = cliUsageJSON(usage)
	} else {
		r.UsageMissing = true
	}
	if usage.ThinkingTokensKnown {
		tt := usage.ThinkingTokens
		r.ReasoningTokens = &tt
	}
	l.writeFlight(callsPrefix, r, -1)
	if err != nil && r.Result != "canceled" {
		slog.Warn("llm attempt failed", "call", call.id, "job", r.JobID, "role", call.role, "provider", call.providerName,
			"model", call.model, "attempt", n, "result", r.Result, "status", r.Status, "effort", call.effortSent,
			"duration_ms", ms, "error", r.Error)
	}
	return r
}

// cliAttemptResult names the outcome of a failed CLI attempt: the HTTP
// wires' names where the failure is the same (truncated, refused,
// http_error for a throttled run, timeout, idle, canceled), else "cli_" and
// the kind of the failure ("cli_plan_limit", "cli_signed_out", …).
func cliAttemptResult(ctx context.Context, ce *claudecli.Error) string {
	switch ce.Kind {
	case claudecli.KindTruncated:
		return "truncated"
	case claudecli.KindRefusal:
		return "refused"
	case claudecli.KindThrottled:
		return "http_error"
	case claudecli.KindTimeout:
		return "timeout"
	case claudecli.KindIdleTimeout:
		return "idle"
	}
	if ctx.Err() != nil {
		return "canceled"
	}
	return "cli_" + ce.Kind.String()
}

// cliUsageJSON is the usage of a CLI result in the CLI's own field names
// (only the numbers claudecli read).
func cliUsageJSON(u claudecli.Usage) json.RawMessage {
	type cacheCreation struct {
		Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
		Ephemeral5m int64 `json:"ephemeral_5m_input_tokens"`
	}
	type outputDetails struct {
		ThinkingTokens int64 `json:"thinking_tokens"`
	}
	var details *outputDetails
	if u.ThinkingTokensKnown {
		details = &outputDetails{u.ThinkingTokens}
	}
	b, err := json.Marshal(struct {
		InputTokens              int64          `json:"input_tokens"`
		OutputTokens             int64          `json:"output_tokens"`
		CacheCreationInputTokens int64          `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int64          `json:"cache_read_input_tokens"`
		CacheCreation            cacheCreation  `json:"cache_creation"`
		OutputTokensDetails      *outputDetails `json:"output_tokens_details,omitempty"`
	}{u.InputTokens, u.OutputTokens, u.CacheCreationInputTokens, u.CacheReadInputTokens,
		cacheCreation{u.CacheWrite1hTokens, u.CacheWrite5mTokens}, details})
	if err != nil {
		return nil
	}
	return b
}

func cloneFloat(f *float64) *float64 {
	if f == nil {
		return nil
	}
	v := *f
	return &v
}

// cliReportBillingClear reports (sched.RequestBillingClear) that attempt n
// of call got a complete answer that leaves the provider without a pause
// for paid overage: a provider's protected trial (sched/provider_hold.go)
// lets its other requests run only on this, matched by call id and attempt
// number. completeCLI sends it after classifying the answer and before the
// attempt's slot is released.
func cliReportBillingClear(ctx context.Context, call callInfo, n int) {
	sched.ReportRequest(ctx, requestEvent(sched.RequestBillingClear, call, n, time.Now()))
}

// cliReportEnd reports the end of attempt n of call at at (events.go's
// reportEnd for a CLI run): the outcome of its end record, the status of a
// throttled run, the tokens of an answer or of a billed refusal or
// truncation (none when the usage is missing), its reasoning tokens.
func cliReportEnd(ctx context.Context, call callInfo, n int, at time.Time, rec callRecord, usage Result) {
	ev := requestEvent(sched.RequestEnd, call, n, at)
	ev.Outcome = outcomeOf(rec.Result)
	if ev.Outcome == model.LLMOutcomeHTTPError {
		ev.Status = rec.Status
	}
	ev.EmptyText = rec.EmptyText
	ev.PromptTokens, ev.CompletionTokens, ev.CacheHitTokens = usage.PromptTokens, usage.CompletionTokens, usage.CacheHitTokens
	if rec.ReasoningTokens != nil {
		v := *rec.ReasoningTokens
		ev.ReasoningTokens = &v
	}
	sched.ReportRequest(ctx, ev)
}
