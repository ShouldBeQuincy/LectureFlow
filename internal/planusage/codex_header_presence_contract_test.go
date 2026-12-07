// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package planusage

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"lectureflow/internal/codexusage"
)

func TestCodexHeaderTimeWithoutPercentInCache(t *testing.T) {
	const window = 5 * time.Hour
	for _, tc := range []struct {
		name     string
		seed     string
		rollover bool
	}{
		{name: "empty cache"},
		{name: "passive same reset", seed: "passive"},
		{name: "passive new reset", seed: "passive", rollover: true},
		{name: "active same reset", seed: "active"},
		{name: "active new reset", seed: "active", rollover: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk, src := newClock(), &fakeSource{}
			s := newService(t, src, clk, nil)
			reset := clk.Now().Add(window)
			h := make(http.Header)
			h.Set("X-Codex-Primary-Window-Minutes", "300")
			h.Set("X-Codex-Primary-Reset-At", strconv.FormatInt(reset.Unix(), 10))
			if tc.seed != "" {
				h.Set("X-Codex-Primary-Used-Percent", "37.5")
				seed, ok := codexusage.FromHeaders(h, clk.Now())
				if !ok {
					t.Fatal("seed headers did not parse")
				}
				if tc.seed == "active" {
					src.push(result{u: seed})
					if _, err := s.Refresh(context.Background(), codexProvider, true); err != nil {
						t.Fatal(err)
					}
				} else {
					s.Note(pid, seed)
				}
				before, ok := s.Get(pid)
				if !ok || before.Passive != (tc.seed == "passive") || len(before.Windows) != 1 || before.Windows[0].UsedPercent == nil || *before.Windows[0].UsedPercent != 37.5 {
					t.Fatalf("unexpected %s seed: %+v", tc.seed, before)
				}
				h.Del("X-Codex-Primary-Used-Percent")
			}
			if tc.rollover {
				clk.add(window)
				reset = reset.Add(window)
				h.Set("X-Codex-Primary-Reset-At", strconv.FormatInt(reset.Unix(), 10))
			}
			clk.add(time.Second)
			partial, ok := codexusage.FromHeaders(h, clk.Now())
			if !ok || len(partial.Windows) != 1 || partial.Windows[0].UsedPercent != nil {
				t.Fatalf("expected a parsed window with no reported percentage: %+v", partial)
			}
			s.Note(pid, partial)
			got, ok := s.Get(pid)
			if !ok || !got.Available || len(got.Windows) != 1 {
				t.Fatalf("missing cached window: ok=%t usage=%+v", ok, got)
			}
			w := got.Windows[0]
			if w.ID != "primary" || w.WindowSeconds != 18000 || w.ResetsAt == nil || !w.ResetsAt.Equal(reset) {
				t.Fatalf("wrong cached window for reset %v: %+v", reset, w)
			}
			// Set the expectation from the input, independently of both Get and JSON.
			wantPercent := tc.seed != "" && !tc.rollover
			if (w.UsedPercent != nil) != wantPercent {
				t.Errorf("Get used_percent present=%t, want %t", w.UsedPercent != nil, wantPercent)
			} else if wantPercent && *w.UsedPercent != 37.5 {
				t.Errorf("Get used_percent=%g, want 37.5", *w.UsedPercent)
			}
			data, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			var wire struct {
				Windows []struct {
					ID            string          `json:"id"`
					ResetsAt      time.Time       `json:"resets_at"`
					WindowSeconds int64           `json:"window_seconds"`
					UsedPercent   json.RawMessage `json:"used_percent"`
				} `json:"windows"`
			}
			if err := json.Unmarshal(data, &wire); err != nil {
				t.Fatal(err)
			}
			if len(wire.Windows) != 1 || wire.Windows[0].ID != w.ID || !wire.Windows[0].ResetsAt.Equal(reset) || wire.Windows[0].WindowSeconds != w.WindowSeconds {
				t.Fatalf("JSON lost window timing: %s", data)
			}
			percent := wire.Windows[0].UsedPercent
			if (percent != nil) != wantPercent || (wantPercent && string(percent) != "37.5") {
				t.Fatalf("JSON used_percent: want present=%t (37.5 if present), got %s", wantPercent, data)
			}
			t.Logf("Get JSON: %s", data)
		})
	}
}
