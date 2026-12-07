// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Canaries: placed in prompts and answers, they must never show up in an
// error (the package comment: no event content in errors).
const (
	canaryAnswer = "CANARY-ANSWER-7f3e"
	canaryPrompt = "CANARY-PROMPT-91ab"
)

// initLine is a constructed init event (the shape of the real 2.1.330 one,
// trimmed).
const initLine = `stdout {"type":"system","subtype":"init","cwd":"C:\\Users\\user\\cwd","session_id":"00000000-0000-4000-8000-000000000001",` +
	`"tools":[],"mcp_servers":[],"model":"claude-haiku-5-5","permissionMode":"default","apiKeySource":"none","claude_code_version":"2.1.330"}`

// apiRetryLine is a constructed system/api_retry event (the shape of
// testdata/scripts/api-retry-then-success.txt).
const apiRetryLine = `stdout {"type":"system","subtype":"api_retry","attempt":1,"max_retries":10,"retry_delay_ms":500,"error_status":529,"error":"overloaded_error"}`

// successLine is a constructed successful result.
const successLine = `stdout {"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","api_error_status":null,` +
	`"num_turns":1,"stop_reason":"end_turn","total_cost_usd":0.0001,"usage":{"input_tokens":2,"cache_creation_input_tokens":0,` +
	`"cache_read_input_tokens":685,"output_tokens":4},"modelUsage":{"claude-haiku-5-5":{}},"permission_denials":[],"result":"pong"}`

func unix(sec int64) *time.Time {
	t := time.Unix(sec, 0).UTC()
	return &t
}

func f64(v float64) *float64 { return &v }

func assertNoCanary(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		return
	}
	for _, s := range []string{err.Error(), fmt.Sprintf("%#v", err), fmt.Sprintf("%+v", err)} {
		for _, c := range []string{canaryAnswer, canaryPrompt} {
			if strings.Contains(s, c) {
				t.Fatalf("an error carries event content (%s): %s", c, s)
			}
		}
	}
	var e *Error
	if errors.As(err, &e) {
		for _, c := range []string{canaryAnswer, canaryPrompt} {
			if strings.Contains(e.Detail, c) {
				t.Fatalf("Error.Detail carries event content (%s)", c)
			}
		}
	}
}

func realSample(t *testing.T, name string) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("testdata", "real", name))
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

// runAsync runs r in the background; the returned channel delivers its
// error.
func runAsync(ctx context.Context, r Request) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := Run(ctx, r)
		done <- err
	}()
	return done
}

// ---- real samples (testdata/real) ----

func TestRunRealMinimal(t *testing.T) {
	t.Parallel()
	f := newFakeReplay(t, "a1-min-haiku-2.1.330.jsonl", 0)
	r := f.request()
	var first atomic.Int32
	r.OnFirstEvent = func() { first.Add(1) }
	resp, err := runFakeReq(t, r)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "pong" || resp.Model != "claude-haiku-5-5" || resp.StopReason != "end_turn" || resp.NumTurns != 1 ||
		resp.APIKeySource != "none" || resp.CLIVersion != "2.1.330" || resp.Structured != nil || resp.APIRetries != 0 {
		t.Fatalf("response %+v", resp)
	}
	wantUsage := Usage{Present: true, InputTokens: 2, OutputTokens: 4, CacheCreationInputTokens: 685, CacheWrite1hTokens: 685, ThinkingTokensKnown: true}
	if resp.Usage != wantUsage {
		t.Fatalf("usage %+v, want %+v", resp.Usage, wantUsage)
	}
	if resp.ReportedCostUSD == nil || *resp.ReportedCostUSD != 0.0001392 {
		t.Fatalf("cost %v", resp.ReportedCostUSD)
	}
	wantLimits := &Limits{Status: "allowed", Type: "five_hour", ResetsAt: unix(1800000000),
		Windows: []Window{
			{ID: "five_hour", Utilization: f64(0), ResetsAt: unix(1800000000), Status: "allowed"},
			{ID: "seven_day", Utilization: f64(0), ResetsAt: unix(1800500000), Status: "allowed"},
		},
		Overage: Overage{Status: "rejected", DisabledReason: "org_level_disabled", InUse: false, Known: true}}
	if !reflect.DeepEqual(resp.Limits, wantLimits) {
		t.Fatalf("limits %+v, want %+v", resp.Limits, wantLimits)
	}
	if n := first.Load(); n != 1 {
		t.Fatalf("OnFirstEvent called %d times", n)
	}
	if left := f.tempFiles(); len(left) != 0 {
		t.Fatalf("files left: %v", left)
	}
	rec := f.rec()
	if _, err := os.Stat(rec.SysFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the system prompt file still exists (%v)", err)
	}
	if !within(rec.SysFile, f.temp) || !strings.HasPrefix(filepath.Base(rec.SysFile), "lfclaude-sys-") {
		t.Fatalf("system prompt file %s is not one of ours in the temporary directory", rec.SysFile)
	}
	keys := envKeys(rec.Env)
	if !keys["DISABLE_AUTOUPDATER"] {
		t.Fatal("DISABLE_AUTOUPDATER was not set for the CLI")
	}
}

func TestRunRealSamples(t *testing.T) {
	t.Parallel()
	schema := json.RawMessage(`{"type":"object","properties":{"zh":{"type":"string"}},"required":["zh"],"additionalProperties":false}`)
	cases := []struct {
		name   string
		sample string
		mod    func(*Request)
		check  func(*testing.T, Response)
	}{
		{name: "cache read across processes", sample: "a2-min-haiku-again-2.1.330.jsonl", check: func(t *testing.T, r Response) {
			if want := (Usage{Present: true, InputTokens: 2, OutputTokens: 4, CacheReadInputTokens: 685, ThinkingTokensKnown: true}); r.Usage != want {
				t.Fatalf("usage %+v, want %+v", r.Usage, want)
			}
		}},
		{name: "large system prompt, cached", sample: "c2-bigsys-again-2.1.330.jsonl", check: func(t *testing.T, r Response) {
			want := Usage{Present: true, InputTokens: 2, OutputTokens: 4, CacheCreationInputTokens: 644, CacheReadInputTokens: 42661, CacheWrite1hTokens: 644, ThinkingTokensKnown: true}
			if r.Text != "ok" || r.Usage != want {
				t.Fatalf("text %q usage %+v, want %+v", r.Text, r.Usage, want)
			}
		}},
		{name: "json without schema, thinking", sample: "d-json-noschema-2.1.330.jsonl", check: func(t *testing.T, r Response) {
			if r.Text != `{"zh": "讲座九点开始。 讲座"}` || r.Structured != nil || !r.Usage.ThinkingTokensKnown || r.Usage.ThinkingTokens != 74 || r.Usage.OutputTokens != 96 {
				t.Fatalf("response %+v", r)
			}
		}},
		{name: "schema, one turn", sample: "e1-schema-turns1-2.1.330.jsonl",
			mod: func(r *Request) { r.Schema = schema },
			check: func(t *testing.T, r Response) {
				if string(r.Structured) != `{"zh":"讲座九点开始。"}` || r.Text != `{"zh":"讲座九点开始。"}` ||
					r.StopReason != "tool_use" || r.NumTurns != 2 {
					t.Fatalf("response %+v (structured %s)", r, r.Structured)
				}
			}},
		{name: "schema, three turns allowed", sample: "e2-schema-turns3-2.1.330.jsonl",
			mod: func(r *Request) { r.Schema = schema; r.MaxTurns = 3 },
			check: func(t *testing.T, r Response) {
				if string(r.Structured) != `{"zh":"讲座九点开始。"}` || r.Usage.ThinkingTokens != 52 || r.Usage.CacheReadInputTokens != 1195 {
					t.Fatalf("response %+v", r)
				}
			}},
		{name: "sonnet with effort", sample: "f-sonnet-effort-low-2.1.330.jsonl",
			mod: func(r *Request) { r.Model, r.Effort = "sonnet", "low" },
			check: func(t *testing.T, r Response) {
				if r.Model != "claude-sonnet-5-5" || r.Text != "pong" {
					t.Fatalf("response %+v", r)
				}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeReplay(t, c.sample, 0)
			r := f.request()
			if c.mod != nil {
				c.mod(&r)
			}
			resp, err := runFakeReq(t, r)
			if err != nil {
				t.Fatal(err)
			}
			c.check(t, resp)
			if left := f.tempFiles(); len(left) != 0 {
				t.Fatalf("files left: %v", left)
			}
		})
	}
}

