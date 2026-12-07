// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/claudecli"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
)

// The Claude Code CLI wire (cli.go) against the fake CLI of
// cli_fake_test.go. None of these tests runs a real CLI; none is parallel
// (the wire's state and the environment are process-wide).

// cliInitLine is a system/init event of a CLI that may run (the shape of
// internal/claudecli/testdata/scripts).
const cliInitLine = `{"type":"system","subtype":"init","cwd":"C:\\Users\\user\\cwd","session_id":"00000000-0000-4000-8000-000000000001","tools":[],"mcp_servers":[],"model":"claude-sonnet-5-5","permissionMode":"default","slash_commands":[],"apiKeySource":"none","claude_code_version":"2.1.330","output_style":"default"}`

// cliUsage is a usage object of a result: input 100, cache read 300, cache
// creation 50, output 20 (prompt 450 by the Anthropic wire's rule).
const cliUsage = `{"input_tokens":100,"cache_creation_input_tokens":50,"cache_read_input_tokens":300,"output_tokens":20,"output_tokens_details":{"thinking_tokens":7},"cache_creation":{"ephemeral_1h_input_tokens":50,"ephemeral_5m_input_tokens":0}}`

// cliRateLimit is a rate_limit_event (the real shape of 2.1.330) whose
// paid overage is in use or not.
func cliRateLimit(overageInUse bool) string {
	return fmt.Sprintf(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1800000000,"rateLimitType":"five_hour","overageStatus":"allowed","isUsingOverage":%v,"unifiedWindows":{"five_hour":{"utilization":0.97,"resetsAt":1800000000,"status":"allowed"}}}}`, overageInUse)
}

// cliSuccessScript is a run that answers text, with a rate limit event
// (rateLimit, "" = none) and a usage object (usage, "" = none) in its
// result.
func cliSuccessScript(text, rateLimit, usage string) string {
	tj, _ := json.Marshal(text)
	var b strings.Builder
	b.WriteString("stdout " + cliInitLine + "\n")
	b.WriteString(`stdout {"type":"stream_event","event":{"type":"message_start","message":{"model":"claude-sonnet-5-5","id":"msg_PLACEHOLDER01","type":"message","role":"assistant","content":[]}},"session_id":"00000000-0000-4000-8000-000000000001","parent_tool_use_id":null}` + "\n")
	b.WriteString(`stdout {"type":"assistant","message":{"model":"claude-sonnet-5-5","id":"msg_PLACEHOLDER01","type":"message","role":"assistant","content":[{"type":"text","text":` + string(tj) + `}],"stop_reason":null},"parent_tool_use_id":null,"session_id":"00000000-0000-4000-8000-000000000001"}` + "\n")
	if rateLimit != "" {
		b.WriteString("stdout " + rateLimit + "\n")
	}
	u := ""
	if usage != "" {
		u = `"usage":` + usage + `,`
	}
	b.WriteString(`stdout {"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","num_turns":1,"stop_reason":"end_turn","total_cost_usd":0.01,` + u + `"modelUsage":{"claude-sonnet-5-5":{}},"permission_denials":[],"result":` + string(tj) + `}` + "\n")
	b.WriteString("exit 0\n")
	return b.String()
}

// mustCode fails unless err is coded code (with the params kv) and its
// permanence is permanent; it returns the error's info.
func mustCode(t *testing.T, err error, code string, permanent bool, kv ...any) model.ErrorInfo {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want %s", code)
	}
	if !isCode(err, code, kv...) {
		t.Fatalf("error %v (%+v), want %s %v", err, infoOf(err), code, kv)
	}
	if sched.IsPermanent(err) != permanent {
		t.Fatalf("error %v: permanent %v, want %v", err, sched.IsPermanent(err), permanent)
	}
	return infoOf(err)
}

// mustWait fails unless err is the scheduler's wait reason (model.Wait*;
// "" = err is no wait) for the provider, with until and detail, and the
// wait's error still carries our code.
func mustWait(t *testing.T, err error, providerID, reason string, until time.Time, detail string) {
	t.Helper()
	w, ok := sched.AsProviderWait(err)
	if reason == "" {
		if ok {
			t.Fatalf("%v is a %s wait", err, w.Reason)
		}
		return
	}
	if !ok {
		t.Fatalf("%v is no wait, want %s", err, reason)
	}
	if w.Reason != reason || w.ProviderID != providerID || !w.Until.Equal(until) || w.Detail != detail {
		t.Fatalf("wait %+v, want %s %s %v %q", w, reason, providerID, until, detail)
	}
	if code := infoOf(w.Err).Code; code == "" || code != infoOf(err).Code {
		t.Fatalf("the wait's error %v is not our coded error", w.Err)
	}
}

// extraCodes are the codes of an error's extra sentences.
func extraCodes(info model.ErrorInfo) []string {
	x, _ := info.Params["extra"].([]model.ErrorInfo)
	var out []string
	for _, e := range x {
		out = append(out, e.Code)
	}
	return out
}

// realPath is p with its symbolic links resolved, as far as p exists (the
// rest is kept as written). The wire runs the CLI it located by its
// resolved path, and a child reports its working directory resolved, while
// a test's temporary directory may be named through a link: on macOS it is
// under /var, a link to /private/var.
func realPath(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	dir, base := filepath.Split(p)
	if dir = filepath.Clean(dir); dir == p || base == "" {
		return p
	}
	return filepath.Join(realPath(dir), base)
}

func within(path, dir string) bool {
	p, d := realPath(path), realPath(dir)
	if runtime.GOOS == "windows" {
		p, d = strings.ToLower(p), strings.ToLower(d)
	}
	return p == d || strings.HasPrefix(p, d+string(filepath.Separator))
}

// ---------- dispatch, models ----------

// A claude_cli provider reaches its wire, which is implemented: with no CLI
// on the configured path it says so, never "wire unavailable".
func TestCLIWireIsDispatched(t *testing.T) {
	resetCLIState()
	c := &HTTPClient{}
	tg := target{ptype: model.ProviderClaudeCLI, providerID: "p1", providerName: "Sub", model: "sonnet"}
	_, handled, err := c.completeOtherWire(context.Background(), tg, model.RoleTranslate, "system text", "user text", true)
	if !handled {
		t.Fatal("not dispatched")
	}
	mustCode(t, err, CodeCLINotInstalled, true, "provider", "Sub")
	p := model.Provider{ID: "p1", Name: "Sub", Type: model.ProviderClaudeCLI}
	r, handled := testConnectionOtherWire(context.Background(), p, "sonnet")
	if !handled || r.OK || testCode(r) != CodeCLINotInstalled {
		t.Errorf("test connection %+v (handled %v)", r, handled)
	}
	ids, handled, err := probeModelsOtherWire(context.Background(), p)
	if !handled || err != nil || !reflect.DeepEqual(ids, []string{"fable", "opus", "sonnet", "haiku"}) {
		t.Errorf("probe %v %v (handled %v)", ids, err, handled)
	}
}

// "探测模型" lists the CLI's aliases in a fixed order, without running it.
func TestCLIProbeModels(t *testing.T) {
	f := useFakeCLI(t)
	p := model.Provider{ID: "p1", Name: "Sub", Type: model.ProviderClaudeCLI}
	ids, err := ProbeModels(context.Background(), p)
	if err != nil || !reflect.DeepEqual(ids, []string{"fable", "opus", "sonnet", "haiku"}) {
		t.Fatalf("ProbeModels = %v, %v", ids, err)
	}
	ids[0] = "changed"
	if again, _ := ProbeModels(context.Background(), p); again[0] != "fable" {
		t.Error("the list is shared with the caller")
	}
	if k := f.kinds(); len(k) != 0 {
		t.Errorf("the CLI was run: %v", k)
	}
}

// ---------- answers ----------

// A text answer through HTTPClient.Complete: the preflight, then one run
// with the role's model and effort, one turn, the system prompt in its file
// and the user part on stdin; usage mapped as on the Anthropic wire and
// recorded through the SubscriptionRecorder (the request's context, the
// moment the run started, the API-equivalent cost by the model the CLI
// resolved "haiku" to), never the daily budget's recorders nor the job's
// stats directly; the hooks; the pool's slot and its success feedback;
// RequestStart, RequestPhase (the answer began) and RequestEnd.
func TestCLICompleteText(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)

	sent, first := 0, 0
	stats := &sched.StatsRecorder{}
	u := &Usage{}
	ctx := WithUsage(sched.WithStatsSink(tc.ctx("haiku", "high"), stats), u)
	ctx = WithFirstEventHook(WithSentHook(ctx, func() { sent++ }), func() { first++ })
	before := time.Now()
	res, err := tc.c.Complete(ctx, model.RoleSummary, "Reply with the single word pong.", "ping", false)
	after := time.Now()
	if err != nil {
		t.Fatal(err)
	}
	if res != (Result{Text: "pong", PromptTokens: 687, CacheHitTokens: 0, CompletionTokens: 4}) {
		t.Fatalf("result %+v", res)
	}
	if k := f.kinds(); !reflect.DeepEqual(k, []string{"version", "auth", "run"}) {
		t.Fatalf("calls %v", k)
	}
	run := f.runs()[0]
	for flag, want := range map[string]string{"--model": "haiku", "--effort": "high", "--max-turns": "1", "--output-format": "stream-json"} {
		if v, ok := argValue(run.Args, flag); !ok || v != want {
			t.Errorf("%s = %q (%v), want %q", flag, v, ok, want)
		}
	}
	if _, ok := argValue(run.Args, "--json-schema"); ok {
		t.Error("a schema was sent")
	}
	if run.System != "Reply with the single word pong." || run.Stdin != "ping" {
		t.Errorf("system %q, stdin %q", run.System, run.Stdin)
	}
	if !within(run.Cwd, f.work) {
		t.Errorf("cwd %s, not in %s", run.Cwd, f.work)
	}
	subs := tc.subs()
	if len(subs) != 1 {
		t.Fatalf("%d usage records", len(subs))
	}
	r := subs[0]
	// a1: 2 uncached, 685 written to the 1-hour cache, 4 out; claude-haiku-5-5
	// at 0.10 / 0.20 / 0.50 USD per million.
	wantCost := (2*0.10 + 685*0.20 + 4*0.50) / 1e6
	if r.ProviderID != tc.p.ID || r.PromptTokens != 687 || r.CacheHitTokens != 0 || r.CompletionTokens != 4 || r.UsageMissing ||
		r.EquivCost == nil || math.Abs(*r.EquivCost-wantCost) > 1e-12 || r.EquivCurrency != "USD" ||
		r.At.Before(before) || r.At.After(after) {
		t.Errorf("usage record %+v (cost %v)", r, r.EquivCost)
	}
	if errs := tc.sub.ctxErrs; len(errs) != 1 || errs[0] != nil {
		t.Errorf("recorder contexts %v", errs)
	}
	tc.noBudget(t)
	// The recorder adds the tokens to the job's stats (sched.Pool); the wire
	// does not, or they would count twice. The WithUsage totals it keeps.
	if stats.Stats.PromptTokens != 0 || stats.Stats.Requests != 0 || u.Totals().Requests != 1 || u.Totals().PromptTokens != 687 {
		t.Errorf("stats %+v, totals %+v", stats.Stats, u.Totals())
	}
	if sent != 1 || first != 1 {
		t.Errorf("sent hook %d, first event hook %d", sent, first)
	}
	if a, rel := tc.pool.counts(); a != 1 || rel != 1 {
		t.Errorf("pool acquired %d released %d", a, rel)
	}
	if tc.pool.succeeded != 1 || len(tc.pool.throttled) != 0 {
		t.Errorf("feedback: succeeded %d throttled %d", tc.pool.succeeded, len(tc.pool.throttled))
	}
	var events []string
	for _, ev := range stats.Events {
		events = append(events, ev.Phase+":"+ev.Outcome+ev.StreamPhase)
		if ev.ProviderID != tc.p.ID {
			t.Errorf("event %+v without the provider", ev)
		}
	}
	// ccli-step4: the complete answer left no pause for paid overage, so
	// the attempt's billing is settled (sched.RequestBillingClear) after
	// its end, before its slot is given back.
	want := []string{sched.RequestStart + ":", sched.RequestPhase + ":" + model.LLMPhaseWriting, sched.RequestEnd + ":" + model.LLMOutcomeOK, sched.RequestBillingClear + ":"}
	if !reflect.DeepEqual(events, want) {
		t.Errorf("request events %v, want %v", events, want)
	}
	if end := stats.Events[2]; end.Phase != sched.RequestEnd || end.PromptTokens != 687 || end.CompletionTokens != 4 {
		t.Errorf("end event %+v", end)
	}
	if clear, start := stats.Events[3], stats.Events[0]; clear.CallID != start.CallID || clear.N != start.N {
		t.Errorf("billing clear %+v is not the attempt's (start %+v)", clear, start)
	}
}

// The usage records: a model the price table lacks has no cost (not 0); a
// prompt (input, cache reads and writes) over 100,000 tokens of Claude Haiku
// 5.5 is priced at its dearer prices; the cache writes at their own prices,
// and without their split by lifetime the cost is unavailable, as it is
// when the result names more than one model; the recorder's context keeps
// the job.
func TestCLIUsageRecords(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	script := func(mdl, usage string) string {
		return strings.ReplaceAll(cliSuccessScript("an answer", "", usage), `"modelUsage":{"claude-sonnet-5-5":{}}`, `"modelUsage":{"`+mdl+`":{}}`)
	}
	f.script("run-1", script("claude-mystery-9", cliUsage))
	f.script("run-2", script("claude-haiku-5-5",
		`{"input_tokens":100,"cache_creation_input_tokens":0,"cache_read_input_tokens":100000,"output_tokens":1000}`))
	f.script("run-3", script("claude-sonnet-5-5", cliUsage))
	// cache writes without their split by lifetime
	f.script("run-4", script("claude-sonnet-5-5",
		`{"input_tokens":100,"cache_creation_input_tokens":50,"cache_read_input_tokens":300,"output_tokens":20}`))
	// more than one model in modelUsage: no one model's prices
	f.script("run-5", script(`claude-sonnet-5-5":{},"claude-haiku-5-5`, cliUsage))
	ctx := sched.WithJob(tc.ctx("sonnet", "high"), model.Job{ID: "job-7"})
	for i := 0; i < 5; i++ {
		if _, err := tc.c.Complete(ctx, model.RoleSummary, "s", "u", false); err != nil {
			t.Fatal(err)
		}
	}
	subs := tc.subs()
	if len(subs) != 5 {
		t.Fatalf("%d records", len(subs))
	}
	if subs[3].EquivCost != nil || subs[3].PromptTokens != 450 || subs[3].UsageMissing {
		t.Errorf("cache writes without their lifetimes: %+v", subs[3])
	}
	if subs[4].EquivCost != nil || subs[4].EquivCurrency != "" || subs[4].PromptTokens != 450 || subs[4].UsageMissing {
		t.Errorf("two models: %+v", subs[4])
	}
	if subs[0].EquivCost != nil || subs[0].EquivCurrency != "" || subs[0].PromptTokens != 450 || subs[0].UsageMissing {
		t.Errorf("unpriced model: %+v", subs[0])
	}
	// 100 uncached × 0.50 + 100 000 read × 0.05 + 1 000 out × 2.50 (the
	// prompt is 100 100 tokens: over the threshold)
	if c := subs[1].EquivCost; c == nil || math.Abs(*c-(100*0.50+100_000*0.05+1_000*2.50)/1e6) > 1e-12 {
		t.Errorf("haiku over 100,000: %+v (%v)", subs[1], c)
	}
	// cliUsage: 100 uncached × 2 + 300 read × 0.10 + 50 1-hour writes × 4 + 20 out × 10
	if c := subs[2].EquivCost; c == nil || math.Abs(*c-(100*2.0+300*0.10+50*4.0+20*10.0)/1e6) > 1e-12 {
		t.Errorf("sonnet: %+v (%v)", subs[2], c)
	}
	if !reflect.DeepEqual(tc.sub.jobs, []string{"job-7", "job-7", "job-7", "job-7", "job-7"}) {
		t.Errorf("jobs %v", tc.sub.jobs)
	}
	tc.noBudget(t)
}

// The call log: one start and one end record per attempt, with the fields
// that mean something for a CLI run, and never the prompt, the answer or a
// part of them (canaries).
func TestCLICallLogHasNoContent(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	const sys, user, answer = "CANARY-SYS-51d2 translate this", "CANARY-USER-88aa the sentence", "CANARY-ANSWER-7f3e the answer"
	f.script("run", cliSuccessScript(answer, cliRateLimit(false), cliUsage))
	res, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, sys, user, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != answer || res.PromptTokens != 450 || res.CacheHitTokens != 300 || res.CompletionTokens != 20 {
		t.Fatalf("result %+v", res)
	}
	text := tc.logText(t)
	for _, canary := range []string{"CANARY-SYS", "CANARY-USER", "CANARY-ANSWER"} {
		if strings.Contains(text, canary) {
			t.Errorf("the log holds %s:\n%s", canary, text)
		}
	}
	recs := tc.records(t)
	if len(recs) != 2 || recs[0].Event != "start" || recs[1].Event != "end" {
		t.Fatalf("records %+v", recs)
	}
	st, end := recs[0], recs[1]
	if st.API != model.ProviderClaudeCLI || st.EffortSent != "high" || st.Effort != "" || !st.Stream || st.IdleTimeoutS == nil ||
		st.ProviderID != tc.p.ID || st.Model != "sonnet" || st.Structured || st.JSONMode {
		t.Errorf("start %+v", st)
	}
	wantTimeout := int((DefaultTimeout + time.Duration(ThinkingBudgetHigh)*ThinkingTimeoutPerToken) / time.Second)
	if st.TimeoutS != wantTimeout {
		t.Errorf("timeout_s %d, want %d", st.TimeoutS, wantTimeout)
	}
	if end.Result != "ok" || end.StopReason != "end_turn" || end.UsageMissing || end.ReportedCostUSD == nil || *end.ReportedCostUSD != 0.01 ||
		end.ReasoningTokens == nil || *end.ReasoningTokens != 7 || end.TextChars == nil || *end.TextChars != len([]rune(answer)) || end.DurationMS == nil {
		t.Errorf("end %+v", end)
	}
	var usage map[string]any
	if err := json.Unmarshal(end.Usage, &usage); err != nil || usage["input_tokens"] != float64(100) || usage["cache_read_input_tokens"] != float64(300) {
		t.Errorf("usage %s (%v)", end.Usage, err)
	}
}

// JSON mode with the stage's schema: --json-schema carries it (compact) and
// the answer is the structured output as compact JSON; nothing is added to
// the user part.
func TestCLICompleteJSONSchema(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.replay("run", "e1-schema-turns1-2.1.330.jsonl", 0)
	schema := "{\n  \"type\": \"object\",\n  \"properties\": {\"zh\": {\"type\": \"string\"}},\n  \"required\": [\"zh\"],\n  \"additionalProperties\": false\n}"
	ctx := WithJSONSchema(tc.ctx("haiku", ""), schema)
	res, err := tc.c.Complete(ctx, model.RoleTranslate, "Translate into Chinese.", "The lecture starts at nine.", true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != `{"zh":"讲座九点开始。"}` || res.PromptTokens != 1197 || res.CompletionTokens != 59 {
		t.Fatalf("result %+v", res)
	}
	run := f.runs()[0]
	if v, ok := argValue(run.Args, "--json-schema"); !ok || v != `{"type":"object","properties":{"zh":{"type":"string"}},"required":["zh"],"additionalProperties":false}` {
		t.Errorf("--json-schema %q (%v)", v, ok)
	}
	if run.Stdin != "The lecture starts at nine." {
		t.Errorf("stdin %q", run.Stdin)
	}
	if _, ok := argValue(run.Args, "--effort"); ok {
		t.Error("an effort was sent for the model's default")
	}
	if recs := tc.records(t); len(recs) == 0 || !recs[0].Structured || !recs[0].JSONMode {
		t.Errorf("start record %+v", recs)
	}
}

// JSON mode without a schema (or with one the CLI cannot be given): the user
// part ends with the Anthropic wire's instruction; no --json-schema.
func TestCLICompleteJSONWithoutSchema(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.replay("run", "d-json-noschema-2.1.330.jsonl", 0)
	if _, err := tc.c.Complete(tc.ctx("haiku", "low"), model.RoleTranslate, "Answer in JSON.", "the sentence", true); err != nil {
		t.Fatal(err)
	}
	huge := `{"description":"` + strings.Repeat("x", cliMaxSchemaBytes) + `"}`
	for _, sc := range []string{"", "[1,2]", "{not json", huge} {
		ctx := tc.ctx("haiku", "low")
		if sc != "" {
			ctx = WithJSONSchema(ctx, sc)
		}
		if _, err := tc.c.Complete(ctx, model.RoleTranslate, "Answer in JSON.", "the sentence", true); err != nil {
			t.Fatalf("schema %.20q: %v", sc, err)
		}
	}
	for i, run := range f.runs() {
		if run.Stdin != "the sentence"+JSONInstruction {
			t.Errorf("run %d: stdin %q", i, run.Stdin)
		}
		if _, ok := argValue(run.Args, "--json-schema"); ok {
			t.Errorf("run %d: a schema was sent", i)
		}
	}
}

// A run whose result has no usage: the answer is returned and the request
// is recorded with its usage missing (no tokens, no cost: never zeros
// presented as real); its end record says usage_missing. A run that ended
// without a result before its answer began is no request; one whose answer
// had begun is (missing), and so is one cancelled after that — recorded with
// the job's context, not its cancellation.
func TestCLIUsageMissing(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.script("run", cliSuccessScript("an answer", "", ""))
	stats := &sched.StatsRecorder{}
	u := &Usage{}
	ctx := WithUsage(sched.WithStatsSink(tc.ctx("sonnet", "high"), stats), u)
	res, err := tc.c.Complete(ctx, model.RoleSummary, "s", "u", false)
	if err != nil || res != (Result{Text: "an answer"}) {
		t.Fatalf("Complete = %+v, %v", res, err)
	}
	subs := tc.subs()
	if len(subs) != 1 || !subs[0].UsageMissing || subs[0].PromptTokens != 0 || subs[0].CompletionTokens != 0 || subs[0].EquivCost != nil ||
		subs[0].EquivCurrency != "" || subs[0].ProviderID != tc.p.ID || subs[0].At.IsZero() {
		t.Fatalf("usage records %+v", subs)
	}
	if stats.Stats.Requests != 0 || stats.Stats.PromptTokens != 0 || u.Totals().Requests != 1 || u.Totals().PromptTokens != 0 {
		t.Fatalf("stats %+v, totals %+v", stats.Stats, u.Totals())
	}
	tc.noBudget(t)
	recs := tc.records(t)
	if end := recs[len(recs)-1]; end.Event != "end" || !end.UsageMissing || end.Usage != nil || end.ReasoningTokens != nil {
		t.Errorf("end %+v", end)
	}

	// Ended without a result (exit 3) before any answer: not retried here
	// (no backoff), llm.cli.crashed, not permanent, no request.
	tc.c.Backoff = nil
	f.script("run", "stdout "+cliInitLine+"\nexit 3\n")
	_, err = tc.c.Complete(ctx, model.RoleSummary, "s", "u", false)
	mustCode(t, err, CodeCLICrashed, false, "provider", "Sub")
	if n := len(tc.subs()); n != 1 {
		t.Fatalf("a crash before the answer was recorded: %+v", tc.subs())
	}
	recs = tc.records(t)
	var end callRecord
	for _, r := range recs {
		if r.Event == "end" {
			end = r
		}
	}
	if end.Result != "cli_crashed" || !end.UsageMissing {
		t.Errorf("end %+v", end)
	}
	if last := recs[len(recs)-1]; last.Event != "failed" || !strings.Contains(last.Error, CodeCLICrashed) {
		t.Errorf("last record %+v", last)
	}

	// The same crash once the answer had begun: spent, not known.
	f.script("run", "stdout "+cliInitLine+"\n"+cliMessageStart+"\nexit 3\n")
	_, err = tc.c.Complete(ctx, model.RoleSummary, "s", "u", false)
	mustCode(t, err, CodeCLICrashed, false, "provider", "Sub")
	if subs := tc.subs(); len(subs) != 2 || !subs[1].UsageMissing || subs[1].EquivCost != nil {
		t.Fatalf("a crash after the answer began: %+v", subs)
	}

	// An error result with a usage of all zeros once the answer had begun:
	// spent, not known (not "0 tokens, cost 0").
	f.script("run", "stdout "+cliInitLine+"\n"+cliMessageStart+"\n"+
		`stdout {"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error","api_error_status":500,"num_turns":1,"stop_reason":"stop_sequence","total_cost_usd":0,"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0},"modelUsage":{},"permission_denials":[],"result":"API Error: 500"}`+"\nexit 1\n")
	_, err = tc.c.Complete(ctx, model.RoleSummary, "s", "u", false)
	mustCode(t, err, CodeServerError, false)
	if subs := tc.subs(); len(subs) != 3 || !subs[2].UsageMissing || subs[2].EquivCost != nil || subs[2].PromptTokens != 0 {
		t.Fatalf("zeros after the answer began: %+v", subs)
	}

	// Cancelled once the answer had begun.
	f.script("run", "stdout "+cliInitLine+"\n"+cliMessageStart+"\nhang\n")
	cctx, cancel := context.WithCancel(sched.WithJob(ctx, model.Job{ID: "job-9"}))
	defer cancel()
	_, err = tc.c.Complete(WithFirstEventHook(cctx, cancel), model.RoleSummary, "s", "u", false)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	if subs := tc.subs(); len(subs) != 4 || !subs[3].UsageMissing {
		t.Fatalf("a cancel after the answer began: %+v", subs)
	}
	if tc.sub.ctxErrs[3] != nil || tc.sub.jobs[3] != "job-9" {
		t.Errorf("recorded with context error %v, job %q", tc.sub.ctxErrs[3], tc.sub.jobs[3])
	}
	tc.noBudget(t)
}

