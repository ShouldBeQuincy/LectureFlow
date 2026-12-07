// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package resources

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

// oai-step7: the provider rows read the account usage snapshots (memory
// only): a plan_windows provider shows its snapshot as the service reported
// it (stale, passive, its fetch time), without one what it showed before;
// chatgpt_plan always {available: false, manage_url}, whatever the getter
// says; the API-key rows never get plan_usage.
func TestProviderRowsReadPlanUsageSnapshots(t *testing.T) {
	st, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	clk := newClock()
	fetched := time.Date(2026, 11, 24, 8, 0, 0, 0, time.UTC)
	used := 42.5
	resets := fetched.Add(3 * time.Hour)
	snap := model.PlanUsage{Available: true, Plan: "plus", FetchedAt: fetched, Stale: true, Passive: true,
		ManageURL: "https://chatgpt.example.invalid/usage",
		Windows:   []model.PlanWindow{{ID: "primary", UsedPercent: &used, WindowSeconds: 18000, ResetsAt: &resets}, {ID: "secondary"}},
		Credits:   &model.PlanCredits{HasCredits: true, Unlimited: true}}
	var calls atomic.Int32
	get := func(id string) (model.PlanUsage, bool) {
		calls.Add(1)
		if id == "cx-none" {
			return model.PlanUsage{}, false
		}
		return snap, true // also for gpt and ds: they must not show it
	}
	providers := []model.Provider{
		{ID: "ds", Name: "DeepSeek", Type: model.ProviderOpenAI, BalanceAPI: model.BalanceNone, MaxConcurrency: 4},
		{ID: "gpt", Name: "ChatGPT", Type: model.ProviderChatGPTPlan, BalanceAPI: model.BalanceNone, MaxConcurrency: 4},
		{ID: "cx", Name: "Codex", Type: model.ProviderCodexCompat, BalanceAPI: model.BalanceNone, MaxConcurrency: 4},
		{ID: "cx-none", Name: "Codex 2", Type: model.ProviderCodexCompat, BalanceAPI: model.BalanceNone, MaxConcurrency: 4},
	}
	s := New(Deps{Store: st, Now: clk.Now, RunCmd: (&fakeSMI{}).Run, Providers: func() []model.Provider { return providers }, PlanUsage: get})
	rows := s.Snapshot(context.Background()).Providers
	if len(rows) != 4 {
		t.Fatalf("rows: %+v", rows)
	}
	ds, gpt, cx, none := rows[0], rows[1], rows[2], rows[3]
	if ds.PlanUsage != nil {
		t.Fatalf("API-key row: %+v", ds.PlanUsage)
	}
	if u := gpt.PlanUsage; u == nil || u.Available || u.ManageURL != ChatGPTUsageURL || u.FetchedAt != "" || len(u.Windows) != 0 {
		t.Fatalf("chatgpt_plan: %+v", u)
	}
	u := cx.PlanUsage
	if u == nil || !u.Available || u.Plan != "plus" || !u.Stale || !u.Passive || u.FetchedAt != "2026-11-24T08:00:00Z" ||
		u.ManageURL != snap.ManageURL || u.Credits == nil || !u.Credits.Unlimited || u.Error != nil {
		t.Fatalf("codex snapshot: %+v", u)
	}
	b, _ := json.Marshal(u)
	// the second window has no values: none is filled in
	if !strings.Contains(string(b), `{"id":"secondary"}`) || strings.Contains(string(b), `"balance"`) {
		t.Fatalf("codex wire: %s", b)
	}
	if u := none.PlanUsage; u == nil || u.Available || u.ManageURL != ChatGPTUsageURL /* R115 */ || u.FetchedAt != "" {
		t.Fatalf("codex without a snapshot: %+v", u)
	}
	// only the plan_windows providers were asked, and only the getter
	if n := calls.Load(); n != 2 {
		t.Fatalf("getter called %d times", n)
	}
}

// PlanUsageFrom with no getter is PlanUsageOf.
func TestPlanUsageFromWithoutGetter(t *testing.T) {
	for _, p := range []model.Provider{{ID: "a", Type: model.ProviderCodexCompat}, {ID: "b", Type: model.ProviderChatGPTPlan}, {ID: "c", Type: model.ProviderOpenAI}} {
		a, b := PlanUsageFrom(p, nil), PlanUsageOf(p)
		ja, _ := json.Marshal(a)
		jb, _ := json.Marshal(b)
		if string(ja) != string(jb) {
			t.Errorf("%s: %s != %s", p.Type, ja, jb)
		}
	}
}