func TestRunRealSchemaToolWithoutSchemaIsUnexpected(t *testing.T) {
	t.Parallel()
	// The same real stream, but the request had no schema: a StructuredOutput
	// tool in init is then an agent this package did not ask for.
	f := newFakeReplay(t, "e1-schema-turns1-2.1.330.jsonl", 0)
	_, err := runFakeReq(t, f.request())
	mustKind(t, err, KindUnexpectedAgent)
}

// The 2.1.328 recording without a sign-in, without its hook events (lines
// 3–5: init, the synthetic message, the result).
func TestRunRealNotLoggedIn(t *testing.T) {
	t.Parallel()
	f := newFake(t, "replaylines "+realSample(t, "notloggedin-2.1.328.jsonl")+" 3 5\nexit 1\n")
	r := f.request()
	// The recording was made with --json-schema (its init lists
	// StructuredOutput).
	r.Schema = json.RawMessage(`{"type":"object"}`)
	var first atomic.Int32
	r.OnFirstEvent = func() { first.Add(1) }
	_, err := runFakeReq(t, r)
	e := mustKind(t, err, KindSignedOut)
	if e.CLIVersion != "2.1.328" || !e.Usage.Present {
		t.Fatalf("error %+v", e)
	}
	if n := first.Load(); n != 0 {
		t.Fatalf("OnFirstEvent fired %d times for a synthetic error message", n)
	}
	if left := f.tempFiles(); len(left) != 0 {
		t.Fatalf("files left after a failure: %v", left)
	}
}

// The whole 2.1.328 recording: it was made without --safe-mode, and its
// SessionStart hook ran. A hook that runs may change the prompt.
func TestRunRealHooksActive(t *testing.T) {
	t.Parallel()
	f := newFakeReplay(t, "notloggedin-2.1.328.jsonl", 1)
	r := f.request()
	r.Schema = json.RawMessage(`{"type":"object"}`)
	_, err := runFakeReq(t, r)
	e := mustKind(t, err, KindHooksActive)
	if !strings.Contains(e.Detail, "event SessionStart") {
		t.Fatalf("detail %q", e.Detail)
	}
}

// The real 2.1.330 stream of an output that does not match the schema
// (--max-turns 1): an unusable answer with its (billed) usage, the check's
// message not in the detail.
func TestRunRealSchemaViolation(t *testing.T) {
	t.Parallel()
	f := newFakeReplay(t, "h-schema-violation-turns1-2.1.330.jsonl", 1)
	r := f.request()
	r.Schema = json.RawMessage(`{"type":"object","properties":{"x":{"enum":["yes"]}},"required":["x"]}`)
	_, err := runFakeReq(t, r)
	e := mustKind(t, err, KindBadOutput)
	if !e.Usage.Present || e.Usage.InputTokens != 2 || e.Usage.CacheCreationInputTokens != 1224 || e.Usage.OutputTokens != 51 {
		t.Fatalf("usage %+v", e.Usage)
	}
	if strings.Contains(e.Detail, "does not match required") || strings.Contains(e.Detail, "yes") || e.CLIVersion != "2.1.330" {
		t.Fatalf("error %+v", e)
	}
	if e.Limits == nil || len(e.Limits.Windows) != 2 {
		t.Fatalf("limits %+v", e.Limits)
	}
	// The same stream without a schema: the StructuredOutput tool is an
	// agent this package did not ask for.
	f = newFakeReplay(t, "h-schema-violation-turns1-2.1.330.jsonl", 1)
	_, err = runFakeReq(t, f.request())
	mustKind(t, err, KindUnexpectedAgent)
}

// The real 2.1.330 stream of a model the plan gives only with paid usage
// credits (Fable 5.2 on a Team plan): the rate_limit_event says "rejected"
// with a reset time about a week away, but waiting does not help, so it is
// KindModelNeedsCredits without a reset time; the errorCode is kept in
// Limits; the model is the init event's (modelUsage is empty); nothing of
// the CLI's message (its link) reaches the detail.
func TestRunRealModelNeedsCredits(t *testing.T) {
	t.Parallel()
	f := newFakeReplay(t, "i-fable-credits-2.1.330.jsonl", 1)
	r := f.request()
	r.Model = "fable"
	var first atomic.Int32
	r.OnFirstEvent = func() { first.Add(1) }
	_, err := runFakeReq(t, r)
	e := mustKind(t, err, KindModelNeedsCredits)
	if e.ResetsAt != nil || e.Model != "claude-fable-5-2" || e.Status != 429 || e.CLIVersion != "2.1.330" || e.MultiModel {
		t.Fatalf("error %+v", e)
	}
	if e.Limits == nil || e.Limits.ErrorCode != "credits_required" || e.Limits.Status != "rejected" || e.Limits.Type != "" ||
		len(e.Limits.Windows) != 0 || e.Limits.Overage.InUse || !e.Limits.Overage.Known {
		t.Fatalf("limits %+v", e.Limits)
	}
	if !e.Usage.Present || e.Usage != (Usage{Present: true, ThinkingTokensKnown: true}) {
		t.Fatalf("usage %+v", e.Usage)
	}
	if strings.Contains(e.Detail, "claude.ai") || strings.Contains(e.Detail, "Fable") {
		t.Fatalf("detail %q", e.Detail)
	}
	if n := first.Load(); n != 0 {
		t.Fatalf("OnFirstEvent called %d times for the CLI's synthetic message", n)
	}
}

func TestRunRealBadModel(t *testing.T) {
	t.Parallel()
	f := newFakeReplay(t, "g-bad-model-2.1.330.jsonl", 1,
		`[claude-code:unrecognized_model] {"model":"claude-not-a-model-0"}`)
	r := f.request()
	r.Model = "claude-not-a-model-0"
	_, err := runFakeReq(t, r)
	e := mustKind(t, err, KindBadModel)
	if e.CLIVersion != "2.1.330" || e.Limits != nil {
		t.Fatalf("error %+v", e)
	}
}

// ---- constructed scenarios (testdata/scripts) ----

