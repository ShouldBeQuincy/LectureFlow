// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

// Compare each currency's ledger and budget gate with the estimates returned for individual requests.

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

type expectedLedger struct {
	byCurrency map[string]float64
	requests   int64
	unpriced   int64
	trace      []string
}

func (l *expectedLedger) logf(format string, a ...any) {
	l.trace = append(l.trace, fmt.Sprintf(format, a...))
}

func randomModelTariff(r *rand.Rand) string {
	models := []string{}
	for _, m := range []string{"m1", "m2"} {
		if r.Intn(3) == 0 {
			continue
		}
		cur := []string{"", "CNY", "USD", "EUR"}[r.Intn(4)]
		entry := fmt.Sprintf(`"%s":{"input":%d,"input_cache_hit":0,"output":0`, m, 1+r.Intn(4))
		if cur != "" {
			entry += fmt.Sprintf(`,"currency":"%s"`, cur)
		}
		models = append(models, entry+"}")
	}
	return `{"timezone":"UTC","peak_windows":[],"models":{` + strings.Join(models, ",") + `}}`
}

func checkRecordedLedger(t *testing.T, seed int64, step int, pool *Pool, l *expectedLedger) bool {
	t.Helper()
	u, err := pool.UsageToday(context.Background())
	if err != nil {
		t.Errorf("seed %d step %d: UsageToday: %v", seed, step, err)
		return false
	}
	ok := true
	keys := map[string]bool{}
	for c := range u.CostByCurrency {
		keys[c] = true
	}
	for c := range l.byCurrency {
		keys[c] = true
	}
	for c := range keys {
		if math.Abs(u.CostByCurrency[c]-l.byCurrency[c]) > 1e-6 {
			ok = false
		}
	}
	unknown := 0.0
	for _, v := range u.UnknownCosts {
		unknown += v
	}
	if unknown != 0 || u.Requests != l.requests {
		ok = false
	}
	if !ok {
		start := max(0, len(l.trace)-14)
		t.Errorf("seed %d step %d: the ledger differs from what was recorded\n  recorded: %v requests=%d unpriced=%d\n  ledger:   %v unknown=%v requests=%d unpriced=%d\n  last steps:\n    %s",
			seed, step, l.byCurrency, l.requests, l.unpriced, u.CostByCurrency, u.UnknownCosts, u.Requests, u.Unpriced,
			strings.Join(l.trace[start:], "\n    "))
	}
	return ok
}

