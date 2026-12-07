// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
)

func TestMeteredUsagePresence(t *testing.T) {
	for _, wire := range []struct{ name, provider, model string }{
		{"chat", model.ProviderOpenAI, "sample"},
		{"messages", model.ProviderAnthropic, "sample"},
		{"messages_stream", model.ProviderAnthropic, "claude-sonnet-4-6"},
	} {
		for _, tc := range []struct {
			name, input, output   string
			wantInput, wantOutput int64
			priced                bool
		}{
			{"missing", "", "", 0, 0, false},
			{"declined_missing", "", "", 0, 0, false},
			{"reported_zero", "0", "0", 0, 0, true},
			{"partial", "7", "", 7, 0, false},
			{"reported_usage", "7", "3", 7, 3, true},
		} {
			t.Run(wire.name+"/"+tc.name, func(t *testing.T) {
				srv, _ := captureServer(t, func(_ int, w http.ResponseWriter) {
					chatStop, messageStop := "stop", "end_turn"
					if tc.name == "declined_missing" {
						chatStop, messageStop = "content_filter", "refusal"
					}
					switch wire.name {
					case "chat":
						fmt.Fprintf(w, `{"choices":[{"message":{"content":"hello"},"finish_reason":%q}]%s}`, chatStop, usageFragment(t, "prompt_tokens", "completion_tokens", tc.input, tc.output))
					case "messages":
						fmt.Fprintf(w, `{"content":[{"type":"text","text":"hello"}],"stop_reason":%q%s}`, messageStop, usageFragment(t, "input_tokens", "output_tokens", tc.input, tc.output))
					case "messages_stream":
						w.Header().Set("Content-Type", "text/event-stream")
						initialOutput := ""
						if tc.input != "" {
							initialOutput = "0"
						}
						fmt.Fprintf(w, "event: message_start\ndata: "+`{"type":"message_start","message":{"id":"fixture"%s}}`+"\n\n", usageFragment(t, "input_tokens", "output_tokens", tc.input, initialOutput))
						fmt.Fprint(w, "event: content_block_delta\ndata: "+`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`+"\n\n")
						fmt.Fprintf(w, "event: message_delta\ndata: "+`{"type":"message_delta","delta":{"stop_reason":%q}%s}`+"\n\n", messageStop, usageFragment(t, "input_tokens", "output_tokens", "", tc.output))
						fmt.Fprint(w, "event: message_stop\ndata: "+`{"type":"message_stop"}`+"\n\n")
					}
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
				p := addProvider(t, set, "Proxy", wire.provider, srv.URL, "")
				cur := "CNY"
				tf := fmt.Sprintf(`{"timezone":"UTC","models":{"%s":{"input":1,"input_cache_hit":1,"output":1,"currency":"USD"}}}`, wire.model)
				if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{Currency: &cur, PriceInput: f64(1), PriceOutput: f64(1), PriceCacheHit: f64(1), Tariff: &tf}); err != nil {
					t.Fatal(err)
				}
				setRole(t, set, model.RoleSummary, p.ID, wire.model, model.RoleParams{})
				if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgetsConfirmed: true, DailyBudgets: map[string]float64{"USD": 10}}); err != nil {
					t.Fatal(err)
				}
				pool := sched.NewPoolWithSettings(st, set, sched.PoolOptions{})
				c := NewWithSettings(set, pool, pool, t.TempDir(), nil)
				usage := &Usage{}
				res, err := c.Complete(WithUsage(ctx, usage), model.RoleSummary, "system", "test", false)
				if tc.name == "declined_missing" {
					if !errors.Is(err, ErrRefusal) {
						t.Fatalf("want refusal, got %v", err)
					}
				} else if err != nil || res.Text != "hello" {
					t.Fatalf("answer=%+v err=%v", res, err)
				}
				e, recorded := usage.LastEstimate()
				u, err := pool.UsageToday(ctx)
				if err != nil || u.Requests != 1 || u.PromptTokens != tc.wantInput || u.CompletionTokens != tc.wantOutput {
					t.Fatalf("usage=%+v err=%v", u, err)
				}
				if !recorded || e.Priced != tc.priced || (u.EstimatedCost != nil) != tc.priced || (u.Unpriced == 0) != tc.priced {
					t.Fatalf("estimate=%+v recorded=%t usage=%+v want priced=%t", e, recorded, u, tc.priced)
				}
				if tc.priced {
					want := float64(tc.wantInput+tc.wantOutput) / 1e6
					if amount, ok := u.CostByCurrency["USD"]; !ok || amount != want || *u.EstimatedCost != want || pool.BudgetUnpriced(ctx) != 0 {
						t.Fatalf("priced usage=%+v want USD %v", u, want)
					}
				} else {
					if len(u.CostByCurrency) != 0 || pool.BudgetUnpriced(ctx) != 1 {
						t.Fatalf("missing USD usage=%+v budget unpriced=%d", u, pool.BudgetUnpriced(ctx))
					}
					pool.RecordRequest(ctx, p.ID, wire.model, time.Now(), 1_000_000, 0, 0)
					u, err = pool.UsageToday(ctx)
					if err != nil || u.Requests != 2 || u.Unpriced != 1 || u.EstimatedCost == nil || *u.EstimatedCost != 1 || pool.BudgetUnpriced(ctx) != 1 {
						t.Fatalf("partial coverage=%+v err=%v", u, err)
					}
				}
			})
		}
	}
}

func usageFragment(t *testing.T, inputKey, outputKey, input, output string) string {
	fields := map[string]json.Number{}
	if input != "" {
		fields[inputKey] = json.Number(input)
	}
	if output != "" {
		fields[outputKey] = json.Number(output)
	}
	if len(fields) == 0 {
		return ""
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Error(err)
	}
	return `,"usage":` + string(raw)
}