// cliMessageStart is a fake script's line of the stream_event that begins
// an answer (it fires OnFirstEvent).
const cliMessageStart = `stdout {"type":"stream_event","event":{"type":"message_start","message":{"model":"claude-sonnet-5-5","id":"msg_PLACEHOLDER01","type":"message","role":"assistant","content":[]}},"session_id":"00000000-0000-4000-8000-000000000001","parent_tool_use_id":null}`

// ---------- the preflight ----------

func TestCLIPreflightFailures(t *testing.T) {
	auth := model.WaitProviderAuth
	cases := []struct {
		name, version, auth string
		code                string
		permanent           bool
		kv                  []any
		calls               []string
		wait                string // the scheduler's wait ("" = none)
		extra               []string
	}{
		{"too old", "stdout 2.1.100 (Claude Code)\n", "", CodeCLITooOld, true,
			[]any{"version", "2.1.100", "min_version", claudecli.MinVersion}, []string{"version"}, auth, nil},
		{"version unreadable", "stdout Claude Code\n", "", CodeCLIIncompatible, true, nil, []string{"version"}, auth, nil},
		{"version crashed", "stderr boom\nexit 2\n", "", CodeCLICrashed, false, nil, []string{"version"}, "", nil},
		{"signed out", "", "stdout {\"loggedIn\":false,\"authMethod\":\"none\",\"apiProvider\":\"firstParty\"}\nexit 1\n",
			CodeCLISignedOut, true, []any{"expired", false}, []string{"version", "auth"}, auth, nil},
		{"expired", "", "stdout {\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"loginExpiresAt\":\"2020-01-01T00:00:00Z\"}\n",
			CodeCLISignedOut, true, []any{"expired", true}, []string{"version", "auth"}, auth, nil},
		{"api key", "", "stdout {\"loggedIn\":true,\"authMethod\":\"api_key\",\"apiKeySource\":\"ANTHROPIC_API_KEY\"}\n",
			CodeCLIWrongBilling, true, []any{"auth_method", "api_key"}, []string{"version", "auth"}, auth, []string{CodeCLIAuthMethod}},
		{"api key helper", "", "stdout {\"loggedIn\":true,\"authMethod\":\"api_key_helper\"}\n",
			CodeCLIWrongBilling, true, []any{"auth_method", "api_key_helper"}, []string{"version", "auth"}, auth, []string{CodeCLIAuthMethod}},
		{"oauth token", "", "stdout {\"loggedIn\":true,\"authMethod\":\"oauth_token\"}\n",
			CodeCLIWrongBilling, true, []any{"auth_method", "oauth_token"}, []string{"version", "auth"}, auth, []string{CodeCLIAuthMethod}},
		{"third party", "", "stdout {\"loggedIn\":true,\"authMethod\":\"third_party\",\"apiProvider\":\"bedrock\"}\n",
			CodeCLIWrongBilling, true, []any{"auth_method", "third_party"}, []string{"version", "auth"}, auth, []string{CodeCLIAuthMethod}},
		{"subscription through a cloud", "", "stdout {\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"apiProvider\":\"vertex\"}\n",
			CodeCLIWrongBilling, true, []any{"auth_method", "vertex"}, []string{"version", "auth"}, auth, []string{CodeCLIAuthMethod}},
		{"auth status unreadable", "", "stdout not json\n", CodeCLIIncompatible, true, nil, []string{"version", "auth"}, auth, nil},
		{"subscription with an API key source", "", "stdout {\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"apiProvider\":\"firstParty\",\"apiKeySource\":\"ANTHROPIC_API_KEY\"}\n",
			CodeCLIWrongBilling, true, []any{"auth_method", "ANTHROPIC_API_KEY"}, []string{"version", "auth"}, auth, []string{CodeCLIAuthMethod}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := useFakeCLI(t)
			tc := newCLITestClient(t)
			if c.version != "" {
				f.script("version", c.version)
			}
			if c.auth != "" {
				f.script("auth", c.auth)
			}
			f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)
			_, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleSummary, "s", "u", false)
			kv := append([]any{"provider", "Sub"}, c.kv...)
			info := mustCode(t, err, c.code, c.permanent, kv...)
			mustWait(t, err, tc.p.ID, c.wait, time.Time{}, "")
			if got := extraCodes(info); !reflect.DeepEqual(got, c.extra) {
				t.Errorf("extra %v, want %v", got, c.extra)
			}
			// Nothing was run: no inference process, no pool slot, no usage.
			if k := f.kinds(); !reflect.DeepEqual(k, c.calls) {
				t.Errorf("calls %v, want %v", k, c.calls)
			}
			if a, _ := tc.pool.counts(); a != 0 || len(tc.subs()) != 0 {
				t.Errorf("pool %d, usage %v", a, tc.subs())
			}
			tc.noBudget(t)
			// "测试连接" says the same, without running an inference either.
			r := TestConnection(context.Background(), tc.p, "sonnet")
			if r.OK || testCode(r) != c.code || r.Latency <= 0 || strings.HasPrefix(r.Error, "llm.") {
				t.Errorf("test connection %+v", r)
			}
			for _, k := range f.kinds() {
				if k == "run" {
					t.Error("an inference was run")
				}
			}
		})
	}
}

