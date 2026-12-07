// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package db

// usage_daily of the subscription providers (oai-step4; migration 016's
// equiv_cost, equiv_currency, usage_missing_requests and 017's
// equiv_unpriced_requests; shared contract §3, §4). A subscription request
// has no price of its own: it never writes estimated_cost (the daily
// budget's amount), only the tokens LectureFlow recorded and the
// API-equivalent cost — what the same tokens would cost at the public API
// prices, which the user does not pay. AddUsageDaily, the path of every
// other provider, is unchanged and leaves these columns alone.

import (
	"context"
	"errors"

	"lectureflow/internal/model"
)

// SubscriptionUsageStore is the optional Store method that records a
// subscription provider's request (not part of the frozen Store interface:
// callers reach it with a type assertion, as OAuthCredentialStore).
type SubscriptionUsageStore interface {
	// AddSubscriptionUsage adds one request to the usage_daily row of
	// (u.ProviderID, u.Day), creating it, in one statement: Requests, the
	// three token columns, UsageMissingRequests and EquivUnpricedRequests
	// are added; u.EquivCost is added to equiv_cost (a NULL column takes it
	// as it is, a nil EquivCost leaves the column as it is); equiv_currency
	// takes u.EquivCurrency while it is empty. A row that already has
	// another currency keeps it and its sum: u's cost is not added (amounts
	// of two currencies are never summed) and equiv_unpriced_requests counts
	// one more. estimated_cost is never written. It returns the currency the
	// row has afterwards ("" when none): the caller compares it with
	// u.EquivCurrency to tell that u's cost was left out. A cost without a
	// currency is refused (ErrSubscriptionUsageCurrency) and nothing is
	// written.
	AddSubscriptionUsage(ctx context.Context, u model.UsageDaily) (currency string, err error)
}

var _ SubscriptionUsageStore = (*sqlStore)(nil)

var (
	errSubscriptionUsageKey = errors.New("db: subscription usage needs a provider id and a day")
	// ErrSubscriptionUsageCurrency: an API-equivalent cost came without its
	// currency.
	ErrSubscriptionUsageCurrency = errors.New("db: an API-equivalent cost needs its currency")
)

func (s *sqlStore) AddSubscriptionUsage(ctx context.Context, u model.UsageDaily) (string, error) {
	if u.ProviderID == "" || u.Day == "" {
		return "", errSubscriptionUsageKey
	}
	if u.EquivCost != nil && u.EquivCurrency == "" {
		return "", ErrSubscriptionUsageCurrency
	}
	// Every SET expression reads the row as it was before this statement
	// (SQLite), so the CASEs compare with the day's currency so far.
	var cur string
	err := s.q.QueryRowContext(ctx, `INSERT INTO usage_daily (provider_id, day, requests, prompt_tokens, cache_hit_tokens, completion_tokens,
			equiv_cost, equiv_currency, usage_missing_requests, equiv_unpriced_requests)
		VALUES (?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(provider_id, day) DO UPDATE SET
			requests = requests + excluded.requests,
			prompt_tokens = prompt_tokens + excluded.prompt_tokens,
			cache_hit_tokens = cache_hit_tokens + excluded.cache_hit_tokens,
			completion_tokens = completion_tokens + excluded.completion_tokens,
			equiv_cost = CASE
				WHEN excluded.equiv_cost IS NULL THEN equiv_cost
				WHEN equiv_currency <> '' AND excluded.equiv_currency <> equiv_currency THEN equiv_cost
				WHEN equiv_cost IS NULL THEN excluded.equiv_cost
				ELSE equiv_cost + excluded.equiv_cost END,
			equiv_currency = CASE WHEN equiv_currency = '' THEN excluded.equiv_currency ELSE equiv_currency END,
			usage_missing_requests = usage_missing_requests + excluded.usage_missing_requests,
			equiv_unpriced_requests = equiv_unpriced_requests + excluded.equiv_unpriced_requests +
				CASE WHEN excluded.equiv_cost IS NOT NULL AND equiv_currency <> '' AND excluded.equiv_currency <> equiv_currency
					THEN 1 ELSE 0 END
		RETURNING equiv_currency`,
		u.ProviderID, u.Day, u.Requests, u.PromptTokens, u.CacheHitTokens, u.CompletionTokens,
		nullFloat(u.EquivCost), u.EquivCurrency, u.UsageMissingRequests, u.EquivUnpricedRequests).Scan(&cur)
	if err != nil {
		return "", err
	}
	return cur, nil
}
