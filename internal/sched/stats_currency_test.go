// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"testing"

	"lectureflow/internal/model"
)

func TestStatsCurrencySnapshotIsIndependent(t *testing.T) {
	r := &run{stats: model.JobStats{CostByCurrency: map[string]float64{"CNY": 0.3}}}
	snapshot, _ := r.statsSnapshot()
	r.stats.CostByCurrency["CNY"] = 0.8
	if snapshot.CostByCurrency["CNY"] != 0.3 {
		t.Fatalf("flusher snapshot changed with the live run: %+v", snapshot)
	}
	r.Update(func(st *model.JobStats) { st.CostByCurrency["CNY"] = 9 })
	if r.stats.CostByCurrency["CNY"] != 0.8 {
		t.Fatalf("stage changed scheduler-owned costs: %+v", r.stats)
	}
}

func TestOldUnknownCostSurvivesPricedRetry(t *testing.T) {
	r := &run{stats: model.JobStats{EstimatedCost: 0.30}}
	r.addEstimate(1000, 100, 0, model.RequestEstimate{Amount: 0.59, Currency: "USD", Priced: true})
	if r.stats.CostByCurrency["USD"] != 0.59 || len(r.stats.UnknownCosts) != 1 || r.stats.UnknownCosts[0] != 0.30 || r.stats.EstimatedCost != 0 || r.stats.CostCurrency != "" {
		t.Fatalf("legacy amount merged, lost or labelled: %+v", r.stats)
	}
	snapshot, _ := r.statsSnapshot()
	r.stats.UnknownCosts[0] = 1
	if snapshot.UnknownCosts[0] != 0.30 {
		t.Fatalf("snapshot shares unknown amounts with live stats: %+v", snapshot)
	}
}