func TestRunScenarios(t *testing.T) {
	t.Parallel()
	schema := json.RawMessage(`{"type":"object","properties":{"zh":{"type":"string"}}}`)
	withSchema := func(r *Request) { r.Schema = schema }
	cases := []struct {
		script string
		kind   Kind
		mod    func(*Request)
		hangs  bool // the fake hangs after the decisive line: it must be stopped
		check  func(*testing.T, *Error)
	}{
		{script: "login-expired.txt", kind: KindLoginExpired},
		{script: "auth-401.txt", kind: KindLoginExpired},
		{script: "plan-session-limit.txt", kind: KindPlanLimit},
		{script: "plan-weekly-limit.txt", kind: KindPlanLimit},
		{script: "plan-opus-limit.txt", kind: KindPlanLimit},
		{script: "plan-sonnet-limit.txt", kind: KindPlanLimit},
		{script: "plan-credits.txt", kind: KindPlanLimit},
		{script: "rate-limit-rejected.txt", kind: KindPlanLimit, check: func(t *testing.T, e *Error) {
			if e.ResetsAt == nil || !e.ResetsAt.Equal(*unix(1800003600)) {
				t.Fatalf("resets at %v", e.ResetsAt)
			}
			if e.Limits == nil || len(e.Limits.Windows) != 2 || e.Limits.Windows[0].ID != "five_hour" ||
				e.Limits.Windows[0].Status != "rejected" || *e.Limits.Windows[0].Utilization != 1 || e.Limits.Windows[1].ID != "seven_day" {
				t.Fatalf("limits %+v", e.Limits)
			}
		}},
		{script: "rate-limit-rejected-sdk.txt", kind: KindPlanLimit, check: func(t *testing.T, e *Error) {
			if e.ResetsAt == nil || !e.ResetsAt.Equal(*unix(1800007200)) {
				t.Fatalf("resets at %v", e.ResetsAt)
			}
			l := e.Limits
			if l == nil || l.Type != "seven_day" || len(l.Windows) != 1 || l.Windows[0].ID != "seven_day" ||
				*l.Windows[0].Utilization != 1 || !l.Overage.Known || !l.Overage.InUse || l.Overage.Status != "allowed" {
				t.Fatalf("limits %+v", l)
			}
		}},
		{script: "throttled-429.txt", kind: KindThrottled, check: func(t *testing.T, e *Error) {
			if !strings.Contains(e.Detail, "429") {
				t.Fatalf("detail %q", e.Detail)
			}
		}},
		{script: "overloaded-529.txt", kind: KindThrottled},
		{script: "refusal.txt", kind: KindRefusal, check: func(t *testing.T, e *Error) {
			if !e.Usage.Present || e.Usage.InputTokens != 120 || e.Usage.CacheReadInputTokens != 3000 || e.Usage.OutputTokens != 12 {
				t.Fatalf("usage %+v", e.Usage)
			}
		}},
		{script: "truncated.txt", kind: KindTruncated, check: func(t *testing.T, e *Error) {
			if e.Usage.OutputTokens != 32000 || e.Usage.CacheWrite1hTokens != 40000 || e.Usage.ThinkingTokens != 2000 {
				t.Fatalf("usage %+v", e.Usage)
			}
			if e.Model != "claude-sonnet-5-5" { // a billed failure says which model to price it by
				t.Fatalf("model %q", e.Model)
			}
		}},
		{script: "wrong-billing-init.txt", kind: KindWrongBilling, hangs: true},
		{script: "bedrock-init.txt", kind: KindWrongBilling, hangs: true},
		{script: "invalid-api-key.txt", kind: KindCrashed},
		{script: "init-tools.txt", kind: KindUnexpectedAgent, hangs: true, check: func(t *testing.T, e *Error) {
			if !strings.Contains(e.Detail, "Bash") {
				t.Fatalf("detail %q", e.Detail)
			}
		}},
		{script: "init-mcp.txt", kind: KindUnexpectedAgent, hangs: true},
		{script: "init-no-apikeysource.txt", kind: KindIncompatible, hangs: true},
		{script: "tool-use-other.txt", kind: KindUnexpectedAgent, hangs: true, mod: withSchema},
		{script: "subagent.txt", kind: KindUnexpectedAgent, hangs: true},
		{script: "max-turns.txt", kind: KindUnexpectedAgent, mod: withSchema},
		{script: "permission-denials.txt", kind: KindUnexpectedAgent},
		{script: "structured-retries.txt", kind: KindBadOutput, mod: withSchema},
		{script: "crash-stderr.txt", kind: KindCrashed, check: func(t *testing.T, e *Error) {
			for _, want := range []string{"code 3", "panic: the CLI fell over", "sk-[redacted]", "Bearer [redacted]", "[jwt]", "[hex]"} {
				if !strings.Contains(e.Detail, want) {
					t.Errorf("detail lacks %q: %q", want, e.Detail)
				}
			}
			for _, bad := range []string{"FAKEFAKE", "fake.token.value", "eyJhbGci", "0123456789abcdef0123"} {
				if strings.Contains(e.Detail, bad) {
					t.Errorf("detail keeps %q: %q", bad, e.Detail)
				}
			}
		}},
		{script: "unknown-option.txt", kind: KindIncompatible, check: func(t *testing.T, e *Error) {
			if !strings.Contains(e.Detail, "--safe-mode") {
				t.Fatalf("detail %q", e.Detail)
			}
		}},
		{script: "exit0-noresult.txt", kind: KindBadOutput, check: func(t *testing.T, e *Error) {
			if !strings.Contains(e.Detail, "1 line(s)") {
				t.Fatalf("detail %q", e.Detail)
			}
		}},
		{script: "no-init.txt", kind: KindIncompatible},
		{script: "result-no-is-error.txt", kind: KindIncompatible},
		{script: "result-bad-type.txt", kind: KindBadOutput},
		{script: "bad-model-docs.txt", kind: KindBadModel},
		{script: "unexplained-error.txt", kind: KindCrashed, check: func(t *testing.T, e *Error) {
			if !strings.Contains(e.Detail, "api_error_status 418") || !strings.Contains(e.Detail, "terminal_reason api_error") {
				t.Fatalf("detail %q", e.Detail)
			}
		}},
	}
	for _, c := range cases {
		t.Run(strings.TrimSuffix(c.script, ".txt"), func(t *testing.T) {
			t.Parallel()
			f := newFakeFile(t, c.script)
			r := f.request()
			r.System = "Translate. " + canaryPrompt
			r.User = canaryPrompt + " 讲座"
			if c.mod != nil {
				c.mod(&r)
			}
			start := time.Now()
			_, err := runFakeReq(t, r)
			e := mustKind(t, err, c.kind)
			assertNoCanary(t, err)
			if c.check != nil {
				c.check(t, e)
			}
			if c.hangs {
				if d := time.Since(start); d > 30*time.Second {
					t.Fatalf("the run took %s: the process was not stopped at once", d)
				}
				assertGone(t, f.rec().PID, 5*time.Second, "the fake CLI")
			}
			if left := f.tempFiles(); len(left) != 0 {
				t.Fatalf("files left: %v", left)
			}
		})
	}
}

func TestRunAPIRetriesThenSuccess(t *testing.T) {
	t.Parallel()
	f := newFakeFile(t, "api-retry-then-success.txt")
	resp, err := runFakeReq(t, f.request())
	if err != nil {
		t.Fatal(err)
	}
	if resp.APIRetries != 2 || resp.Text != "pong" || resp.Usage.CacheReadInputTokens != 685 {
		t.Fatalf("response %+v", resp)
	}
}

// A rate limit event with fields of the wrong type does not fail the run.
func TestRunMalformedRateLimitEventIsIgnored(t *testing.T) {
	t.Parallel()
	f := newFake(t, initLine+"\n"+
		`stdout {"type":"rate_limit_event","rate_limit_info":{"status":5,"resetsAt":"soon","unifiedWindows":{"a":{"utilization":"high","resetsAt":true,"status":"allowed"},"b":7}}}`+"\n"+
		`stdout {"type":"rate_limit_event","rate_limit_info":"nothing"}`+"\n"+
		successLine+"\n")
	resp, err := runFakeReq(t, f.request())
	if err != nil {
		t.Fatal(err)
	}
	want := &Limits{Windows: []Window{{ID: "a", Status: "allowed"}}}
	if !reflect.DeepEqual(resp.Limits, want) {
		t.Fatalf("limits %+v, want %+v", resp.Limits, want)
	}
}

// overageLine is a constructed rate limit event that says paid overage is
// in use (the verified shape, without windows).
const overageLine = `stdout {"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1800000000,` +
	`"rateLimitType":"five_hour","overageStatus":"allowed","isUsingOverage":true}}`

// A CLI that reported its rate limit state and then crashed or exited
// without a result line: the *Error still carries that state, as every
// other failure's does (review finding 1, 2026-11-28: paid overage already
// in use must reach the caller's billing handling).
func TestRunNoResultKeepsLimits(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, script string
		kind         Kind
		limits       bool
	}{
		{"crash", initLine + "\n" + overageLine + "\nexit 7\n", KindCrashed, true},
		{"no result", initLine + "\n" + overageLine + "\nexit 0\n", KindBadOutput, true},
		{"crash without a rate limit event", initLine + "\nexit 7\n", KindCrashed, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t, c.script)
			_, err := runFakeReq(t, f.request())
			e := mustKind(t, err, c.kind)
			if !c.limits {
				if e.Limits != nil {
					t.Fatalf("limits %+v without a rate limit event", e.Limits)
				}
				return
			}
			if e.Limits == nil || !e.Limits.Overage.Known || !e.Limits.Overage.InUse || e.Limits.Type != "five_hour" {
				t.Fatalf("limits %+v, want the reported state", e.Limits)
			}
		})
	}
}

