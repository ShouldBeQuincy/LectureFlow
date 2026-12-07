// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

// The billed usage and the CLI's total_cost_usd of the recorded run on each
// way out of the fallback (answer, text for the upper layer, agent
// behaviour found after the answer), and paid overage on top of the shape.

import (
	"errors"
	"testing"
)

func TestSchemaTextSchemaTextUsageOnEveryPath(t *testing.T) {
	const cost = 0.006611499999999999
	check := func(name string, u Usage, c *float64) {
		t.Helper()
		if !u.Present || u.InputTokens != 2 || u.CacheCreationInputTokens != 379 || u.CacheWrite1hTokens != 379 ||
			u.CacheReadInputTokens != 6815 || u.OutputTokens != 441 || u.ThinkingTokens != 399 || c == nil || *c != cost {
			t.Errorf("%s: usage %+v cost %v", name, u, c)
		}
	}
	resp, err := rvRun(t, rvLoad(t), rvSchemaTranslate)
	if err != nil {
		t.Fatal(err)
	}
	check("answer", resp.Usage, resp.ReportedCostUSD)

	rows := rvLoad(t)
	rows.setText(t, "not JSON")
	resp, err = rvRun(t, rows, rvSchemaTranslate)
	if err != nil || resp.Text != "not JSON" {
		t.Fatalf("not JSON response: %+v, %v", resp, err)
	}
	check("text for upper layer", resp.Usage, resp.ReportedCostUSD)
	var e *Error

	rows = rvLoad(t)
	rows.result(t)["num_turns"] = 3
	_, err = rvRun(t, rows, rvSchemaTranslate)
	if !errors.As(err, &e) || e.Kind != KindUnexpectedAgent {
		t.Fatalf("num_turns 3: %v", err)
	}
	check("unexpected_agent after the result", e.Usage, e.ReportedCostUSD)
}

// Paid overage in use on the recorded shape: the answer is returned (made
// and paid for) with the rate limit state that says so, as on any success.
func TestSchemaTextSchemaTextOverageInUse(t *testing.T) {
	rows := rvLoad(t)
	info := rows[rows.find(t, "rate_limit_event", func(r map[string]any) bool { return r["type"] == "rate_limit_event" })]["rate_limit_info"].(map[string]any)
	info["isUsingOverage"] = true
	info["overageStatus"] = "allowed"
	resp, err := rvRun(t, rows, rvSchemaTranslate)
	if err != nil || resp.Limits == nil || !resp.Limits.Overage.Known || !resp.Limits.Overage.InUse {
		t.Fatalf("resp %+v (limits %+v), err %v", resp, resp.Limits, err)
	}
}
