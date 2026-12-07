// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// A retry keeps the job's subscription tokens even when the new snapshot names a metered provider.

import (
	"context"
	"net/http"
	"testing"

	"lectureflow/internal/model"
)

func TestSubscriptionTokensAreNotPricedAsMeteredCostAfterARetry(t *testing.T) {
	e := newEnv(t)
	metered := reviewUSDProvider(t, e) // US$2 / 0.5 / 8 per million tokens
	snapshot := model.MarshalSnapshot(model.LLMSnapshot{ProviderID: metered.ID, ProviderName: metered.Name, Model: "model-b"})
	// One subscription response, before any response from the metered retry.
	j := model.Job{Scope: model.ScopeLecture, Stage: model.StageSummary, Status: model.StatusFailed, ConfigSnapshot: snapshot,
		Stats: model.JobStats{PromptTokens: 1_000_000, CompletionTokens: 2000, Requests: 1, SubscriptionRequests: 1}}
	u := e.srv.usageOf(j)
	if u.EstimatedCost != nil || len(u.CostByCurrency) != 0 {
		cost := 0.0
		if u.EstimatedCost != nil {
			cost = *u.EstimatedCost
		}
		t.Errorf("the subscription's tokens are shown as an estimated cost of %g %s (cost_by_currency %v); nothing metered was recorded for this job",
			cost, u.Currency, u.CostByCurrency)
	}
	var total UsageStats
	addUsage(&total, u)
	if total.EstimatedCost != nil || len(total.CostByCurrency) != 0 {
		t.Errorf("and it is added to the lecture's total: %+v", total)
	}
}

// Exercise the wire views as well as the individual job. Another stage
// already has a priced snapshot, but has received no responses.
func TestLectureRetryCostCoverage(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := reviewUSDProvider(t, e)
	snap := model.MarshalSnapshot(model.LLMSnapshot{ProviderID: p.ID, ProviderName: p.Name, Model: "model-b"})
	l := e.lecture(e.course("Course").ID, "Lecture")
	for _, stage := range []string{model.StageTranslate, model.StageSummary} {
		job, err := e.st.GetCurrentJob(ctx, model.ScopeLecture, l.ID, stage)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.st.SetJobSnapshot(ctx, job.ID, snap); err != nil {
			t.Fatal(err)
		}
	}
	job, err := e.st.GetCurrentJob(ctx, model.ScopeLecture, l.ID, model.StageSummary)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		stats  model.JobStats
		want   float64
		priced bool
	}{
		{"subscription only", model.JobStats{PromptTokens: 1_000_000, Requests: 1, SubscriptionRequests: 1}, 0, false},
		{"subscription usage missing", model.JobStats{Requests: 1, SubscriptionRequests: 1}, 0, false},
		{"subscription and unpriced", model.JobStats{PromptTokens: 1_000_000, Requests: 2, SubscriptionRequests: 1, UnpricedRequests: 1}, 0, false},
		{"subscription and priced", model.JobStats{PromptTokens: 1_000_100, Requests: 2, SubscriptionRequests: 1, CostByCurrency: map[string]float64{"USD": 0.25}}, 0.25, true},
		{"subscription and priced zero", model.JobStats{PromptTokens: 1_000_000, Requests: 2, SubscriptionRequests: 1, CostByCurrency: map[string]float64{"USD": 0}}, 0, true},
		{"legacy tokens", model.JobStats{PromptTokens: 1_000_000, CompletionTokens: 2000, Requests: 1}, 2.016, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := e.st.SetJobStats(ctx, job.ID, tc.stats); err != nil {
				t.Fatal(err)
			}
			var got Lecture
			e.call("GET", "/api/lectures/"+l.ID+"?usage_total=1", nil, http.StatusOK, &got)
			if got.UsageTotal == nil {
				t.Fatal("missing usage_total")
			}
			views := map[string]UsageStats{"lecture": got.Usage, "history": *got.UsageTotal}
			for _, stage := range got.Stages {
				if stage.Stage == model.StageSummary {
					views["stage"] = stage.Stats
				}
			}
			if len(views) != 3 {
				t.Fatal("missing summary stage")
			}
			for name, u := range views {
				if u.PromptTokens != tc.stats.PromptTokens || u.CompletionTokens != tc.stats.CompletionTokens || u.UnpricedRequests != tc.stats.UnpricedRequests || len(u.UnknownCosts) != 0 {
					t.Errorf("%s unexpected usage: %+v", name, u)
				}
				if !tc.priced {
					if u.EstimatedCost != nil || len(u.CostByCurrency) != 0 {
						t.Errorf("%s unexpected amount: %+v", name, u)
					}
				} else if amount, ok := u.CostByCurrency["USD"]; !ok || len(u.CostByCurrency) != 1 || !near(&amount, tc.want) || !near(u.EstimatedCost, tc.want) {
					t.Errorf("%s got %+v, want USD %v", name, u, tc.want)
				}
			}
		})
	}
}
