// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

// Budget admission on a single slot. The cost of a request is recorded before
// its slot is released, the order of llm.(*HTTPClient).attempt, so the request
// admitted next finds it in today's spending. The other order (release, then
// record) is not the client's any more, and the pool cannot hold the limit
// for it: the request admitted at the release reads the ledger before the
// write (public CI, 2026-12-08). The client's side is tested in internal/llm
// (TestBudgetCountsAnAnswerBeforeItsSlotIsFree).

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/model"
)

func sentUnderBudget(t *testing.T) int64 {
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
			pool.RecordRequestCost(ctx, p.ID, "m", time.Now(), 1_000_000, 0, 0)
			release()
		}()
	}
	wg.Wait()
	return sent.Load()
}

func TestBudgetWithOneSlotStopsAtTheLimit(t *testing.T) {
	t.Run("record, then release", func(t *testing.T) {
		if sent := sentUnderBudget(t); sent != 2 {
			t.Errorf("%d requests were sent with a budget of 2 USD at 1 USD each on a single slot; want 2", sent)
		}
	})
}
