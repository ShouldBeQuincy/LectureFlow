// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package planusage

import (
	"net/http"
	"testing"
	"time"

	"lectureflow/internal/codexusage"
	"lectureflow/internal/model"
)

func TestG3OlderPassiveSampleAfterActiveQuery(t *testing.T) {
	for _, delay := range []time.Duration{0, time.Second} {
		t.Run(delay.String(), func(t *testing.T) {
			clk, src := newClock(), &fakeSource{}
			s := newService(t, src, clk, nil)
			const key = "X-Codex-Primary-Used-Percent"
			// The inference server already computed these headers. Only their
			// delivery is delayed until after the settings query completes.
			receive := s.BindNote(pid)
			headers := http.Header{key: {"17"}, "X-Codex-Primary-Reset-At": {"1780000000"}}
			clk.add(time.Second)
			reset := time.Unix(1780000000, 0).UTC()
			src.push(result{u: model.PlanUsage{Available: true, FetchedAt: clk.Now(), Windows: []model.PlanWindow{
				{ID: "primary", UsedPercent: pct(73), ResetsAt: &reset},
			}}})
			if _, err := s.Refresh(t.Context(), codexProvider, true); err != nil {
				t.Fatal(err)
			}
			clk.add(delay)
			old, ok := codexusage.FromHeaders(headers, clk.Now())
			if !ok || receive == nil {
				t.Fatal("fixture did not yield a bound passive snapshot")
			}
			receive(old)
			u, ok := s.Get(pid)
			if !ok || len(u.Windows) != 1 || u.Windows[0].UsedPercent == nil {
				t.Fatal("the complete active window disappeared")
			}
			if got := *u.Windows[0].UsedPercent; got != 73 {
				t.Fatalf("later active query reported 73%%, older inference produced 17%%, cache=%v%% (passive=%t)", got, u.Passive)
			}
		})
	}
}

func TestG3PassiveCreditsUnlimitedPresence(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		want        bool
	}{
		{"omitted", "", true}, {"not a boolean", "unreported", true}, {"explicit false", "false", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk, src := newClock(), &fakeSource{}
			s := newService(t, src, clk, nil)
			src.push(result{u: model.PlanUsage{Available: true, FetchedAt: clk.Now(), Credits: &model.PlanCredits{HasCredits: true, Unlimited: true}}})
			if _, err := s.Refresh(t.Context(), codexProvider, true); err != nil {
				t.Fatal(err)
			}
			clk.add(time.Second)
			h := http.Header{"X-Codex-Credits-Has-Credits": {"true"}}
			if tc.field != "" {
				h.Set("X-Codex-Credits-Unlimited", tc.field)
			}
			u, ok := codexusage.FromHeaders(h, clk.Now())
			if !ok {
				t.Fatal("server credit flags were not parsed")
			}
			s.BindNote(pid)(u)
			got, ok := s.Get(pid)
			if !ok || got.Credits == nil || got.Credits.Unlimited != tc.want {
				t.Fatalf("previously reported unlimited credit, new unlimited field=%q, credits=%+v", tc.field, got.Credits)
			}
		})
	}
}
