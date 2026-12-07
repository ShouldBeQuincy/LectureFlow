// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

// Reviewer's checks of the p6 billing line, round 2 (CL-A1): the job's
// stats.subscription_requests under concurrent answers, stage updates and
// flushes, and across a restart of the process.

import (
	"context"
	"math"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/settings"
	"lectureflow/internal/state"
)

// reviewR2NoProviderEnv keeps the environment's own provider keys out of
// the test.
func reviewR2NoProviderEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"DEEPSEEK_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY"} {
		t.Setenv(k, "")
	}
}

// reviewR2Providers creates a subscription provider and a metered one in
// USD (2 / 0.5 / 8 per million tokens).
func reviewR2Providers(e *env) (sub, metered model.Provider) {
	e.t.Helper()
	name, typ := "claude subscription", model.ProviderClaudeCLI
	sub, err := e.s.set.CreateProvider(e.ctx, settings.ProviderInput{Name: &name, Type: &typ})
	if err != nil {
		e.t.Fatal(err)
	}
	metered = e.provider("metered", 4, 2, 0.5, 8)
	usd := "USD"
	if _, err := e.s.set.UpdateProvider(e.ctx, metered.ID, settings.ProviderInput{Currency: &usd}); err != nil {
		e.t.Fatal(err)
	}
	return sub, metered
}

// One run gets subscription answers (with and without usage) and metered
// answers (priced and without usage) from several goroutines while the
// stage updates its own stats and the flusher persists them. Every stored
// snapshot is consistent: each answer is in exactly one of the three
// counts, and only the priced metered ones have an amount.
func TestReviewBillR2ConcurrentResponseKinds(t *testing.T) {
	reviewR2NoProviderEnv(t)
	const workers, rounds = 4, 40 // each round: one answer of each of the four kinds
	const amount = 0.2            // 100,000 prompt tokens at US$2 per million
	var e *env
	var subID, metID string
	begin := make(chan struct{})
	var fmu sync.Mutex
	var failed error
	fail := func(err error) {
		fmu.Lock()
		failed = err
		fmu.Unlock()
	}
	sum := &fakeStage{name: model.StageSummary, res: ResourceAPI, run: func(ctx context.Context, id string, p func(float64)) error {
		<-begin
		pool := e.s.Pool()
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for range rounds {
					if err := pool.RecordSubscriptionRequest(ctx, SubscriptionUsage{ProviderID: subID, PromptTokens: 1000, CompletionTokens: 10}); err != nil {
						fail(err)
					}
					if err := pool.RecordSubscriptionRequest(ctx, SubscriptionUsage{ProviderID: subID, UsageMissing: true}); err != nil {
						fail(err)
					}
					est := pool.RecordMeteredRequest(context.WithoutCancel(ctx), metID, "model-b", time.Now(), 100_000, 0, 0, true)
					ReportRequestEstimate(ctx, 100_000, 0, 0, est)
					est = pool.RecordMeteredRequest(context.WithoutCancel(ctx), metID, "model-b", time.Now(), 500, 0, 0, false)
					ReportRequestEstimate(ctx, 500, 0, 0, est)
				}
			})
		}
		wg.Go(func() {
			for i := range 200 {
				// a stage cannot change the billing counters, whatever it writes
				UpdateStats(ctx, func(st *model.JobStats) {
					st.SubscriptionRequests, st.UnpricedRequests, st.Requests, st.CostByCurrency = 99, 99, 99, nil
					st.PromptTermsUsed = i
				})
			}
		})
		wg.Wait()
		fmu.Lock()
		defer fmu.Unlock()
		return Permanent(failed)
	}}
	e = newEnv(t, nil, allInstant(sum)...)
	sub, metered := reviewR2Providers(e)
	subID, metID = sub.ID, metered.ID
	e.assign(metered.ID, "model-b", llmStages...)
	l := e.lecture()
	e.start()
	close(begin)
	check := func(st model.JobStats, final bool) {
		t.Helper()
		priced := int64(math.Round(st.CostByCurrency["USD"] / amount))
		if st.Requests != st.SubscriptionRequests+st.UnpricedRequests+priced || len(st.UnknownCosts) != 0 || len(st.CostByCurrency) > 1 {
			t.Fatalf("inconsistent stored stats (final %t): requests %d = subscription %d + unpriced %d + priced %d? %+v",
				final, st.Requests, st.SubscriptionRequests, st.UnpricedRequests, priced, st)
		}
	}
	// A bound against a run that hangs, not on its speed: every answer is
	// a write to the database, about a second in all on a developer's
	// computer and more than 20 s on a loaded Windows CI runner.
	deadline := time.Now().Add(3 * time.Minute)
	for {
		j := e.lj(l.ID, model.StageSummary)
		check(j.Stats, false)
		if j.Status == model.StatusDone {
			break
		}
		if j.Status == model.StatusFailed || time.Now().After(deadline) {
			t.Fatalf("the run did not finish: %s %v (requests stored so far: %d)", j.Status, j.Error, j.Stats.Requests)
		}
		time.Sleep(2 * time.Millisecond)
	}
	st := e.lj(l.ID, model.StageSummary).Stats
	check(st, true)
	const n = workers * rounds
	if st.Requests != 4*n || st.SubscriptionRequests != 2*n || st.UnpricedRequests != n ||
		st.PromptTokens != n*(1000+100_000+500) || st.CompletionTokens != n*10 || math.Abs(st.CostByCurrency["USD"]-n*amount) > 1e-6 {
		t.Fatalf("lost or mislabelled answers: %+v", st)
	}
	// the metered ledger holds the metered answers only
	u, err := e.s.Pool().UsageToday(e.ctx)
	if err != nil || u.BudgetRequests != 2*n || u.Unpriced != n || math.Abs(u.CostByCurrency["USD"]-n*amount) > 1e-6 {
		t.Fatalf("metered ledger %+v, %v", u, err)
	}
}

