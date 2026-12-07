// SPDX-License-Identifier: AGPL-3.0-or-later
package sched

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/settings"
)

func TestUsageAtDefaultProviderConcurrency(t *testing.T) {
	ctx := context.Background()
	d, err := db.OpenDB(filepath.Join(t.TempDir(), "timed.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	st := db.New(d)
	set, err := settings.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := mkProvider(t, set, "latency", settings.DefaultMaxConcurrency, 0, 1, 0, 0)
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	var busy int
	if err := d.QueryRow("pragma busy_timeout").Scan(&busy); err != nil {
		t.Fatal(err)
	}
	const perWorker = 100
	const k = settings.DefaultMaxConcurrency
	times := make([]time.Duration, k*perWorker)
	ready := make(chan struct{})
	var wg sync.WaitGroup
	for i := range k {
		wg.Go(func() {
			<-ready
			for j := range perWorker {
				start := time.Now()
				pool.RecordUsage(ctx, p.ID, 1_000_000, 0, 0)
				times[i*perWorker+j] = time.Since(start)
			}
		})
	}
	before := d.Stats()
	start := time.Now()
	close(ready)
	wg.Wait()
	elapsed := time.Since(start)
	after := d.Stats()
	slices.Sort(times)
	u, err := pool.UsageToday(ctx)
	if err != nil || u.Requests != k*perWorker || !maps.Equal(u.CostByCurrency, map[string]float64{"CNY": float64(k * perWorker)}) {
		t.Fatalf("inconsistent usage %+v err=%v", u, err)
	}
	t.Logf("workers=%d calls=%d maxConns=%d busy_ms=%d elapsed=%s p50=%s p95=%s max=%s connWaits=%d sumWait=%s", k, len(times), after.MaxOpenConnections, busy, elapsed, times[len(times)/2], times[len(times)*95/100], times[len(times)-1], after.WaitCount-before.WaitCount, after.WaitDuration-before.WaitDuration)
}
