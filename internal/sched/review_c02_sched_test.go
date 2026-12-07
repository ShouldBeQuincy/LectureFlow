// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Independent review evidence for C02 (per-currency costs and daily
// budgets, no conversion). Each test states the behaviour the change should
// have; a failing test is a review finding, a passing one a guard.

package sched

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/settings"
	"lectureflow/internal/state"
)

func reviewCurrency(t *testing.T, set *settings.Service, p model.Provider, cur string) {
	t.Helper()
	if _, err := set.UpdateProvider(context.Background(), p.ID, settings.ProviderInput{Currency: &cur}); err != nil {
		t.Fatal(err)
	}
}

// R-retry: a retry keeps the job's stats (scheduler.go start: r.stats =
// r.job.Stats) while RetryWith may give the job a snapshot of another
// provider, so the next attempt prices its responses in another currency.
// The amounts of the two attempts must not be added under one label.
func TestReviewC02RetryAcrossCurrenciesKeepsAmountsApart(t *testing.T) {
	r := &run{}
	r.stats = model.JobStats{PromptTokens: 3000, Requests: 3, EstimatedCost: 0.30, CostCurrency: "CNY"} // attempt 1 (DeepSeek)

	r.addEstimate(1000, 100, 0, model.RequestEstimate{Amount: 0.59, Currency: "USD", Priced: true})
	if r.stats.CostCurrency == "USD" && r.stats.EstimatedCost > 0.59+1e-9 {
		t.Errorf("¥0.30 of the first attempt and US$0.59 of the retry are one amount labelled %s: estimated_cost=%v", r.stats.CostCurrency, r.stats.EstimatedCost)
	}
}

// R-retry (end to end): the summary job spends with a CNY provider and
// fails; the user retries it "with the current settings" (state.RetryWith,
// the same job and its stats) on a USD provider.
func TestReviewC02RetryWithAnotherProviderMixesCurrencies(t *testing.T) {
	var attempt atomic.Int32
	sum := &fakeStage{name: model.StageSummary, res: ResourceAPI, run: func(ctx context.Context, id string, p func(float64)) error {
		ReportUsage(ctx, 1_000_000, 0, 0) // priced with the run's provider: its input price
		if attempt.Add(1) == 1 {
			return Permanent(errors.New("review: the first provider gives up"))
		}
		return nil
	}}
	e := newEnv(t, nil, allInstant(sum)...)
	cny := e.provider("dscny", 4, 0.30, 0.30, 0.30)
	usd := e.provider("oaiusd", 4, 0.59, 0.59, 0.59)
	for id, cur := range map[string]string{cny.ID: "CNY", usd.ID: "USD"} {
		c := cur
		if _, err := e.s.set.UpdateProvider(e.ctx, id, settings.ProviderInput{Currency: &c}); err != nil {
			t.Fatal(err)
		}
	}
	e.assign(cny.ID, "model-a", llmStages...)
	l := e.lecture()
	e.start()
	j := e.waitStatus(l.ID, model.StageSummary, model.StatusFailed)
	if j.Stats.CostCurrency != "CNY" || math.Abs(j.Stats.EstimatedCost-0.30) > 1e-9 {
		t.Fatalf("precondition: attempt 1 recorded ¥0.30: %+v", j.Stats)
	}
	e.assign(usd.ID, "model-b", llmStages...)
	snap := model.MarshalSnapshot(model.LLMSnapshot{ProviderID: usd.ID, ProviderName: usd.Name, Model: "model-b"})
	if err := state.RetryWith(e.ctx, e.st, e.dataDir, model.ScopeLecture, l.ID, model.StageSummary, map[string]string{model.StageSummary: snap}); err != nil {
		t.Fatal(err)
	}
	j = e.waitStatus(l.ID, model.StageSummary, model.StatusDone)
	t.Logf("after the retry: estimated_cost=%v cost_currency=%q (¥0.30 + US$0.59 recorded)", j.Stats.EstimatedCost, j.Stats.CostCurrency)
	if j.Stats.EstimatedCost > 0.59+1e-9 && j.Stats.CostCurrency != "" {
		t.Errorf("the job's one amount %v adds ¥0.30 and US$0.59 and is labelled %q (shown as such on the stage card, the lecture total and usage_total)", j.Stats.EstimatedCost, j.Stats.CostCurrency)
	}
}