// No CLI at the chosen path, or only npm's launcher: llm.cli.not_installed
// (the launcher with its extra sentence), and nothing is run.
func TestCLINotInstalled(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	missing := filepath.Join(t.TempDir(), filepath.Base(f.exe))
	ConfigureCLI(CLIRuntime{WorkDir: f.work, TempDir: f.temp, PathOverride: func() string { return missing }})
	_, err := tc.c.Complete(tc.ctx("sonnet", ""), model.RoleSummary, "s", "u", false)
	info := mustCode(t, err, CodeCLINotInstalled, true, "provider", "Sub")
	mustWait(t, err, tc.p.ID, model.WaitProviderAuth, time.Time{}, "")
	if len(extraCodes(info)) != 0 {
		t.Errorf("extra %v", extraCodes(info))
	}
	if runtime.GOOS == "windows" { // npm's launchers are a Windows matter
		shim := filepath.Join(t.TempDir(), "claude.cmd")
		if err := os.WriteFile(shim, []byte("@echo off\r\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		ConfigureCLI(CLIRuntime{WorkDir: f.work, TempDir: f.temp, PathOverride: func() string { return shim }})
		_, err = tc.c.Complete(tc.ctx("sonnet", ""), model.RoleSummary, "s", "u", false)
		info = mustCode(t, err, CodeCLINotInstalled, true)
		if !reflect.DeepEqual(extraCodes(info), []string{CodeCLINpmShim}) {
			t.Errorf("extra %v", extraCodes(info))
		}
	}
	if k := f.kinds(); len(k) != 0 {
		t.Errorf("calls %v", k)
	}
}

// A usable preflight is kept for CLIStatusTTL per executable;
// InvalidateCLIStatus forgets it; a result that refuses the CLI is not kept.
func TestCLIStatusCache(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)
	var offset time.Duration
	base := time.Now()
	old := cliNow
	cliNow = func() time.Time { return base.Add(offset) }
	t.Cleanup(func() { cliNow = old })
	complete := func() error {
		_, err := tc.c.Complete(tc.ctx("haiku", "high"), model.RoleSummary, "s", "u", false)
		return err
	}
	for i := 0; i < 2; i++ {
		if err := complete(); err != nil {
			t.Fatal(err)
		}
	}
	if k := f.kinds(); !reflect.DeepEqual(k, []string{"version", "auth", "run", "run"}) {
		t.Fatalf("calls %v", k)
	}
	InvalidateCLIStatus()
	if err := complete(); err != nil {
		t.Fatal(err)
	}
	offset = CLIStatusTTL - time.Second
	if err := complete(); err != nil {
		t.Fatal(err)
	}
	offset = CLIStatusTTL + time.Second
	if err := complete(); err != nil {
		t.Fatal(err)
	}
	want := []string{"version", "auth", "run", "run", "version", "auth", "run", "run", "version", "auth", "run"}
	if k := f.kinds(); !reflect.DeepEqual(k, want) {
		t.Fatalf("calls %v, want %v", k, want)
	}

	// Signed out, then signed in: the next request sees it at once.
	InvalidateCLIStatus()
	n := len(f.calls())
	f.script("auth-4", "stdout {\"loggedIn\":false,\"authMethod\":\"none\"}\nexit 1\n")
	mustCode(t, complete(), CodeCLISignedOut, true)
	if err := complete(); err != nil {
		t.Fatal(err)
	}
	if k := f.kinds()[n:]; !reflect.DeepEqual(k, []string{"version", "auth", "version", "auth", "run"}) {
		t.Fatalf("calls %v", k)
	}
}

// A fresh check ("重新检测" through CLIAuth, "测试连接") that finds the CLI
// unusable, or cannot ask it, drops the usable result kept from before: the
// next request asks again (and is refused) instead of running on it while
// CLIReady says not ready.
func TestCLIFreshCheckForgetsTheCache(t *testing.T) {
	signedOut := "stdout {\"loggedIn\":false,\"authMethod\":\"none\",\"apiProvider\":\"firstParty\"}\nexit 1\n"
	for _, c := range []struct {
		name  string
		check func(tc *cliTestClient) (ok bool)
		// script of the fresh check; then of the request after it
		fresh, after map[string]string
		code         string   // the request's error ("" = it runs)
		calls        []string // the request's calls
	}{
		{"CLIAuth signed out",
			func(tc *cliTestClient) bool { return CLIAuth(context.Background(), tc.p.ID, true).State == CLIAuthNone },
			map[string]string{"auth": signedOut}, nil, CodeCLISignedOut, []string{"version", "auth"}},
		{"TestConnection signed out",
			func(tc *cliTestClient) bool {
				return testCode(TestConnection(context.Background(), tc.p, "haiku")) == CodeCLISignedOut
			},
			map[string]string{"auth": signedOut}, nil, CodeCLISignedOut, []string{"version", "auth"}},
		{"CLIAuth could not ask",
			func(tc *cliTestClient) bool {
				return CLIAuth(context.Background(), tc.p.ID, true).State == CLIAuthError
			},
			map[string]string{"version": "stderr boom\nexit 2\n"}, map[string]string{"version": "stdout 2.1.330 (Claude Code)\n"},
			"", []string{"version", "auth", "run"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := useFakeCLI(t)
			tc := newCLITestClient(t)
			f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)
			complete := func() error {
				_, err := tc.c.Complete(tc.ctx("haiku", "high"), model.RoleSummary, "s", "u", false)
				return err
			}
			if err := complete(); err != nil {
				t.Fatal(err)
			}
			for name, s := range c.fresh {
				f.script(name, s)
			}
			if !c.check(tc) {
				t.Fatal("the fresh check did not see the change")
			}
			for name, s := range c.after {
				f.script(name, s)
			}
			n := len(f.calls())
			err := complete()
			if c.code == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				mustCode(t, err, c.code, true)
			}
			if k := f.kinds()[n:]; !reflect.DeepEqual(k, c.calls) {
				t.Errorf("calls %v, want %v", k, c.calls)
			}
		})
	}
}

// The requests of a cold cache share one preflight: the CLI is asked for
// its version and sign-in once however many start together.
func TestCLIPreflightShared(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.script("version", "sleep 700ms\nstdout 2.1.330 (Claude Code)\n")
	f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)
	const n = 4
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = tc.c.Complete(tc.ctx("haiku", "high"), model.RoleSummary, "s", "u", false)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("request %d: %v", i, err)
		}
	}
	count := map[string]int{}
	for _, k := range f.kinds() {
		count[k]++
	}
	if count["version"] != 1 || count["auth"] != 1 || count["run"] != n {
		t.Errorf("calls %v", count)
	}
	// A fresh check does not join it: asked afresh, never an older answer.
	before := len(f.calls())
	InvalidateCLIStatus()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = tc.c.Complete(tc.ctx("haiku", "high"), model.RoleSummary, "s", "u", false)
	}()
	// once the request's probe has started (`claude --version` sleeps)
	for deadline := time.Now().Add(10 * time.Second); len(f.calls()) == before; {
		if time.Now().After(deadline) {
			t.Fatal("the request's probe did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if a := CLIAuth(context.Background(), tc.p.ID, true); a.State != CLIAuthSignedIn {
		t.Errorf("CLIAuth %+v", a)
	}
	<-done
	count = map[string]int{}
	for _, k := range f.kinds()[before:] {
		count[k]++
	}
	if count["version"] != 2 || count["auth"] != 2 {
		t.Errorf("calls after %v", count)
	}
}

// Without directories from the runtime the runs get folders of their own
// under the system's temporary directory: a new one of an unpredictable
// name per process (os.MkdirTemp), not a fixed path another user could
// prepare.
func TestCLIDefaultDirs(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	exe := f.exe
	ConfigureCLI(CLIRuntime{PathOverride: func() string { return exe }, Background: f.bg})
	s := cliRT
	s.mu.Lock()
	oldW, oldT := s.defWork, s.defTemp
	s.defWork, s.defTemp = "", ""
	s.mu.Unlock()
	t.Cleanup(func() {
		s.mu.Lock()
		s.defWork, s.defTemp = oldW, oldT
		s.mu.Unlock()
	})
	f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)
	if _, err := tc.c.Complete(tc.ctx("haiku", "high"), model.RoleSummary, "s", "u", false); err != nil {
		t.Fatal(err)
	}
	work, temp, err := cliRT.dirs()
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Dir(work)
	if filepath.Dir(temp) != base || filepath.Base(work) != "cwd" || filepath.Base(temp) != "tmp" ||
		!within(base, tmp) || base == tmp || !strings.HasPrefix(filepath.Base(base), "lectureflow-claudecli-") ||
		filepath.Base(base) == "lectureflow-claudecli-" {
		t.Errorf("directories %s, %s (temp %s)", work, temp, tmp)
	}
	for _, d := range []string{work, temp} {
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			t.Errorf("%s: %v", d, err)
		}
	}
	if run := f.runs()[0]; !within(run.Cwd, work) {
		t.Errorf("the run's cwd %s is not under %s", run.Cwd, work)
	}
	// The same folders for the rest of the process.
	if w2, t2, _ := cliRT.dirs(); w2 != work || t2 != temp {
		t.Errorf("second call %s, %s", w2, t2)
	}
}

// "测试连接" checks afresh (the cache is not read), runs no inference and
// reports how long the checks took.
func TestCLITestConnection(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	for i := 0; i < 2; i++ {
		r := TestConnection(context.Background(), tc.p, "")
		if !r.OK || r.Latency <= 0 || r.Error != "" || r.ErrorInfo != nil {
			t.Fatalf("TestConnection %+v", r)
		}
	}
	if k := f.kinds(); !reflect.DeepEqual(k, []string{"version", "auth", "version", "auth"}) {
		t.Fatalf("calls %v", k)
	}
	f.script("auth", "stdout {\"loggedIn\":false,\"authMethod\":\"none\"}\nexit 1\n")
	r := TestConnection(context.Background(), tc.p, "sonnet")
	if r.OK || testCode(r) != CodeCLISignedOut || !strings.Contains(r.Error, "claude auth login") || r.ErrorInfo.Detail != r.Error {
		t.Fatalf("TestConnection %+v", r)
	}
}

// cliRejectedScript is a run the API rejected as invalid (the assistant's
// "invalid_request", HTTP 400; built after the shapes of the real samples).
var cliRejectedScript = "stdout " + cliInitLine + "\n" +
	`stdout {"type":"assistant","message":{"id":"00000000-0000-4000-8000-000000000002","model":"<synthetic>","role":"assistant","stop_reason":"stop_sequence","type":"message","content":[{"type":"text","text":"API Error: 400 bad request"}]},"parent_tool_use_id":null,"session_id":"00000000-0000-4000-8000-000000000001","error":"invalid_request","is_api_error_message":true,"api_error_status":400}` + "\n" +
	`stdout {"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error","api_error_status":400,"num_turns":1,"stop_reason":"stop_sequence","total_cost_usd":0,"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0},"modelUsage":{},"permission_denials":[],"result":"API Error: 400 bad request"}` + "\n" +
	"exit 1\n"

