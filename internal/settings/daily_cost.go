// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

const archivedProviderType = "provider_archived_type:"

func archiveSubscription(ctx context.Context, tx db.Store, p model.Provider) error {
	if p.Caps().DailyBudget {
		return nil
	}
	return tx.SetKV(ctx, archivedProviderType+p.ID, p.Type)
}

const frozenCostPrefix = "usage_frozen_cost:"

// Only the active currency's estimate is in usage_daily. PricedThrough counts
// priced requests already represented here, including other model currencies.
type frozenCost struct {
	UnpricedByCurrency map[string]int64   `json:"unpriced_by_currency,omitempty"`
	ByCurrency         map[string]float64 `json:"by_currency,omitempty"`
	Unknown            []float64          `json:"unknown,omitempty"`
	PricedThrough      int64              `json:"priced_through"`
}

// DayCost contains only locally recorded estimates for one provider and day.
type DayCost struct {
	Subscription       bool
	UnpricedByCurrency map[string]int64
	ByCurrency         map[string]float64
	Unknown            []float64
	Unpriced           int64
	CurrencyAssumed    bool
}

// Scalar serves older consumers when the day has a single amount.
func (d DayCost) Scalar() (amount *float64, currency *string) {
	if len(d.Unknown) == 1 && len(d.ByCurrency) == 0 {
		return &d.Unknown[0], nil
	}
	if len(d.Unknown) == 0 && len(d.ByCurrency) == 1 {
		for c, v := range d.ByCurrency {
			return &v, &c
		}
	}
	return nil, nil
}

// dayCost reads the live and frozen portions in the transaction that read r
// and its provider. Older rows without a frozen portion use their original
// currency convention, including the archive for a deleted provider.
func dayCost(ctx context.Context, tx db.Store, r model.UsageDaily, p *model.Provider) (DayCost, int64, error) {
	frozen, err := readFrozen(ctx, tx, r.Day, r.ProviderID)
	if err != nil {
		return DayCost{}, 0, err
	}
	n, err := UnpricedRequests(ctx, tx, r.ProviderID, r.Day)
	if err != nil {
		return DayCost{}, 0, err
	}
	d := DayCost{ByCurrency: frozen.ByCurrency, Unknown: frozen.Unknown, Unpriced: min(n, r.Requests)}
	hasPrices := p != nil && HasAnyPrice(*p)
	if !hasPrices && p != nil && r.EstimatedCost == 0 {
		d.Unpriced = max(d.Unpriced, r.Requests-frozen.PricedThrough)
	}
	d.UnpricedByCurrency = frozen.UnpricedByCurrency
	remaining := d.Unpriced
	for _, count := range d.UnpricedByCurrency {
		remaining -= count
	}
	if remaining > 0 {
		// Pre-attribution counters provide no evidence of the request currency.
		if d.UnpricedByCurrency == nil {
			d.UnpricedByCurrency = map[string]int64{}
		}
		d.UnpricedByCurrency[""] += remaining
	}
	priced := r.Requests - d.Unpriced
	if r.EstimatedCost == 0 && !(hasPrices && priced > frozen.PricedThrough) {
		return d, priced, nil
	}
	var currency *string
	if p != nil {
		currency = EffectiveProviderCurrency(*p)
		d.CurrencyAssumed = currency != nil && ProviderCurrency(*p) == nil
	}
	if currency == nil {
		c, _, err := tx.GetKV(ctx, "provider_currency:"+r.ProviderID)
		if err != nil {
			return DayCost{}, 0, err
		}
		if c != "" {
			currency = &c
		}
	}
	if currency == nil {
		d.Unknown = append(d.Unknown, r.EstimatedCost)
	} else {
		if d.ByCurrency == nil {
			d.ByCurrency = make(map[string]float64)
		}
		d.ByCurrency[NormalizeCurrency(*currency)] += r.EstimatedCost
	}
	return d, priced, nil
}

func readFrozen(ctx context.Context, tx db.Store, day, id string) (f frozenCost, err error) {
	raw, ok, err := tx.GetKV(ctx, frozenCostPrefix+day+":"+id)
	if err == nil && ok {
		if err = json.Unmarshal([]byte(raw), &f); err != nil {
			return f, fmt.Errorf("read frozen cost for %s on %s: %w", id, day, err)
		}
		f.ByCurrency, _ = model.NormalizeCurrencyBuckets(f.ByCurrency)
		f.UnpricedByCurrency, _ = model.NormalizeCurrencyBuckets(f.UnpricedByCurrency)
	}
	return f, err
}

func (f frozenCost) save(ctx context.Context, tx db.Store, day, id string) error {
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return tx.SetKV(ctx, frozenCostPrefix+day+":"+id, string(raw))
}

func dayCostBoundaryChanged(old, next model.Provider) bool {
	a, b := EffectiveProviderCurrency(old), EffectiveProviderCurrency(next)
	return HasAnyPrice(old) != HasAnyPrice(next) || (a == nil) != (b == nil) || (a != nil && b != nil && *a != *b)
}

// freezeDayCost must run in the same transaction as the currency change.
func freezeDayCost(ctx context.Context, tx db.Store, old model.Provider, today string) error {
	rows, err := tx.ListUsageDaily(ctx, today)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.Day != today || r.ProviderID != old.ID {
			continue
		}
		d, priced, err := dayCost(ctx, tx, r, &old)
		if err != nil {
			return err
		}
		if d.Unpriced > 0 {
			if err := tx.SetKV(ctx, UnpricedKey(old.ID, today), strconv.FormatInt(d.Unpriced, 10)); err != nil {
				return err
			}
		}
		f := frozenCost{UnpricedByCurrency: d.UnpricedByCurrency, ByCurrency: d.ByCurrency, Unknown: d.Unknown, PricedThrough: priced}
		if err := f.save(ctx, tx, today, old.ID); err != nil {
			return err
		}
		return tx.AddUsageDaily(ctx, model.UsageDaily{ProviderID: old.ID, Day: today, EstimatedCost: -r.EstimatedCost})
	}
	return nil
}