// R-deleted: usage_daily has no currency; the spend of a provider deleted
// later the same day must stay in its own currency for the budget.
func TestReviewC02DeletedProviderSpendStaysInItsCurrency(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	cny := mkProvider(t, set, "deepseek", 2, 1000, 1, 0, 0)
	usdA := mkProvider(t, set, "openai-a", 2, 1000, 1, 0, 0)
	usdB := mkProvider(t, set, "openai-b", 2, 1000, 1, 0, 0)
	reviewCurrency(t, set, cny, "CNY")
	reviewCurrency(t, set, usdA, "USD")
	reviewCurrency(t, set, usdB, "USD")
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"CNY": 1, "USD": 1}}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
	pool.RecordUsage(ctx, usdA.ID, 2_000_000, 0, 0) // US$2 >= US$1
	if !pool.BudgetExceededFor(ctx, usdB.ID) || pool.BudgetExceededFor(ctx, cny.ID) {
		t.Fatal("precondition: USD over budget, CNY not")
	}
	if _, err := set.DeleteProvider(ctx, usdA.ID); err != nil {
		t.Fatal(err)
	}
	u, err := pool.UsageToday(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("after deleting the USD provider: cost_by_currency=%v", u.CostByCurrency)
	if !pool.BudgetExceededFor(ctx, usdB.ID) {
		t.Errorf("US$2 spent today by a provider deleted afterwards no longer counts against the USD budget")
	}
	if pool.BudgetExceededFor(ctx, cny.ID) {
		t.Errorf("US$2 spent today by a deleted provider now holds the CNY providers (counted as ¥2)")
	}
}

