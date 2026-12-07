// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package model

import (
	"slices"
	"strings"
)

func NormalizeCurrency(currency string) string {
	c := strings.ToUpper(strings.TrimSpace(currency))
	if c == "RMB" {
		return "CNY"
	}
	return c
}

// NormalizeCurrencyBuckets folds aliases in stored amounts or request counts.
// Canonical maps can be shared by readers without allocating or mutating them.
func NormalizeCurrencyBuckets[T ~int64 | ~float64](raw map[string]T) (map[string]T, bool) {
	for currency := range raw {
		if currency != NormalizeCurrency(currency) {
			out := make(map[string]T, len(raw))
			for key, value := range raw {
				out[NormalizeCurrency(key)] += value
			}
			return out, true
		}
	}
	return raw, false
}

// RestoreRecordedCost reconciles the scalar written by older jobs with their
// recorded buckets before a read or a retry. A scalar can include an amount
// from before the job started tracking its current denomination.
func (s *JobStats) RestoreRecordedCost() bool {
	buckets, changed := NormalizeCurrencyBuckets(s.CostByCurrency)
	s.CostByCurrency = buckets
	currency := NormalizeCurrency(s.CostCurrency)
	if currency != s.CostCurrency {
		s.CostCurrency = currency
		changed = true
	}
	if s.EstimatedCost == 0 && currency != "" && len(buckets) == 0 && len(s.UnknownCosts) == 0 && s.Requests > s.UnpricedRequests {
		s.CostByCurrency = map[string]float64{currency: 0}
		return true
	}
	if s.EstimatedCost <= 0 {
		return changed
	}
	switch len(buckets) {
	case 0:
		if currency != "" {
			s.CostByCurrency = map[string]float64{currency: s.EstimatedCost}
		} else {
			s.UnknownCosts = append(slices.Clip(s.UnknownCosts), s.EstimatedCost)
		}
	case 1:
		for _, amount := range buckets {
			if s.EstimatedCost > amount {
				s.UnknownCosts = append(slices.Clip(s.UnknownCosts), s.EstimatedCost-amount)
			} else if len(s.UnknownCosts) == 0 {
				return changed
			}
		}
	default:
		// A scalar spanning several denominations cannot be reconciled.
		// Keep its original value independently of the recorded buckets.
		s.UnknownCosts = append(slices.Clip(s.UnknownCosts), s.EstimatedCost)
	}
	if len(s.UnknownCosts) > 0 {
		s.EstimatedCost, s.CostCurrency = 0, ""
	}
	return true
}