// ReadDailyUsage reads the ledger, currency and frozen estimates from a
// single database snapshot. Resources can supply providers from its injected
// source when they are not backed by settings rows.
func ReadDailyUsage(ctx context.Context, st db.Store, now func() time.Time, allDays bool, providers []model.Provider) (today string, rows []model.UsageDaily, costs map[string]DayCost, err error) {
	err = st.Tx(ctx, func(tx db.Store) error {
		// The first SELECT pins SQLite's deferred transaction to a snapshot.
		stored, err := tx.ListProviders(ctx)
		if err != nil {
			return err
		}
		today = now().Local().Format(time.DateOnly)
		since := today
		if allDays {
			since = ""
		}
		rows, err = tx.ListUsageDaily(ctx, since)
		if err != nil {
			return err
		}
		byID := make(map[string]*model.Provider)
		for _, p := range stored {
			byID[p.ID] = &p
		}
		for _, p := range providers {
			if byID[p.ID] != nil {
				continue
			}
			// A deleted provider's currency archive takes precedence over a
			// resource sampler that fetched its provider list before deletion.
			if _, archived, err := tx.GetKV(ctx, "provider_currency:"+p.ID); err != nil {
				return err
			} else if archived {
				continue
			}
			if _, archived, err := tx.GetKV(ctx, archivedProviderType+p.ID); err != nil {
				return err
			} else if !archived {
				byID[p.ID] = &p
			}
		}
		costs = make(map[string]DayCost)
		for id, p := range byID {
			if p.Caps().DailyBudget && HasAnyPrice(*p) {
				c := EffectiveProviderCurrency(*p)
				costs[id] = DayCost{ByCurrency: map[string]float64{*c: 0}, CurrencyAssumed: ProviderCurrency(*p) == nil}
			}
		}
		for _, r := range rows {
			if r.Day != today {
				continue
			}
			p := byID[r.ProviderID]
			subscription := p != nil && !p.Caps().DailyBudget
			if p == nil {
				subscription = r.EquivCost != nil || r.EquivUnpricedRequests > 0 || r.UsageMissingRequests > 0 || r.EquivCurrency != ""
				if !subscription {
					kind, _, err := tx.GetKV(ctx, archivedProviderType+r.ProviderID)
					if err != nil {
						return err
					}
					subscription = !model.CapsFor(kind).DailyBudget
				}
			}
			if subscription {
				costs[r.ProviderID] = DayCost{Subscription: true}
				continue
			}
			d, _, err := dayCost(ctx, tx, r, p)
			if err != nil {
				return err
			}
			if r.Requests > 0 && d.Unpriced == r.Requests {
				d.ByCurrency, d.Unknown = nil, nil // no request has a usable estimate
			}
			costs[r.ProviderID] = d
		}
		return nil
	})
	return
}

// RecordRequest prices and writes a response under the same database
// snapshot. A concurrent edit takes effect wholly before or after it,
// including an edit that changes both the tariff and its currency.
func (s *Service) RecordRequest(ctx context.Context, st db.Store, u model.UsageDaily, modelName string, start time.Time, now func() time.Time, usageComplete bool) (estimate model.RequestEstimate, err error) {
	err = st.Tx(ctx, func(tx db.Store) error {
		p, err := tx.GetProvider(ctx, u.ProviderID)
		u.Day = now().Local().Format(time.DateOnly)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return err
		}
		if err == nil {
			estimate.Amount, estimate.Currency, estimate.Priced = requestCost(p, parseProviderTariff(p.Tariff), s.HolidaySet(), modelName, start, u.PromptTokens, u.CacheHitTokens, u.CompletionTokens)
		}
		if !usageComplete {
			estimate.Amount, estimate.Priced = 0, false
		}
		u.EstimatedCost = estimate.Amount
		if estimate.Priced && estimate.Currency != *EffectiveProviderCurrency(p) {
			f, err := readFrozen(ctx, tx, u.Day, p.ID)
			if err != nil {
				return err
			}
			if f.ByCurrency == nil {
				f.ByCurrency = map[string]float64{}
			}
			f.ByCurrency[estimate.Currency] += estimate.Amount
			f.PricedThrough += u.Requests
			if err := f.save(ctx, tx, u.Day, p.ID); err != nil {
				return err
			}
			u.EstimatedCost = 0
		}
		if err := tx.AddUsageDaily(ctx, u); err != nil {
			return err
		}
		if !estimate.Priced {
			f, err := readFrozen(ctx, tx, u.Day, u.ProviderID)
			if err != nil {
				return err
			}
			currency := estimate.Currency
			if currency == "" && p.Currency != nil {
				currency = NormalizeCurrency(*p.Currency)
			}
			if f.UnpricedByCurrency == nil {
				f.UnpricedByCurrency = map[string]int64{}
			}
			f.UnpricedByCurrency[currency]++
			if err := f.save(ctx, tx, u.Day, u.ProviderID); err != nil {
				return err
			}
			return addUnpricedRequest(ctx, tx, u.ProviderID, u.Day)
		}
		return nil
	})
	return
}
