// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

//go:build realclaude

package llm

// The Claude Code CLI wire against the real, signed-in CLI: four very small
// requests through HTTPClient.Complete — the preflight, the API pool, the
// run, the usage report, the call log — each of a few dozen tokens of the
// subscription. Run by the lead only, on a machine where using the
// subscription is allowed:
//
//	go test -tags realclaude -run TestRealClaudeCLI -count=1 -v -timeout 900s ./internal/llm/
//
// LFLLM_REAL_CLAUDE_MODEL picks the model (default haiku);
// LFLLM_REAL_CLAUDE_PATH the CLI (default: found as the app finds it).
// Skipped when no CLI is found or it is not signed in with a subscription.
// It prints the results (texts cut to 60 characters), the usage records the
// SubscriptionRecorder got (tokens, the API-equivalent cost or 不可用, the
// model ID the CLI resolved the alias to), whether the RequestPhase event
// was sent (the answer began), the rate limit snapshot, CLIAuth's state,
// version and plan, and the call log's field names; no account information
// other than the CLI's path.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

func TestRealClaudeCLI(t *testing.T) {
	mdl := os.Getenv("LFLLM_REAL_CLAUDE_MODEL")
	if mdl == "" {
		mdl = "haiku"
	}
	path := os.Getenv("LFLLM_REAL_CLAUDE_PATH")
	resetCLIState()
	ConfigureCLI(CLIRuntime{WorkDir: t.TempDir(), TempDir: t.TempDir(), PathOverride: func() string { return path }})
	t.Cleanup(func() {
		ConfigureCLI(noCLIRuntime())
		resetCLIState()
	})
	tc := newCLITestClient(t)
	tc.c.Sleep = sleepCtx // real backoff waits against the real service
	var models []string   // the model of each usage record, in order
	var mu sync.Mutex
	cliUsageObserver = func(_ SubscriptionUsage, mdl string) {
		mu.Lock()
		models = append(models, mdl)
		mu.Unlock()
	}
	t.Cleanup(func() { cliUsageObserver = nil })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	a := CLIAuth(ctx, tc.p.ID, true)
	cancel()
	t.Logf("CLIAuth: state %s, version %s, plan %q, path %s, checked %s", a.State, a.Version, a.Plan, a.Path, a.CheckedAt.Format(time.RFC3339))
	switch a.State {
	case CLIAuthSignedIn:
	case CLIAuthNotInstalled:
		t.Skipf("no usable Claude Code CLI: %v", a.Err)
	default:
		t.Skipf("the CLI is not signed in with a subscription (state %s): %v", a.State, a.Err)
	}

	schema := `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`
	cases := []struct {
		name, model, system, user string
		json                      bool
		schema                    string
		wantCode                  string // "" = an answer
	}{
		{"text", mdl, "Reply with the single word pong.", "ping", false, "", ""},
		{"JSON with a schema", mdl, "Answer in JSON.", `Put the word "yes" in the field answer.`, true, schema, ""},
		{"JSON without a schema", mdl, `Answer in JSON with one field "answer".`, `Put the word "yes" in the field answer.`, true, "", ""},
		{"unknown model", "claude-not-a-model-0", "Reply with the single word pong.", "ping", false, "", CodeCLIBadModel},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := WithTarget(context.Background(), model.LLMSnapshot{ProviderID: tc.p.ID, ProviderName: tc.p.Name, Model: c.model})
			if c.schema != "" {
				ctx = WithJSONSchema(ctx, c.schema)
			}
			stats := &sched.StatsRecorder{}
			ctx = sched.WithStatsSink(ctx, stats)
			ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			defer cancel()
			before := len(tc.subs())
			start := time.Now()
			res, err := tc.c.Complete(ctx, model.RoleSummary, c.system, c.user, c.json)
			t.Logf("took %s", time.Since(start).Round(time.Millisecond))
			if c.wantCode != "" {
				if !isCode(err, c.wantCode) {
					t.Errorf("error %v, want %s", err, c.wantCode)
				} else {
					t.Logf("error %s as expected", c.wantCode)
				}
			} else if err != nil {
				t.Errorf("error %v", err)
			} else {
				t.Logf("result: text %q, prompt %d, cache hit %d, completion %d",
					cut(res.Text, 60), res.PromptTokens, res.CacheHitTokens, res.CompletionTokens)
			}
			mu.Lock()
			mdls := append([]string(nil), models...)
			mu.Unlock()
			for i, r := range tc.subs()[before:] {
				cost := "不可用"
				if r.EquivCost != nil {
					cost = strconv.FormatFloat(*r.EquivCost, 'f', 6, 64) + " " + r.EquivCurrency
				}
				mdl := "?"
				if j := before + i; j < len(mdls) {
					mdl = mdls[j]
				}
				t.Logf("usage record: model %q, prompt %d, cache hit %d, completion %d, usage missing %v, equivalent cost %s",
					mdl, r.PromptTokens, r.CacheHitTokens, r.CompletionTokens, r.UsageMissing, cost)
			}
			phase := false
			for _, ev := range stats.Events {
				if ev.Phase == sched.RequestPhase {
					phase = true
				}
			}
			t.Logf("RequestPhase sent: %v (%d request events)", phase, len(stats.Events))
			if l, at, ok := CLILimits(tc.p.ID); ok {
				var wins []string
				for _, w := range l.Windows {
					u := "-"
					if w.Utilization != nil {
						u = strconv.FormatFloat(*w.Utilization, 'f', -1, 64)
					}
					reset := "-"
					if w.ResetsAt != nil {
						reset = w.ResetsAt.Format(time.RFC3339)
					}
					wins = append(wins, w.ID+" "+w.Status+" utilization "+u+" resets "+reset)
				}
				t.Logf("limits (read %s): status %s, type %s, overage %s/%s in use %v (known %v); windows: %s",
					at.Format(time.RFC3339), l.Status, l.Type, l.Overage.Status, l.Overage.DisabledReason, l.Overage.InUse, l.Overage.Known,
					strings.Join(wins, "; "))
			} else {
				t.Log("limits: none reported")
			}
			if keys := lastEndKeys(t, tc.logDir); keys != nil {
				t.Logf("call log end record fields: %s", strings.Join(keys, ", "))
			}
		})
	}
}

// cut returns s cut to n characters.
func cut(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// lastEndKeys are the field names of the call log's last end record.
func lastEndKeys(t *testing.T, dir string) []string {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, callsPrefix+"*"+callLogExt))
	var keys []string
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			var m map[string]json.RawMessage
			if json.Unmarshal([]byte(line), &m) != nil || string(m["event"]) != `"end"` {
				continue
			}
			keys = keys[:0]
			for k := range m {
				keys = append(keys, k)
			}
		}
	}
	sort.Strings(keys)
	return keys
}
