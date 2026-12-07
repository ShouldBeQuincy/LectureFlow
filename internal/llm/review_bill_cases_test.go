// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

// Reviewer's cases for the p6 billing line (A-02): synthetic answers of the
// three metered wires with their usage complete, partial or missing. Each
// case sends one Complete through the real client, pool and SQLite ledger
// (reviewRunCase) and returns what the ledger holds.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
)

type reviewDiffCase struct {
	name, wire, body string
}

func reviewSSE(start, delta string, tail ...string) string {
	var b strings.Builder
	msg := `{"id":"m","type":"message","role":"assistant","content":[]` + start + `}`
	fmt.Fprintf(&b, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":%s}\n\n", msg)
	b.WriteString("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
	b.WriteString("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n")
	b.WriteString("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
	if delta != "" {
		fmt.Fprintf(&b, "event: message_delta\ndata: %s\n\n", delta)
	}
	for _, t := range tail {
		b.WriteString(t)
	}
	return b.String()
}

const reviewStop = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

func reviewDiffCases() []reviewDiffCase {
	chat := func(finish, usage string) string {
		return `{"choices":[{"message":{"content":"hello"},"finish_reason":"` + finish + `"}]` + usage + `}`
	}
	msg := func(stop, usage string) string {
		content := `[{"type":"text","text":"hello"}]`
		if stop == "refusal" {
			content = `[]`
		}
		return `{"id":"m","type":"message","role":"assistant","content":` + content + `,"stop_reason":"` + stop + `"` + usage + `}`
	}
	delta := func(stop, usage string) string {
		return `{"type":"message_delta","delta":{"stop_reason":"` + stop + `"}` + usage + `}`
	}
	return []reviewDiffCase{
		// ---- chat completions, usage reported ----
		{"chat/normal", "chat", chat("stop", `,"usage":{"prompt_tokens":1000,"completion_tokens":200,"total_tokens":1200}`)},
		{"chat/cache_hit_deepseek", "chat", chat("stop", `,"usage":{"prompt_tokens":1000,"completion_tokens":200,"prompt_cache_hit_tokens":640,"prompt_cache_miss_tokens":360}`)},
		{"chat/cache_hit_details", "chat", chat("stop", `,"usage":{"prompt_tokens":1000,"completion_tokens":200,"prompt_tokens_details":{"cached_tokens":640}}`)},
		{"chat/reasoning_details", "chat", chat("stop", `,"usage":{"prompt_tokens":1000,"completion_tokens":200,"completion_tokens_details":{"reasoning_tokens":150}}`)},
		{"chat/no_optional_fields", "chat", chat("stop", `,"usage":{"prompt_tokens":7,"completion_tokens":3}`)},
		{"chat/zero", "chat", chat("stop", `,"usage":{"prompt_tokens":0,"completion_tokens":0}`)},
		{"chat/completion_zero", "chat", chat("stop", `,"usage":{"prompt_tokens":1000,"completion_tokens":0}`)},
		{"chat/unknown_fields", "chat", chat("stop", `,"usage":{"prompt_tokens":1000,"completion_tokens":200,"queue_time":0.1,"x":{"y":[1]}}`)},
		{"chat/truncated_usage", "chat", chat("length", `,"usage":{"prompt_tokens":1000,"completion_tokens":50}`)},
		{"chat/filter_usage", "chat", chat("content_filter", `,"usage":{"prompt_tokens":1000,"completion_tokens":5}`)},
		{"chat/resource_usage", "chat", chat("insufficient_system_resource", `,"usage":{"prompt_tokens":1000,"completion_tokens":5}`)},
		// ---- chat completions, usage missing or partial ----
		{"chat/MISSING_no_usage", "chat", chat("stop", ``)},
		{"chat/MISSING_usage_null", "chat", chat("stop", `,"usage":null`)},
		{"chat/MISSING_usage_empty", "chat", chat("stop", `,"usage":{}`)},
		{"chat/MISSING_prompt_only", "chat", chat("stop", `,"usage":{"prompt_tokens":1000}`)},
		{"chat/MISSING_completion_only", "chat", chat("stop", `,"usage":{"completion_tokens":200}`)},
		{"chat/MISSING_null_count", "chat", chat("stop", `,"usage":{"prompt_tokens":null,"completion_tokens":200}`)},
		{"chat/MISSING_total_only", "chat", chat("stop", `,"usage":{"total_tokens":1200}`)},
		{"chat/MISSING_truncated", "chat", chat("length", ``)},
		{"chat/MISSING_resource", "chat", chat("insufficient_system_resource", ``)},
		// ---- Anthropic messages (whole), usage reported ----
		{"messages/normal_cache", "messages", msg("end_turn", `,"usage":{"input_tokens":100,"cache_read_input_tokens":300,"cache_creation_input_tokens":50,"output_tokens":20}`)},
		{"messages/no_cache_fields", "messages", msg("end_turn", `,"usage":{"input_tokens":7,"output_tokens":3}`)},
		{"messages/zero", "messages", msg("end_turn", `,"usage":{"input_tokens":0,"output_tokens":0}`)},
		{"messages/server_tool_fields", "messages", msg("end_turn", `,"usage":{"input_tokens":100,"output_tokens":20,"service_tier":"standard","cache_creation":{"ephemeral_5m_input_tokens":0}}`)},
		{"messages/truncated_usage", "messages", msg("max_tokens", `,"usage":{"input_tokens":100,"output_tokens":4000}`)},
		{"messages/refusal_usage", "messages", msg("refusal", `,"usage":{"input_tokens":50,"output_tokens":3}`)},
		// ---- Anthropic messages (whole), missing or partial ----
		{"messages/MISSING_no_usage", "messages", msg("end_turn", ``)},
		{"messages/MISSING_input_only", "messages", msg("end_turn", `,"usage":{"input_tokens":100}`)},
		{"messages/MISSING_output_only", "messages", msg("end_turn", `,"usage":{"output_tokens":20}`)},
		{"messages/MISSING_cache_only", "messages", msg("end_turn", `,"usage":{"cache_read_input_tokens":300}`)},
		{"messages/MISSING_truncated", "messages", msg("max_tokens", ``)},
		{"messages/MISSING_refusal", "messages", msg("refusal", ``)},
		// ---- Anthropic SSE, usage reported ----
		{"sse/normal_cache", "sse", reviewSSE(`,"usage":{"input_tokens":100,"cache_read_input_tokens":300,"cache_creation_input_tokens":50,"output_tokens":1}`,
			delta("end_turn", `,"usage":{"output_tokens":20}`), reviewStop)},
		{"sse/no_cache_fields", "sse", reviewSSE(`,"usage":{"input_tokens":7,"output_tokens":1}`, delta("end_turn", `,"usage":{"output_tokens":3}`), reviewStop)},
		{"sse/zero", "sse", reviewSSE(`,"usage":{"input_tokens":0,"output_tokens":0}`, delta("end_turn", `,"usage":{"output_tokens":0}`), reviewStop)},
		{"sse/delta_restates_input", "sse", reviewSSE(`,"usage":{"input_tokens":0,"output_tokens":0}`,
			delta("end_turn", `,"usage":{"input_tokens":100,"output_tokens":20,"cache_read_input_tokens":300}`), reviewStop)},
		{"sse/start_input_only_delta_output", "sse", reviewSSE(`,"usage":{"input_tokens":100}`, delta("end_turn", `,"usage":{"output_tokens":20}`), reviewStop)},
		{"sse/all_usage_in_delta", "sse", reviewSSE(``, delta("end_turn", `,"usage":{"input_tokens":100,"output_tokens":20}`), reviewStop)},
		{"sse/truncated_usage", "sse", reviewSSE(`,"usage":{"input_tokens":100,"output_tokens":1}`, delta("max_tokens", `,"usage":{"output_tokens":4000}`), reviewStop)},
		{"sse/refusal_usage", "sse", reviewSSE(`,"usage":{"input_tokens":50,"output_tokens":1}`, delta("refusal", `,"usage":{"output_tokens":3}`), reviewStop)},
		{"sse/cut_after_start_both_counts", "sse", reviewSSE(`,"usage":{"input_tokens":100,"output_tokens":1}`, ``)},
		{"sse/cut_after_delta", "sse", reviewSSE(`,"usage":{"input_tokens":100,"output_tokens":1}`, delta("end_turn", `,"usage":{"output_tokens":20}`))},
		{"sse/error_event_after_start", "sse", reviewSSE(`,"usage":{"input_tokens":100,"output_tokens":1}`, ``,
			"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"x\"}}\n\n")},
		// ---- Anthropic SSE, missing or partial ----
		{"sse/MISSING_no_usage", "sse", reviewSSE(``, delta("end_turn", ``), reviewStop)},
		{"sse/MISSING_start_only_final_absent", "sse", reviewSSE(`,"usage":{"input_tokens":100,"output_tokens":1}`, delta("end_turn", ``), reviewStop)},
		{"sse/MISSING_input_only", "sse", reviewSSE(`,"usage":{"input_tokens":100}`, delta("end_turn", ``), reviewStop)},
		{"sse/MISSING_output_only", "sse", reviewSSE(``, delta("end_turn", `,"usage":{"output_tokens":20}`), reviewStop)},
		{"sse/MISSING_cut_input_only", "sse", reviewSSE(`,"usage":{"input_tokens":100}`, ``)},
		{"sse/MISSING_refusal", "sse", reviewSSE(``, delta("refusal", ``), reviewStop)},
		{"sse/MISSING_truncated", "sse", reviewSSE(``, delta("max_tokens", ``), reviewStop)},
	}
}

type reviewDiffDump struct {
	Case       string
	Err        string
	Text       string
	Res        [3]int64
	Posts      int
	Rows       []model.UsageDaily
	UnpricedKV int64
	Frozen     string
	Today      sched.Usage
	TodayErr   string
	BudgetNote int64
	Estimate   model.RequestEstimate
	Recorded   bool
	Totals     Totals
	JobStats   model.JobStats
	OverBudget bool
}

// reviewRunCase sends one Complete for tc through the real client, pool and
// SQLite ledger of a fresh database and returns what the ledger holds.
func reviewRunCase(t *testing.T, pricing string, tc reviewDiffCase) reviewDiffDump {
	t.Helper()
	name := pricing + "/" + tc.name
	posts := 0
	srv, _ := captureServer(t, func(_ int, w http.ResponseWriter) {
		posts++
		if tc.wire == "sse" {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		fmt.Fprint(w, tc.body)
	})
	ctx := context.Background()
	st, err := db.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetKV(ctx, model.KVSettingsImported, "1"); err != nil {
		t.Fatal(err)
	}
	set, err := settings.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	set.Config().DataDir = t.TempDir()
	ptype, mdl := model.ProviderOpenAI, "sample"
	switch tc.wire {
	case "messages":
		ptype, mdl = model.ProviderAnthropic, "claude-haiku-4-5"
	case "sse":
		ptype, mdl = model.ProviderAnthropic, "claude-sonnet-4-6"
	}
	if (tc.wire == "sse") != Streams(ptype, mdl) {
		t.Fatalf("%s: streamed=%v", mdl, Streams(ptype, mdl))
	}
	p := addProvider(t, set, "Proxy", ptype, srv.URL, "")
	var in settings.ProviderInput
	cny := "CNY"
	switch pricing {
	case "prov_cny":
		in = settings.ProviderInput{Currency: &cny, PriceInput: f64(2), PriceOutput: f64(8), PriceCacheHit: f64(0.5)}
	case "prov_nocurrency":
		in = settings.ProviderInput{PriceInput: f64(2), PriceOutput: f64(8), PriceCacheHit: f64(0.5)}
	case "tariff_usd":
		tf := fmt.Sprintf(`{"timezone":"UTC","models":{"%s":{"input":3,"input_cache_hit":0.3,"output":15,"currency":"USD"}}}`, mdl)
		in = settings.ProviderInput{Currency: &cny, PriceInput: f64(2), PriceOutput: f64(8), PriceCacheHit: f64(0.5), Tariff: &tf}
	}
	if pricing != "noprice" {
		if _, err := set.UpdateProvider(ctx, p.ID, in); err != nil {
			t.Fatal(err)
		}
	}
	setRole(t, set, model.RoleSummary, p.ID, mdl, model.RoleParams{})
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgetsConfirmed: true, DailyBudgets: map[string]float64{"CNY": 0.01, "USD": 0.01}}); err != nil {
		t.Fatal(err)
	}
	pool := sched.NewPoolWithSettings(st, set, sched.PoolOptions{})
	c := NewWithSettings(set, pool, pool, t.TempDir(), nil)
	c.Backoff = nil
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	usage := &Usage{}
	stats := &sched.StatsRecorder{}
	cctx, cancel := context.WithTimeout(WithUsage(sched.WithStatsSink(ctx, stats), usage), 20*time.Second)
	defer cancel()
	res, cerr := c.Complete(cctx, model.RoleSummary, "system", "test", false)
	d := reviewDiffDump{Case: name, Text: res.Text, Res: [3]int64{res.PromptTokens, res.CacheHitTokens, res.CompletionTokens}, Posts: posts}
	switch {
	case cerr == nil:
	case errors.Is(cerr, ErrRefusal):
		d.Err = "refusal"
	case errors.Is(cerr, ErrTruncated):
		d.Err = "truncated"
	default:
		d.Err = "other"
	}
	rows, err := st.ListUsageDaily(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	day := time.Now().Local().Format(time.DateOnly)
	for i := range rows {
		if rows[i].ProviderID == p.ID {
			rows[i].ProviderID = "P"
		}
		if rows[i].Day == day {
			rows[i].Day = "today"
		}
	}
	d.Rows = rows
	if d.UnpricedKV, err = settings.UnpricedRequests(ctx, st, p.ID, day); err != nil {
		t.Fatal(err)
	}
	d.Frozen, _, _ = st.GetKV(ctx, "usage_frozen_cost:"+day+":"+p.ID)
	u, uerr := pool.UsageToday(ctx)
	d.Today = u
	if uerr != nil {
		d.TodayErr = uerr.Error()
	}
	d.BudgetNote = pool.BudgetUnpriced(ctx)
	d.OverBudget = pool.BudgetExceededForModel(ctx, p.ID, mdl)
	d.Estimate, d.Recorded = usage.LastEstimate()
	d.Totals = usage.Totals()
	d.JobStats = stats.Stats
	return d
}

// Reviewer's supplement to TestMeteredUsagePresence (p6 billing line, A-02):
// the billed failures and the partial shapes that test does not reach. Each
// case goes through Complete, the pool and the SQLite ledger (reviewRunCase).
func TestReviewBillUnpricedShapes(t *testing.T) {
	byName := map[string]reviewDiffCase{}
	for _, tc := range reviewDiffCases() {
		byName[tc.name] = tc
	}
	for _, tc := range []struct {
		name               string
		requests           int64
		prompt, hit, compl int64
		priced             bool
		wantCNY            float64 // prov_cny: input 2, cache hit 0.5, output 8 per million
	}{
		// usage missing on a billed failure: counted, never priced
		{"chat/MISSING_truncated", 1, 0, 0, 0, false, 0},
		{"chat/MISSING_resource", 1, 0, 0, 0, false, 0},
		{"messages/MISSING_truncated", 3, 0, 0, 0, false, 0}, // the truncation ladder: three billed answers
		{"messages/MISSING_refusal", 1, 0, 0, 0, false, 0},
		{"sse/MISSING_refusal", 1, 0, 0, 0, false, 0},
		{"sse/MISSING_truncated", 3, 0, 0, 0, false, 0},
		{"sse/MISSING_cut_input_only", 1, 100, 0, 0, false, 0},
		// one count only, either side: the tokens stay, no amount
		{"chat/MISSING_completion_only", 1, 0, 0, 200, false, 0},
		{"chat/MISSING_null_count", 1, 0, 0, 200, false, 0},
		{"messages/MISSING_output_only", 1, 0, 0, 20, false, 0},
		{"messages/MISSING_cache_only", 1, 300, 300, 0, false, 0},
		{"sse/MISSING_output_only", 1, 0, 0, 20, false, 0},
		{"sse/MISSING_start_only_final_absent", 1, 100, 0, 1, false, 0},
		// the same failures with their usage: priced as before
		{"chat/truncated_usage", 1, 1000, 0, 50, true, 0.0024},
		{"chat/resource_usage", 1, 1000, 0, 5, true, 0.00204},
		{"messages/refusal_usage", 1, 50, 0, 3, true, 0.000124},
		{"sse/cut_after_start_both_counts", 1, 100, 0, 1, true, 0.000208},
		// optional fields absent or present: a normal answer stays priced
		{"chat/no_optional_fields", 1, 7, 0, 3, true, 0.000038},
		{"chat/cache_hit_details", 1, 1000, 640, 200, true, 0.00264},
		{"chat/reasoning_details", 1, 1000, 0, 200, true, 0.0036},
		{"messages/no_cache_fields", 1, 7, 0, 3, true, 0.000038},
		{"sse/start_input_only_delta_output", 1, 100, 0, 20, true, 0.00036},
		{"sse/all_usage_in_delta", 1, 100, 0, 20, true, 0.00036},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, ok := byName[tc.name]
			if !ok {
				t.Fatalf("no case %s", tc.name)
			}
			d := reviewRunCase(t, "prov_cny", c)
			u := d.Today
			if u.Requests != tc.requests || u.PromptTokens != tc.prompt || u.CacheHitTokens != tc.hit || u.CompletionTokens != tc.compl {
				t.Fatalf("ledger %+v", u)
			}
			if tc.priced {
				got, has := u.CostByCurrency["CNY"]
				if !has || len(u.CostByCurrency) != 1 || u.Unpriced != 0 || d.UnpricedKV != 0 || d.BudgetNote != 0 || u.EstimatedCost == nil ||
					got < tc.wantCNY-1e-12 || got > tc.wantCNY+1e-12 || !d.Estimate.Priced || d.Estimate.Currency != "CNY" {
					t.Fatalf("want CNY %v priced: usage %+v estimate %+v unpricedKV %d", tc.wantCNY, u, d.Estimate, d.UnpricedKV)
				}
				return
			}
			if len(u.CostByCurrency) != 0 || u.EstimatedCost != nil || u.Unpriced != tc.requests || d.UnpricedKV != tc.requests ||
				d.BudgetNote != tc.requests || d.Estimate.Priced || !d.Recorded || d.Rows[0].EstimatedCost != 0 || d.OverBudget {
				t.Fatalf("want unpriced: usage %+v estimate %+v recorded %t unpricedKV %d note %d row %+v", u, d.Estimate, d.Recorded, d.UnpricedKV, d.BudgetNote, d.Rows[0])
			}
		})
	}
}
