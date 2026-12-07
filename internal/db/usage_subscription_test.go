// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package db

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"lectureflow/internal/model"
)

// oai-step4: usage_daily of the subscription providers.
func TestAddSubscriptionUsage(t *testing.T) {
	ctx := context.Background()
	st := openTest(t)
	ss, ok := st.(SubscriptionUsageStore)
	if !ok {
		t.Fatal("the SQL store does not record subscription usage")
	}
	f := func(v float64) *float64 { return &v }
	add := func(u model.UsageDaily) string {
		t.Helper()
		cur, err := ss.AddSubscriptionUsage(ctx, u)
		if err != nil {
			t.Fatal(err)
		}
		return cur
	}
	get := func(p, day string) model.UsageDaily {
		t.Helper()
		rows, err := st.ListUsageDaily(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.ProviderID == p && r.Day == day {
				return r
			}
		}
		t.Fatalf("no row %s/%s", p, day)
		return model.UsageDaily{}
	}
	const day = "2026-11-23"

	// A new row without a cost: NULL, no currency.
	if cur := add(model.UsageDaily{ProviderID: "s", Day: day, Requests: 1, PromptTokens: 100, CacheHitTokens: 40, CompletionTokens: 10}); cur != "" {
		t.Fatalf("currency %q", cur)
	}
	want := model.UsageDaily{ProviderID: "s", Day: day, Requests: 1, PromptTokens: 100, CacheHitTokens: 40, CompletionTokens: 10}
	if got := get("s", day); !reflect.DeepEqual(got, want) {
		t.Fatalf("new row %+v", got)
	}
	// NULL takes the first cost; then the costs add up.
	if cur := add(model.UsageDaily{ProviderID: "s", Day: day, Requests: 1, PromptTokens: 1, EquivCost: f(0.25), EquivCurrency: "USD"}); cur != "USD" {
		t.Fatalf("currency %q", cur)
	}
	add(model.UsageDaily{ProviderID: "s", Day: day, Requests: 1, EquivCost: f(0.5), EquivCurrency: "USD"})
	// No cost (the caller counts it as unpriced): the sum stays. A request
	// without usage.
	add(model.UsageDaily{ProviderID: "s", Day: day, Requests: 1, CompletionTokens: 5, EquivUnpricedRequests: 1})
	add(model.UsageDaily{ProviderID: "s", Day: day, Requests: 1, UsageMissingRequests: 1})
	want = model.UsageDaily{ProviderID: "s", Day: day, Requests: 5, PromptTokens: 101, CacheHitTokens: 40, CompletionTokens: 15,
		EquivCost: f(0.75), EquivCurrency: "USD", UsageMissingRequests: 1, EquivUnpricedRequests: 1}
	if got := get("s", day); !reflect.DeepEqual(got, want) {
		t.Fatalf("summed %+v", got)
	}
	// Another currency: the row keeps its own and its sum; the counts add,
	// and the cost left out counts as unpriced.
	if cur := add(model.UsageDaily{ProviderID: "s", Day: day, Requests: 1, PromptTokens: 9, EquivCost: f(3), EquivCurrency: "CNY"}); cur != "USD" {
		t.Fatalf("currency %q, want the kept USD", cur)
	}
	want.Requests, want.PromptTokens, want.EquivUnpricedRequests = 6, 110, 2
	if got := get("s", day); !reflect.DeepEqual(got, want) {
		t.Fatalf("other currency %+v", got)
	}
	// A cost without its currency: refused, nothing written.
	if _, err := ss.AddSubscriptionUsage(ctx, model.UsageDaily{ProviderID: "s", Day: day, Requests: 1, EquivCost: f(3)}); !errors.Is(err, ErrSubscriptionUsageCurrency) {
		t.Fatalf("a cost without a currency: %v", err)
	}
	if got := get("s", day); !reflect.DeepEqual(got, want) {
		t.Fatalf("written anyway %+v", got)
	}
	// A new row with a cost.
	add(model.UsageDaily{ProviderID: "s", Day: "2026-11-24", Requests: 1, EquivCost: f(0.1), EquivCurrency: "CNY"})
	if got := get("s", "2026-11-24"); got.EquivCost == nil || *got.EquivCost != 0.1 || got.EquivCurrency != "CNY" || got.Requests != 1 {
		t.Fatalf("new row with a cost %+v", got)
	}

	// estimated_cost is never written; AddUsageDaily never writes the
	// subscription columns.
	if err := st.AddUsageDaily(ctx, model.UsageDaily{ProviderID: "s", Day: day, Requests: 1, PromptTokens: 1, EstimatedCost: 0.5}); err != nil {
		t.Fatal(err)
	}
	want.Requests, want.PromptTokens, want.EstimatedCost = 7, 111, 0.5
	if got := get("s", day); !reflect.DeepEqual(got, want) {
		t.Fatalf("after AddUsageDaily %+v", got)
	}
	add(model.UsageDaily{ProviderID: "s", Day: day, Requests: 1})
	if got := get("s", day); got.EstimatedCost != 0.5 || got.Requests != 8 {
		t.Fatalf("estimated_cost changed %+v", got)
	}

	// Inside a transaction too; a row needs its key.
	if err := st.Tx(ctx, func(tx Store) error {
		_, err := tx.(SubscriptionUsageStore).AddSubscriptionUsage(ctx, model.UsageDaily{ProviderID: "t", Day: day, Requests: 1})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := get("t", day); got.Requests != 1 {
		t.Fatalf("in a transaction %+v", got)
	}
	if _, err := ss.AddSubscriptionUsage(ctx, model.UsageDaily{Day: day, Requests: 1}); err == nil {
		t.Fatal("a row without a provider")
	}
}
