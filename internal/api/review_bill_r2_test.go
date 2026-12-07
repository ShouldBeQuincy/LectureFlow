// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// Reviewer's end-to-end check of the p6 billing line, round 2 (CL-A1): what a
// lecture's views say it cost when its summary stage got answers from a
// subscription provider, from a metered one, or from both across a retry.
// The stage is run by the real scheduler; its answers are recorded the way
// the wires record them (Pool.RecordSubscriptionRequest; RecordMeteredRequest
// followed by ReportRequestEstimate, as llm's reportUsage does); the retry
// onto the metered provider goes through POST .../stages/summary/retry; the
// views are read with GET /api/lectures/{id}?usage_total=1.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
	"lectureflow/internal/state"
)

const (
	r2SubPrompt, r2SubCompletion = 1_000_000, 2000
	r2MetPrompt, r2MetCompletion = 100_000, 1000
	r2MetCost                    = 0.208 // US$2 and US$8 per million tokens (reviewUSDProvider)
	r2LegacyCost                 = 2.016 // the subscription's tokens at those prices
)

// r2Attempt is one run of the stage: its answers in order — s a subscription
// answer, m a subscription answer without usage, p a metered answer, u a
// metered answer without usage, z a metered answer of no tokens — then
// whether it waits (hold) and how it ends.
type r2Attempt struct {
	provider string // "sub" or "met": the snapshot the attempt runs with
	steps    string
	hold     bool
	fail     bool
}

type r2Stage struct {
	pool     *sched.Pool
	sub, met string
	attempts []r2Attempt
	started  atomic.Int32
	holding  atomic.Int32
	release  chan struct{}
}

func (s *r2Stage) Name() string                 { return model.StageSummary }
func (s *r2Stage) Resource() sched.ResourceKind { return sched.ResourceAPI }
func (s *r2Stage) InputHash(context.Context, string) (string, error) {
	return "", nil
}