// The billing variables: with IgnoreEnvAPIKey the provider's CLI processes
// (the preflight's and the run) go without them; without it a non-empty one
// refuses the CLI before anything is run, naming the variable.
func TestCLIIgnoreEnvAPIKey(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	t.Setenv("ANTHROPIC_API_KEY", "test-not-a-real-key")
	f.configure(func(id string) bool { return id == tc.p.ID }, nil)
	f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)
	if _, err := tc.c.Complete(tc.ctx("haiku", "high"), model.RoleSummary, "s", "u", false); err != nil {
		t.Fatal(err)
	}
	// `claude --version` reads no credential (claudecli.Version has no
	// environment of its own); `auth status` and the run are what count.
	for _, c := range f.calls() {
		if c.Kind != "version" && c.APIKey {
			t.Errorf("%s saw ANTHROPIC_API_KEY", c.Kind)
		}
	}
	if k := f.kinds(); !reflect.DeepEqual(k, []string{"version", "auth", "run"}) {
		t.Fatalf("calls %v", k)
	}
	n := len(f.calls())
	f.configure(nil, nil)
	_, err := tc.c.Complete(tc.ctx("haiku", "high"), model.RoleSummary, "s", "u", false)
	info := mustCode(t, err, CodeCLIWrongBilling, true, "provider", "Sub", "auth_method", "unknown")
	mustWait(t, err, tc.p.ID, model.WaitProviderAuth, time.Time{}, "")
	if vars, _ := info.Params["vars"].([]string); !reflect.DeepEqual(vars, []string{"ANTHROPIC_API_KEY"}) {
		t.Errorf("vars %v", info.Params["vars"])
	}
	x, _ := info.Params["extra"].([]model.ErrorInfo)
	if len(x) != 1 || x[0].Code != CodeCLIBillingVars || !reflect.DeepEqual(x[0].Params["vars"], []string{"ANTHROPIC_API_KEY"}) {
		t.Errorf("extra %+v", x)
	}
	if strings.Contains(err.Error(), "test-not-a-real-key") {
		t.Error("the error holds the variable's value")
	}
	if calls := f.calls()[n:]; len(calls) != 0 {
		t.Fatalf("the CLI was run: %+v", calls)
	}
	// "测试连接" and CLIAuth say the same.
	if r := TestConnection(context.Background(), tc.p, ""); r.OK || testCode(r) != CodeCLIWrongBilling {
		t.Errorf("test connection %+v", r)
	}
	a := CLIAuth(context.Background(), tc.p.ID, true)
	if a.State != CLIAuthWrongBilling || !reflect.DeepEqual(a.BillingVars, []string{"ANTHROPIC_API_KEY"}) || a.Path == "" || a.Version != "" {
		t.Errorf("CLIAuth %+v", a)
	}

	// The official ANTHROPIC_BASE_URL is no billing variable; an empty one is
	// none either.
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_BASE_URL", "https://api.anthropic.com/")
	if _, err := tc.c.Complete(tc.ctx("haiku", "high"), model.RoleSummary, "s", "u", false); err != nil {
		t.Fatal(err)
	}
}

// ---------- failures of a run ----------

// A reached plan limit is a plan-limit error with the reset time the CLI
// gave (none when it gave none): not retried, not a throttle for the pool.
func TestCLIPlanLimit(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.scriptFile("run", "plan-session-limit.txt")
	_, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
	info := mustCode(t, err, CodeCLIPlanLimit, true, "provider", "Sub", "resets_at", "", "reason", "")
	mustWait(t, err, tc.p.ID, model.WaitPlanLimit, time.Time{}, "")
	if len(extraCodes(info)) != 0 {
		t.Errorf("extra %v", extraCodes(info))
	}

	f.scriptFile("run", "rate-limit-rejected.txt")
	_, err = tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
	at := time.Unix(1800003600, 0).UTC().Format(time.RFC3339)
	info = mustCode(t, err, CodeCLIPlanLimit, true, "resets_at", at, "reason", "")
	mustWait(t, err, tc.p.ID, model.WaitPlanLimit, time.Unix(1800003600, 0), "")
	x, _ := info.Params["extra"].([]model.ErrorInfo)
	if len(x) != 1 || x[0].Code != CodeCLIPlanResets || x[0].Params["resets_at"] != at {
		t.Errorf("extra %+v", x)
	}
	if n := len(f.runs()); n != 2 {
		t.Errorf("%d runs: a plan limit was retried", n)
	}
	if len(tc.pool.throttled) != 0 || len(tc.rec.waits) != 0 {
		t.Errorf("throttled %d, waits %v", len(tc.pool.throttled), tc.rec.waits)
	}
	l, _, ok := CLILimits(tc.p.ID)
	if !ok || l.Status != "rejected" {
		t.Errorf("limits %+v %v", l, ok)
	}

	// A reset time that is not after now counts as none: no Until (the
	// scheduler tries again every so often), no param, no sentence.
	old := cliNow
	cliNow = func() time.Time { return time.Unix(1800003600, 0) }
	t.Cleanup(func() { cliNow = old })
	_, err = tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
	info = mustCode(t, err, CodeCLIPlanLimit, true, "resets_at", "", "reason", "")
	mustWait(t, err, tc.p.ID, model.WaitPlanLimit, time.Time{}, "")
	if len(extraCodes(info)) != 0 {
		t.Errorf("extra %v", extraCodes(info))
	}
}

// A run that never got an answer — a plan limit, a sign-in problem found by
// the run, a preflight that refused the CLI — sends no RequestPhase and no
// end event whose outcome says the provider answered (the scheduler's probe
// reads those), and is no request for the usage records.
func TestCLINoAnswerEvents(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(f *fakeCLI)
		code  string
		start bool // a run was started (RequestStart / RequestEnd)
	}{
		{"plan limit", func(f *fakeCLI) { f.scriptFile("run", "plan-session-limit.txt") }, CodeCLIPlanLimit, true},
		{"rejecting limit", func(f *fakeCLI) { f.scriptFile("run", "rate-limit-rejected.txt") }, CodeCLIPlanLimit, true},
		{"login expired", func(f *fakeCLI) { f.scriptFile("run", "login-expired.txt") }, CodeCLISignedOut, true},
		{"signed out at the preflight", func(f *fakeCLI) {
			f.script("auth", "stdout {\"loggedIn\":false,\"authMethod\":\"none\",\"apiProvider\":\"firstParty\"}\nexit 1\n")
		}, CodeCLISignedOut, false},
		{"too old at the preflight", func(f *fakeCLI) { f.script("version", "stdout 2.1.100 (Claude Code)\n") }, CodeCLITooOld, false},
		{"model needs usage credits", func(f *fakeCLI) { f.replay("run", "i-fable-credits-2.1.330.jsonl", 1) }, CodeCLIModelNeedsCredits, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := useFakeCLI(t)
			tc := newCLITestClient(t)
			c.setup(f)
			stats := &sched.StatsRecorder{}
			first := 0
			ctx := WithFirstEventHook(sched.WithStatsSink(tc.ctx("sonnet", "high"), stats), func() { first++ })
			_, err := tc.c.Complete(ctx, model.RoleTranslate, "s", "u", false)
			mustCode(t, err, c.code, true)
			var phases []string
			for _, ev := range stats.Events {
				phases = append(phases, ev.Phase)
				switch {
				case ev.Phase == sched.RequestPhase:
					t.Errorf("RequestPhase %+v", ev)
				case ev.Outcome == model.LLMOutcomeOK || ev.Outcome == model.LLMOutcomeTruncated || ev.Outcome == model.LLMOutcomeRefused:
					t.Errorf("an answered outcome %+v", ev)
				}
			}
			want := []string(nil)
			if c.start {
				want = []string{sched.RequestStart, sched.RequestEnd}
			}
			if !reflect.DeepEqual(phases, want) {
				t.Errorf("events %v, want %v", phases, want)
			}
			if first != 0 {
				t.Errorf("first event hook called %d times", first)
			}
			if n := len(tc.subs()); n != 0 {
				t.Errorf("%d usage records", n)
			}
			tc.noBudget(t)
		})
	}
}

// A throttled run tells the pool and is retried with the backoff; when the
// retries are used up, the HTTP wires' code of its status.
func TestCLIThrottled(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.scriptFile("run-1", "throttled-429.txt")
	f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)
	res, err := tc.c.Complete(tc.ctx("haiku", "high"), model.RoleSummary, "s", "u", false)
	if err != nil || res.Text != "pong" {
		t.Fatalf("Complete = %+v, %v", res, err)
	}
	if len(tc.pool.throttled) != 1 || tc.pool.succeeded != 1 || !reflect.DeepEqual(tc.rec.waits, []time.Duration{2 * time.Second}) {
		t.Errorf("throttled %d succeeded %d waits %v", len(tc.pool.throttled), tc.pool.succeeded, tc.rec.waits)
	}
	recs := tc.records(t)
	if st := recs[2]; st.Event != "start" || st.Attempt != 1 || !strings.Contains(st.Reason, "throttled (http 429)") {
		t.Errorf("second start %+v", st)
	}
	if end := recs[1]; end.Result != "http_error" || end.Status != 429 {
		t.Errorf("first end %+v", end)
	}

	tc.c.Backoff = []time.Duration{time.Millisecond, time.Millisecond}
	f.scriptFile("run-1", "overloaded-529.txt")
	f.scriptFile("run", "overloaded-529.txt")
	n := len(f.runs())
	_, err = tc.c.Complete(tc.ctx("haiku", "high"), model.RoleSummary, "s", "u", false)
	mustCode(t, err, CodeOverloaded, false, "retries", 2)
	if got := len(f.runs()) - n; got != 3 {
		t.Errorf("%d runs, want 3", got)
	}
}

// A crashed run is retried; its stderr reaches the log only redacted.
func TestCLICrashRetried(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.scriptFile("run-1", "crash-stderr.txt")
	f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)
	if _, err := tc.c.Complete(tc.ctx("haiku", "high"), model.RoleSummary, "s", "u", false); err != nil {
		t.Fatal(err)
	}
	if len(f.runs()) != 2 || len(tc.pool.throttled) != 0 {
		t.Errorf("%d runs, %d throttles", len(f.runs()), len(tc.pool.throttled))
	}
	text := tc.logText(t)
	for _, secret := range []string{"FAKEFAKEFAKEFAKE", "fake.token.value", "eyJhbGciOiJub25lIn0"} {
		if strings.Contains(text, secret) {
			t.Errorf("the log holds %q", secret)
		}
	}
	if !strings.Contains(text, "cli_crashed") {
		t.Errorf("no cli_crashed end record:\n%s", text)
	}
}

// A truncated answer is sent once more one effort level lower (its tokens
// count); still truncated, or with no level below, it is the permanent
// ErrTruncated.
func TestCLITruncated(t *testing.T) {
	t.Run("lower effort", func(t *testing.T) {
		f := useFakeCLI(t)
		tc := newCLITestClient(t)
		f.scriptFile("run-1", "truncated.txt")
		f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)
		res, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
		if err != nil || res.Text != "pong" {
			t.Fatalf("Complete = %+v, %v", res, err)
		}
		runs := f.runs()
		if len(runs) != 2 {
			t.Fatalf("%d runs", len(runs))
		}
		for i, want := range []string{"high", "medium"} {
			if v, _ := argValue(runs[i].Args, "--effort"); v != want {
				t.Errorf("run %d: effort %q, want %q", i, v, want)
			}
		}
		subs := tc.subs()
		// the truncated run, priced by the model the CLI resolved "sonnet" to:
		// 300 uncached × 2 + 40 000 1-hour writes × 4 + 32 000 out × 10
		if len(subs) != 2 || subs[0].PromptTokens != 40300 || subs[0].CompletionTokens != 32000 || subs[0].UsageMissing ||
			subs[0].EquivCost == nil || math.Abs(*subs[0].EquivCost-(300*2.0+40_000*4.0+32_000*10.0)/1e6) > 1e-12 ||
			subs[1].PromptTokens != 687 || subs[1].EquivCost == nil {
			t.Errorf("usage %+v", subs)
		}
		tc.noBudget(t)
		if len(tc.rec.waits) != 0 {
			t.Errorf("waited %v", tc.rec.waits)
		}
		recs := tc.records(t)
		if st := recs[2]; st.EffortSent != "medium" || st.Reason != "truncated: effort high -> medium" {
			t.Errorf("second start %+v", st)
		}
		if end := recs[1]; end.Result != "truncated" || end.StopReason != "max_tokens" {
			t.Errorf("first end %+v", end)
		}
	})
	for _, c := range []struct {
		name, effort string
		noRetry      bool
		runs         int
		tried        string
	}{
		{"still truncated", "high", false, 2, "high, medium"},
		{"lowest level", "low", false, 1, "low"},
		{"model default", "", false, 1, "default"},
		{"caller asks for less", "high", true, 1, "high"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := useFakeCLI(t)
			tc := newCLITestClient(t)
			f.scriptFile("run", "truncated.txt")
			ctx := tc.ctx("sonnet", c.effort)
			if c.noRetry {
				ctx = WithNoTruncationRetry(ctx)
			}
			_, err := tc.c.Complete(ctx, model.RoleTranslate, "s", "u", false)
			mustCode(t, err, CodeTruncated, true, "tried", c.tried, "max_tokens", 0, "provider", "Sub", "model", "sonnet")
			if !errors.Is(err, ErrTruncated) || strings.Contains(err.Error(), "CANARY") {
				t.Errorf("error %v", err)
			}
			if n := len(f.runs()); n != c.runs {
				t.Errorf("%d runs, want %d", n, c.runs)
			}
			if subs := tc.subs(); len(subs) != c.runs || subs[0].EquivCost == nil || subs[0].UsageMissing {
				t.Errorf("usage recorded %+v, want %d records", subs, c.runs)
			}
			tc.noBudget(t)
		})
	}
}

