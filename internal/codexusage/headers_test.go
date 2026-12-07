// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexusage

import (
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"lectureflow/internal/model"
)

func hdr(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i+1 < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

func TestFromHeaders(t *testing.T) {
	for name, tc := range map[string]struct {
		h    http.Header
		want *model.PlanUsage // nil = ok false
	}{
		"both windows and credits": {
			hdr("x-codex-primary-used-percent", "12.5", "x-codex-primary-window-minutes", "300", "x-codex-primary-reset-at", "1764000000",
				"x-codex-secondary-used-percent", "40", "x-codex-secondary-window-minutes", "10080", "x-codex-secondary-reset-at", "1764500000",
				"x-codex-limit-name", "Codex", "x-codex-credits-has-credits", "true", "x-codex-credits-unlimited", "0",
				"x-codex-credits-balance", "7.25", "x-request-id", "req_1", "x-codex-active-limit", "codex"),
			&model.PlanUsage{Windows: []model.PlanWindow{
				{ID: "primary", Label: "Codex", UsedPercent: f64(12.5), WindowSeconds: 18000, ResetsAt: at(1764000000)},
				{ID: "secondary", Label: "Codex", UsedPercent: f64(40), WindowSeconds: 604800, ResetsAt: at(1764500000)},
			}, Credits: &model.PlanCredits{HasCredits: true, Balance: "7.25"}},
		},
		"an additional family": {
			hdr("X-Codex-Bengalfox-Primary-Used-Percent", "3", "X-Codex-Bengalfox-Limit-Name", "Fast lane",
				"X-Codex-Bengalfox-Secondary-Used-Percent", "0", "X-Codex-Bengalfox-Secondary-Window-Minutes", "60"),
			&model.PlanUsage{Windows: []model.PlanWindow{
				{ID: "codex_bengalfox", Label: "Fast lane", UsedPercent: f64(3)},
				{ID: "codex_bengalfox.secondary", Label: "Fast lane", UsedPercent: f64(0), WindowSeconds: 3600},
			}},
		},
		"only the percentage, not 0": {hdr("x-codex-primary-used-percent", "1"),
			&model.PlanUsage{Windows: []model.PlanWindow{{ID: "primary", UsedPercent: f64(1)}}}},
		"no percentage": {hdr("x-codex-primary-window-minutes", "300", "x-codex-primary-reset-at", "1764000000"),
			&model.PlanUsage{Windows: []model.PlanWindow{{ID: "primary", UsedPercent: nil, WindowSeconds: 18000, ResetsAt: at(1764000000)}}}},
		"only window length": {hdr("x-codex-primary-window-minutes", "60"),
			&model.PlanUsage{Windows: []model.PlanWindow{{ID: "primary", UsedPercent: nil, WindowSeconds: 3600}}}},
		"only reset time": {hdr("x-codex-secondary-reset-at", "1764500000"),
			&model.PlanUsage{Windows: []model.PlanWindow{{ID: "secondary", UsedPercent: nil, ResetsAt: at(1764500000)}}}},
		"zero with reset time": {hdr("x-codex-secondary-used-percent", "0", "x-codex-secondary-reset-at", "1764500000"),
			&model.PlanUsage{Windows: []model.PlanWindow{{ID: "secondary", UsedPercent: f64(0), ResetsAt: at(1764500000)}}}},
		"invalid percentage with valid length": {hdr("x-codex-primary-used-percent", "NaN", "x-codex-primary-window-minutes", "60"),
			&model.PlanUsage{Windows: []model.PlanWindow{{ID: "primary", UsedPercent: nil, WindowSeconds: 3600}}}},
		"empty headers":               {hdr(), nil},
		"0 with nothing else":         {hdr("x-codex-primary-used-percent", "0"), nil},
		"only invalid times":          {hdr("x-codex-primary-window-minutes", "5.5", "x-codex-primary-reset-at", "0"), nil},
		"zero with invalid times":     {hdr("x-codex-primary-used-percent", "0", "x-codex-primary-window-minutes", "999999999", "x-codex-primary-reset-at", "253402300800"), nil},
		"percentage not a number":     {hdr("x-codex-primary-used-percent", "NaN", "x-codex-secondary-used-percent", "abc"), nil},
		"negative percentage":         {hdr("x-codex-primary-used-percent", "-1"), nil},
		"bad length and reset":        {hdr("x-codex-primary-used-percent", "5", "x-codex-primary-window-minutes", "5.5", "x-codex-primary-reset-at", "0"), &model.PlanUsage{Windows: []model.PlanWindow{{ID: "primary", UsedPercent: f64(5)}}}},
		"credits false":               {hdr("x-codex-credits-has-credits", "FALSE"), &model.PlanUsage{Credits: &model.PlanCredits{UnlimitedOmitted: true}}},
		"credits malformed unlimited": {hdr("x-codex-credits-has-credits", "TRUE", "x-codex-credits-unlimited", "unknown"), &model.PlanUsage{Credits: &model.PlanCredits{HasCredits: true, UnlimitedOmitted: true}}},
		"credits without has":         {hdr("x-codex-credits-unlimited", "true", "x-codex-credits-balance", "5"), nil},
		"credits has not a boolean":   {hdr("x-codex-credits-has-credits", "yes"), nil},
		"nothing":                     {hdr("x-request-id", "r", "openai-model", "gpt-test"), nil},
		// Families that are not x-codex are not read.
		"another prefix": {hdr("x-other-primary-used-percent", "50", "x-codex--primary-used-percent", "5", "x-codex-Bad_Name-primary-used-percent", "5"), nil},
	} {
		u, ok := FromHeaders(tc.h, testNow)
		if tc.want == nil {
			if ok {
				t.Errorf("%s: %+v", name, u)
			}
			continue
		}
		w := *tc.want
		w.Available, w.Passive, w.ManageURL, w.FetchedAt = true, true, ManageURL, testNow
		if !ok || !reflect.DeepEqual(u, w) {
			got, _ := json.Marshal(u)
			exp, _ := json.Marshal(w)
			t.Errorf("%s (ok %v)\n got  %s\n want %s", name, ok, got, exp)
		}
	}
}

func TestBlockedPage(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		h      http.Header
		body   string
		want   bool
	}{
		"cloudflare blocked":      {403, nil, "<title>Attention Required! | Cloudflare</title> Sorry, you have been blocked", true},
		"cloudflare challenge":    {403, nil, "<title>Just a moment...</title> cloudflare", true},
		"cf-mitigated":            {403, hdr("Cf-Mitigated", "challenge"), "", true},
		"403 json":                {403, nil, `{"error":{"code":"codex_workspace_access_denied"}}`, false},
		"blocked, not cloudflare": {403, nil, "blocked", false},
		"not 403":                 {503, nil, "cloudflare blocked", false},
	} {
		if got := BlockedPage(tc.status, tc.h, []byte(tc.body)); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// ConsumeResetCredit is called by nothing in this package: no retry loop,
// no automatic path. Its only appearance outside the tests is its
// declaration (and the comments).
func TestConsumeIsNeverCalledByThePackage(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	call := regexp.MustCompile(`ConsumeResetCredit\(`)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			code, _, _ := strings.Cut(line, "//")
			if call.MatchString(code) && !strings.HasPrefix(strings.TrimSpace(code), "func (c *Client) ConsumeResetCredit(") {
				t.Errorf("%s:%d calls ConsumeResetCredit: %s", name, i+1, strings.TrimSpace(line))
			}
		}
	}
}
