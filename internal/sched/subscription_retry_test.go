// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

// RetryWith keeps the job's accumulated stats when a subscription run is retried on a metered provider.

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"lectureflow/internal/model"
	"lectureflow/internal/settings"
	"lectureflow/internal/state"
)

func TestSubscriptionTokensStayOnAJobRetriedWithAMeteredProvider(t *testing.T) {
	var attempt atomic.Int32
	var e *env
	var subID string
	sum := &fakeStage{name: model.StageSummary, res: ResourceAPI, run: func(ctx context.Context, id string, p func(float64)) error {
		if attempt.Add(1) == 1 {
			equiv := 3.2
			if err := e.s.Pool().RecordSubscriptionRequest(ctx, SubscriptionUsage{ProviderID: subID,
				PromptTokens: 1_000_000, CompletionTokens: 2000, EquivCost: &equiv, EquivCurrency: "USD"}); err != nil {
				return Permanent(err)
			}
			UpdateStats(ctx, func(st *model.JobStats) { st.SubscriptionRequests = 0 }) // stage updates cannot overwrite billing counters
			return Permanent(errors.New("the subscription run stops after one answer"))
		}
		return Permanent(errors.New("the metered provider gives no answer"))
	}}
	e = newEnv(t, nil, allInstant(sum)...)
	name, typ := "claude subscription", model.ProviderClaudeCLI
	sub, err := e.s.set.CreateProvider(e.ctx, settings.ProviderInput{Name: &name, Type: &typ})
	if err != nil {
		t.Fatal(err)
	}
	subID = sub.ID
	metered := e.provider("metered", 4, 2, 0.5, 8)
	usd := "USD"
	if _, err := e.s.set.UpdateProvider(e.ctx, metered.ID, settings.ProviderInput{Currency: &usd}); err != nil {
		t.Fatal(err)
	}
	e.assign(sub.ID, "sonnet", llmStages...)
	l := e.lecture()
	e.start()
	j := e.waitStatus(l.ID, model.StageSummary, model.StatusFailed)
	if j.Stats.PromptTokens != 1_000_000 || j.Stats.Requests != 1 || j.Stats.SubscriptionRequests != 1 || j.Stats.EstimatedCost != 0 || len(j.Stats.CostByCurrency) != 0 || j.Stats.UnpricedRequests != 0 {
		t.Fatalf("precondition: the subscription answer left tokens and no cost: %+v", j.Stats)
	}

	e.assign(metered.ID, "model-b", llmStages...)
	snap := model.MarshalSnapshot(model.LLMSnapshot{ProviderID: metered.ID, ProviderName: metered.Name, Model: "model-b"})
	if err := state.RetryWith(e.ctx, e.st, e.dataDir, model.ScopeLecture, l.ID, model.StageSummary, map[string]string{model.StageSummary: snap}); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the retry's run", 5e9, func() bool { return attempt.Load() >= 2 })
	j = e.waitStatus(l.ID, model.StageSummary, model.StatusFailed)
	got, ok := model.ParseLLMSnapshot(j.ConfigSnapshot)
	stats, _ := json.Marshal(j.Stats)
	t.Logf("after the retry: snapshot provider is the metered one=%v model=%q stats=%s", ok && got.ProviderID == metered.ID, got.Model, stats)
	if !ok || got.ProviderID != metered.ID {
		t.Fatalf("the retry did not move the job to the metered provider: %q", j.ConfigSnapshot)
	}
	if j.Stats.PromptTokens != 1_000_000 || j.Stats.CompletionTokens != 2000 || j.Stats.Requests != 1 || j.Stats.SubscriptionRequests != 1 ||
		j.Stats.EstimatedCost != 0 || len(j.Stats.CostByCurrency) != 0 || len(j.Stats.UnknownCosts) != 0 || j.Stats.UnpricedRequests != 0 {
		t.Fatalf("unexpected stats after retry: %s", stats)
	}
	u, err := e.s.Pool().UsageToday(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(u.CostByCurrency) != 0 && u.CostByCurrency["USD"] != 0 || u.BudgetRequests != 0 {
		t.Errorf("the subscription answer reached the metered ledger: %+v", u)
	}
}

func TestJobStatsCountSubscriptionResponses(t *testing.T) {
	r := &run{}
	ctx := WithStatsSink(context.Background(), r)
	pool := &Pool{}
	for _, u := range []SubscriptionUsage{{PromptTokens: 100}, {UsageMissing: true}} {
		if err := pool.RecordSubscriptionRequest(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	ReportRequestEstimate(ctx, 50, 7, 0, model.RequestEstimate{Priced: true, Amount: 0.25, Currency: "USD"})
	ReportRequestEstimate(ctx, 10, 0, 0, model.RequestEstimate{})
	st, _ := r.statsSnapshot()
	if st.Requests != 4 || st.SubscriptionRequests != 2 || st.UnpricedRequests != 1 || st.PromptTokens != 160 || st.CompletionTokens != 7 || st.EstimatedCost != 0.25 || st.CostByCurrency["USD"] != 0.25 {
		t.Fatalf("mixed responses: %+v", st)
	}
}