// A refusal is the permanent ErrRefusal at once; its tokens count; its text
// is not in the error.
func TestCLIRefusal(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.scriptFile("run", "refusal.txt")
	_, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
	mustCode(t, err, CodeRefusal, true, "provider", "Sub", "model", "sonnet")
	if !errors.Is(err, ErrRefusal) || strings.Contains(err.Error(), "CANARY") {
		t.Errorf("error %v", err)
	}
	if len(f.runs()) != 1 || tc.pool.succeeded != 1 {
		t.Errorf("%d runs, succeeded %d", len(f.runs()), tc.pool.succeeded)
	}
	// 120 uncached × 2 + 3 000 read × 0.10 + 12 out × 10 (claude-sonnet-5-5)
	subs := tc.subs()
	if len(subs) != 1 || subs[0].PromptTokens != 3120 || subs[0].CacheHitTokens != 3000 || subs[0].CompletionTokens != 12 ||
		subs[0].EquivCost == nil || math.Abs(*subs[0].EquivCost-(120*2.0+3_000*0.10+12*10.0)/1e6) > 1e-12 {
		t.Errorf("usage %+v", subs)
	}
	tc.noBudget(t)
	if strings.Contains(tc.logText(t), "CANARY") {
		t.Error("the log holds the refusal's text")
	}
}

// The other permanent failures of a run, and the sign-in and billing ones
// that make the next request check the CLI again.
func TestCLIRunFailures(t *testing.T) {
	auth := model.WaitProviderAuth
	cases := []struct {
		name    string
		setup   func(f *fakeCLI)
		schema  bool // the request carries a JSON Schema (the sample was recorded with one)
		code    string
		kv      []any
		reprobe bool
		wait    string // the scheduler's wait ("" = none)
	}{
		{"bad model", func(f *fakeCLI) { f.replay("run-1", "g-bad-model-2.1.330.jsonl", 1) }, false, CodeCLIBadModel, []any{"model", "sonnet"}, false, ""},
		{"tools offered", func(f *fakeCLI) { f.scriptFile("run-1", "init-tools.txt") }, false, CodeCLIUnexpectedAgent, nil, false, ""},
		// Updating the CLI or LectureFlow, or removing the hook, makes the
		// same request work: the provider_auth wait, not a permanent failure.
		{"unknown option", func(f *fakeCLI) { f.scriptFile("run-1", "unknown-option.txt") }, false, CodeCLIIncompatible, nil, false, auth},
		// The real 2.1.328 stream without its hook events (lines 3–5: init,
		// the synthetic assistant message, the result) ...
		{"not signed in", func(f *fakeCLI) { f.replayLines("run-1", "notloggedin-2.1.328.jsonl", 3, 5, 1) }, true, CodeCLISignedOut, nil, true, auth},
		// ... and as recorded: a SessionStart hook ran, which may have
		// changed the prompt, whatever the result says.
		{"hooks in the stream", func(f *fakeCLI) { f.replay("run-1", "notloggedin-2.1.328.jsonl", 1) }, true, CodeCLIHooksActive, nil, false, auth},
		{"login expired", func(f *fakeCLI) { f.scriptFile("run-1", "login-expired.txt") }, false, CodeCLISignedOut, []any{"expired", true}, true, auth},
		{"api key at init", func(f *fakeCLI) { f.scriptFile("run-1", "wrong-billing-init.txt") }, false, CodeCLIWrongBilling,
			[]any{"auth_method", "ANTHROPIC_API_KEY"}, true, auth},
		{"rejected request", func(f *fakeCLI) { f.script("run-1", cliRejectedScript) }, false, CodeRejected,
			[]any{"status", 400, "model", "sonnet", "retries", 0}, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := useFakeCLI(t)
			tc := newCLITestClient(t)
			c.setup(f)
			f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)
			ctx := tc.ctx("sonnet", "high")
			if c.schema {
				ctx = WithJSONSchema(ctx, `{"type":"object","properties":{"zh":{"type":"string"}},"required":["zh"],"additionalProperties":false}`)
			}
			_, err := tc.c.Complete(ctx, model.RoleTranslate, "s", "u", c.schema)
			mustCode(t, err, c.code, true, append([]any{"provider", "Sub"}, c.kv...)...)
			mustWait(t, err, tc.p.ID, c.wait, time.Time{}, "")
			if n := len(f.runs()); n != 1 {
				t.Errorf("%d runs: retried", n)
			}
			if _, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false); err != nil {
				t.Fatal(err)
			}
			want := []string{"version", "auth", "run", "run"}
			if c.reprobe {
				want = []string{"version", "auth", "run", "version", "auth", "run"}
			}
			if k := f.kinds(); !reflect.DeepEqual(k, want) {
				t.Errorf("calls %v, want %v", k, want)
			}
		})
	}
}

// A run that runs out of its time before its answer began: retried with the
// backoff, or returned at once (not permanent) when the caller asks for less
// (WithNoDeadlineRetry).
func TestCLITimeout(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	old := MaxAttemptTimeout
	MaxAttemptTimeout = 3 * time.Second
	t.Cleanup(func() { MaxAttemptTimeout = old })
	tc.c.Backoff = []time.Duration{time.Millisecond}
	f.script("run", "stdout "+cliInitLine+"\nhang\n")
	_, err := tc.c.Complete(WithNoDeadlineRetry(tc.ctx("sonnet", "high")), model.RoleTranslate, "s", "u", false)
	mustCode(t, err, CodeTimeout, false, "retries", 0)
	if !f.waitRuns(1, 10*time.Second) || len(f.runs()) != 1 {
		t.Errorf("%d runs, want 1", len(f.runs()))
	}
	_, err = tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
	mustCode(t, err, CodeTimeout, false, "retries", 1)
	if !f.waitRuns(3, 10*time.Second) || len(f.runs()) != 3 {
		t.Errorf("%d runs, want 3", len(f.runs()))
	}
	if n := len(tc.subs()); n != 0 {
		t.Errorf("%d usage records for runs that never answered", n)
	}
}

// A run whose answer was still coming when its time ran out (its last
// output within stillStreamingWindow of the timeout): longer than one
// attempt may take, so the permanent llm.time_limit at once, not sent again
// (the HTTP wires' rule); its spent tokens are recorded as missing. One that
// stalled after it began is an ordinary time-out.
func TestCLITimeLimit(t *testing.T) {
	old := MaxAttemptTimeout
	MaxAttemptTimeout = 3 * time.Second
	t.Cleanup(func() { MaxAttemptTimeout = old })

	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	tc.c.Backoff = []time.Duration{time.Millisecond}
	f.script("run", "stdout "+cliInitLine+"\n"+cliMessageStart+"\nticks 100 100ms\n")
	_, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
	mustCode(t, err, CodeTimeLimit, true, "provider", "Sub", "model", "sonnet")
	f.waitRuns(2, 500*time.Millisecond) // a second run would show up by now
	if n := len(f.runs()); n != 1 {
		t.Errorf("%d runs, want 1", n)
	}
	if len(tc.rec.waits) != 0 {
		t.Errorf("backed off %v", tc.rec.waits)
	}
	if subs := tc.subs(); len(subs) != 1 || !subs[0].UsageMissing {
		t.Errorf("usage %+v", subs)
	}
	recs := tc.records(t)
	if last := recs[len(recs)-1]; last.Event != "failed" || !strings.Contains(last.Error, CodeTimeLimit) {
		t.Errorf("last record %+v", last)
	}

	// Stalled after the answer began: llm.timeout (here at once, the caller
	// asks for less). A longer attempt, so that a slow start of the fake does
	// not bring its one stream event near the end.
	MaxAttemptTimeout = 8 * time.Second
	f2 := useFakeCLI(t)
	tc2 := newCLITestClient(t)
	f2.script("run", "stdout "+cliInitLine+"\n"+cliMessageStart+"\nhang\n")
	_, err = tc2.c.Complete(WithNoDeadlineRetry(tc2.ctx("sonnet", "high")), model.RoleTranslate, "s", "u", false)
	mustCode(t, err, CodeTimeout, false, "retries", 0)
}

// Cancelling the request ends the run within a few seconds; ctx.Err() is
// returned and the end record says canceled.
func TestCLICancel(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.script("run", "stdout "+cliInitLine+"\nhang\n")
	ctx, cancel := context.WithCancel(tc.ctx("sonnet", "high"))
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := tc.c.Complete(ctx, model.RoleTranslate, "s", "u", false)
		done <- err
	}()
	if !f.waitRun(30 * time.Second) {
		t.Fatal("the fake did not start")
	}
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Complete did not return after the cancel")
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %s", d)
	}
	recs := tc.records(t)
	if end := recs[len(recs)-1]; end.Event != "end" || end.Result != "canceled" || !end.UsageMissing {
		t.Errorf("last record %+v", end)
	}
}

// ---------- rate limits and paid overage ----------

// Every rate limit state is kept per provider as the CLI sent it.
func TestCLILimitsSnapshot(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	if _, _, ok := CLILimits(tc.p.ID); ok {
		t.Fatal("limits before any request")
	}
	f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)
	before := time.Now()
	if _, err := tc.c.Complete(tc.ctx("haiku", "high"), model.RoleSummary, "s", "u", false); err != nil {
		t.Fatal(err)
	}
	l, at, ok := CLILimits(tc.p.ID)
	if !ok || at.Before(before) || at.After(time.Now()) {
		t.Fatalf("limits %+v at %v (%v)", l, at, ok)
	}
	if l.Status != "allowed" || l.Type != "five_hour" || l.ResetsAt == nil || !l.ResetsAt.Equal(time.Unix(1800000000, 0)) ||
		l.Overage.Status != "rejected" || l.Overage.DisabledReason != "org_level_disabled" || !l.Overage.Known || l.Overage.InUse {
		t.Errorf("limits %+v", l)
	}
	if len(l.Windows) != 2 || l.Windows[0].ID != "five_hour" || l.Windows[1].ID != "seven_day" ||
		l.Windows[0].Utilization == nil || *l.Windows[0].Utilization != 0 {
		t.Fatalf("windows %+v", l.Windows)
	}
	// The snapshot is a copy.
	*l.Windows[0].Utilization = 5
	l.Windows[0].ID = "changed"
	if again, _, _ := CLILimits(tc.p.ID); again.Windows[0].ID != "five_hour" || *again.Windows[0].Utilization != 0 {
		t.Error("the snapshot is shared with the caller")
	}
	if _, _, ok := CLILimits("another"); ok {
		t.Error("limits of another provider")
	}
	if CLIOveragePaused(tc.p.ID) {
		t.Error("paused without overage")
	}
}

// cliRateLimitAt is cliRateLimit with the binding (five-hour) limit
// resetting at the Unix time resets.
func cliRateLimitAt(overageInUse bool, resets int64) string {
	return strings.ReplaceAll(cliRateLimit(overageInUse), "1800000000", strconv.FormatInt(resets, 10))
}

// Paid overage in use: the answer that reported it is returned; the
// provider is paused (a plan-limit error, reason overage, until the binding
// limit's reset, before anything is run) until AllowOverage, a state
// without overage, or InvalidateCLIStatus.
func TestCLIOveragePause(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.script("run-1", cliSuccessScript("first", cliRateLimit(true), cliUsage))
	res, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
	if err != nil || res.Text != "first" {
		t.Fatalf("Complete = %+v, %v", res, err)
	}
	if !CLIOveragePaused(tc.p.ID) {
		t.Fatal("not paused")
	}
	n := len(f.calls())
	_, err = tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
	reset := time.Unix(1800000000, 0)
	info := mustCode(t, err, CodeCLIPlanLimit, true, "provider", "Sub", "reason", "overage", "resets_at", reset.UTC().Format(time.RFC3339))
	mustWait(t, err, tc.p.ID, model.WaitPlanLimit, reset, sched.DetailOverage)
	if !reflect.DeepEqual(extraCodes(info), []string{CodeCLIPlanResets, CodeCLIOverage}) {
		t.Errorf("extra %v", extraCodes(info))
	}
	if len(f.calls()) != n {
		t.Errorf("the CLI was run while paused: %v", f.kinds()[n:])
	}

	// Allowed: it runs; a state without overage lifts the pause.
	f.configure(nil, func(string) bool { return true })
	if CLIOveragePaused(tc.p.ID) {
		t.Error("paused although allowed")
	}
	f.script("run-2", cliSuccessScript("second", cliRateLimit(false), cliUsage))
	if _, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false); err != nil {
		t.Fatal(err)
	}
	f.configure(nil, nil)
	if CLIOveragePaused(tc.p.ID) {
		t.Error("still paused after a state without overage")
	}

	// Paused again; "重新检测" lifts it.
	f.script("run-3", cliSuccessScript("third", cliRateLimit(true), cliUsage))
	if _, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false); err != nil {
		t.Fatal(err)
	}
	if !CLIOveragePaused(tc.p.ID) {
		t.Fatal("not paused again")
	}
	InvalidateCLIStatus()
	if CLIOveragePaused(tc.p.ID) {
		t.Error("InvalidateCLIStatus did not lift the pause")
	}
	// Allowed from the start: never paused.
	f.configure(nil, func(string) bool { return true })
	f.script("run-4", cliSuccessScript("fourth", cliRateLimit(true), cliUsage))
	if _, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false); err != nil {
		t.Fatal(err)
	}
	f.configure(nil, nil)
	if CLIOveragePaused(tc.p.ID) {
		t.Error("paused although overage was allowed when it was reported")
	}
}