// A run cancelled after the CLI reported its rate limit state still ends
// as cancelled (errors.Is), and as a *Canceled it carries that state
// (review finding 6, 2026-11-28); cancelled before any such event, the
// error is the bare ctx.Err().
func TestRunCancelKeepsLimits(t *testing.T) {
	t.Parallel()
	const text = `stdout {"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"part"}]}}`
	for _, c := range []struct {
		name, script string
		limits       bool
	}{
		{"after a rate limit event", initLine + "\n" + overageLine + "\n" + text + "\nhang\n", true},
		{"without one", initLine + "\n" + text + "\nhang\n", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t, c.script)
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			r := f.request()
			// The answer's first event: any rate limit event before it is
			// read by then.
			r.OnFirstEvent = cancel
			_, err := Run(ctx, r)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error %v, want context.Canceled", err)
			}
			var cc *Canceled
			if !c.limits {
				if err != context.Canceled {
					t.Fatalf("error %#v, want the bare context.Canceled", err)
				}
				return
			}
			if !errors.As(err, &cc) || cc.Limits == nil || !cc.Limits.Overage.Known || !cc.Limits.Overage.InUse || cc.Limits.Type != "five_hour" {
				t.Fatalf("error %#v, want a *Canceled with the reported state", err)
			}
		})
	}
}

// A CLI that does not read its stdin but first writes a lot to stdout does
// not deadlock: stdin and stdout are copied by separate goroutines.
func TestRunChildIgnoresStdin(t *testing.T) {
	t.Parallel()
	f := newFake(t, "nostdin\n"+initLine+"\nflood 8000000\n"+successLine+"\nexit 0\n")
	r := f.request()
	r.User = strings.Repeat("u", 8<<20)
	resp, err := runFakeReq(t, r)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "pong" {
		t.Fatalf("text %q", resp.Text)
	}
}

// ---- leaks ----

// No error of any kind carries the prompt or the answer: the canaries are in
// the system prompt, the user part and every answer field of the streams.
func TestErrorsNeverCarryContent(t *testing.T) {
	t.Parallel()
	answerLines := []string{
		// an error result whose text is unknown
		initLine + "\n" + `stdout {"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error","result":"` + canaryAnswer + `"}` + "\nexit 1\n",
		// a malformed assistant event
		initLine + "\n" + `stdout {"type":"assistant","message":{"content":"` + canaryAnswer + `"}}` + "\nhang\n",
		// a malformed result
		initLine + "\n" + `stdout {"type":"result","is_error":"` + canaryAnswer + `"}` + "\nexit 0\n",
		// a tool call with the canary as its input and name
		initLine + "\n" + `stdout {"type":"assistant","message":{"content":[{"type":"tool_use","name":"` + canaryAnswer + `","input":{"x":"` + canaryAnswer + `"}}]}}` + "\nhang\n",
		// the canary as an init field
		`stdout {"type":"system","subtype":"init","tools":["` + canaryAnswer + ` x"],"mcp_servers":[],"apiKeySource":"` + canaryAnswer + ` key"}` + "\nhang\n",
		// an unknown stop reason made of the canary (with a space: not a token)
		initLine + "\n" + `stdout {"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","num_turns":1,"stop_reason":"` + canaryAnswer + ` x","result":"` + canaryAnswer + `"}` + "\nexit 0\n",
		// junk lines and a crash (stderr is the only text kept, and it holds no canary)
		`stdout ` + canaryAnswer + "\nstderr something broke\nexit 2\n",
		// a too-long line made of the canary
		initLine + "\nstdout " + strings.Repeat(canaryAnswer, (maxLineBytes/len(canaryAnswer))+2) + "\nhang\n",
	}
	for i, script := range answerLines {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			f := newFake(t, script)
			r := f.request()
			r.System = canaryPrompt
			r.User = canaryPrompt
			_, err := runFakeReq(t, r)
			if err == nil {
				t.Fatal("no error")
			}
			assertNoCanary(t, err)
		})
	}
}

// ---- process control ----
//
// The timing tests wait until the fake CLI has started (its record exists)
// and allow seconds of slack: a loaded machine may start processes slowly.

func TestRunIdleTimeoutStopsTheProcess(t *testing.T) {
	f := newFake(t, initLine+"\nhang\n")
	r := f.request()
	r.IdleTimeout = 3 * time.Second
	done := runAsync(context.Background(), r)
	if !f.waitRecord(30 * time.Second) {
		t.Fatal("the fake CLI did not start")
	}
	start := time.Now()
	select {
	case err := <-done:
		mustKind(t, err, KindIdleTimeout)
	case <-time.After(60 * time.Second):
		t.Fatal("Run did not return")
	}
	if d := time.Since(start); d > r.IdleTimeout+10*time.Second {
		t.Fatalf("the idle timeout took %s after the CLI started", d)
	}
	assertGone(t, f.rec().PID, 5*time.Second, "the fake CLI")
	if left := f.tempFiles(); len(left) != 0 {
		t.Fatalf("files left: %v", left)
	}
}

func TestRunOutputRestartsTheIdleTimer(t *testing.T) {
	// 10 lines 0.5 s apart: 5 s in all, more than the idle timeout of 3 s.
	f := newFake(t, initLine+"\nticks 10 500ms\n"+successLine+"\n")
	r := f.request()
	r.IdleTimeout = 3 * time.Second
	resp, err := runFakeReq(t, r)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "pong" {
		t.Fatalf("text %q", resp.Text)
	}
}

func TestRunCancelEndsTheTreeWithinSeconds(t *testing.T) {
	f := newFake(t, initLine+"\nspawn\nhang\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, f.request())
	if !f.waitRecord(30 * time.Second) {
		t.Fatal("the fake CLI did not start")
	}
	child := f.childPID(30 * time.Second)
	if child == 0 {
		t.Fatal("the fake CLI's child did not start")
	}
	cancel()
	start := time.Now()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error %v, want context.Canceled", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return within 30 s of the cancellation")
	}
	// Within seconds; the bound leaves room for the removal of the run's
	// temporary files, which retries while a virus scanner holds them.
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("Run returned %s after the cancellation, want < 10 s", d)
	}
	assertGone(t, f.rec().PID, 5*time.Second, "the fake CLI")
	assertGone(t, child, 5*time.Second, "the fake CLI's child")
	if left := f.tempFiles(); len(left) != 0 {
		t.Fatalf("files left after a cancellation: %v", left)
	}
}

func TestRunTimeout(t *testing.T) {
	f := newFake(t, "hang\n")
	r := f.request()
	r.Timeout = 3 * time.Second
	begin := time.Now()
	done := runAsync(context.Background(), r)
	if !f.waitRecord(30 * time.Second) {
		t.Fatal("the fake CLI did not start")
	}
	select {
	case err := <-done:
		mustKind(t, err, KindTimeout)
	case <-time.After(60 * time.Second):
		t.Fatal("Run did not return")
	}
	if d := time.Since(begin); d > r.Timeout+10*time.Second {
		t.Fatalf("the timeout took %s", d)
	}
	assertGone(t, f.rec().PID, 5*time.Second, "the fake CLI")
}