// The count is in the stored stats while the job runs, stays through a
// stop and a restart of the process (state.Recover, a new scheduler), and
// the restarted run adds to it.
func TestReviewBillR2MarkerSurvivesRestart(t *testing.T) {
	reviewR2NoProviderEnv(t)
	var e *env
	var subID, metID string
	answered := make(chan struct{})
	first := &fakeStage{name: model.StageSummary, res: ResourceAPI, run: func(ctx context.Context, id string, p func(float64)) error {
		for _, u := range []SubscriptionUsage{{ProviderID: subID, PromptTokens: 1_000_000, CompletionTokens: 2000}, {ProviderID: subID, UsageMissing: true}} {
			if err := e.s.Pool().RecordSubscriptionRequest(ctx, u); err != nil {
				return Permanent(err)
			}
		}
		close(answered)
		<-ctx.Done() // the process stops mid-run
		return ctx.Err()
	}}
	e = newEnv(t, nil, allInstant(first)...)
	sub, metered := reviewR2Providers(e)
	subID, metID = sub.ID, metered.ID
	e.assign(sub.ID, "sonnet", llmStages...)
	l := e.lecture()
	e.start()
	<-answered
	e.waitFor("the running job's stats in the database", 5*time.Second, func() bool {
		j := e.lj(l.ID, model.StageSummary)
		return j.Status == model.StatusRunning && j.Stats.SubscriptionRequests == 2 && j.Stats.Requests == 2
	})
	e.s.Stop()
	if err := state.Recover(e.ctx, e.st, e.dataDir); err != nil {
		t.Fatal(err)
	}
	j := e.lj(l.ID, model.StageSummary)
	recovered := j.Status
	if j.Stats.SubscriptionRequests != 2 || j.Stats.Requests != 2 || j.Stats.PromptTokens != 1_000_000 || len(j.Stats.CostByCurrency) != 0 || j.Stats.UnpricedRequests != 0 {
		t.Fatalf("after the stop and recovery: %s %+v", j.Status, j.Stats)
	}
	// the restarted process: the user moves the stage to the metered provider
	seen := make(chan int64, 4)
	second := &fakeStage{name: model.StageSummary, res: ResourceAPI, run: func(ctx context.Context, id string, p func(float64)) error {
		cur, _ := JobFrom(ctx)
		seen <- cur.Stats.SubscriptionRequests
		est := e.s.Pool().RecordMeteredRequest(context.WithoutCancel(ctx), metID, "model-b", time.Now(), 100_000, 0, 1000, true)
		ReportRequestEstimate(ctx, 100_000, 1000, 0, est)
		if err := e.s.Pool().RecordSubscriptionRequest(ctx, SubscriptionUsage{ProviderID: subID, PromptTokens: 7}); err != nil {
			return Permanent(err)
		}
		return nil
	}}
	e.s = e.newScheduler(allInstant(second)...)
	if j.Status == model.StatusFailed || j.Status == model.StatusCancelled {
		snap := model.MarshalSnapshot(model.LLMSnapshot{ProviderID: metered.ID, ProviderName: metered.Name, Model: "model-b"})
		if err := state.RetryWith(e.ctx, e.st, e.dataDir, model.ScopeLecture, l.ID, model.StageSummary, map[string]string{model.StageSummary: snap}); err != nil {
			t.Fatal(err)
		}
	}
	e.start()
	j = e.waitStatus(l.ID, model.StageSummary, model.StatusDone)
	if got := <-seen; got != 2 {
		t.Fatalf("the restarted run started from subscription_requests %d, want 2", got)
	}
	if j.Stats.SubscriptionRequests != 3 || j.Stats.Requests != 4 || j.Stats.PromptTokens != 1_100_007 || j.Stats.UnpricedRequests != 0 ||
		len(j.Stats.CostByCurrency) != 1 || math.Abs(j.Stats.CostByCurrency["USD"]-0.208) > 1e-9 {
		t.Fatalf("after the restarted run: %+v", j.Stats)
	}
	t.Logf("status after recovery %q; final stats: subscription_requests %d of %d requests, cost %v", recovered, j.Stats.SubscriptionRequests, j.Stats.Requests, j.Stats.CostByCurrency)
}