// After the binding limit's reset the wire lets one request through (in the
// application: the scheduler's trial after the user's "现在重试"; the
// others still wait, without a time to wait for); paused again until the
// next reset when it still drew on overage, lifted when it did not. A
// let-through request that got no answer leaves the pause, and the next
// request tries again. A pause without a reset time stays until
// "重新检测".
func TestCLIOverageRelease(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	tc.c.Backoff = nil
	var offset time.Duration
	old := cliNow
	cliNow = func() time.Time { return time.Now().Add(offset) }
	t.Cleanup(func() { cliNow = old })
	now := time.Now()
	r1, r2 := now.Add(time.Hour).Unix(), now.Add(6*time.Hour).Unix()
	complete := func() error {
		_, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
		return err
	}
	runs := func() int { return len(f.runs()) }

	f.script("run-1", cliSuccessScript("first", cliRateLimitAt(true, r1), cliUsage))
	if err := complete(); err != nil {
		t.Fatal(err)
	}
	err := complete()
	mustWait(t, err, tc.p.ID, model.WaitPlanLimit, time.Unix(r1, 0), sched.DetailOverage)
	if runs() != 1 {
		t.Fatalf("%d runs while paused", runs())
	}

	// Past the reset: the let-through request gets no answer (it crashed);
	// still paused, and the next one is let through again.
	offset = time.Hour + time.Minute
	f.script("run-2", "stdout "+cliInitLine+"\nexit 3\n")
	mustCode(t, complete(), CodeCLICrashed, false)
	if !CLIOveragePaused(tc.p.ID) {
		t.Fatal("a request without an answer lifted the pause")
	}
	// It still draws on overage: paused again until the next reset.
	f.script("run-3", cliSuccessScript("third", cliRateLimitAt(true, r2), cliUsage))
	if err := complete(); err != nil {
		t.Fatal(err)
	}
	if runs() != 3 || !CLIOveragePaused(tc.p.ID) {
		t.Fatalf("%d runs, paused %v", runs(), CLIOveragePaused(tc.p.ID))
	}
	err = complete()
	mustWait(t, err, tc.p.ID, model.WaitPlanLimit, time.Unix(r2, 0), sched.DetailOverage)
	if runs() != 3 {
		t.Fatalf("%d runs while paused again", runs())
	}

	// While the one let through runs, the others wait for its answer (here,
	// until their context ends): no wait signal, no run.
	offset = 6*time.Hour + time.Minute
	p, _, probe, wait := cliRT.overageGate(tc.p.ID, 0)
	if p || probe == 0 || wait != nil {
		t.Fatalf("after the reset: paused %v, probe %v, wait %v", p, probe, wait)
	}
	wctx, cancel := context.WithTimeout(tc.ctx("sonnet", "high"), 300*time.Millisecond)
	_, err = tc.c.Complete(wctx, model.RoleTranslate, "s", "u", false)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) || runs() != 3 {
		t.Fatalf("a request while another is let through: %v, %d runs", err, runs())
	}
	cliRT.endOverageProbe(tc.p.ID, probe)

	// No overage any more: the pause is lifted.
	f.script("run-4", cliSuccessScript("fourth", cliRateLimitAt(false, now.Add(11*time.Hour).Unix()), cliUsage))
	if err := complete(); err != nil {
		t.Fatal(err)
	}
	if CLIOveragePaused(tc.p.ID) {
		t.Fatal("still paused after a state without overage")
	}
	if err := complete(); err == nil || runs() != 5 {
		// run-5 has no script: the fake crashes, but it ran.
		t.Fatalf("%d runs, %v", runs(), err)
	}

	// A pause without a reset time (the time given has passed) never
	// releases itself.
	f.script("run-6", cliSuccessScript("sixth", cliRateLimitAt(true, now.Unix()), cliUsage))
	if err := complete(); err != nil {
		t.Fatal(err)
	}
	offset = 1000 * time.Hour
	err = complete()
	mustWait(t, err, tc.p.ID, model.WaitPlanLimit, time.Time{}, sched.DetailOverage)
	if runs() != 6 {
		t.Fatalf("%d runs", runs())
	}
}

// ---------- small parts ----------

// The time of one run follows the effort (the HTTP wires' level of about the
// same weight), at least a translate batch's.
func TestCLITimeoutFormula(t *testing.T) {
	c := &HTTPClient{Timeout: DefaultTimeout}
	tg := target{providerID: "p", providerName: "P", ptype: model.ProviderClaudeCLI, model: "sonnet"}
	for effort, budget := range map[string]int{
		"low": ThinkingBudgetLow, "medium": ThinkingBudgetHigh, "high": ThinkingBudgetHigh, "": ThinkingBudgetHigh,
		"xhigh": ThinkingBudgetMax, "max": ThinkingBudgetMax,
	} {
		d, long := c.cliTimeout(tg, model.RoleSummary, effort)
		if want := thinkingTimeout(DefaultTimeout, budget); d != want || long {
			t.Errorf("%q: %s (long %v), want %s", effort, d, long, want)
		}
	}
	tg.batch = 20
	d, _ := c.cliTimeout(tg, model.RoleTranslate, "low")
	if want := c.batchTimeout(tg, model.RoleTranslate, ThinkingBudgetLow); d != want || d <= thinkingTimeout(DefaultTimeout, ThinkingBudgetLow) {
		t.Errorf("translate batch: %s, want %s", d, want)
	}
}

func TestCLISchemaCheck(t *testing.T) {
	if sc, ok := cliSchema(json.RawMessage(" {\"type\": \"object\"} ")); !ok || string(sc) != `{"type":"object"}` {
		t.Errorf("object: %s %v", sc, ok)
	}
	for _, s := range []string{"", "  ", "[]", "\"x\"", "{", `{"a":"` + strings.Repeat("y", cliMaxSchemaBytes) + `"}`} {
		if _, ok := cliSchema(json.RawMessage(s)); ok {
			t.Errorf("%.20q accepted", s)
		}
	}
}

// How a failed run of each kind ends the request: the kinds sent again, the
// permanent ones, the waits; a kind the wire does not know is a permanent
// crash, not sent again.
func TestCLIRunErrorKinds(t *testing.T) {
	resetCLIState()
	t.Cleanup(resetCLIState)
	call := callInfo{role: model.RoleTranslate, provider: "p1", providerName: "Sub", model: "sonnet", effortSent: "high"}
	ready := cliReady{version: "2.1.330", env: []string{"PATH=/x"}}
	for _, k := range []claudecli.Kind{claudecli.KindThrottled, claudecli.KindCrashed, claudecli.KindStartFailed,
		claudecli.KindTimeout, claudecli.KindIdleTimeout, claudecli.KindBadOutput} {
		if err, retry := cliRunError(call, &claudecli.Error{Kind: k, Detail: "d"}, ready, 0); !retry || err != nil {
			t.Errorf("%s: %v, retry %v", k, err, retry)
		}
	}
	// Failed to start, retries used up: llm.cli.crashed, not permanent.
	mustCode(t, cliFinalError(call, &claudecli.Error{Kind: claudecli.KindStartFailed, Detail: "access denied"}, 4),
		CodeCLICrashed, false, "retries", 4, "provider", "Sub")

	err, retry := cliRunError(call, &claudecli.Error{Kind: claudecli.Kind(999), Detail: "new"}, ready, 1)
	if retry {
		t.Error("an unknown kind is sent again")
	}
	mustCode(t, err, CodeCLICrashed, true, "retries", 1)
	mustWait(t, err, "p1", "", time.Time{}, "")

	err, retry = cliRunError(call, &claudecli.Error{Kind: claudecli.KindHooksActive, Detail: "a Claude Code hook ran (event SessionStart)"}, ready, 0)
	if retry {
		t.Error("a run with hooks is sent again")
	}
	mustCode(t, err, CodeCLIHooksActive, true, "provider", "Sub", "role", model.RoleTranslate)
	// removing the hook makes the same request work
	mustWait(t, err, "p1", model.WaitProviderAuth, time.Time{}, "")

	// A CLI that does not answer as expected waits for an update; a request
	// too large for it fails as it is.
	err, retry = cliRunError(call, &claudecli.Error{Kind: claudecli.KindIncompatible, Detail: "unknown option"}, ready, 0)
	if retry {
		t.Error("an incompatible run is sent again")
	}
	mustCode(t, err, CodeCLIIncompatible, true, "provider", "Sub", "version", "2.1.330")
	mustWait(t, err, "p1", model.WaitProviderAuth, time.Time{}, "")
	err, retry = cliRunError(call, &claudecli.Error{Kind: claudecli.KindInputTooLarge, Detail: "too large"}, ready, 0)
	if retry {
		t.Error("a request too large is sent again")
	}
	mustCode(t, err, CodeCLIIncompatible, true)
	mustWait(t, err, "p1", "", time.Time{}, "")
	// A model the plan gives only with paid usage credits: the request's own
	// problem (another model), not a wait for a reset.
	err, retry = cliRunError(call, &claudecli.Error{Kind: claudecli.KindModelNeedsCredits, Detail: "credits_required",
		ResetsAt: func() *time.Time { t := time.Now().Add(7 * 24 * time.Hour); return &t }()}, ready, 0)
	if retry {
		t.Error("a model that needs credits is sent again")
	}
	mustCode(t, err, CodeCLIModelNeedsCredits, true, "role", model.RoleTranslate, "provider", "Sub", "model", "sonnet", "retries", 0)
	mustWait(t, err, "p1", "", time.Time{}, "")
	// The ones a different request would not fix either: permanent, no wait.
	for _, k := range []claudecli.Kind{claudecli.KindUnexpectedAgent, claudecli.KindBadModel, claudecli.KindRefusal} {
		err, retry = cliRunError(call, &claudecli.Error{Kind: k, Detail: "d"}, ready, 0)
		if retry || !sched.IsPermanent(err) {
			t.Errorf("%s: %v, retry %v", k, err, retry)
		}
		mustWait(t, err, "p1", "", time.Time{}, "")
	}

	for status, want := range map[int]int{400: 400, 401: 401, 403: 403, 0: 400, 422: 400} {
		err, retry := cliRunError(call, &claudecli.Error{Kind: claudecli.KindRejected, Status: status, Detail: "invalid_request"}, ready, 2)
		if retry {
			t.Error("a rejected request is sent again")
		}
		mustCode(t, err, CodeRejected, true, "status", want, "retries", 2, "provider", "Sub", "model", "sonnet")
	}

	// Refused at start for a billing variable (Run's own check): the
	// variables of the environment the run got are named.
	ready.env = []string{"PATH=/x", "ANTHROPIC_AUTH_TOKEN=test-not-a-real-token", "ANTHROPIC_BASE_URL=https://api.anthropic.com"}
	err, _ = cliRunError(call, &claudecli.Error{Kind: claudecli.KindWrongBilling,
		Detail: "the environment sets ANTHROPIC_AUTH_TOKEN, which would take the CLI off the subscription"}, ready, 0)
	info := mustCode(t, err, CodeCLIWrongBilling, true, "auth_method", "unknown")
	mustWait(t, err, "p1", model.WaitProviderAuth, time.Time{}, "")
	if !reflect.DeepEqual(info.Params["vars"], []string{"ANTHROPIC_AUTH_TOKEN"}) || !reflect.DeepEqual(extraCodes(info), []string{CodeCLIBillingVars}) {
		t.Errorf("vars %v, extra %v", info.Params["vars"], extraCodes(info))
	}
	// With IgnoreEnvAPIKey the run got none of them.
	ready.ignoreAPIKey = true
	err, _ = cliRunError(call, &claudecli.Error{Kind: claudecli.KindWrongBilling,
		Detail: "the CLI is not using the subscription (apiKeySource apiKeyHelper)"}, ready, 0)
	info = mustCode(t, err, CodeCLIWrongBilling, true, "auth_method", "apiKeyHelper")
	if v, _ := info.Params["vars"].([]string); len(v) != 0 || !reflect.DeepEqual(extraCodes(info), []string{CodeCLIAuthMethod}) {
		t.Errorf("vars %v, extra %v", info.Params["vars"], extraCodes(info))
	}
}

