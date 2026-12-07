// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

// SubscriptionUsage is one request of a subscription provider (oai-step4,
// frozen; shared contract §3, §4). It never has a price: the daily budget
// does not see it.
type SubscriptionUsage struct {
	ProviderID string
	// At is when the request started; its local date is the usage_daily
	// day (zero: now).
	At               time.Time
	PromptTokens     int64 // cache hits included
	CacheHitTokens   int64
	CompletionTokens int64
	// UsageMissing: the answer carried no usage. The three counts are not
	// added; usage_missing_requests is.
	UsageMissing bool
	// EquivCost is the API-equivalent cost; nil = unavailable (the model is
	// not in the public price list, or the usage is missing).
	EquivCost     *float64
	EquivCurrency string
}

// ErrNoSubscriptionUsage: the pool's store cannot record a subscription
// request (it is not a db.SubscriptionUsageStore).
var ErrNoSubscriptionUsage = errors.New("sched: the store does not record subscription usage")

// RecordSubscriptionRequest records one request of a subscription provider
// in usage_daily of its local day (u.At): requests + 1; the three token
// counts unless the usage is missing (then usage_missing_requests + 1 and
// nothing else); the API-equivalent cost added to equiv_cost (a NULL column
// takes it as it is) with its currency. A request with usage whose cost is
// not added counts in equiv_unpriced_requests, so equiv_cost reads as a
// partial sum: EquivCost nil (the model is not in the public price list),
// or a cost in another currency than the day's, which keeps its own (this
// cost is left out, with a warning). estimated_cost, the daily budget's
// unpriced count and the budget cache are not touched: the request is
// outside the daily budget. RecordRequest, the path of every other
// provider, is unchanged.
//
// When ctx belongs to a running job, the tokens are also added to the
// job's stats: requests + 1 and the three counts (only requests + 1 when
// the usage is missing), never a cost and never "unpriced" — the run's own
// pricing (its provider's prices) is not asked. This is the only place a
// subscription request reaches the job's stats: the wire must not call
// sched.ReportUsage or sched.ReportUsageCost for it as well.
//
// An EquivCost without its EquivCurrency (with usage) is refused
// (db.ErrSubscriptionUsageCurrency) and nothing is recorded. A store that
// cannot record it is ErrNoSubscriptionUsage; a database error is returned
// (and the job's stats are still updated). Without a store: only the job's
// stats.
func (p *Pool) RecordSubscriptionRequest(ctx context.Context, u SubscriptionUsage) error {
	if !u.UsageMissing && u.EquivCost != nil && u.EquivCurrency == "" {
		slog.Warn("usage_daily (subscription): an API-equivalent cost without its currency; the request is not recorded", "provider", u.ProviderID)
		return db.ErrSubscriptionUsageCurrency
	}
	var pt, ht, ct int64
	if !u.UsageMissing {
		pt, ht, ct = u.PromptTokens, u.CacheHitTokens, u.CompletionTokens
	}
	reportUnpricedUsage(ctx, pt, ct, ht)
	if p.st == nil {
		return nil
	}
	at := u.At
	if at.IsZero() {
		at = p.o.Now()
	}
	row := model.UsageDaily{ProviderID: u.ProviderID, Day: dayKey(at), Requests: 1,
		PromptTokens: pt, CacheHitTokens: ht, CompletionTokens: ct}
	switch {
	case u.UsageMissing:
		row.UsageMissingRequests = 1
	case u.EquivCost != nil:
		v := *u.EquivCost
		row.EquivCost, row.EquivCurrency = &v, u.EquivCurrency
	default:
		row.EquivUnpricedRequests = 1 // the model is not in the public price list
	}
	ss, ok := p.st.(db.SubscriptionUsageStore)
	if !ok {
		return ErrNoSubscriptionUsage
	}
	cur, err := ss.AddSubscriptionUsage(context.WithoutCancel(ctx), row)
	if err != nil {
		slog.Warn("usage_daily (subscription)", "provider", u.ProviderID, "err", err)
		return err
	}
	if row.EquivCost != nil && cur != row.EquivCurrency {
		slog.Warn("usage_daily: the API-equivalent cost of a request is in another currency than the day's; it was left out (counted as unpriced)",
			"provider", u.ProviderID, "day", row.Day, "kept", cur, "currency", row.EquivCurrency)
	}
	return nil
}

// reportUnpricedUsage adds one response's tokens to the running job's stats
// (requests + 1) without any cost: the scheduler's run never prices them
// (its cfgCost is not asked), another sink gets AddUsage.
func reportUnpricedUsage(ctx context.Context, promptTokens, completionTokens, cacheHitTokens int64) {
	s, ok := ctx.Value(statsKey{}).(StatsSink)
	if !ok {
		return
	}
	if r, isRun := s.(*run); isRun {
		r.addResponse(promptTokens, completionTokens, cacheHitTokens, nil)
		return
	}
	s.AddUsage(promptTokens, completionTokens, cacheHitTokens)
}