func TestLedgerKeepsEveryRecordedAmountInItsCurrency(t *testing.T) {
	const seeds, steps = 5, 120
	failures := 0
	for seed := int64(1); seed <= seeds && failures < 3; seed++ {
		r := rand.New(rand.NewSource(seed))
		st, set := poolSettings(t)
		ctx := context.Background()
		budgets := map[string]float64{"CNY": 25, "USD": 25, "EUR": 25}
		if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: budgets, DailyBudgetsConfirmed: true}); err != nil {
			t.Fatal(err)
		}
		pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
		l := &expectedLedger{byCurrency: map[string]float64{}}
		n := 0
		create := func() string {
			n++
			var p model.Provider
			if r.Intn(3) == 0 {
				p = mkProvider(t, set, fmt.Sprintf("p%d-%d", seed, n), 4, 0)
				l.logf("create %s without prices", p.Name)
			} else {
				price := float64(1 + r.Intn(3))
				p = mkProvider(t, set, fmt.Sprintf("p%d-%d", seed, n), 4, 0, price, 0, 0)
				l.logf("create %s price %g", p.Name, price)
			}
			return p.ID
		}
		live := []string{create(), create()}
		var gone []string
		for step := 0; step < steps; step++ {
			i := r.Intn(len(live))
			id := live[i]
			name := id[:6]
			var err error
			switch op := r.Intn(12); {
			case op < 5: // a response is recorded
				target := id
				if len(gone) > 0 && r.Intn(8) == 0 {
					target = gone[r.Intn(len(gone))] // in flight when its provider was deleted
				}
				mdl := []string{"", "m1", "m2", "other"}[r.Intn(4)]
				_, wantCur, wantPriced := set.RequestCost(target, mdl, time.Now(), 1_000_000, 0, 0)
				e := pool.RecordRequestCost(ctx, target, mdl, time.Now(), 1_000_000, 0, 0)
				l.requests++
				if e.Priced {
					l.byCurrency[e.Currency] += e.Amount
				} else {
					l.unpriced++
				}
				l.logf("record %s model=%q -> %+v", target[:6], mdl, e)
				if e.Priced != wantPriced || (e.Priced && e.Currency != wantCur) {
					t.Errorf("seed %d step %d: recorded %+v, priced before as (%s,%v)", seed, step, e, wantCur, wantPriced)
				}
			case op == 5:
				cur := []string{"CNY", "USD", "EUR", "RMB", "usd"}[r.Intn(5)]
				_, err = set.UpdateProvider(ctx, id, settings.ProviderInput{Currency: &cur})
				l.logf("%s currency=%s err=%v", name, cur, err)
			case op == 6:
				none := ""
				_, err = set.UpdateProvider(ctx, id, settings.ProviderInput{Currency: &none})
				l.logf("%s currency cleared err=%v", name, err)
			case op == 7:
				price, zero := float64(1+r.Intn(3)), 0.0
				_, err = set.UpdateProvider(ctx, id, settings.ProviderInput{PriceInput: &price, PriceCacheHit: &zero, PriceOutput: &zero})
				l.logf("%s price=%g err=%v", name, price, err)
			case op == 8:
				_, err = set.UpdateProvider(ctx, id, settings.ProviderInput{ClearPrices: true})
				l.logf("%s prices cleared err=%v", name, err)
			case op == 9:
				tf := randomModelTariff(r)
				_, err = set.UpdateProvider(ctx, id, settings.ProviderInput{Tariff: &tf})
				l.logf("%s tariff=%s err=%v", name, tf, err)
			case op == 10:
				_, err = set.UpdateProvider(ctx, id, settings.ProviderInput{ClearTariff: true})
				l.logf("%s tariff cleared err=%v", name, err)
			default:
				if _, err = set.DeleteProvider(ctx, id); err == nil {
					gone = append(gone, id)
					live[i] = create()
				}
				l.logf("%s deleted err=%v", name, err)
			}
			if !checkRecordedLedger(t, seed, step, pool, l) {
				failures++
				break
			}
			// The gate of every live provider and model agrees with the sums.
			ids := append([]string(nil), live...)
			sort.Strings(ids)
			for _, pid := range ids {
				for _, mdl := range []string{"", "m1", "m2"} {
					_, cur, priced := set.RequestCost(pid, mdl, time.Now(), 0, 0, 0)
					if !priced {
						continue
					}
					want := l.byCurrency[cur] >= budgets[cur]-1e-9
					near := math.Abs(l.byCurrency[cur]-budgets[cur]) < 1e-6
					if got := pool.BudgetExceededForModel(ctx, pid, mdl); got != want && !near {
						t.Errorf("seed %d step %d: provider %s model %q (%s): gate=%v, spent %g of %g", seed, step, pid[:6], mdl, cur, got, l.byCurrency[cur], budgets[cur])
						failures++
					}
				}
			}
			if failures > 0 {
				break
			}
		}
		if seed <= 3 {
			refused := 0
			for _, line := range l.trace {
				if strings.Contains(line, "err=") && !strings.HasSuffix(line, "err=<nil>") {
					refused++
				}
			}
			t.Logf("seed %d: %d steps (%d edits refused), recorded %v, requests %d, unpriced %d, deleted providers %d",
				seed, len(l.trace), refused, l.byCurrency, l.requests, l.unpriced, len(gone))
		}
	}
}