// `claude --version` that cannot be started (the file is not a program):
// the preflight's llm.cli.crashed, not permanent, no wait.
func TestCLIPreflightStartFailed(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	bad := filepath.Join(t.TempDir(), filepath.Base(f.exe))
	if err := os.WriteFile(bad, []byte("not a program\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ConfigureCLI(CLIRuntime{WorkDir: f.work, TempDir: f.temp, PathOverride: func() string { return bad }})
	_, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleSummary, "s", "u", false)
	mustCode(t, err, CodeCLICrashed, false, "provider", "Sub")
	mustWait(t, err, tc.p.ID, "", time.Time{}, "")
	if a := CLIAuth(context.Background(), tc.p.ID, true); a.State != CLIAuthError || testCodeOf(a.Err) != CodeCLICrashed || a.Path == "" {
		t.Errorf("CLIAuth %+v", a)
	}
}

func testCodeOf(err error) string { return infoOf(err).Code }

// CLIAuth: the preflight's result as auth.state, with the executable, its
// version, the plan and the expiry; fresh asks again; no inference; the
// account fields of `claude auth status` go nowhere.
func TestCLIAuth(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.script("auth", `stdout {"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty","subscriptionType":"team",`+
		`"loginExpiresAt":"2099-12-23T05:19:34Z","email":"user@example.invalid","orgId":"00000000-0000-4000-8000-000000000009","orgName":"Example Org"}`+"\n")
	before := time.Now()
	a := CLIAuth(context.Background(), tc.p.ID, false)
	if a.State != CLIAuthSignedIn || a.Err != nil || !samePathFold(a.Path, f.exe) || a.Version != "2.1.330" || a.Plan != "team" ||
		a.ExpiresAt == nil || !a.ExpiresAt.Equal(time.Date(2099, 12, 23, 5, 19, 34, 0, time.UTC)) || a.BillingVars != nil || a.CheckedAt.Before(before) {
		t.Fatalf("CLIAuth %+v", a)
	}
	if s := fmt.Sprintf("%+v %#v", a, a); strings.Contains(s, "example.invalid") || strings.Contains(s, "Example Org") || strings.Contains(s, "000000000009") {
		t.Fatalf("account fields reached CLIAuthInfo: %s", s)
	}
	CLIAuth(context.Background(), tc.p.ID, false) // cached
	CLIAuth(context.Background(), tc.p.ID, true)  // asked again
	if k := f.kinds(); !reflect.DeepEqual(k, []string{"version", "auth", "version", "auth"}) {
		t.Fatalf("calls %v", k)
	}
	for _, c := range []struct {
		version, auth, state, code string
	}{
		{"", "stdout {\"loggedIn\":false,\"authMethod\":\"none\"}\nexit 1\n", CLIAuthNone, CodeCLISignedOut},
		{"", "stdout {\"loggedIn\":true,\"authMethod\":\"claude.ai\",\"loginExpiresAt\":\"2020-01-01T00:00:00Z\"}\n", CLIAuthExpired, CodeCLISignedOut},
		{"", "stdout {\"loggedIn\":true,\"authMethod\":\"oauth_token\"}\n", CLIAuthWrongBilling, CodeCLIWrongBilling},
		{"stdout 2.1.100 (Claude Code)\n", "", CLIAuthNotInstalled, CodeCLITooOld},
		{"stdout Claude Code\n", "", CLIAuthError, CodeCLIIncompatible},
	} {
		os.Remove(filepath.Join(f.dir, "version.txt"))
		os.Remove(filepath.Join(f.dir, "auth.txt"))
		if c.version != "" {
			f.script("version", c.version)
		}
		if c.auth != "" {
			f.script("auth", c.auth)
		}
		a := CLIAuth(context.Background(), tc.p.ID, true)
		if a.State != c.state || testCodeOf(a.Err) != c.code || a.Path == "" {
			t.Errorf("%s: CLIAuth %+v", c.state, a)
		}
		if c.code == CodeCLITooOld && a.Version != "2.1.100" {
			t.Errorf("too old: version %q", a.Version)
		}
		if c.state == CLIAuthExpired && (a.ExpiresAt == nil || a.Plan != "") {
			t.Errorf("expired: %+v", a)
		}
	}
	ConfigureCLI(CLIRuntime{WorkDir: f.work, TempDir: f.temp, PathOverride: func() string { return filepath.Join(t.TempDir(), filepath.Base(f.exe)) }})
	if a := CLIAuth(context.Background(), tc.p.ID, true); a.State != CLIAuthNotInstalled || a.Path != "" || testCodeOf(a.Err) != CodeCLINotInstalled {
		t.Errorf("not installed: %+v", a)
	}
	for _, k := range f.kinds() {
		if k == "run" {
			t.Fatal("CLIAuth ran an inference")
		}
	}
}

// samePathFold: a and b name the same file (links resolved, see realPath).
func samePathFold(a, b string) bool {
	a, b = realPath(a), realPath(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// What a crash left in the working and temporary directories (per-run
// folders, system prompt files, older than an hour) is removed before their
// first run; recent ones (another LectureFlow's) and other files stay.
func TestCLISweepsLeftovers(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)
	leftCwd := filepath.Join(f.work, "lfclaude-cwd-123")
	leftSys := filepath.Join(f.temp, "lfclaude-sys-123.txt")
	recentCwd := filepath.Join(f.work, "lfclaude-cwd-456")
	recentSys := filepath.Join(f.temp, "lfclaude-sys-456.txt")
	other := filepath.Join(f.work, "keep.txt")
	for _, d := range []string{filepath.Join(leftCwd, "sub"), recentCwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{leftSys, recentSys, other} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * time.Hour)
	for _, p := range []string{leftCwd, leftSys, other} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tc.c.Complete(tc.ctx("haiku", "high"), model.RoleSummary, "s", "u", false); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{leftCwd, leftSys} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s was left (%v)", p, err)
		}
	}
	for _, p := range []string{recentCwd, recentSys, other} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was removed: %v", p, err)
		}
	}
}

// An output the CLI's schema check refused (the real 2.1.330 stream,
// --max-turns 1) is an unusable answer: sent again with the backoff like
// any unreadable output, and the tokens of every attempt are counted
// (they were billed).
func TestCLISchemaViolationRetried(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.replay("run-1", "h-schema-violation-turns1-2.1.330.jsonl", 1)
	f.replay("run", "e1-schema-turns1-2.1.330.jsonl", 0)
	schema := `{"type":"object","properties":{"zh":{"type":"string"}},"required":["zh"],"additionalProperties":false}`
	ctx := WithJSONSchema(tc.ctx("haiku", "low"), schema)
	res, err := tc.c.Complete(ctx, model.RoleTranslate, "Translate into Chinese.", "The lecture starts at nine.", true)
	if err != nil || res.Text != `{"zh":"讲座九点开始。"}` {
		t.Fatalf("Complete = %+v, %v", res, err)
	}
	if n := len(f.runs()); n != 2 {
		t.Fatalf("%d runs", n)
	}
	if !reflect.DeepEqual(tc.rec.waits, []time.Duration{2 * time.Second}) || len(tc.pool.throttled) != 0 {
		t.Errorf("waits %v, throttled %d", tc.rec.waits, len(tc.pool.throttled))
	}
	subs := tc.subs()
	if len(subs) != 2 || subs[0].PromptTokens != 1226 || subs[0].CompletionTokens != 51 || subs[0].UsageMissing || subs[0].EquivCost == nil ||
		subs[1].PromptTokens != 1197 || subs[1].EquivCost == nil {
		t.Fatalf("usage %+v", subs)
	}
	tc.noBudget(t)
	recs := tc.records(t)
	if end := recs[1]; end.Event != "end" || end.Result != "cli_bad_output" || end.UsageMissing || end.Usage == nil {
		t.Errorf("first end %+v", end)
	}
	if strings.Contains(tc.logText(t), "does not match required") {
		t.Error("the log holds the schema check's message")
	}

	// Every attempt refused: llm.cli.bad_output, not permanent, each
	// attempt's tokens counted.
	f2 := useFakeCLI(t)
	tc2 := newCLITestClient(t)
	tc2.c.Backoff = []time.Duration{time.Millisecond}
	f2.replay("run", "h-schema-violation-turns1-2.1.330.jsonl", 1)
	_, err = tc2.c.Complete(WithJSONSchema(tc2.ctx("haiku", "low"), schema), model.RoleTranslate, "s", "u", true)
	mustCode(t, err, CodeCLIBadOutput, false, "retries", 1, "provider", "Sub")
	mustWait(t, err, tc2.p.ID, "", time.Time{}, "")
	if len(f2.runs()) != 2 || len(tc2.subs()) != 2 {
		t.Errorf("%d runs, usage %+v", len(f2.runs()), tc2.subs())
	}
	tc2.noBudget(t)
}

// An unreadable answer that was billed is sent again at most
// cliBilledBadOutputRetries times, whatever backoff is left: each attempt
// costs the plan's quota.
func TestCLIBilledBadOutputCapped(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	tc.c.Backoff = []time.Duration{time.Millisecond, 2 * time.Millisecond, 3 * time.Millisecond, 4 * time.Millisecond}
	f.replay("run", "h-schema-violation-turns1-2.1.330.jsonl", 1)
	schema := `{"type":"object","properties":{"zh":{"type":"string"}},"required":["zh"],"additionalProperties":false}`
	_, err := tc.c.Complete(WithJSONSchema(tc.ctx("haiku", "low"), schema), model.RoleTranslate, "s", "u", true)
	mustCode(t, err, CodeCLIBadOutput, false, "retries", 2, "provider", "Sub")
	if n := len(f.runs()); n != 1+cliBilledBadOutputRetries {
		t.Errorf("%d runs, want %d", n, 1+cliBilledBadOutputRetries)
	}
	if !reflect.DeepEqual(tc.rec.waits, []time.Duration{time.Millisecond, 2 * time.Millisecond}) {
		t.Errorf("waits %v", tc.rec.waits)
	}
	if n := len(tc.subs()); n != 3 {
		t.Errorf("%d usage records, want 3", n)
	}

	// An unreadable answer that was not billed keeps the whole backoff.
	f2 := useFakeCLI(t)
	tc2 := newCLITestClient(t)
	tc2.c.Backoff = tc.c.Backoff
	f2.scriptFile("run", "result-bad-type.txt")
	_, err = tc2.c.Complete(tc2.ctx("haiku", "low"), model.RoleTranslate, "s", "u", false)
	mustCode(t, err, CodeCLIBadOutput, false, "retries", 4, "provider", "Sub")
	if n := len(f2.runs()); n != 5 {
		t.Errorf("unbilled: %d runs, want 5", n)
	}
	if n := len(tc2.subs()); n != 0 {
		t.Errorf("unbilled: %d usage records", n)
	}
}

// The environment rules v2 in the preflight: a variable only removed
// (ANTHROPIC_MODEL, CLAUDE_CODE_USE_POWERSHELL_TOOL, a host session's)
// does not refuse the CLI and does not reach it; an unknown ANTHROPIC_*
// name does refuse it, named.
func TestCLIEnvRules(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)
	t.Setenv("ANTHROPIC_MODEL", "claude-other")
	t.Setenv("CLAUDE_CODE_USE_POWERSHELL_TOOL", "1")
	t.Setenv("CLAUDE_CODE_EFFORT_LEVEL", "max")
	if _, err := tc.c.Complete(tc.ctx("haiku", "high"), model.RoleSummary, "s", "u", false); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTHROPIC_SOMETHING_NEW", "1")
	_, err := tc.c.Complete(tc.ctx("haiku", "high"), model.RoleSummary, "s", "u", false)
	info := mustCode(t, err, CodeCLIWrongBilling, true)
	if !reflect.DeepEqual(info.Params["vars"], []string{"ANTHROPIC_SOMETHING_NEW"}) {
		t.Errorf("vars %v", info.Params["vars"])
	}
	if a := CLIAuth(context.Background(), tc.p.ID, true); a.State != CLIAuthWrongBilling || !reflect.DeepEqual(a.BillingVars, []string{"ANTHROPIC_SOMETHING_NEW"}) {
		t.Errorf("CLIAuth %+v", a)
	}
	if k := f.kinds(); !reflect.DeepEqual(k, []string{"version", "auth", "run"}) {
		t.Errorf("calls %v", k)
	}
}

// The status check reads the fields itself and agrees with
// claudecli.Status.Subscription (logged in, claude.ai, first party): the
// same answer whatever Subscription says for a cloud provider or a sign-in
// that is not logged in.
func TestCLIStatusError(t *testing.T) {
	now := time.Now()
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	for _, c := range []struct {
		st   claudecli.Status
		code string
		kv   []any
	}{
		{claudecli.Status{LoggedIn: true, AuthMethod: "claude.ai", APIProvider: "firstParty", Subscription: true, LoginExpiresAt: &future}, "", nil},
		{claudecli.Status{LoggedIn: true, AuthMethod: "claude.ai", Subscription: true}, "", nil},
		{claudecli.Status{LoggedIn: true, AuthMethod: "claude.ai", APIProvider: "vertex", Subscription: true}, CodeCLIWrongBilling, []any{"auth_method", "vertex"}},
		{claudecli.Status{LoggedIn: true, AuthMethod: "claude.ai", APIProvider: "vertex"}, CodeCLIWrongBilling, []any{"auth_method", "vertex"}},
		{claudecli.Status{LoggedIn: true, AuthMethod: "claude.ai", Subscription: true, LoginExpiresAt: &past}, CodeCLISignedOut, []any{"expired", true}},
		{claudecli.Status{AuthMethod: "claude.ai", LoginExpiresAt: &past}, CodeCLISignedOut, []any{"expired", true}},
		{claudecli.Status{AuthMethod: "claude.ai", Subscription: true}, CodeCLISignedOut, []any{"expired", false}},
		{claudecli.Status{AuthMethod: "claude.ai"}, CodeCLISignedOut, []any{"expired", false}},
		{claudecli.Status{AuthMethod: "none"}, CodeCLISignedOut, []any{"expired", false}},
		{claudecli.Status{LoggedIn: true, AuthMethod: "oauth_token", APIProvider: "firstParty"}, CodeCLIWrongBilling, []any{"auth_method", "oauth_token"}},
		{claudecli.Status{LoggedIn: true, AuthMethod: "third_party", APIProvider: "bedrock"}, CodeCLIWrongBilling, []any{"auth_method", "third_party"}},
	} {
		err := cliStatusError("p1", "Sub", c.st, now)
		if c.code == "" {
			if err != nil {
				t.Errorf("%+v: %v", c.st, err)
			}
			continue
		}
		if !isCode(err, c.code, c.kv...) || !sched.IsPermanent(err) {
			t.Errorf("%+v: %v (%+v), want %s %v", c.st, err, infoOf(err), c.code, c.kv)
		}
	}
}

func TestCLIThrottleStatusAndAuthMethod(t *testing.T) {
	// claudecli.Error.Status, not the detail's text.
	for status, want := range map[int]int{529: 529, 503: 503, 500: 500, 429: 429, 0: 429, 404: 429, 600: 429} {
		ce := &claudecli.Error{Kind: claudecli.KindThrottled, Status: status, Detail: "(HTTP 503)"}
		if got := cliThrottleStatus(ce); got != want {
			t.Errorf("status %d: %d, want %d", status, got, want)
		}
	}
	for in, want := range map[string]string{"api_key": "api_key", "": "unknown", "has space": "other", strings.Repeat("a", 41): "other"} {
		if got := cleanAuthMethod(in); got != want {
			t.Errorf("cleanAuthMethod(%q) = %q", in, got)
		}
	}
	if got := runAuthMethod("the CLI is not using the subscription (apiKeySource ANTHROPIC_API_KEY)"); got != "ANTHROPIC_API_KEY" {
		t.Errorf("runAuthMethod = %q", got)
	}
	if got := runAuthMethod("the CLI's API credentials were rejected: it is not using the subscription"); got != "" {
		t.Errorf("runAuthMethod = %q", got)
	}
}

// ---------- round 4: credits, retries, the pool ----------

