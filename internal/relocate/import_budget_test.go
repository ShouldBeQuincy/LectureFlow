// SPDX-License-Identifier: AGPL-3.0-or-later
package relocate

import (
	"context"
	"maps"
	"path/filepath"
	"testing"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
)

func TestImportedLedgerKeepsPerCurrencyBudget(t *testing.T) {
	e := newImportEnv(t)
	ctx := context.Background()
	open := func(dir string) (db.Store, *settings.Service) {
		t.Helper()
		st, err := db.Open(filepath.Join(dir, DBName))
		if err != nil {
			t.Fatal(err)
		}
		set, err := settings.Open(ctx, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := set.ApplyPhase2Defaults(ctx); err != nil {
			t.Fatal(err)
		}
		return st, set
	}
	src, set := open(e.src)
	usd, cny := "USD", "CNY"
	one, zero := 1.0, 0.0
	create := func(name string) model.Provider {
		url := "https://example.invalid/v1"
		typ := model.ProviderOpenAI
		p, err := set.CreateProvider(ctx, settings.ProviderInput{Name: &name, Type: &typ, BaseURL: &url, PriceInput: &one, PriceCacheHit: &zero, PriceOutput: &zero, Currency: &usd})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p, peer := create("edited"), create("USD peer")
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"USD": 2, "CNY": 9}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	pool := sched.NewPoolWithSettings(src, set, sched.PoolOptions{})
	pool.RecordUsage(ctx, p.ID, 2_000_000, 0, 0)
	if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{Currency: &cny}); err != nil {
		t.Fatal(err)
	}
	pool.RecordUsage(ctx, p.ID, 3_000_000, 0, 0)
	if _, err := set.DeleteProvider(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}
	if err := StageImport(ctx, ImportOptions{Src: e.src, DataDir: e.cur}); err != nil {
		t.Fatal(err)
	}
	if err := ApplyStaged(ctx, e.cur); err != nil {
		t.Fatal(err)
	}
	dst, set := open(e.cur)
	defer dst.Close()
	pool = sched.NewPoolWithSettings(dst, set, sched.PoolOptions{})
	u, err := pool.UsageToday(ctx)
	if err != nil || !maps.Equal(u.CostByCurrency, map[string]float64{"USD": 2, "CNY": 3}) || u.Requests != 2 || !pool.BudgetExceededFor(ctx, peer.ID) {
		t.Fatalf("usage=%+v budgets=%v gate=%t err=%v", u, set.General().DailyBudgets, pool.BudgetExceededFor(ctx, peer.ID), err)
	}
	t.Log("after StageImport + ApplyStaged + startup: deleted provider USD 2, CNY 3, USD peer blocked")
}