// A timed-out run says whether the answer had begun and how long before the
// timeout the last line of output came: still coming (stream events until
// the end), stalled (one event, then nothing), or nothing at all.
func TestRunTimeoutKnowsTheLastOutput(t *testing.T) {
	t.Parallel()
	// Start the overall timeout only after the relevant fake output is
	// observed. Process startup and concurrent package tests cannot consume
	// the silence interval that this test measures.
	streamEvent := `stdout {"type":"stream_event","event":{"type":"message_start","message":{"id":"m1","content":[]}}}`
	for _, c := range []struct {
		name, script string
		answering    bool
		check        func(time.Duration) bool
	}{
		{"still coming", initLine + "\n" + streamEvent + "\nticks 200 100ms\n", true, func(d time.Duration) bool { return d >= 0 && d < 700*time.Millisecond }},
		{"stalled", initLine + "\n" + streamEvent + "\nhang\n", true, func(d time.Duration) bool { return d > 1500*time.Millisecond }},
		// system events are not output of the answer
		{"stalled, status lines coming", initLine + "\n" + streamEvent + "\nstatusticks 200 100ms\n", true, func(d time.Duration) bool { return d > 1500*time.Millisecond }},
		{"no answer", initLine + "\nhang\n", false, func(d time.Duration) bool { return d == -1 }},
		{"no answer, status lines coming", initLine + "\nstatusticks 200 100ms\n", false, func(d time.Duration) bool { return d == -1 }},
		// an api_retry: what the retried request sends is the answer
		{"retried after it began", initLine + "\n" + streamEvent + "\n" + apiRetryLine + "\nhang\n", false, func(d time.Duration) bool { return d == -1 }},
		{"retried, then coming", initLine + "\n" + streamEvent + "\n" + apiRetryLine + "\nticks 200 100ms\n", true, func(d time.Duration) bool { return d >= 0 && d < 700*time.Millisecond }},
		{"no output", "hang\n", false, func(d time.Duration) bool { return d == -1 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t, c.script)
			r := f.request()
			r.Timeout = 2500 * time.Millisecond
			ready := make(chan struct{})
			var once sync.Once
			var retried atomic.Bool
			r.timeoutStart = ready
			r.observe = func(typ, subtype string, line []byte) {
				if typ == "system" && subtype == "api_retry" {
					retried.Store(true)
				}
				start := false
				switch c.name {
				case "still coming", "stalled", "stalled, status lines coming":
					start = typ == "stream_event" && bytes.Contains(line, []byte(`"message_start"`))
				case "retried after it began":
					start = typ == "system" && subtype == "api_retry"
				case "retried, then coming":
					start = retried.Load() && typ == "stream_event" && bytes.Contains(line, []byte(`"ping"`))
				case "no answer", "no answer, status lines coming":
					start = typ == "system" && subtype == "init"
				}
				if start {
					once.Do(func() { close(ready) })
				}
			}
			if c.name == "no output" {
				r.StartProcess = func(create func() error) error {
					if err := create(); err != nil {
						return err
					}
					once.Do(func() { close(ready) })
					return nil
				}
			}
			_, err := runFakeReq(t, r)
			e := mustKind(t, err, KindTimeout)
			if e.Answering != c.answering || !c.check(e.SinceOutput) {
				t.Fatalf("answering %v, since output %s", e.Answering, e.SinceOutput)
			}
		})
	}
}

// A CLI that keeps running after its result is ended; the result counts.
// (That the idle timer stops at the result is TestWatchdogResultStopsIdle.)
func TestRunResultThenHang(t *testing.T) {
	f := newFake(t, initLine+"\n"+successLine+"\nhang\n")
	r := f.request()
	r.resultGrace = 300 * time.Millisecond
	start := time.Now()
	resp, err := runFakeReq(t, r)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "pong" {
		t.Fatalf("text %q", resp.Text)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("took %s", d)
	}
	assertGone(t, f.rec().PID, 5*time.Second, "the fake CLI")
}

func TestRunLineTooLong(t *testing.T) {
	f := newFake(t, initLine+"\nbigline 2097152\nhang\n")
	_, err := runFakeReq(t, f.request())
	e := mustKind(t, err, KindBadOutput)
	if !strings.Contains(e.Detail, "longer than") {
		t.Fatalf("detail %q", e.Detail)
	}
	assertGone(t, f.rec().PID, 5*time.Second, "the fake CLI")
}

func TestRunStdoutTooLarge(t *testing.T) {
	f := newFake(t, initLine+"\nflood 40000000\nhang\n")
	_, err := runFakeReq(t, f.request())
	e := mustKind(t, err, KindBadOutput)
	if !strings.Contains(e.Detail, "more than") {
		t.Fatalf("detail %q", e.Detail)
	}
	assertGone(t, f.rec().PID, 5*time.Second, "the fake CLI")
}

func TestRunInputTooLarge(t *testing.T) {
	t.Parallel()
	f := newFake(t, initLine+"\n"+successLine+"\n")
	r := f.request()
	r.User = strings.Repeat("a", MaxUserBytes+1)
	_, err := runFakeReq(t, r)
	mustKind(t, err, KindInputTooLarge)
	if _, err := os.Stat(f.record); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the CLI was started for an input that is too large")
	}
	if left := f.tempFiles(); len(left) != 0 {
		t.Fatalf("files left: %v", left)
	}
	r.User = strings.Repeat("a", MaxUserBytes)
	if _, err := runFakeReq(t, r); err != nil {
		t.Fatalf("an input of exactly MaxUserBytes: %v", err)
	}
}

func TestRunContextAlreadyDone(t *testing.T) {
	t.Parallel()
	f := newFake(t, initLine+"\n"+successLine+"\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Run(ctx, f.request()); !errors.Is(err, context.Canceled) {
		t.Fatalf("error %v", err)
	}
	if _, err := os.Stat(f.record); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the CLI was started with a cancelled context")
	}
}

func TestRunMissingExecutable(t *testing.T) {
	t.Parallel()
	f := newFake(t, "exit 0\n")
	r := f.request()
	r.Path = filepath.Join(f.dir, "missing", exeName())
	_, err := runFakeReq(t, r)
	mustKind(t, err, KindNotInstalled)
	if left := f.tempFiles(); len(left) != 0 {
		t.Fatalf("files left: %v", left)
	}
}