// A model the plan gives only with paid usage credits (the real 2.1.330
// stream of Fable 5.2 on a Team plan, sanitized): the permanent
// llm.cli.model_needs_credits at once, not a plan limit waiting a week; not
// retried, not a throttle nor a success for the pool, no "answered" event,
// no usage record. Its rate limit event (status rejected, no windows) is not
// kept as the provider's state and does not lift a pause for paid overage.
func TestCLIModelNeedsCredits(t *testing.T) {
	f := useFakeCLI(t)
	allowOverage := false
	f.configure(nil, func(string) bool { return allowOverage })
	tc := newCLITestClient(t)
	tc.c.Backoff = []time.Duration{time.Millisecond, time.Millisecond}
	// First a state of the plan, with paid overage in use: paused.
	f.script("run-1", cliSuccessScript("first", cliRateLimit(true), cliUsage))
	if _, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleSummary, "s", "u", false); err != nil {
		t.Fatal(err)
	}
	if !CLIOveragePaused(tc.p.ID) {
		t.Fatal("not paused")
	}
	allowOverage = true // same login and runtime: the model's response must preserve the previous snapshot
	f.replay("run", "i-fable-credits-2.1.330.jsonl", 1)
	stats := &sched.StatsRecorder{}
	ctx := sched.WithStatsSink(tc.ctx("fable", "high"), stats)
	_, err := tc.c.Complete(ctx, model.RoleTranslate, "s", "u", false)
	info := mustCode(t, err, CodeCLIModelNeedsCredits, true, "provider", "Sub", "model", "fable", "role", model.RoleTranslate, "retries", 0)
	mustWait(t, err, tc.p.ID, "", time.Time{}, "")
	if _, ok := info.Params["resets_at"]; ok {
		t.Errorf("params %v", info.Params)
	}
	if strings.Contains(err.Error(), "claude.ai/admin") {
		t.Errorf("the CLI's message reached the error: %v", err)
	}
	if n := len(f.runs()); n != 2 {
		t.Errorf("%d runs: retried", n)
	}
	if len(tc.pool.throttled) != 0 || tc.pool.succeeded != 1 || len(tc.rec.waits) != 0 {
		t.Errorf("throttled %d, succeeded %d, waits %v", len(tc.pool.throttled), tc.pool.succeeded, tc.rec.waits)
	}
	var phases []string
	for _, ev := range stats.Events {
		phases = append(phases, ev.Phase+":"+ev.Outcome)
	}
	if !reflect.DeepEqual(phases, []string{sched.RequestStart + ":", sched.RequestEnd + ":" + model.LLMOutcomeBadResponse}) {
		t.Errorf("events %v", phases)
	}
	if n := len(tc.subs()); n != 1 {
		t.Errorf("%d usage records, want only the first request's", n)
	}
	l, _, ok := CLILimits(tc.p.ID)
	if !ok || l.Type != "five_hour" || l.Status != "allowed" || l.ErrorCode != "" {
		t.Errorf("the provider's state was replaced: %+v", l)
	}
	allowOverage = false
	if !CLIOveragePaused(tc.p.ID) {
		t.Error("the credits answer lifted the pause for paid overage")
	}
	recs := tc.records(t)
	if last := recs[len(recs)-1]; last.Event != "failed" || !strings.Contains(last.Error, CodeCLIModelNeedsCredits) {
		t.Errorf("last record %+v", last)
	}
}

// slotSink is a stats sink that records each request event's phase with
// the number of API pool slots in use when it came.
type slotSink struct {
	sched.StatsRecorder
	pool *feedbackPool
	mu   sync.Mutex
	log  []string
}

func (s *slotSink) ReportRequest(ev sched.RequestEvent) {
	s.pool.fakePool.mu.Lock()
	n := s.pool.inUse
	s.pool.fakePool.mu.Unlock()
	s.mu.Lock()
	s.log = append(s.log, fmt.Sprintf("%s:%d", ev.Phase, n))
	s.mu.Unlock()
	s.StatsRecorder.ReportRequest(ev)
}

// Every retry is announced (RequestBackoff) before the attempt's slot is
// given back — the truncation retry one effort lower, sent at once, with a
// zero wait — so that the scheduler's trial does not hold it back; the
// slot is given back before the backoff's wait.
func TestCLIRetriesAreAnnounced(t *testing.T) {
	for _, c := range []struct {
		name, first string
		wait        time.Duration
		phase1      bool // the first attempt's answer began
	}{
		{"truncated, one effort lower at once", "truncated.txt", 0, true},
		{"crashed, after the backoff", "crash-stderr.txt", 2 * time.Second, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := useFakeCLI(t)
			tc := newCLITestClient(t)
			tc.c.Backoff = []time.Duration{2 * time.Second}
			var heldInSleep []int
			tc.c.Sleep = func(ctx context.Context, d time.Duration) error {
				tc.pool.fakePool.mu.Lock()
				heldInSleep = append(heldInSleep, tc.pool.inUse)
				tc.pool.fakePool.mu.Unlock()
				return tc.rec.sleep(ctx, d)
			}
			f.scriptFile("run-1", c.first)
			f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)
			sink := &slotSink{pool: tc.pool}
			if _, err := tc.c.Complete(sched.WithStatsSink(tc.ctx("sonnet", "high"), sink), model.RoleTranslate, "s", "u", false); err != nil {
				t.Fatal(err)
			}
			want := []string{sched.RequestStart + ":1"}
			if c.phase1 {
				want = append(want, sched.RequestPhase+":1")
			}
			want = append(want, sched.RequestEnd+":1")
			if c.phase1 {
				// a billed truncation is an answer: its billing is settled
				// before the retry is announced, with the slot still held
				want = append(want, sched.RequestBillingClear+":1")
			}
			want = append(want, sched.RequestBackoff+":1",
				sched.RequestStart+":1", sched.RequestPhase+":1", sched.RequestEnd+":1", sched.RequestBillingClear+":1")
			if !reflect.DeepEqual(sink.log, want) {
				t.Errorf("events %v, want %v", sink.log, want)
			}
			for _, ev := range sink.Events {
				if ev.Phase == sched.RequestBackoff && (ev.RetryIn != c.wait || ev.N != 1) {
					t.Errorf("backoff event %+v", ev)
				}
			}
			if c.wait > 0 && !reflect.DeepEqual(heldInSleep, []int{0}) {
				t.Errorf("slots in use during the backoff: %v", heldInSleep)
			}
			if a, r := tc.pool.counts(); a != 2 || r != 2 {
				t.Errorf("pool acquired %d released %d", a, r)
			}
		})
	}
}

// cliWithRateLimit is a script of internal/claudecli/testdata/scripts with
// a rate limit event added before its result.
func cliWithRateLimit(t *testing.T, file, rateLimit string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "claudecli", "testdata", "scripts", file))
	if err != nil {
		t.Fatal(err)
	}
	s := strings.ReplaceAll(string(b), "\r\n", "\n")
	const result = `stdout {"type":"result"`
	if !strings.Contains(s, result) {
		t.Fatalf("%s has no result", file)
	}
	return strings.Replace(s, result, "stdout "+rateLimit+"\n"+result, 1)
}

// The pause for paid overage is checked again before every retry: an
// attempt whose answer drew on paid overage, or a pause another request set
// during the backoff, ends the request with the overage wait instead of
// another attempt (nor is that attempt announced). The request let through
// after a reset keeps its retries while the pause is unchanged.
func TestCLIOverageStopsRetries(t *testing.T) {
	now := time.Now()
	reset := now.Add(time.Hour).Unix()
	throttled := "stdout " + cliInitLine + "\nstdout " + cliRateLimitAt(true, reset) + "\n" +
		`stdout {"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error","api_error_status":529,"num_turns":1,"stop_reason":"stop_sequence","total_cost_usd":0,"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0},"modelUsage":{},"permission_denials":[],"result":"API Error: 529 overloaded"}` +
		"\nexit 1\n"
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, f *fakeCLI, tc *cliTestClient)
		// backoff: the retry was announced before the pause was seen
		backoff bool
	}{
		{"a truncated answer that drew on overage", func(t *testing.T, f *fakeCLI, tc *cliTestClient) {
			f.script("run-1", cliWithRateLimit(t, "truncated.txt", cliRateLimitAt(true, reset)))
		}, false},
		{"a throttled answer that drew on overage", func(t *testing.T, f *fakeCLI, tc *cliTestClient) {
			f.script("run-1", throttled)
		}, false},
		{"paused by another request during the backoff", func(t *testing.T, f *fakeCLI, tc *cliTestClient) {
			f.scriptFile("run-1", "crash-stderr.txt")
			tc.c.Sleep = func(ctx context.Context, d time.Duration) error {
				noteCLILimits(tc.p.ID, &claudecli.Limits{ResetsAt: func() *time.Time { t := time.Unix(reset, 0); return &t }(),
					Overage: claudecli.Overage{InUse: true, Known: true}})
				return nil
			}
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := useFakeCLI(t)
			tc := newCLITestClient(t)
			tc.c.Backoff = []time.Duration{time.Millisecond, time.Millisecond}
			c.setup(t, f, tc)
			f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)
			stats := &sched.StatsRecorder{}
			_, err := tc.c.Complete(sched.WithStatsSink(tc.ctx("sonnet", "high"), stats), model.RoleTranslate, "s", "u", false)
			mustCode(t, err, CodeCLIPlanLimit, true, "reason", "overage")
			mustWait(t, err, tc.p.ID, model.WaitPlanLimit, time.Unix(reset, 0), sched.DetailOverage)
			if n := len(f.runs()); n != 1 {
				t.Errorf("%d runs after the pause began", n)
			}
			backoffs := 0
			for _, ev := range stats.Events {
				if ev.Phase == sched.RequestBackoff {
					backoffs++
				}
			}
			if (backoffs == 1) != c.backoff || backoffs > 1 {
				t.Errorf("%d backoff events", backoffs)
			}
			if a, r := tc.pool.counts(); a != r {
				t.Errorf("pool acquired %d released %d", a, r)
			}
			recs := tc.records(t)
			if last := recs[len(recs)-1]; last.Event != "failed" || !strings.Contains(last.Error, CodeCLIPlanLimit) {
				t.Errorf("last record %+v", last)
			}
		})
	}

	// The request let through after the reset: a crash of its first attempt
	// (nothing said of overage) is retried; its answer without overage lifts
	// the pause.
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	tc.c.Backoff = []time.Duration{time.Millisecond}
	var offset time.Duration
	old := cliNow
	cliNow = func() time.Time { return time.Now().Add(offset) }
	t.Cleanup(func() { cliNow = old })
	f.script("run-1", cliSuccessScript("first", cliRateLimitAt(true, reset), cliUsage))
	if _, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false); err != nil {
		t.Fatal(err)
	}
	offset = time.Hour + time.Minute
	f.scriptFile("run-2", "crash-stderr.txt")
	f.script("run-3", cliSuccessScript("third", cliRateLimitAt(false, now.Add(6*time.Hour).Unix()), cliUsage))
	if _, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false); err != nil {
		t.Fatal(err)
	}
	if n := len(f.runs()); n != 3 || CLIOveragePaused(tc.p.ID) {
		t.Errorf("%d runs, paused %v", n, CLIOveragePaused(tc.p.ID))
	}
}

// poolRecorder is the application's connection of the wire's recorder to
// the scheduler (cmd: llm.SubscriptionUsage to sched.SubscriptionUsage).
type poolRecorder struct{ p *sched.Pool }

func (r poolRecorder) RecordSubscriptionRequest(ctx context.Context, u SubscriptionUsage) error {
	return r.p.RecordSubscriptionRequest(ctx, sched.SubscriptionUsage{ProviderID: u.ProviderID, At: u.At,
		PromptTokens: u.PromptTokens, CacheHitTokens: u.CacheHitTokens, CompletionTokens: u.CompletionTokens,
		UsageMissing: u.UsageMissing, EquivCost: u.EquivCost, EquivCurrency: u.EquivCurrency})
}

// Through a real sched.Pool: a request of the CLI wire lands in usage_daily
// of its day as a subscription request (requests, tokens, equiv_cost in
// USD), and in the job's stats once; estimated_cost and the daily budget's
// counts are not touched.
func TestCLIUsageThroughThePool(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	pool := sched.NewPoolWithSettings(tc.st, tc.set, sched.PoolOptions{})
	tc.c.SetSubscriptionRecorder(poolRecorder{pool})
	f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)
	stats := &sched.StatsRecorder{}
	before := time.Now()
	if _, err := tc.c.Complete(sched.WithStatsSink(tc.ctx("haiku", "high"), stats), model.RoleSummary, "s", "u", false); err != nil {
		t.Fatal(err)
	}
	after := time.Now()
	ctx := context.Background()
	rows, err := tc.st.ListUsageDaily(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	var got []model.UsageDaily
	for _, r := range rows {
		if r.ProviderID == tc.p.ID {
			got = append(got, r)
		}
	}
	if len(got) != 1 {
		t.Fatalf("usage_daily rows %+v", got)
	}
	r := got[0]
	if day := r.Day; day != before.Format("2006-01-02") && day != after.Format("2006-01-02") {
		t.Errorf("day %s", day)
	}
	want := (2*0.10 + 685*0.20 + 4*0.50) / 1e6
	if r.Requests != 1 || r.PromptTokens != 687 || r.CacheHitTokens != 0 || r.CompletionTokens != 4 || r.EstimatedCost != 0 ||
		r.EquivCost == nil || math.Abs(*r.EquivCost-want) > 1e-12 || r.EquivCurrency != "USD" ||
		r.UsageMissingRequests != 0 || r.EquivUnpricedRequests != 0 {
		t.Errorf("usage_daily %+v (equiv %v)", r, r.EquivCost)
	}
	if stats.Stats.Requests != 1 || stats.Stats.PromptTokens != 687 || stats.Stats.CompletionTokens != 4 || stats.Stats.EstimatedCost != 0 {
		t.Errorf("job stats %+v", stats.Stats)
	}
	u, err := pool.UsageToday(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if u.Unpriced != 0 || u.Requests != 1 {
		t.Errorf("today %+v", u)
	}
	if n, err := settings.UnpricedRequests(ctx, tc.st, tc.p.ID, r.Day); err != nil || n != 0 {
		t.Errorf("the daily budget's unpriced count %d (%v)", n, err)
	}
	tc.noBudget(t)
}
