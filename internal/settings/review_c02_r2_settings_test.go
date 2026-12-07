// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Independent review, round 2, of C02: the one-time budget migration when
// its write fails, and under concurrent writers (characterisation; logged).

package settings

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

type failGeneralKV struct {
	db.Store
	fail atomic.Bool
}

func (f *failGeneralKV) SetKV(ctx context.Context, k, v string) error {
	if f.fail.Load() && k == model.KVSettingsGeneral {
		return errors.New("review: disk full")
	}
	return f.Store.SetKV(ctx, k, v)
}

func (f *failGeneralKV) Tx(ctx context.Context, fn func(db.Store) error) error {
	return f.Store.Tx(ctx, func(tx db.Store) error { return fn(&failGeneralKV{Store: tx, fail: atomic.Bool{}}) })
}

func TestReviewC02R2MigrationWriteFails(t *testing.T) {
	st := openStore(t)
	ctx := bg()
	st.SetKV(ctx, model.KVSettingsImported, "1")
	s1, err := Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	name, typ, url, key, usd := "openai", model.ProviderOpenAI, "https://api.example.com", "sk-review", "USD"
	one, zero := 1.0, 0.0
	if _, err := s1.CreateProvider(ctx, ProviderInput{Name: &name, Type: &typ, BaseURL: &url, APIKey: &key, Currency: &usd, PriceInput: &one, PriceCacheHit: &zero, PriceOutput: &zero}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetKV(ctx, model.KVSettingsGeneral, `{"keep_original_media":true,"notifications":true,"daily_budget":5}`); err != nil {
		t.Fatal(err)
	}
	f := &failGeneralKV{Store: st}
	f.fail.Store(true)
	s2, err := Open(ctx, f, nil)
	t.Logf("Open with the migration write failing: err=%v", err)
	if s2 != nil {
		t.Logf("in-memory general after the failed Open: %+v", s2.General())
	}
	if err != nil {
		t.Errorf("a failed one-time migration write makes settings.Open fail (the application does not start): %v", err)
	}
}

func TestReviewC02R2ConcurrentLoadAndSave(t *testing.T) {
	st := openStore(t)
	ctx := bg()
	st.SetKV(ctx, model.KVSettingsImported, "1")
	// an upgraded database: the old single value, no provider priced yet
	if err := st.SetKV(ctx, model.KVSettingsGeneral, `{"keep_original_media":true,"notifications":true,"daily_budget":5}`); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			n, typ, url, key, cur := "p"+string(rune('a'+i)), model.ProviderOpenAI, "https://api.example.com", "sk-review", []string{"CNY", "USD"}[i%2]
			one, zero := 1.0, 0.0
			_, err := s.CreateProvider(ctx, ProviderInput{Name: &n, Type: &typ, BaseURL: &url, APIKey: &key, Currency: &cur, PriceInput: &one, PriceCacheHit: &zero, PriceOutput: &zero})
			errs <- err
		}(i)
		go func() {
			defer wg.Done()
			errs <- s.UpdateGeneral(ctx, func(g *model.GeneralSettings) error { g.Notifications = !g.Notifications; return nil })
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent call: %v", err)
		}
	}
	v, _, _ := st.GetKV(ctx, model.KVSettingsGeneral)
	g := s.General()
	t.Logf("stored %s; in memory %+v", v, g.DailyBudgets)
	if g.DailyBudgets["CNY"] != 5 || g.DailyBudgets["USD"] != 5 || g.DailyBudget != 5 {
		t.Errorf("after concurrent loads and saves: %+v", g)
	}
}