// The same invariant with responses recorded while the providers are being
// edited: an edit takes effect wholly before or after a recorded response,
// so the sums by currency are still those of the returned estimates.
func TestLedgerUnderConcurrentEditsAndRecords(t *testing.T) {
	st, set := poolSettings(t)
	ctx := context.Background()
	pool := NewPoolWithSettings(st, set, PoolOptions{BudgetCacheTTL: -1})
	a := mkProvider(t, set, "a", 4, 0, 1, 0, 0)
	b := mkProvider(t, set, "b", 4, 0, 2, 0, 0)
	reviewCurrency(t, set, a, "CNY")
	reviewCurrency(t, set, b, "USD")
	ids := []string{a.ID, b.ID}

	type sum struct {
		byCurrency map[string]float64
		requests   int64
	}
	const recorders, perRecorder, edits = 4, 120, 90
	results := make(chan sum, recorders)
	stop := make(chan struct{})
	editorDone := make(chan error, 1)
	go func() {
		r := rand.New(rand.NewSource(7))
		var err error
		for i := 0; i < edits && err == nil; i++ {
			select {
			case <-stop:
				editorDone <- nil
				return
			default:
			}
			id := ids[r.Intn(len(ids))]
			switch r.Intn(5) {
			case 0, 1:
				cur := []string{"CNY", "USD", "EUR"}[r.Intn(3)]
				_, err = set.UpdateProvider(ctx, id, settings.ProviderInput{Currency: &cur})
			case 2:
				_, err = set.UpdateProvider(ctx, id, settings.ProviderInput{ClearPrices: true})
			case 3:
				price, zero := float64(1+r.Intn(3)), 0.0
				_, err = set.UpdateProvider(ctx, id, settings.ProviderInput{PriceInput: &price, PriceCacheHit: &zero, PriceOutput: &zero})
			default:
				tf := randomModelTariff(r)
				_, err = set.UpdateProvider(ctx, id, settings.ProviderInput{Tariff: &tf})
			}
		}
		editorDone <- err
	}()
	for g := 0; g < recorders; g++ {
		go func(g int) {
			r := rand.New(rand.NewSource(int64(100 + g)))
			s := sum{byCurrency: map[string]float64{}}
			for i := 0; i < perRecorder; i++ {
				e := pool.RecordRequestCost(ctx, ids[r.Intn(len(ids))], []string{"", "m1", "m2"}[r.Intn(3)], time.Now(), 1_000_000, 0, 0)
				s.requests++
				if e.Priced {
					s.byCurrency[e.Currency] += e.Amount
				}
			}
			results <- s
		}(g)
	}
	want := sum{byCurrency: map[string]float64{}}
	for g := 0; g < recorders; g++ {
		select {
		case s := <-results:
			want.requests += s.requests
			for c, v := range s.byCurrency {
				want.byCurrency[c] += v
			}
		case <-time.After(4 * time.Minute):
			t.Fatal("the recorders did not finish")
		}
	}
	close(stop)
	select {
	case err := <-editorDone:
		if err != nil {
			t.Fatalf("an edit failed: %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the editor did not finish")
	}
	u, err := pool.UsageToday(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	for c := range u.CostByCurrency {
		keys[c] = true
	}
	for c := range want.byCurrency {
		keys[c] = true
	}
	for c := range keys {
		if math.Abs(u.CostByCurrency[c]-want.byCurrency[c]) > 1e-6 {
			t.Errorf("%s: ledger %g, recorded %g", c, u.CostByCurrency[c], want.byCurrency[c])
		}
	}
	if len(u.UnknownCosts) != 0 || u.Requests != want.requests {
		t.Errorf("ledger unknown=%v requests=%d, recorded requests=%d", u.UnknownCosts, u.Requests, want.requests)
	}
	t.Logf("recorded %v in %d requests; ledger %v", want.byCurrency, want.requests, u.CostByCurrency)
}
