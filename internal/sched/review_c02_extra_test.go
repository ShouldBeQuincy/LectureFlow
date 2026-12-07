// SPDX-License-Identifier: AGPL-3.0-or-later
// Review of C02: where an upgraded single budget ends up after later
// provider changes (characterisation; logged, not asserted).

package sched

import (
	"context"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

func TestReviewC02ExtraMigrationStability(t *testing.T) {
	ctx := context.Background()
	old := `{"keep_original_media":true,"notifications":true,"daily_budget":5}`

	t.Run("mixed, then the CNY provider is deleted", func(t *testing.T) {
		st, set := poolSettings(t)
		cny := mkProvider(t, set, "deepseek", 2, 1000, 1, 0, 0)
		usd := mkProvider(t, set, "openai", 2, 1000, 1, 0, 0)
		reviewCurrency(t, set, cny, "CNY")
		reviewCurrency(t, set, usd, "USD")
		st.SetKV(ctx, model.KVSettingsGeneral, old)
		set.Load(ctx)
		a := set.General().DailyBudgets
		if _, err := set.DeleteProvider(ctx, cny.ID); err != nil {
			t.Fatal(err)
		}
		t.Logf("after upgrade %v; after deleting the CNY provider %v", a, set.General().DailyBudgets)
	})

	t.Run("no priced provider, then USD prices; saved or not in between", func(t *testing.T) {
		for _, saved := range []bool{false, true} {
			st, set := poolSettings(t)
			p := mkProvider(t, set, "openai", 2, 1000)
			st.SetKV(ctx, model.KVSettingsGeneral, old)
			set.Load(ctx)
			a := set.General().DailyBudgets
			if saved { // any save of the general block, e.g. the notifications switch
				g := set.General()
				g.Notifications = !g.Notifications
				if err := set.SetGeneral(ctx, g); err != nil {
					t.Fatal(err)
				}
			}
			usd := "USD"
			in, hit, out := 1.0, 0.0, 0.0
			if _, err := set.UpdateProvider(ctx, p.ID, settings.ProviderInput{PriceInput: &in, PriceCacheHit: &hit, PriceOutput: &out, Currency: &usd}); err != nil {
				t.Fatal(err)
			}
			t.Logf("saved in between=%v: after upgrade %v; after USD prices %v", saved, a, set.General().DailyBudgets)
		}
	})
}

// Scheduler level (tryStart): with the CNY budget over, a queued job whose
// snapshot provider is USD starts; one whose snapshot provider is CNY waits
// with waiting_for = budget.
func TestReviewC02ExtraQueuedJobsByCurrency(t *testing.T) {
	sum := &fakeStage{name: model.StageSummary, res: ResourceAPI, run: func(ctx context.Context, id string, p func(float64)) error { return nil }}
	e := newEnv(t, nil, allInstant(sum)...)
	cny := e.provider("dscny", 4, 1, 1, 1)
	usd := e.provider("oaiusd", 4, 1, 1, 1)
	for id, cur := range map[string]string{cny.ID: "CNY", usd.ID: "USD"} {
		c := cur
		if _, err := e.s.set.UpdateProvider(e.ctx, id, settings.ProviderInput{Currency: &c}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.s.set.SetGeneral(e.ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"CNY": 1, "USD": 1}}); err != nil {
		t.Fatal(err)
	}
	e.s.Pool().RecordUsage(e.ctx, cny.ID, 2_000_000, 0, 0) // ¥2 >= ¥1
	e.assign(usd.ID, "model-b", llmStages...)
	lu := e.lecture()
	e.assign(cny.ID, "model-a", llmStages...)
	lc := e.lecture()
	e.start()
	e.waitStatus(lu.ID, model.StageSummary, model.StatusDone)
	e.waitFor("CNY job waits for the budget", 5*time.Second, func() bool {
		j := e.lj(lc.ID, model.StageSummary)
		return j.Status == model.StatusQueued && e.s.WaitingFor(j) == model.WaitBudget
	})
	t.Logf("USD lecture done; CNY lecture summary queued with waiting_for=budget")
}
