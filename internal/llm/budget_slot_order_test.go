// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
)

// lateRecorder is the pool's ledger with a write that takes a moment, as a
// busy database or a goroutine the system set aside does.
type lateRecorder struct {
	*sched.Pool
	pause time.Duration
}

func (r lateRecorder) RecordMeteredRequest(ctx context.Context, providerID, mdl string, start time.Time, prompt, cacheHit, completion int64, usageComplete bool) model.RequestEstimate {
	time.Sleep(r.pause)
	return r.Pool.RecordMeteredRequest(ctx, providerID, mdl, start, prompt, cacheHit, completion, usageComplete)
}

// The cost of an answer is written while its request still holds the
// provider's slot, so the request the pool admits next counts it against
// the daily budget. With the slot released first, the next request read
// today's spending before the write and went out over the limit: three
// requests on a budget of two. (Found when the pool's own test of that
// order, sched's TestBudgetWithOneSlotStopsAtTheLimit, failed on public CI,
// 2026-12-08.) A billed failure counts the same way: a truncated answer is
// paid for, and its retry is one more request.
func TestBudgetCountsAnAnswerBeforeItsSlotIsFree(t *testing.T) {
	ok := okBody(`{"ok":true}`)
	truncated := strings.Replace(ok, `"finish_reason":"stop"`, `"finish_reason":"length"`, 1)
	if truncated == ok {
		t.Fatal("okBody has no finish_reason to replace")
	}
	t.Run("an answer", func(t *testing.T) { budgetOnOneSlot(t, ok) })
	t.Run("a truncated answer", func(t *testing.T) { budgetOnOneSlot(t, truncated) })
}

func budgetOnOneSlot(t *testing.T, body string) {
	var posts atomic.Int64
	srv, _ := captureServer(t, func(_ int, w http.ResponseWriter) {
		posts.Add(1)
		time.Sleep(20 * time.Millisecond) // the request itself
		w.Write([]byte(body))
	})
	st, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	if err := st.SetKV(ctx, model.KVSettingsImported, "1"); err != nil {
		t.Fatal(err)
	}
	set, err := settings.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	set.Config().DataDir = t.TempDir()
	// One response (okBody: 20 completion tokens) costs a little over 1 USD.
	tf := `{"timezone":"UTC","models":{"m-1":{"input":1,"input_cache_hit":0.1,"output":50000,"currency":"USD"}}}`
	// One slot and no rate limit: a request is admitted the moment the one
	// before it gives its slot back.
	name, typ, url, key, one, none := "Serial", model.ProviderOpenAI, srv.URL, testKey, 1, 0
	p, err := set.CreateProvider(ctx, settings.ProviderInput{Name: &name, Type: &typ, BaseURL: &url, APIKey: &key, Tariff: &tf, MaxConcurrency: &one, RPM: &none})
	if err != nil {
		t.Fatal(err)
	}
	setRole(t, set, model.RoleSummary, p.ID, "m-1", model.RoleParams{})
	if err := set.SetGeneral(ctx, model.GeneralSettings{DailyBudgets: map[string]float64{"USD": 2}, DailyBudgetsConfirmed: true}); err != nil {
		t.Fatal(err)
	}
	pool := sched.NewPoolWithSettings(st, set, sched.PoolOptions{})
	c := NewWithSettings(set, pool, lateRecorder{pool, 5 * time.Millisecond}, t.TempDir(), nil)
	c.Backoff = nil
	c.Sleep = func(context.Context, time.Duration) error { return nil }

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			c.Complete(req, model.RoleSummary, "sys", "user", true) // held by the budget until the deadline once it is reached
		}()
	}
	wg.Wait()
	if n := posts.Load(); n != 2 {
		t.Errorf("%d requests were sent with a budget of 2 USD at about 1 USD each on a single slot; want 2", n)
	}
	rows, err := st.ListUsageDaily(ctx, "")
	if err != nil || len(rows) != 1 || rows[0].Requests != posts.Load() {
		t.Errorf("usage_daily %+v %v, want one row with the %d requests sent", rows, err, posts.Load())
	}
}
