// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

// Check budget admission for both orderings of slot release and request accounting.

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/model"
)

func sentUnderBudget(t *testing.T, recordBeforeRelease bool) int64 {
	t.Helper()
	st, set := poolSettings(t)
	ctx := context.Background()
	p := mkProvider(t, set, "serial", 1, 0, 1, 0, 0) // max_concurrency 1, 1 USD per request below
	reviewCurrency(t, set, p, "USD")
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"USD": 2}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	var sent atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			release, err := pool.AcquireModel(req, p.ID, "m")
			if err != nil {
				return // held by the budget until the deadline
			}
			sent.Add(1)
			time.Sleep(20 * time.Millisecond) // the request itself
			if recordBeforeRelease {
				pool.RecordRequestCost(ctx, p.ID, "m", time.Now(), 1_000_000, 0, 0)
				release()
				return
			}
			release() // llm.(*HTTPClient).attempt: defer release()
			pool.RecordRequestCost(ctx, p.ID, "m", time.Now(), 1_000_000, 0, 0)
		}()
	}
	wg.Wait()
	return sent.Load()
}

func TestBudgetWithOneSlotStopsAtTheLimit(t *testing.T) {
	t.Run("the client's order: release, then record", func(t *testing.T) {
		if sent := sentUnderBudget(t, false); sent > 2 {
			t.Errorf("%d requests were sent with a budget of 2 USD at 1 USD each on a single slot; want 2", sent)
		}
	})
	t.Run("record, then release", func(t *testing.T) {
		if sent := sentUnderBudget(t, true); sent != 2 {
			t.Errorf("%d requests were sent; want 2", sent)
		}
	})
}
