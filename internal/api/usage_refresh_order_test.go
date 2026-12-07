// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"context"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/resources"
)

type g3rUsageSource func() model.PlanUsage

func (f g3rUsageSource) Usage(context.Context) (model.PlanUsage, error) { return f(), nil }

// Only one provider is involved. The passive percentage is sampled when its
// receiver is bound; like a normal passive report, FetchedAt is the time of
// delivery. The manual read and the resource panel both use the real cache.
func TestG3rManualRefreshUsageOrder(t *testing.T) {
	for _, tc := range []struct {
		name          string
		beforeRefresh bool
		newGeneration bool
	}{
		{name: "g1_before_refresh", beforeRefresh: true},
		{name: "g1_after_refresh"},
		{name: "g1_after_g2_refresh", newGeneration: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := model.Provider{ID: "fixture", Type: model.ProviderCodexCompat, BalanceAPI: model.BalanceNone}
			now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			reset := now.Add(5 * time.Hour)
			sample := func(percent float64) model.PlanUsage {
				return model.PlanUsage{Available: true, FetchedAt: now, Windows: []model.PlanWindow{
					{ID: "primary", UsedPercent: &percent, ResetsAt: &reset},
				}}
			}
			calls := 0
			source := g3rUsageSource(func() model.PlanUsage {
				calls++
				if calls == 1 {
					return sample(39)
				}
				return sample(73)
			})
			cache := planusage.New(planusage.Options{Now: func() time.Time { return now }, Sources: map[string]planusage.SourceFunc{
				model.AuthOAuthCodex: func(p model.Provider) (planusage.Source, bool) { return source, p.ID == "fixture" },
			}})
			t.Cleanup(cache.Close)
			srv := &Server{usage: cache}
			panel := resources.New(resources.Deps{
				Providers:   func() []model.Provider { return []model.Provider{p} },
				PlanUsage:   cache.Get,
				HasNVIDIA:   func(context.Context) (bool, error) { return false, nil },
				SystemStats: func() resources.System { return resources.System{} },
				Now:         func() time.Time { return now },
			})
			t.Cleanup(panel.Stop)
			check := func(stage string, percent float64, at time.Time, passive bool) {
				t.Helper()
				rows := panel.Snapshot(t.Context()).Providers
				if len(rows) != 1 || rows[0].ID != p.ID {
					t.Fatalf("%s: missing fixture resource row", stage)
				}
				raw, ok := cache.Get(p.ID)
				if !ok {
					t.Fatalf("%s: missing cached sample", stage)
				}
				for _, view := range []struct {
					name string
					u    *resources.PlanUsage
				}{
					{"cache", resources.PlanUsageView(raw)},
					{"manual view", srv.planUsageView(p, true)},
					{"resource row", rows[0].PlanUsage},
				} {
					u := view.u
					if u == nil || !u.Available || u.Stale || u.Error != nil || u.Passive != passive || u.FetchedAt != at.Format(time.RFC3339) ||
						len(u.Windows) != 1 || u.Windows[0].ID != "primary" || u.Windows[0].UsedPercent == nil {
						t.Errorf("%s / %s: missing or misdated window (want %s, passive=%t)", stage, view.name, at, passive)
						continue
					}
					if got := *u.Windows[0].UsedPercent; got != percent {
						t.Errorf("%s / %s: got %.0f%%, want %.0f%%", stage, view.name, got, percent)
					}
				}
			}
			bind := func() func(model.PlanUsage) {
				t.Helper()
				receive := cache.BindNote(p.ID)
				if receive == nil {
					t.Fatal("missing passive receiver")
				}
				return receive
			}
			g1 := bind()
			g1(sample(11))
			check("g1 passive", 11, now, true)
			pending := bind()
			old := sample(17)
			deliver := func() {
				old.FetchedAt = now
				pending(old)
			}
			if tc.newGeneration {
				cache.Reset(p.ID)
				if _, ok := cache.Get(p.ID); ok {
					t.Fatal("g1 sample still present at the generation boundary")
				}
				g2 := bind()
				g2(sample(61))
				check("g2 passive", 61, now, true)
			}
			if tc.beforeRefresh {
				deliver()
				check("old sample on time", 17, now, true)
			}
			now = now.Add(time.Second)
			if _, err := cache.Refresh(t.Context(), p, false); err != nil {
				t.Fatal(err)
			}
			check("first active read", 39, now, false)
			now = now.Add(planusage.ForceMinInterval + time.Second)
			// Inside DefaultMinInterval: a manual refresh must still query.
			if !srv.refreshUsage(t.Context(), p, true, time.Second) || calls != 2 {
				t.Fatalf("manual refresh did not complete two active reads, calls=%d", calls)
			}
			activeAt := now
			check("manual refresh", 73, activeAt, false)
			now = now.Add(time.Second)
			if !tc.beforeRefresh {
				deliver()
			}
			check("final", 73, activeAt, false)
			current := bind()
			current(sample(85))
			check("passive sample bound after refresh", 85, activeAt, false)
			if calls != 2 {
				t.Fatalf("cache and resource reads caused additional queries, calls=%d", calls)
			}
		})
	}
}
