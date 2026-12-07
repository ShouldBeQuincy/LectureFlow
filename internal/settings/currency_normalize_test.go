// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package settings

import (
	"errors"
	"testing"

	"lectureflow/internal/model"
)

func TestCurrencyAliases(t *testing.T) {
	for input, want := range map[string]string{"rmb": "CNY", " RMB ": "CNY", "cny": "CNY", "usd": "USD"} {
		if got := NormalizeCurrency(input); got != want {
			t.Errorf("%q: %q, want %q", input, got, want)
		}
	}
}

func TestCurrencyRequiredForNewPricesButLegacyEditAllowed(t *testing.T) {
	st := openStore(t)
	ctx := bg()
	if err := st.SetKV(ctx, model.KVSettingsImported, "1"); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	name, typ, url, key := "legacy-priced", model.ProviderOpenAI, "https://api.example.com", "sk-test"
	one, zero := 1.0, 0.0
	in := ProviderInput{Name: &name, Type: &typ, BaseURL: &url, APIKey: &key, PriceInput: &one, PriceCacheHit: &zero, PriceOutput: &zero, RequireCurrency: true}
	if _, err := s.CreateProvider(ctx, in); !hasCurrencyRequired(err) {
		t.Fatalf("new priced without currency: %v", err)
	}
	in.RequireCurrency = false // simulate an existing database from before this validation
	p, err := s.CreateProvider(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	newName := "legacy-renamed"
	if _, err := s.UpdateProvider(ctx, p.ID, ProviderInput{Name: &newName, RequireCurrency: true}); err != nil {
		t.Fatalf("unrelated edit of legacy provider: %v", err)
	}
	two := 2.0
	if _, err := s.UpdateProvider(ctx, p.ID, ProviderInput{PriceInput: &two, RequireCurrency: true}); !hasCurrencyRequired(err) {
		t.Fatalf("price change without currency: %v", err)
	}
	cny := "CNY"
	if _, err := s.UpdateProvider(ctx, p.ID, ProviderInput{PriceInput: &two, Currency: &cny, RequireCurrency: true}); err != nil {
		t.Fatalf("price change with currency: %v", err)
	}
}

func hasCurrencyRequired(err error) bool {
	var coded *model.CodedError
	return errors.As(err, &coded) && coded.Info.Code == CodeCurrencyRequired
}

// A downgrade reads only daily_budget. Its scalar must be the smallest
// positive limit, even when another currency is explicitly unlimited.
func TestLegacyBudgetAliasUsesSmallestPositiveCurrency(t *testing.T) {
	s, _ := newService(t)
	for _, tc := range []struct {
		name    string
		budgets map[string]float64
		want    float64
	}{
		{"two positive", map[string]float64{"CNY": 10, "USD": 3}, 3},
		{"ignore zero", map[string]float64{"CNY": 10, "USD": 0}, 10},
		{"all unlimited", map[string]float64{"CNY": 0, "USD": 0}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.SetGeneral(bg(), model.GeneralSettings{DailyBudgets: tc.budgets, DailyBudgetsConfirmed: true}); err != nil {
				t.Fatal(err)
			}
			if got := s.General().DailyBudget; got != tc.want {
				t.Fatalf("downgrade alias = %v, want %v", got, tc.want)
			}
		})
	}
}