// A path that exists but cannot be run (a file that is not a program:
// Windows "not a valid Win32 application", elsewhere "permission denied")
// is KindStartFailed, with a redacted system error.
func TestRunStartFailed(t *testing.T) {
	t.Parallel()
	f := newFake(t, "exit 0\n")
	bad := filepath.Join(f.dir, exeName())
	if err := os.WriteFile(bad, []byte("not a program\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := f.request()
	r.Path = bad
	_, err := runFakeReq(t, r)
	e := mustKind(t, err, KindStartFailed)
	if home, _ := os.UserHomeDir(); len(home) > 3 && strings.Contains(strings.ToLower(e.Detail), strings.ToLower(home)) {
		t.Fatalf("the detail holds the home directory: %q", e.Detail)
	}
	if left := f.tempFiles(); len(left) != 0 {
		t.Fatalf("files left: %v", left)
	}
}

// ---- watchdog ----

// causes records the causes a watchdog cancels with.
func causes() (context.CancelCauseFunc, <-chan error) {
	ch := make(chan error, 8)
	return func(c error) {
		select {
		case ch <- c:
		default:
		}
	}, ch
}

// After the result the idle timer never fires, whatever activity follows.
func TestWatchdogResultStopsIdle(t *testing.T) {
	cancel, got := causes()
	w := newWatchdog(cancel, 200*time.Millisecond, time.Hour)
	defer w.stop()
	w.result()
	w.activity()
	select {
	case c := <-got:
		t.Fatalf("cancelled (%v) after the result", c)
	case <-time.After(time.Second):
	}
}

func TestWatchdogIdleFires(t *testing.T) {
	cancel, got := causes()
	w := newWatchdog(cancel, 100*time.Millisecond, time.Hour)
	defer w.stop()
	select {
	case c := <-got:
		if !errors.Is(c, errIdle) {
			t.Fatalf("cause %v", c)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the idle timer did not fire")
	}
}

func TestWatchdogActivityRestartsIdle(t *testing.T) {
	cancel, got := causes()
	w := newWatchdog(cancel, time.Second, time.Hour)
	defer w.stop()
	for i := 0; i < 20; i++ { // 2 s of activity, 0.1 s apart
		w.activity()
		time.Sleep(100 * time.Millisecond)
	}
	select {
	case c := <-got:
		t.Fatalf("cancelled (%v) during activity", c)
	default:
	}
	select {
	case c := <-got:
		if !errors.Is(c, errIdle) {
			t.Fatalf("cause %v", c)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the idle timer did not fire after the activity ended")
	}
}

func TestWatchdogGraceAfterResult(t *testing.T) {
	cancel, got := causes()
	w := newWatchdog(cancel, 0, 100*time.Millisecond)
	defer w.stop()
	w.result()
	select {
	case c := <-got:
		if !errors.Is(c, errAfterResult) {
			t.Fatalf("cause %v", c)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the grace timer did not fire")
	}
}

func TestWatchdogStop(t *testing.T) {
	cancel, got := causes()
	w := newWatchdog(cancel, 100*time.Millisecond, 100*time.Millisecond)
	w.stop()
	w.activity()
	w.result()
	select {
	case c := <-got:
		t.Fatalf("cancelled (%v) after stop", c)
	case <-time.After(500 * time.Millisecond):
	}
}

// ---- arguments, environment, input ----

func TestRunArguments(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		mod  func(*Request)
		want func(sys string) []string
	}{
		{"defaults", func(r *Request) {}, func(sys string) []string {
			return []string{"-p", "--output-format", "stream-json", "--verbose", "--include-partial-messages",
				"--model", "haiku", "--system-prompt-file", sys,
				"--tools", "", "--disallowedTools", "mcp__*", "--strict-mcp-config",
				"--safe-mode", "--disable-slash-commands", "--no-session-persistence",
				"--permission-prompts", "none", "--max-turns", "1"}
		}},
		{"effort, schema, turns capped", func(r *Request) {
			r.Model, r.Effort, r.MaxTurns = "claude-sonnet-5-5", "high", 7
			r.Schema = json.RawMessage("{\n  \"type\": \"object\",\n  \"properties\": {\"zh\": {\"type\": \"string\"}}\n}")
		}, func(sys string) []string {
			return []string{"-p", "--output-format", "stream-json", "--verbose", "--include-partial-messages",
				"--model", "claude-sonnet-5-5", "--effort", "high", "--system-prompt-file", sys,
				"--tools", "", "--disallowedTools", "mcp__*", "--strict-mcp-config",
				"--safe-mode", "--disable-slash-commands", "--no-session-persistence",
				"--permission-prompts", "none", "--max-turns", "3",
				"--json-schema", `{"type":"object","properties":{"zh":{"type":"string"}}}`}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeReplay(t, "a1-min-haiku-2.1.330.jsonl", 0)
			r := f.request()
			c.mod(&r)
			if _, err := runFakeReq(t, r); err != nil {
				t.Fatal(err)
			}
			rec := f.rec()
			if want := c.want(rec.SysFile); !reflect.DeepEqual(rec.Args, want) {
				t.Fatalf("argv\n%q\nwant\n%q", rec.Args, want)
			}
		})
	}
}

// Every run gets a new, empty working directory inside WorkDir, removed
// afterwards; nothing else in WorkDir is touched.
func TestRunWorkDirGetsAFreshSubdirectory(t *testing.T) {
	t.Parallel()
	f := newFakeReplay(t, "a1-min-haiku-2.1.330.jsonl", 0)
	keep := filepath.Join(f.work, "keep.txt")
	if err := os.WriteFile(keep, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runFakeReq(t, f.request()); err != nil {
		t.Fatal(err)
	}
	rec := f.rec()
	if !samePath(filepath.Dir(rec.Cwd), f.work) || !strings.HasPrefix(filepath.Base(rec.Cwd), "lfclaude-cwd-") {
		t.Fatalf("cwd %s is not a new directory in %s", rec.Cwd, f.work)
	}
	if len(rec.CwdEntries) != 0 {
		t.Fatalf("the working directory was not empty: %v", rec.CwdEntries)
	}
	if _, err := os.Stat(rec.Cwd); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the working directory still exists (%v)", err)
	}
	if b, err := os.ReadFile(keep); err != nil || string(b) != "x" {
		t.Fatalf("a file in WorkDir was touched: %q, %v", b, err)
	}
	if left := f.tempFiles(); len(left) != 0 {
		t.Fatalf("files left: %v", left)
	}
}

func samePath(a, b string) bool {
	ea, err1 := filepath.EvalSymlinks(a)
	eb, err2 := filepath.EvalSymlinks(b)
	if err1 != nil || err2 != nil {
		ea, eb = a, b
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(ea), filepath.Clean(eb))
	}
	return filepath.Clean(ea) == filepath.Clean(eb)
}

func TestRunUTF8RoundTrip(t *testing.T) {
	t.Parallel()
	f := newFakeReplay(t, "a1-min-haiku-2.1.330.jsonl", 0)
	r := f.request()
	r.System = "系统提示：保留术语“张量”。\nSecond line\n"
	r.User = "讲座九点开始。\n第二行 — ok"
	if _, err := runFakeReq(t, r); err != nil {
		t.Fatal(err)
	}
	rec := f.rec()
	if rec.SysErr != "" || !bytes.Equal(rec.SysContent, []byte(r.System)) {
		t.Fatalf("system prompt file %q (err %s), want the exact bytes %q", rec.SysContent, rec.SysErr, r.System)
	}
	if bytes.HasPrefix(rec.SysContent, []byte("\xef\xbb\xbf")) {
		t.Fatal("the system prompt file has a BOM")
	}
	if !bytes.Equal(rec.Stdin, []byte(r.User)) {
		t.Fatalf("stdin %q, want %q", rec.Stdin, r.User)
	}
}

// envKeys are the keys of env (values are never printed: the runner's
// environment may hold secrets).
func envKeys(env []string) map[string]bool {
	keys := map[string]bool{}
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		keys[envName(k)] = true
	}
	return keys
}

// hostVars are variables a host Claude Code session may set (the review's
// list and the earlier ones); all must be removed.
var hostVars = []string{
	"CLAUDECODE=1", "CLAUDE_CODE_ENTRYPOINT=cli", "CLAUDE_EFFORT=max", "CLAUDE_CODE_EFFORT_LEVEL=max",
	"CLAUDE_CODE_ENABLE_ASK_USER_QUESTION_TOOL=1", "CLAUDE_CODE_TERMINAL_MCP_TOOLS=1", "CLAUDE_AGENT_SDK_MCP_NO_PREFIX=1",
	"CLAUDE_CODE_ACCOUNT_UUID=00000000-0000-4000-8000-000000000001", "CLAUDE_CODE_ORGANIZATION_UUID=00000000-0000-4000-8000-000000000002",
	"CLAUDE_CODE_USER_EMAIL=user@example.invalid", "CLAUDE_PID=1234", "CLAUDE_CODE_EXECPATH=/x/claude",
	"CLAUDE_CODE_SESSION_ID=x", "CLAUDE_CODE_MESSAGING_TOKEN=test-not-a-real-token", "CLAUDE_AGENT_SDK_VERSION=0.0.1",
	"CLAUDE_CODE_SAFE_MODE=0", "CLAUDE_CODE_SIMPLE=1",
}

// keepVars are some of the CLAUDE_* variables that stay (KeepVars).
var keepVars = []string{
	"CLAUDE_CONFIG_DIR=/x/config", "CLAUDE_CODE_GIT_BASH_PATH=/x/bash.exe", "CLAUDE_CODE_CLIENT_CERT=/x/cert.pem",
	"CLAUDE_CODE_CLIENT_KEY=/x/key.pem", "CLAUDE_CODE_CLIENT_KEY_PASSPHRASE=test-not-a-real-passphrase",
}

// billingVars are billing / routing variables (made-up values): some of
// BillingVars and unknown names of the two families.
var billingVars = []string{
	"ANTHROPIC_API_KEY=test-not-a-real-key", "ANTHROPIC_AUTH_TOKEN=test-not-a-real-token", "ANTHROPIC_BASE_URL=https://proxy.example.invalid",
	"ANTHROPIC_FOUNDRY_API_KEY=test-not-a-real-key", "ANTHROPIC_CUSTOM_HEADERS=X-Test: 1", "ANTHROPIC_PROFILE=work",
	"CLAUDE_CODE_OAUTH_TOKEN=test-not-a-real-token", "CLAUDE_CODE_USE_BEDROCK=1", "CLAUDE_CODE_USE_VERTEX=1",
	"CLAUDE_CODE_USE_SOMETHING_NEW=1", "ANTHROPIC_SOMETHING_NEW=1",
}

func names(kvs []string) []string {
	var out []string
	for _, kv := range kvs {
		k, _, _ := strings.Cut(kv, "=")
		out = append(out, k)
	}
	return out
}

func TestRunEnvironment(t *testing.T) {
	t.Parallel()
	f := newFakeReplay(t, "a1-min-haiku-2.1.330.jsonl", 0)
	r := f.request()
	env := append(append(append([]string(nil), testEnv()...), hostVars...), keepVars...)
	env = append(env, "claude_code_effort_level=max", "LF_KEEP_ME=1", "DISABLE_AUTOUPDATER=0")
	r.Env = append(env, f.fakeVars()...)
	if _, err := runFakeReq(t, r); err != nil {
		t.Fatal(err)
	}
	child := f.rec().Env
	keys := envKeys(child)
	for _, k := range names(hostVars) {
		if keys[envName(k)] {
			t.Errorf("%s reached the CLI", k)
		}
	}
	if keys[envName("claude_code_effort_level")] != (runtime.GOOS != "windows") {
		t.Errorf("the lower-case effort variable: present %v (only Windows compares names case-insensitively)", keys[envName("claude_code_effort_level")])
	}
	for _, k := range append(names(keepVars), "LF_KEEP_ME", "DISABLE_AUTOUPDATER") {
		if !keys[envName(k)] {
			t.Errorf("%s was removed", k)
		}
	}
	n := 0
	for _, kv := range child {
		if k, v, _ := strings.Cut(kv, "="); envName(k) == "DISABLE_AUTOUPDATER" {
			n++
			if v != "0" {
				t.Error("the user's DISABLE_AUTOUPDATER was overridden")
			}
		}
	}
	if n != 1 {
		t.Errorf("DISABLE_AUTOUPDATER appears %d times", n)
	}
}

// Without IgnoreEnvAPIKey, any billing / routing variable stops the run
// before the CLI starts; the detail names it but never shows its value.
func TestRunRefusesBillingVariables(t *testing.T) {
	t.Parallel()
	for _, kv := range billingVars {
		k, v, _ := strings.Cut(kv, "=")
		t.Run(k, func(t *testing.T) {
			t.Parallel()
			f := newFake(t, initLine+"\n"+successLine+"\n")
			r := f.request()
			r.Env = append(r.Env, kv)
			_, err := runFakeReq(t, r)
			e := mustKind(t, err, KindWrongBilling)
			if !strings.Contains(e.Detail, k) || len(v) > 3 && strings.Contains(e.Detail, v) {
				t.Fatalf("detail %q (must name %s, not its value)", e.Detail, k)
			}
			if _, err := os.Stat(f.record); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("the CLI was started")
			}
			if left := f.tempFiles(); len(left) != 0 {
				t.Fatalf("files left: %v", left)
			}
		})
	}
}

// ANTHROPIC_BASE_URL set to the official default and empty billing
// variables do not count, and do not reach the CLI.
func TestRunDefaultBaseURLAndEmptyVarsAreNotBilling(t *testing.T) {
	t.Parallel()
	f := newFakeReplay(t, "a1-min-haiku-2.1.330.jsonl", 0)
	r := f.request()
	r.Env = append(r.Env, "ANTHROPIC_BASE_URL=https://api.anthropic.com/", "ANTHROPIC_API_KEY=", "CLAUDE_CODE_USE_BEDROCK=")
	if _, err := runFakeReq(t, r); err != nil {
		t.Fatal(err)
	}
	keys := envKeys(f.rec().Env)
	for _, k := range []string{"ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY", "CLAUDE_CODE_USE_BEDROCK"} {
		if keys[k] {
			t.Errorf("%s reached the CLI", k)
		}
	}
}

func TestRunIgnoreEnvAPIKeyRemovesBillingVariables(t *testing.T) {
	t.Parallel()
	f := newFakeReplay(t, "a1-min-haiku-2.1.330.jsonl", 0)
	r := f.request()
	r.Env = append(append([]string(nil), r.Env...), billingVars...)
	r.IgnoreEnvAPIKey = true
	if _, err := runFakeReq(t, r); err != nil {
		t.Fatal(err)
	}
	keys := envKeys(f.rec().Env)
	for _, k := range names(billingVars) {
		if keys[envName(k)] {
			t.Errorf("%s reached the CLI", k)
		}
	}
}

func TestCleanEnv(t *testing.T) {
	in := []string{"=C:=C:\\x", "CLAUDECODE=1", "Path=x", "ANTHROPIC_API_KEY=k", "ANTHROPIC_AUTH_TOKEN=", "claudecode=1",
		"CLAUDE_CONFIG_DIR=c", "ANTHROPIC_BASE_URL=https://api.anthropic.com", "CLAUDE_CODE_USE_VERTEX=1", "ANTHROPIC_MODEL=m"}
	lower := []string(nil)
	if runtime.GOOS != "windows" {
		lower = []string{"claudecode=1"} // only Windows compares names case-insensitively
	}
	got := CleanEnv(in, false)
	want := append(append([]string{"=C:=C:\\x", "Path=x", "ANTHROPIC_API_KEY=k"}, lower...), "CLAUDE_CONFIG_DIR=c", "CLAUDE_CODE_USE_VERTEX=1", "DISABLE_AUTOUPDATER=1")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CleanEnv = %q, want %q", got, want)
	}
	got = CleanEnv(in, true)
	want = append(append([]string{"=C:=C:\\x", "Path=x"}, lower...), "CLAUDE_CONFIG_DIR=c", "DISABLE_AUTOUPDATER=1")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CleanEnv(ignore) = %q, want %q", got, want)
	}
}