// R-zero: with no price at all, or with every request of the day unpriced
// (D3), the amount is unknown: the per-currency map must not carry 0 (the
// diagnostics page shows any key of it as "¥0.00").
func TestReviewC02UnknownCostHasNoCurrencyEntry(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	free := mkProvider(t, set, "no prices", 2, 1000)
	pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
	pool.RecordUsage(ctx, free.ID, 1000, 0, 100)
	u, err := pool.UsageToday(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if u.EstimatedCost != nil {
		t.Fatalf("precondition: no price, estimated_cost %v", *u.EstimatedCost)
	}
	if len(u.CostByCurrency) != 0 {
		t.Errorf("no price configured: cost_by_currency=%v (an unknown amount reaches the page as 0)", u.CostByCurrency)
	}
}

// R-migrate: an old database has only general.daily_budget. Scenarios of
// the providers it may have; budget 5 was compared with the numeric sum of
// every provider's estimate before the change.
func TestReviewC02LegacyBudgetMigration(t *testing.T) {
	type prov struct {
		name, currency string // currency "" = none set
		priced         bool
	}
	cases := []struct {
		name  string
		provs []prov
		// want: the currencies whose spending the old value must still limit
		limited []string
	}{
		{"only USD", []prov{{"openai", "USD", true}}, []string{"USD"}},
		{"only CNY", []prov{{"deepseek", "CNY", true}}, []string{"CNY"}},
		{"legacy import (prices, no currency)", []prov{{"deepseek", "", true}}, []string{"CNY"}},
		{"no priced provider", []prov{{"local", "", false}}, nil},
		{"CNY and USD", []prov{{"deepseek", "CNY", true}, {"openai", "USD", true}}, []string{"CNY", "USD"}},
		{"legacy import and USD", []prov{{"deepseek", "", true}, {"openai", "USD", true}}, []string{"CNY", "USD"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, set := poolSettings(t)
			ctx := context.Background()
			ids := map[string]string{}
			for _, p := range tc.provs {
				var m model.Provider
				if p.priced {
					m = mkProvider(t, set, p.name, 2, 1000, 1, 0, 0)
				} else {
					m = mkProvider(t, set, p.name, 2, 1000)
				}
				if p.currency != "" {
					reviewCurrency(t, set, m, p.currency)
				}
				cur := p.currency
				if cur == "" {
					cur = "CNY"
				}
				ids[cur] = m.ID
			}
			// what an older LectureFlow wrote
			if err := st.SetKV(ctx, model.KVSettingsGeneral, `{"keep_original_media":true,"notifications":true,"daily_budget":5}`); err != nil {
				t.Fatal(err)
			}
			if err := set.Load(ctx); err != nil {
				t.Fatal(err)
			}
			g := set.General()
			t.Logf("daily_budget=%v → daily_budgets=%v", g.DailyBudget, g.DailyBudgets)
			if g.DailyBudget != 5 {
				t.Fatalf("legacy value lost: %+v", g)
			}
			pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
			for _, cur := range tc.limited {
				pool.RecordUsage(ctx, ids[cur], 6_000_000, 0, 0) // 6 >= 5 in that currency
				if !pool.BudgetExceededFor(ctx, ids[cur]) {
					t.Errorf("%s spending of 6 is no longer limited by the old daily budget 5 (it was before the upgrade): daily_budgets=%v", cur, g.DailyBudgets)
				}
			}
		})
	}
}

// R-flip: the legacy value is only kept in memory until the general
// settings are saved, and Load runs on every provider change: adding a
// provider must not move an upgraded budget to another currency.
func TestReviewC02LegacyBudgetDoesNotMoveWhenAProviderIsAdded(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	usd := mkProvider(t, set, "openai", 2, 1000, 1, 0, 0)
	reviewCurrency(t, set, usd, "USD")
	if err := st.SetKV(ctx, model.KVSettingsGeneral, `{"keep_original_media":true,"notifications":true,"daily_budget":5}`); err != nil {
		t.Fatal(err)
	}
	if err := set.Load(ctx); err != nil {
		t.Fatal(err)
	}
	before := set.General().DailyBudgets
	if before["USD"] != 5 {
		t.Fatalf("precondition: USD-only database: %v", before)
	}
	cny := mkProvider(t, set, "deepseek", 2, 1000, 1, 0, 0) // the user adds DeepSeek; nothing else
	reviewCurrency(t, set, cny, "CNY")
	after := set.General().DailyBudgets
	t.Logf("before %v, after adding a CNY provider %v", before, after)
	if after["USD"] != 5 {
		t.Errorf("adding a CNY provider moved the upgraded budget: %v → %v (USD spending is now unlimited)", before, after)
	}
}

// R-zero-semantics: 0 or an absent currency is "no limit", as the single
// value's 0 was before (guard).
func TestReviewC02ZeroAndAbsentAreUnlimited(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	cny := mkProvider(t, set, "deepseek", 2, 1000, 1, 0, 0)
	usd := mkProvider(t, set, "openai", 2, 1000, 1, 0, 0)
	eur := mkProvider(t, set, "mistral", 2, 1000, 1, 0, 0)
	reviewCurrency(t, set, cny, "CNY")
	reviewCurrency(t, set, usd, "USD")
	reviewCurrency(t, set, eur, "EUR")
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"CNY": 0, "USD": 1}}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
	pool.RecordUsage(ctx, cny.ID, 50_000_000, 0, 0)
	pool.RecordUsage(ctx, eur.ID, 50_000_000, 0, 0)
	if pool.BudgetExceededFor(ctx, cny.ID) || pool.BudgetExceededFor(ctx, eur.ID) || pool.BudgetExceededFor(ctx, usd.ID) {
		t.Fatal("0 / absent currency must not limit, and other currencies' spend must not count for USD")
	}
	pool.RecordUsage(ctx, usd.ID, 1_000_000, 0, 0)
	if !pool.BudgetExceededFor(ctx, usd.ID) || pool.BudgetExceededFor(ctx, cny.ID) {
		t.Fatal("USD reached exactly 1 >= 1: held; CNY not")
	}
	if !pool.BudgetExceeded(ctx) {
		t.Fatal("the top-bar flag (budget_hit) must be on while one currency is over")
	}
}

// R-float: the budget compares float sums (as before the change). 0.7 + 0.1
// is 0.7999999999999999 in float64, so a budget of 0.8 is not reached and
// one more request is sent (characterisation: same as the single budget).
func TestReviewC02FloatBoundary(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	cny := mkProvider(t, set, "deepseek", 2, 1000, 1, 0, 0) // 1 per million input tokens
	reviewCurrency(t, set, cny, "CNY")
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"CNY": 0.8}}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
	pool.RecordUsage(ctx, cny.ID, 700_000, 0, 0) // 0.7
	pool.RecordUsage(ctx, cny.ID, 100_000, 0, 0) // 0.1
	u, _ := pool.UsageToday(ctx)
	spent := u.CostByCurrency["CNY"]
	t.Logf("spent %.17g (exact 0.8: %v), exceeded %v", spent, spent == 0.8, pool.BudgetExceededFor(ctx, cny.ID))
	if math.Abs(spent-0.8) > 1e-12 {
		t.Fatalf("spent %v", spent)
	}
	if spent < 0.8 && pool.BudgetExceededFor(ctx, cny.ID) {
		t.Fatal("unexpected: float sum below 0.8 held")
	}
}

