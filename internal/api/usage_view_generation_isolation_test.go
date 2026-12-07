// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/resources"
)

// Both generations have the same provider and display identity. A marker in
// the old sample's extra window also detects a partial merge into a new view.
func TestG3rViewGenerationIsolation(t *testing.T) {
	for _, order := range []string{"ordered_control", "late_g1_passive", "late_g1_notice"} {
		t.Run(order, func(t *testing.T) {
			p := model.Provider{ID: "fixture", Type: model.ProviderCodexCompat, BalanceAPI: model.BalanceNone}
			now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			intervalEnd := now.Add(time.Hour)
			sample := func(tag string, used float64, at time.Time) model.PlanUsage {
				return model.PlanUsage{Available: true, Plan: tag, FetchedAt: at, Windows: []model.PlanWindow{
					{ID: "primary", Label: tag, UsedPercent: &used, ResetsAt: &intervalEnd},
				}}
			}
			g1 := sample("sample-amber", 17, now)
			g1.Windows = append(g1.Windows, model.PlanWindow{ID: "secondary", Label: g1.Plan})
			g2 := sample("sample-cedar", 73, now.Add(time.Second))

			cache := planusage.New(planusage.Options{Now: func() time.Time { return now }})
			t.Cleanup(cache.Close)
			panel := resources.New(resources.Deps{
				Providers:   func() []model.Provider { return []model.Provider{p} },
				PlanUsage:   cache.Get,
				HasNVIDIA:   func(context.Context) (bool, error) { return false, nil },
				SystemStats: func() resources.System { return resources.System{} },
				Now:         func() time.Time { return now },
			})
			t.Cleanup(panel.Stop)
			srv := &Server{res: panel, usage: cache}
			encode := func(v any) []byte {
				t.Helper()
				b, err := json.Marshal(v)
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			check := func(stage, generation string, want, other model.PlanUsage) {
				t.Helper()
				display := ProviderAuthView{State: AuthStateSignedIn, AccountLabel: "fixture", Since: generation}
				account := srv.accountViewOf(t.Context(), p, display)
				if account.Auth.Since != generation || account.Auth.AccountLabel != display.AccountLabel {
					t.Fatal("unexpected account display identity")
				}
				rec := httptest.NewRecorder()
				srv.getResources(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/resources", nil))
				var data struct {
					Providers []struct {
						ID    string          `json:"id"`
						Usage json.RawMessage `json:"plan_usage"`
					} `json:"providers"`
				}
				if rec.Code != http.StatusOK {
					t.Fatalf("resources status %d", rec.Code)
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
					t.Fatal(err)
				}
				if len(data.Providers) != 1 || data.Providers[0].ID != p.ID {
					t.Fatal("expected exactly one fixture resource row")
				}
				cached := []byte("null")
				if u, ok := cache.Get(p.ID); ok {
					cached = encode(u)
				}
				for _, view := range []struct {
					name        string
					whole, plan []byte
				}{
					{"account", encode(account), encode(account.PlanUsage)},
					{"resources", rec.Body.Bytes(), data.Providers[0].Usage},
					{"cache", cached, cached},
				} {
					var u model.PlanUsage
					if len(view.plan) != 0 {
						if err := json.Unmarshal(view.plan, &u); err != nil {
							t.Fatalf("%s/%s: %v", stage, view.name, err)
						}
					}
					otherMarker := bytes.Contains(view.whole, []byte(other.Plan))
					otherValue, currentWindow := false, false
					for _, w := range u.Windows {
						if w.UsedPercent == nil {
							continue
						}
						otherValue = otherValue || *w.UsedPercent == *other.Windows[0].UsedPercent
						if w.ID == "primary" && w.Label == want.Plan && *w.UsedPercent == *want.Windows[0].UsedPercent {
							currentWindow = true
						}
					}
					kept := currentWindow && u.Available && u.Passive && !u.Stale && u.Plan == want.Plan && u.FetchedAt.Equal(want.FetchedAt)
					t.Logf("%s/%s other_marker=%t other_value=%t retained=%t available=%t windows=%d", stage, view.name, otherMarker, otherValue, kept, u.Available, len(u.Windows))
					if otherMarker || otherValue {
						t.Errorf("%s/%s: unexpected sample %s or %.0f%% visible", stage, view.name, other.Plan, *other.Windows[0].UsedPercent)
					}
					if !kept {
						t.Errorf("%s/%s: expected %s %.0f%% at %s", stage, view.name, want.Plan, *want.Windows[0].UsedPercent, want.FetchedAt)
					}
				}
			}

			bind := func() func(model.PlanUsage) {
				t.Helper()
				receive := cache.BindNote(p.ID)
				if receive == nil {
					t.Fatal("no passive receiver for the fixture")
				}
				return receive
			}
			g1Login, g2Login := make(chan struct{}), make(chan struct{})
			cache.AdoptLogin(p.ID, g1Login)
			receiveG1 := bind()
			receiveG1(g1)
			check("g1_current", "g1", g1, g2)
			pendingG1 := bind()
			// The application's sign-in callback invalidates by provider ID.
			notifyG1 := func() { cache.AdoptLogin(p.ID, g1Login) }
			if order == "ordered_control" {
				pendingG1(g1)
				notifyG1()
			}
			now = g2.FetchedAt
			close(g1Login)
			cache.AdoptLogin(p.ID, g2Login)
			receiveG2 := bind()
			receiveG2(g2)
			check("g2_before", "g2", g2, g1)
			if t.Failed() {
				t.FailNow() // both controls must be observable before delivery
			}

			now = now.Add(time.Second)
			switch order {
			case "late_g1_passive":
				late := g1
				late.FetchedAt = now // the old observation arrived after g2
				pendingG1(late)
			case "late_g1_notice":
				notifyG1()
			}
			check("g2_after", "g2", g2, g1)
		})
	}
}