// The rules v2, class by class: the lists, the unknown names of the billing
// families, the CLAUDE_ prefix (with its underscore) and CLAUDECODE, the
// rest inherited; empty values and the official base URL.
func TestEnvClasses(t *testing.T) {
	type tc struct {
		kv           string
		keep, ignore bool // reaches the CLI without / with IgnoreEnvAPIKey
		billing      bool // named by BillingVarsIn
	}
	var cases []tc
	for _, k := range KeepVars {
		cases = append(cases, tc{k + "=v", true, true, false})
	}
	for _, k := range BillingVars {
		cases = append(cases, tc{k + "=v", true, false, true})
	}
	for _, k := range StripVars {
		cases = append(cases, tc{k + "=v", false, false, false})
	}
	cases = append(cases,
		tc{"ANTHROPIC_CUSTOM_MODEL_OPTION_NAME=n", false, false, false}, // a suffixed form
		tc{"ANTHROPIC_CUSTOM_MODEL_OPTION_DESCRIPTION=d", false, false, false},
		tc{"ANTHROPIC_SOMETHING_NEW=1", true, false, true},             // unknown ANTHROPIC_*: billing
		tc{"CLAUDE_CODE_USE_SOMETHING_NEW=1", true, false, true},       // unknown provider switch: billing
		tc{"CLAUDE_CODE_USE_POWERSHELL_TOOL=1", false, false, false},   // only removed
		tc{"CLAUDE_CODE_EFFORT_LEVEL=max", false, false, false},        // a host session's
		tc{"CLAUDE_CODE_RETRY_WATCHDOG_MS=5", false, false, false},     //
		tc{"CLAUDE_ANYTHING=1", false, false, false},                   //
		tc{"CLAUDECODE=1", false, false, false},                        //
		tc{"CLAUDEX=1", true, true, false},                             // no underscore: not ours
		tc{"HTTPS_PROXY=http://proxy.invalid:8080", true, true, false}, // network settings: inherited
		tc{"NODE_EXTRA_CA_CERTS=/x/ca.pem", true, true, false},
		tc{"DISABLE_TELEMETRY=1", true, true, false},
		tc{"ANTHROPIC_API_KEY=", false, false, false},                            // empty: none
		tc{"CLAUDE_CODE_USE_BEDROCK=", false, false, false},                      //
		tc{"ANTHROPIC_BASE_URL=https://api.anthropic.com/", false, false, false}, // the official default
		tc{"ANTHROPIC_BASE_URL= https://api.anthropic.com", false, false, false},
		tc{"ANTHROPIC_BASE_URL=https://api.anthropic.com/v2", true, false, true},
	)
	// Case: only Windows compares names case-insensitively.
	win := runtime.GOOS == "windows"
	cases = append(cases,
		tc{"anthropic_api_key=k", true, !win, win},
		tc{"Claude_Code_Effort_Level=max", !win, !win, false},
		tc{"claude_config_dir=c", true, true, false},
		tc{"Anthropic_Model=m", !win, !win, false},
	)
	for _, c := range cases {
		k, _, _ := strings.Cut(c.kv, "=")
		for _, ignore := range []bool{false, true} {
			want := c.keep
			if ignore {
				want = c.ignore
			}
			if got := slices.Contains(CleanEnv([]string{c.kv}, ignore), c.kv); got != want {
				t.Errorf("%s (ignore %v): reaches the CLI %v, want %v", c.kv, ignore, got, want)
			}
		}
		if got := len(BillingVarsIn([]string{c.kv})) == 1; got != c.billing {
			t.Errorf("%s: billing %v, want %v", c.kv, got, c.billing)
		} else if got && BillingVarsIn([]string{c.kv})[0] != k {
			t.Errorf("%s: named %q", c.kv, BillingVarsIn([]string{c.kv}))
		}
	}
	// DISABLE_AUTOUPDATER is added once, unless set.
	if got := CleanEnv([]string{"Path=x"}, false); !reflect.DeepEqual(got, []string{"Path=x", "DISABLE_AUTOUPDATER=1"}) {
		t.Errorf("CleanEnv = %q", got)
	}
	if got := CleanEnv([]string{"DISABLE_AUTOUPDATER=0"}, false); !reflect.DeepEqual(got, []string{"DISABLE_AUTOUPDATER=0"}) {
		t.Errorf("CleanEnv = %q", got)
	}
	// The three lists do not overlap.
	seen := map[string]string{}
	for name, list := range map[string][]string{"KeepVars": KeepVars, "BillingVars": BillingVars, "StripVars": StripVars} {
		for _, v := range list {
			if other, dup := seen[v]; dup {
				t.Errorf("%s is in %s and %s", v, other, name)
			}
			seen[v] = name
		}
	}
}

