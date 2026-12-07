// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package settings

import (
	"lectureflow/internal/model"
	"maps"
)

// MaxLLMIdleTimeoutS is the largest general llm_idle_timeout_s (v3.2.x
// P1-c): one hour; 0 turns the idle timeout off.
const MaxLLMIdleTimeoutS = 3600

// MinLLMIdleTimeoutS is the shortest llm_idle_timeout_s other than 0 (off;
// SEC5 N4): SetGeneral accepts 0 or MinLLMIdleTimeoutS..MaxLLMIdleTimeoutS,
// a shorter value saved by an earlier version reads as it, and the LLM
// client raises a shorter one to it (llm.MinIdleTimeout, SEC4 L10). A
// variable only so tests of the LLM client can store a shorter one; nothing
// else changes it.
var MinLLMIdleTimeoutS = 30

func NormalizeCurrency(currency string) string {
	return model.NormalizeCurrency(currency)
}

// NormalizeBudgets treats currency aliases as one limit. For conflicting
// historical keys use the lowest positive cap (zero means unlimited).
// New writes reject conflicts before changing any settings.
func NormalizeBudgets(raw map[string]float64) (map[string]float64, bool) {
	if raw == nil {
		return nil, false
	}
	out := make(map[string]float64, len(raw))
	conflict := false
	for k, v := range raw {
		c := NormalizeCurrency(k)
		if old, ok := out[c]; ok && old != v {
			conflict = true
			if old > 0 && (v == 0 || old < v) {
				continue
			}
		}
		out[c] = v
	}
	return out, conflict
}

// MergeBudgetPatch applies only the submitted currencies to a settings copy.
// An explicit null clears the map; conflicting aliases leave it untouched.
func MergeBudgetPatch(current, patch map[string]float64) (map[string]float64, bool) {
	values, conflict := NormalizeBudgets(patch)
	if conflict || values == nil || current == nil {
		return values, conflict
	}
	maps.Copy(current, values)
	return current, false
}

// normalizeGeneral raises a stored llm_idle_timeout_s between 0 and
// MinLLMIdleTimeoutS (accepted before SEC5 N4) to the minimum, the
// value the LLM client has always used for it, so the settings page shows
// what applies and saving the block again passes the check.
func normalizeGeneral(g model.GeneralSettings) model.GeneralSettings {
	g.DailyBudgets, _ = NormalizeBudgets(g.DailyBudgets)
	if v := g.LLMIdleTimeoutS; v != nil && *v > 0 && *v < MinLLMIdleTimeoutS {
		m := MinLLMIdleTimeoutS
		g.LLMIdleTimeoutS = &m
	}
	return g
}

// validIdleTimeoutS reports an allowed llm_idle_timeout_s: 0 (off) or
// MinLLMIdleTimeoutS..MaxLLMIdleTimeoutS.
func validIdleTimeoutS(v int) bool {
	return v == 0 || (v >= MinLLMIdleTimeoutS && v <= MaxLLMIdleTimeoutS)
}

// cloneGeneral returns g with its own copies of the optional values, so a
// caller of General cannot change the service's settings through them.
func cloneGeneral(g model.GeneralSettings) model.GeneralSettings {
	if g.DailyBudgets != nil {
		copy := make(map[string]float64, len(g.DailyBudgets))
		for k, v := range g.DailyBudgets {
			copy[k] = v
		}
		g.DailyBudgets = copy
	}
	if g.AutoChapters != nil {
		v := *g.AutoChapters
		g.AutoChapters = &v
	}
	if g.LLMIdleTimeoutS != nil {
		v := *g.LLMIdleTimeoutS
		g.LLMIdleTimeoutS = &v
	}
	return g
}