func (s *r2Stage) Run(ctx context.Context, _ string, _ func(float64)) error {
	i := int(s.started.Add(1)) - 1
	if i >= len(s.attempts) {
		return sched.Permanent(errors.New("review: an attempt the scenario does not have"))
	}
	a := s.attempts[i]
	for _, k := range a.steps {
		var err error
		switch k {
		case 's':
			equiv := 3.2
			err = s.pool.RecordSubscriptionRequest(ctx, sched.SubscriptionUsage{ProviderID: s.sub,
				PromptTokens: r2SubPrompt, CompletionTokens: r2SubCompletion, EquivCost: &equiv, EquivCurrency: "USD"})
		case 'm':
			err = s.pool.RecordSubscriptionRequest(ctx, sched.SubscriptionUsage{ProviderID: s.sub, UsageMissing: true})
		case 'p', 'u', 'z':
			var pt, ct int64 = r2MetPrompt, r2MetCompletion
			switch k {
			case 'u':
				ct = 0
			case 'z':
				pt, ct = 0, 0
			}
			e := s.pool.RecordMeteredRequest(context.WithoutCancel(ctx), s.met, "model-b", time.Now(), pt, 0, ct, k != 'u')
			sched.ReportRequestEstimate(ctx, pt, ct, 0, e)
		}
		if err != nil {
			return sched.Permanent(err)
		}
	}
	if a.hold {
		s.holding.Store(int32(i + 1))
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if a.fail {
		return sched.Permanent(errors.New("review: the attempt ends here"))
	}
	return nil
}

// r2Want is what the three views (the stage, the lecture, the lecture's
// history) must say: the tokens, the amount (nil: no amount and no currency
// bucket) and the number of unpriced metered answers; marker is the job's
// stats.subscription_requests.
type r2Want struct {
	prompt, completion int64
	cost               *float64
	unpriced           int64
	marker             int64
}

type r2Capture struct {
	Scenario string         `json:"scenario"`
	Point    string         `json:"point"`
	Snapshot string         `json:"snapshot"` // the provider kind of the job's snapshot
	Status   string         `json:"status"`
	JobStats map[string]any `json:"job_stats"` // the billing fields of job.stats as stored
	Stage    UsageStats     `json:"stage"`
	Lecture  UsageStats     `json:"lecture"`
	Total    UsageStats     `json:"total"`
	Ledger   map[string]any `json:"ledger"` // today's metered ledger
	Leaks    bool           `json:"marker_in_response"`
	Raw      string         `json:"raw"` // the response body, for the page probe
}

func r2Cost(v float64) *float64 { return &v }

type r2Env struct {
	*env
	t        *testing.T
	scenario string
	sub, met model.Provider
	stage    *r2Stage
	lecture  Lecture
	out      *[]r2Capture
}

func (r *r2Env) snapshot(kind string) string {
	if kind == "sub" {
		return model.MarshalSnapshot(model.LLMSnapshot{ProviderID: r.sub.ID, ProviderName: r.sub.Name, Model: "sonnet"})
	}
	return model.MarshalSnapshot(model.LLMSnapshot{ProviderID: r.met.ID, ProviderName: r.met.Name, Model: "model-b"})
}

func (r *r2Env) job() model.Job {
	r.t.Helper()
	j, err := r.st.GetCurrentJob(context.Background(), model.ScopeLecture, r.lecture.ID, model.StageSummary)
	if err != nil {
		r.t.Fatal(err)
	}
	return j
}

func (r *r2Env) wait(what string, cond func() bool) {
	r.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			r.t.Fatalf("%s: timed out waiting for %s (job %+v)", r.scenario, what, r.job())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// capture reads the views and checks them against want.
func (r *r2Env) capture(point string, want r2Want, metered, pricedMetered, unpricedMetered int64) {
	r.t.Helper()
	ctx := context.Background()
	res, body := r.do("GET", "/api/lectures/"+r.lecture.ID+"?usage_total=1", nil)
	if res.StatusCode != http.StatusOK {
		r.t.Fatalf("%s %s: GET %d %s", r.scenario, point, res.StatusCode, body)
	}
	var l Lecture
	if err := json.Unmarshal(body, &l); err != nil {
		r.t.Fatal(err)
	}
	if l.UsageTotal == nil {
		r.t.Fatalf("%s %s: no usage_total", r.scenario, point)
	}
	j := r.job()
	stored, err := json.Marshal(j.Stats)
	if err != nil {
		r.t.Fatal(err)
	}
	var all map[string]any
	if err := json.Unmarshal(stored, &all); err != nil {
		r.t.Fatal(err)
	}
	billing := map[string]any{}
	for _, k := range []string{"prompt_tokens", "completion_tokens", "cache_hit_tokens", "requests", "estimated_cost", "cost_currency",
		"cost_by_currency", "unknown_costs", "cost_unpriced_requests", "subscription_requests"} {
		if v, ok := all[k]; ok {
			billing[k] = v
		}
	}
	u, err := r.sc.Pool().UsageToday(ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	snap, _ := model.ParseLLMSnapshot(j.ConfigSnapshot)
	kind := "met"
	if snap.ProviderID == r.sub.ID {
		kind = "sub"
	}
	c := r2Capture{Scenario: r.scenario, Point: point, Snapshot: kind, Status: j.Status, JobStats: billing,
		Stage: stageOf(l.Stages, model.StageSummary).Stats, Lecture: l.Usage, Total: *l.UsageTotal,
		Ledger: map[string]any{"cost_by_currency": u.CostByCurrency, "budget_requests": u.BudgetRequests, "unpriced": u.Unpriced, "requests": u.Requests},
		Leaks:  strings.Contains(string(body), "subscription_requests"), Raw: string(body)}
	*r.out = append(*r.out, c)

	for name, v := range map[string]UsageStats{"stage": c.Stage, "lecture": c.Lecture, "history": c.Total} {
		if v.PromptTokens != want.prompt || v.CompletionTokens != want.completion || v.UnpricedRequests != want.unpriced || len(v.UnknownCosts) != 0 {
			r.t.Errorf("%s %s: %s tokens or unpriced count: %+v, want %+v", r.scenario, point, name, v, want)
		}
		if want.cost == nil {
			if v.EstimatedCost != nil || len(v.CostByCurrency) != 0 || v.Currency != "" {
				amount := 0.0
				if v.EstimatedCost != nil {
					amount = *v.EstimatedCost
				}
				r.t.Errorf("%s %s: %s shows an amount (estimated_cost %v = %g, cost_by_currency %v, currency %q), want none",
					r.scenario, point, name, v.EstimatedCost != nil, amount, v.CostByCurrency, v.Currency)
			}
			continue
		}
		if amount, ok := v.CostByCurrency["USD"]; !ok || len(v.CostByCurrency) != 1 || !near(&amount, *want.cost) || !near(v.EstimatedCost, *want.cost) {
			r.t.Errorf("%s %s: %s amount %+v, want USD %g", r.scenario, point, name, v, *want.cost)
		}
	}
	marker, _ := billing["subscription_requests"].(float64)
	if int64(marker) != want.marker {
		r.t.Errorf("%s %s: stats.subscription_requests %v, want %d (stored %s)", r.scenario, point, billing["subscription_requests"], want.marker, stored)
	}
	// the metered ledger and the daily budget see the metered answers only
	wantLedger := float64(pricedMetered) * r2MetCost
	if got := u.CostByCurrency["USD"]; got < wantLedger-1e-9 || got > wantLedger+1e-9 || u.BudgetRequests != metered || u.Unpriced != unpricedMetered {
		r.t.Errorf("%s %s: ledger %+v, want USD %g over %d metered requests, %d unpriced", r.scenario, point, u, wantLedger, metered, unpricedMetered)
	}
}

// retry moves the failed stage to the provider of the next attempt: onto
// the metered provider as the page does ("换模型重试…"), onto the
// subscription with state.RetryWith (its sign-in is not part of this test).
func (r *r2Env) retry(kind string) {
	r.t.Helper()
	if kind == "met" {
		var lv Lecture
		r.call("POST", "/api/lectures/"+r.lecture.ID+"/stages/summary/retry", ModelChoiceRequest{ModelChoice: model.ModelChoiceManual,
			Manual: &ManualModel{ProviderID: r.met.ID, Model: "model-b"}}, http.StatusOK, &lv)
		return
	}
	if err := state.RetryWith(context.Background(), r.st, r.cfg.DataDir, model.ScopeLecture, r.lecture.ID, model.StageSummary,
		map[string]string{model.StageSummary: r.snapshot("sub")}); err != nil {
		r.t.Fatal(err)
	}
}

func newR2Env(t *testing.T, scenario, first string, attempts []r2Attempt, out *[]r2Capture) *r2Env {
	t.Helper()
	t.Setenv("DEEPSEEK_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	ctx := context.Background()
	e := newEnvWith(t, envConfig{sched: func(o *sched.Options) { o.ScanInterval = 10 * time.Millisecond }})
	r := &r2Env{env: e, t: t, scenario: scenario, out: out}
	r.met = reviewUSDProvider(t, e)
	name, typ := "Claude subscription", model.ProviderClaudeCLI
	sub, err := e.set.CreateProvider(ctx, settings.ProviderInput{Name: &name, Type: &typ})
	if err != nil {
		t.Fatal(err)
	}
	r.sub = sub
	r.stage = &r2Stage{pool: e.sc.Pool(), sub: sub.ID, met: r.met.ID, attempts: attempts, release: make(chan struct{})}
	e.sc.Register(r.stage)
	r.lecture = e.lecture(e.course("Course").ID, "Lecture")
	for _, stage := range []string{model.StageSummary, model.StageRepair, model.StageTranslate} {
		j, err := e.st.GetCurrentJob(ctx, model.ScopeLecture, r.lecture.ID, stage)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.st.SetJobSnapshot(ctx, j.ID, r.snapshot(first)); err != nil {
			t.Fatal(err)
		}
	}
	e.moveJob(model.ScopeLecture, r.lecture.ID, model.StagePrep, model.StatusQueued, model.StatusRunning, model.StatusDone)
	e.moveJob(model.ScopeLecture, r.lecture.ID, model.StageASR, model.StatusQueued, model.StatusRunning, model.StatusDone)
	return r
}

func (r *r2Env) start() {
	r.t.Helper()
	if err := r.sc.Start(context.Background()); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(r.sc.Stop)
}

func TestReviewBillR2RetryCostViews(t *testing.T) {
	sub := r2Want{prompt: r2SubPrompt, completion: r2SubCompletion, marker: 1}
	scenarios := []struct {
		name     string
		attempts []r2Attempt
		want     []r2Want // after each attempt
	}{
		{"subscription only", []r2Attempt{{"sub", "s", false, false}}, []r2Want{sub}},
		{"subscription only, usage missing", []r2Attempt{{"sub", "m", false, false}}, []r2Want{{marker: 1}}},
		{"subscription twice, one without usage", []r2Attempt{{"sub", "sm", false, false}}, []r2Want{{prompt: r2SubPrompt, completion: r2SubCompletion, marker: 2}}},
		{"metered only", []r2Attempt{{"met", "pp", false, false}},
			[]r2Want{{prompt: 2 * r2MetPrompt, completion: 2 * r2MetCompletion, cost: r2Cost(2 * r2MetCost)}}},
		{"metered only, usage missing", []r2Attempt{{"met", "u", false, false}}, []r2Want{{prompt: r2MetPrompt, unpriced: 1}}},
		{"metered only, priced zero", []r2Attempt{{"met", "z", false, false}}, []r2Want{{cost: r2Cost(0)}}},
		{"metered priced and unpriced", []r2Attempt{{"met", "pu", false, false}},
			[]r2Want{{prompt: 2 * r2MetPrompt, completion: r2MetCompletion, cost: r2Cost(r2MetCost), unpriced: 1}}},
		// CL-A1: the retry waits, then ends without an answer of the metered provider
		{"subscription, then metered retry without an answer", []r2Attempt{{"sub", "s", false, true}, {"met", "", true, true}}, []r2Want{sub, sub}},
		{"subscription, then metered retry priced", []r2Attempt{{"sub", "s", false, true}, {"met", "p", true, false}},
			[]r2Want{sub, {prompt: r2SubPrompt + r2MetPrompt, completion: r2SubCompletion + r2MetCompletion, cost: r2Cost(r2MetCost), marker: 1}}},
		{"subscription, then metered retry priced zero", []r2Attempt{{"sub", "s", false, true}, {"met", "z", false, false}},
			[]r2Want{sub, {prompt: r2SubPrompt, completion: r2SubCompletion, cost: r2Cost(0), marker: 1}}},
		{"subscription, then metered retry without usage", []r2Attempt{{"sub", "s", false, true}, {"met", "u", false, false}},
			[]r2Want{sub, {prompt: r2SubPrompt + r2MetPrompt, completion: r2SubCompletion, unpriced: 1, marker: 1}}},
		{"metered, then subscription retry", []r2Attempt{{"met", "p", false, true}, {"sub", "s", true, false}},
			[]r2Want{{prompt: r2MetPrompt, completion: r2MetCompletion, cost: r2Cost(r2MetCost)},
				{prompt: r2SubPrompt + r2MetPrompt, completion: r2SubCompletion + r2MetCompletion, cost: r2Cost(r2MetCost), marker: 1}}},
		{"metered without usage, then subscription retry", []r2Attempt{{"met", "u", false, true}, {"sub", "s", false, false}},
			[]r2Want{{prompt: r2MetPrompt, unpriced: 1}, {prompt: r2SubPrompt + r2MetPrompt, completion: r2SubCompletion, unpriced: 1, marker: 1}}},
		{"subscription, metered, subscription again", []r2Attempt{{"sub", "s", false, true}, {"met", "p", false, true}, {"sub", "m", false, false}},
			[]r2Want{sub, {prompt: r2SubPrompt + r2MetPrompt, completion: r2SubCompletion + r2MetCompletion, cost: r2Cost(r2MetCost), marker: 1},
				{prompt: r2SubPrompt + r2MetPrompt, completion: r2SubCompletion + r2MetCompletion, cost: r2Cost(r2MetCost), marker: 2}}},
	}
	var out []r2Capture
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			r := newR2Env(t, sc.name, sc.attempts[0].provider, sc.attempts, &out)
			r.start()
			var metered, priced, unpriced int64
			prev := r2Want{}
			for i, a := range sc.attempts {
				if i > 0 {
					r.retry(a.provider)
				}
				if a.hold {
					// the answers of this attempt are in; the run has not ended
					r.wait("the attempt to hold", func() bool { return int(r.stage.holding.Load()) == i+1 })
				}
				for _, k := range a.steps {
					switch k {
					case 'p', 'z':
						metered++
						if k == 'p' {
							priced++
						}
					case 'u':
						metered++
						unpriced++
					}
				}
				if a.hold {
					if a.steps == "" {
						// nothing new yet: what the page shows while the retry waits
						r.capture("attempt "+string(rune('1'+i))+" running, no answer yet", prev, metered, priced, unpriced)
					} else {
						// the flusher has to persist the answers of the running job
						r.wait("the running job's stats", func() bool {
							return r.job().Stats.Requests > 0 && r.job().Status == model.StatusRunning && statsReached(r.job().Stats, sc.want[i])
						})
						r.capture("attempt "+string(rune('1'+i))+" running, answers in", sc.want[i], metered, priced, unpriced)
					}
					r.stage.release <- struct{}{}
				}
				end := model.StatusDone
				if a.fail {
					end = model.StatusFailed
				}
				r.wait("attempt to end as "+end, func() bool { j := r.job(); return j.Status == end && int(r.stage.started.Load()) == i+1 })
				r.capture("attempt "+string(rune('1'+i))+" "+end, sc.want[i], metered, priced, unpriced)
				prev = sc.want[i]
			}
		})
	}
	r2Dump(t, out)
}

func statsReached(st model.JobStats, w r2Want) bool {
	return st.PromptTokens == w.prompt && st.CompletionTokens == w.completion
}

// Jobs that never ran under the scheduler: what an older version left
// (tokens, or a scalar amount, without the newer fields), and a lecture
// nothing has been asked for yet.
func TestReviewBillR2StoredStatsViews(t *testing.T) {
	var out []r2Capture
	for _, tc := range []struct {
		name  string
		stats string // job.stats as stored; "" leaves the launched lecture as it is
		want  r2Want
	}{
		// an older version's job: tokens and requests only → the fallback at today's prices stays (CL-A2)
		{"old job, tokens only", `{"prompt_tokens":1000000,"completion_tokens":2000,"requests":1}`,
			r2Want{prompt: r2SubPrompt, completion: r2SubCompletion, cost: r2Cost(r2LegacyCost)}},
		{"old job, tokens without a request count", `{"prompt_tokens":1000000,"completion_tokens":2000}`,
			r2Want{prompt: r2SubPrompt, completion: r2SubCompletion, cost: r2Cost(r2LegacyCost)}},
		// an older version's scalar amount with its currency
		{"old job, scalar amount", `{"prompt_tokens":5000,"completion_tokens":100,"requests":3,"estimated_cost":0.59,"cost_currency":"USD"}`,
			r2Want{prompt: 5000, completion: 100, cost: r2Cost(0.59)}},
		// the marker with a recorded amount: the amount is shown
		{"marker and a recorded amount", `{"prompt_tokens":1000100,"requests":2,"subscription_requests":1,"cost_by_currency":{"USD":0.25}}`,
			r2Want{prompt: 1000100, cost: r2Cost(0.25), marker: 1}},
		{"marker and an old scalar amount", `{"prompt_tokens":1000100,"requests":2,"subscription_requests":1,"estimated_cost":0.25,"cost_currency":"USD"}`,
			r2Want{prompt: 1000100, cost: r2Cost(0.25), marker: 1}},
		// the marker alone: no amount, whatever the snapshot's prices
		{"marker alone", `{"prompt_tokens":1000000,"completion_tokens":2000,"requests":1,"subscription_requests":1}`,
			r2Want{prompt: r2SubPrompt, completion: r2SubCompletion, marker: 1}},
		// nothing asked yet: no tokens, and no amount of 0 either
		{"launched, nothing asked yet", "", r2Want{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newR2Env(t, tc.name, "met", nil, &out) // the scheduler is not started
			if tc.stats != "" {
				var st model.JobStats
				if err := json.Unmarshal([]byte(tc.stats), &st); err != nil {
					t.Fatal(err)
				}
				j := r.moveJob(model.ScopeLecture, r.lecture.ID, model.StageSummary, model.StatusQueued, model.StatusRunning, model.StatusFailed)
				if err := r.st.SetJobStats(context.Background(), j.ID, st); err != nil {
					t.Fatal(err)
				}
			}
			r.capture("stored", tc.want, 0, 0, 0)
		})
	}
	r2Dump(t, out)
}

// The lecture's other LLM stages wait on a provider priced in another
// currency. A stage that has asked nothing adds no amount of 0 in that
// currency to the lecture's sums: the one recorded amount stays a single
// amount in its own currency.
func TestReviewBillR2SiblingStageInAnotherCurrency(t *testing.T) {
	var out []r2Capture
	r := newR2Env(t, "sibling stages on a provider in another currency", "met", nil, &out) // the scheduler is not started
	ctx := context.Background()
	name, typ, url, key := "Other", model.ProviderOpenAI, "http://127.0.0.1:1", "synthetic-test-key"
	in := settingsPrices(1, 0.2, 2, "CNY")
	in.Name, in.Type, in.BaseURL, in.APIKey = &name, &typ, &url, &key
	other, err := r.set.CreateProvider(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	snap := model.MarshalSnapshot(model.LLMSnapshot{ProviderID: other.ID, ProviderName: other.Name, Model: "model-c"})
	for _, stage := range []string{model.StageRepair, model.StageTranslate} {
		j, err := r.st.GetCurrentJob(ctx, model.ScopeLecture, r.lecture.ID, stage)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.st.SetJobSnapshot(ctx, j.ID, snap); err != nil {
			t.Fatal(err)
		}
	}
	j := r.moveJob(model.ScopeLecture, r.lecture.ID, model.StageSummary, model.StatusQueued, model.StatusRunning, model.StatusFailed)
	st := model.JobStats{PromptTokens: r2MetPrompt, CompletionTokens: r2MetCompletion, Requests: 1, CostByCurrency: map[string]float64{"USD": r2MetCost}}
	if err := r.st.SetJobStats(ctx, j.ID, st); err != nil {
		t.Fatal(err)
	}
	r.capture("stored", r2Want{prompt: r2MetPrompt, completion: r2MetCompletion, cost: r2Cost(r2MetCost)}, 0, 0, 0)
	r2Dump(t, out)
}

// r2Dump writes the captures for the comparison with the round-1 tree and
// the page probe (REVIEW_BILL_R2_DUMP names a directory).
func r2Dump(t *testing.T, out []r2Capture) {
	t.Helper()
	dir := os.Getenv("REVIEW_BILL_R2_DUMP")
	if dir == "" {
		return
	}
	b, err := json.MarshalIndent(out, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name()) + ".json"
	if err := os.WriteFile(filepath.Join(dir, name), append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}
