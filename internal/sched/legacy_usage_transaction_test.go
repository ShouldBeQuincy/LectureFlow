// SPDX-License-Identifier: AGPL-3.0-or-later
package sched

import (
	"context"
	"testing"
	"time"

	"lectureflow/internal/config"
	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

type legacyUsageWriteBarrier struct {
	db.Store
	rowWritten, release, readStarted chan struct{}
}

func (s *legacyUsageWriteBarrier) Tx(ctx context.Context, fn func(db.Store) error) error {
	select {
	case <-s.rowWritten:
		select {
		case <-s.readStarted:
		default:
			close(s.readStarted)
		}
	default:
	}
	return s.Store.Tx(ctx, func(tx db.Store) error {
		return fn(&legacyUsageWriteBarrier{Store: tx, rowWritten: s.rowWritten, release: s.release, readStarted: s.readStarted})
	})
}

func (s *legacyUsageWriteBarrier) AddUsageDaily(ctx context.Context, u model.UsageDaily) error {
	err := s.Store.AddUsageDaily(ctx, u)
	close(s.rowWritten)
	<-s.release
	return err
}

func TestLegacyUsageAndUnpricedCountCommitTogether(t *testing.T) {
	ctx := context.Background()
	base, _ := poolSettings(t)
	st := &legacyUsageWriteBarrier{Store: base, rowWritten: make(chan struct{}), release: make(chan struct{}), readStarted: make(chan struct{})}
	cfg := &config.Config{}
	cfg.LLM.Prices = map[string]map[string]config.Price{"priced": {"m": {Input: 1}}}
	pool := NewPool(cfg, st, PoolOptions{})
	done := make(chan struct{})
	go func() { defer close(done); pool.RecordUsage(ctx, "no-price", 1_000_000, 0, 0) }()
	select {
	case <-st.rowWritten:
	case <-done:
		t.Fatal("writer skipped the transaction barrier")
	case <-time.After(5 * time.Second):
		t.Fatal("writer did not finish or publish row")
	}
	type result struct {
		u   Usage
		err error
	}
	reading := make(chan result, 1)
	go func() { u, err := pool.UsageToday(ctx); reading <- result{u, err} }()
	select {
	case <-st.readStarted:
	case <-time.After(5 * time.Second):
		close(st.release)
		t.Fatal("reader did not enter the transaction")
	}
	close(st.release)
	res := <-reading
	middle, err := res.u, res.err
	<-done
	if err != nil {
		t.Fatal(err)
	}
	final, err := pool.UsageToday(ctx)
	if err != nil || final.Requests != 1 || final.Unpriced != 1 || len(final.CostByCurrency) != 0 {
		t.Fatalf("final reading: %+v %v", final, err)
	}
	if middle.Requests == 1 && (middle.Unpriced != 1 || len(middle.CostByCurrency) != 0) {
		t.Fatalf("overlap requests=%d unpriced=%d costs=%v; completed requests=%d unpriced=%d costs=%v", middle.Requests, middle.Unpriced, middle.CostByCurrency, final.Requests, final.Unpriced, final.CostByCurrency)
	}
}