// slowStore makes the n-th and later ListUsageDaily wait for release.
type slowStore struct {
	db.Store
	*usageDelay
}

type usageDelay struct {
	calls   atomic.Int32
	from    atomic.Int32
	entered chan struct{}
	release chan struct{}
}

// A transaction uses another Store handle, but its reads must hit the
// same barrier and increment the same call count as nontransactional reads.
func (s *slowStore) Tx(ctx context.Context, fn func(db.Store) error) error {
	return s.Store.Tx(ctx, func(tx db.Store) error {
		return fn(&slowStore{Store: tx, usageDelay: s.usageDelay})
	})
}

func (s *slowStore) ListUsageDaily(ctx context.Context, since string) ([]model.UsageDaily, error) {
	if n := s.calls.Add(1); n >= s.from.Load() {
		select {
		case s.entered <- struct{}{}:
		default:
		}
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.Store.ListUsageDaily(ctx, since)
}

// R-flicker: while a job's request is held by the budget, waiting_for =
// budget (BudgetBlocked) must hold for the whole wait, also while the
// budget is read again (before the change: one count for the whole wait).
func TestReviewC02BlockedFlagHoldsDuringRecheck(t *testing.T) {
	base, set := poolSettings(t)
	ctx := context.Background()
	cny := mkProvider(t, set, "deepseek", 2, 1000, 1, 0, 0)
	reviewCurrency(t, set, cny, "CNY")
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"CNY": 1}}); err != nil {
		t.Fatal(err)
	}
	base0 := NewPoolWithSettings(base, set, PoolOptions{})
	base0.RecordUsage(ctx, cny.ID, 2_000_000, 0, 0)
	ss := &slowStore{Store: base, usageDelay: &usageDelay{entered: make(chan struct{}, 1), release: make(chan struct{})}}
	ss.from.Store(1 << 30)
	pool := NewPoolWithSettings(ss, set, PoolOptions{BudgetPoll: 20 * time.Millisecond, BudgetCacheTTL: -1})
	jctx, cancel := context.WithCancel(WithJob(ctx, model.Job{ID: "J1"}))
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		rel, err := pool.Acquire(jctx, cny.ID)
		if rel != nil {
			rel()
		}
		errc <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !pool.BudgetBlocked("J1") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !pool.BudgetBlocked("J1") {
		t.Fatal("precondition: not budget blocked")
	}
	ss.from.Store(ss.calls.Load() + 1) // the next read of the budget waits
	select {
	case <-ss.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("no re-check")
	}
	blocked := pool.BudgetBlocked("J1")
	close(ss.release)
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire: %v", err)
	}
	if !blocked {
		t.Errorf("waiting_for=budget drops while the budget is read again (the stage shows no wait reason for that moment)")
	}
}

// R-midnight: a request held by the budget resumes at local midnight; the
// wait is cut at midnight (before the change: min(BudgetPoll, midnight)).
func TestReviewC02HeldRequestResumesAtMidnight(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	cny := mkProvider(t, set, "deepseek", 2, 1000, 1, 0, 0)
	reviewCurrency(t, set, cny, "CNY")
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"CNY": 1}}); err != nil {
		t.Fatal(err)
	}
	l := time.Now().In(time.Local)
	midnight := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.Local).AddDate(0, 0, 1)
	startFake, startReal := midnight.Add(-300*time.Millisecond), time.Now()
	now := func() time.Time { return startFake.Add(time.Since(startReal)) }
	pool := NewPoolWithSettings(st, set, PoolOptions{Now: now, BudgetPoll: 3 * time.Second, BudgetCacheTTL: -1})
	pool.RecordUsage(ctx, cny.ID, 2_000_000, 0, 0) // today (before midnight): ¥2 >= ¥1
	if !pool.BudgetExceededFor(ctx, cny.ID) {
		t.Fatal("precondition: held before midnight (the fake clock passed midnight first: slow machine, run again)")
	}
	dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rel, err := pool.Acquire(dctx, cny.ID)
	if err != nil {
		t.Errorf("a request held at 23:59:59.7 was not let through within 2 s after midnight: %v", err)
		return
	}
	rel()
}