func TestBillingVarsIn(t *testing.T) {
	env := []string{"ANTHROPIC_MODEL=x", "Path=y", "CLAUDE_CODE_USE_BEDROCK=1", "ANTHROPIC_API_KEY=", "CLAUDE_CODE_OAUTH_TOKEN=t",
		"ANTHROPIC_BASE_URL=https://api.anthropic.com", "CLAUDE_CODE_USE_BEDROCK=1", "anthropic_auth_token=z", "CLAUDE_CONFIG_DIR=c",
		"ANTHROPIC_SOMETHING_NEW=1", "CLAUDE_CODE_USE_POWERSHELL_TOOL=1", "ANTHROPIC_LOG=debug"}
	want := []string{"ANTHROPIC_SOMETHING_NEW", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_USE_BEDROCK"}
	if runtime.GOOS == "windows" {
		want = append(want, "anthropic_auth_token") // sorted: lower case sorts last
	}
	if got := BillingVarsIn(env); !reflect.DeepEqual(got, want) {
		t.Fatalf("BillingVarsIn = %q, want %q", got, want)
	}
	if got := BillingVarsIn([]string{"ANTHROPIC_BASE_URL=https://api.anthropic.com/v2"}); len(got) != 1 {
		t.Fatalf("another base URL must count: %q", got)
	}
}

// ---- request checks ----

func TestRunRejectsBadRequests(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		mod  func(*fakeEnv, *Request)
	}{
		{"empty system prompt", func(_ *fakeEnv, r *Request) { r.System = "" }},
		{"blank system prompt", func(_ *fakeEnv, r *Request) { r.System = " \n\t" }},
		{"no model", func(_ *fakeEnv, r *Request) { r.Model = "" }},
		{"model like an option", func(_ *fakeEnv, r *Request) { r.Model = "--dangerously-skip-permissions" }},
		{"model with a space", func(_ *fakeEnv, r *Request) { r.Model = "claude sonnet" }},
		{"effort like an option", func(_ *fakeEnv, r *Request) { r.Effort = "--max" }},
		{"effort upper case", func(_ *fakeEnv, r *Request) { r.Effort = "HIGH" }},
		{"schema not JSON", func(_ *fakeEnv, r *Request) { r.Schema = json.RawMessage(`{"type":`) }},
		{"schema not an object", func(_ *fakeEnv, r *Request) { r.Schema = json.RawMessage(`["x"]`) }},
		{"schema too long", func(_ *fakeEnv, r *Request) {
			r.Schema = json.RawMessage(`{"description":"` + strings.Repeat("x", maxSchemaBytes) + `"}`)
		}},
		{"relative path", func(_ *fakeEnv, r *Request) { r.Path = exeName() }},
		{"no path", func(_ *fakeEnv, r *Request) { r.Path = "" }},
		{"missing working directory", func(f *fakeEnv, r *Request) { r.WorkDir = filepath.Join(f.dir, "nope") }},
		{"working directory is a file", func(f *fakeEnv, r *Request) { r.WorkDir = f.script }},
		{"no working directory", func(_ *fakeEnv, r *Request) { r.WorkDir = "" }},
		{"missing temporary directory", func(f *fakeEnv, r *Request) { r.TempDir = filepath.Join(f.dir, "nope") }},
		{"temporary directory is the working directory", func(f *fakeEnv, r *Request) { r.TempDir = f.work }},
		{"temporary directory inside the working directory", func(f *fakeEnv, r *Request) {
			sub := filepath.Join(f.work, "t")
			if err := os.Mkdir(sub, 0o755); err != nil {
				panic(err)
			}
			r.TempDir = sub
		}},
		{"negative timeout", func(_ *fakeEnv, r *Request) { r.Timeout = -time.Second }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFake(t, initLine+"\n"+successLine+"\n")
			r := f.request()
			c.mod(f, &r)
			_, err := runFakeReq(t, r)
			if !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("error %v, want ErrInvalidRequest", err)
			}
			if _, err := os.Stat(f.record); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("the CLI was started")
			}
		})
	}
}

func TestRunRejectsShimsOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		return // only Windows decides by extension
	}
	t.Parallel()
	f := newFake(t, "exit 0\n")
	for _, name := range []string{"claude.cmd", "claude.bat", "claude.ps1", "claude"} {
		r := f.request()
		r.Path = filepath.Join(f.dir, name)
		_, err := runFakeReq(t, r)
		mustKind(t, err, KindUnsupportedInstall)
	}
}

// ---- temporary files ----

func TestSweepTemp(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, n := range []string{"lfclaude-sys-123.txt", "lfclaude-sys-abc.txt", "other.txt", "lfclaude-sys-1.log", "lfclaude-cwd-file",
		"lfclaude-sys-new.txt"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{"lfclaude-sys-dir.txt", "lfclaude-cwd-123", "lfclaude-cwd-456/sub", "keep-dir", "lfclaude-cwd-new"} {
		if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(d)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "lfclaude-cwd-456", "sub", "f.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Everything is older than sweepMinAge but the two "new" entries: those
	// may be another LectureFlow's current runs (just under the age).
	old := time.Now().Add(-sweepMinAge - time.Minute)
	recent := time.Now().Add(-sweepMinAge + 5*time.Minute)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		at := old
		if strings.HasSuffix(strings.TrimSuffix(e.Name(), ".txt"), "-new") {
			at = recent
		}
		if err := os.Chtimes(filepath.Join(dir, e.Name()), at, at); err != nil {
			t.Fatal(err)
		}
	}
	n, err := SweepTemp(dir)
	if err != nil || n != 4 {
		t.Fatalf("SweepTemp = %d, %v; want 4", n, err)
	}
	entries, _ = os.ReadDir(dir)
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if want := []string{"keep-dir", "lfclaude-cwd-file", "lfclaude-cwd-new", "lfclaude-sys-1.log", "lfclaude-sys-dir.txt", "lfclaude-sys-new.txt", "other.txt"}; !reflect.DeepEqual(left, want) {
		t.Fatalf("left %v, want %v", left, want)
	}
	if _, err := SweepTemp(""); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("SweepTemp(\"\") = %v", err)
	}
	if _, err := SweepTemp(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("SweepTemp of a missing directory succeeded")
	}
}
