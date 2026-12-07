// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Independent review, round 3, of C02: the daily budgets of an imported
// library (settings.general travels with the import, as before C02).

package relocate

import (
	"context"
	"maps"
	"path/filepath"
	"testing"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

// R3-import: a library from before C02 (one daily_budget, a USD-priced
// provider) is migrated on the next start like an upgrade: USD limited by
// the old value and unconfirmed (the settings page explains it), never
// silently unlimited; a C02 library keeps its confirmed per-currency
// budgets, and a deleted provider's recorded currency comes along.
func TestReviewC02R3ImportedBudgets(t *testing.T) {
	for _, tc := range []struct {
		name, general string
		want          map[string]float64
		confirmed     bool
	}{
		{"before C02", `{"keep_original_media":true,"notifications":true,"daily_budget":5}`, map[string]float64{"USD": 5}, false},
		{"C02 confirmed", `{"keep_original_media":true,"notifications":true,"daily_budget":3,"daily_budgets":{"CNY":10,"USD":3},"daily_budgets_confirmed":true}`, map[string]float64{"CNY": 10, "USD": 3}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			e := newImportEnv(t)
			editSource(t, e,
				`INSERT INTO provider(id,name,type,base_url,api_key,price_input,price_cache_hit,price_output,currency,created_at) VALUES('P1','Dollar','openai','https://example.invalid/v1','',1,0,0,'USD','2026-01-01T00:00:00Z')`,
				`DELETE FROM kv WHERE key = 'settings.general'`,
				`INSERT INTO kv(key,value) VALUES('settings.general','`+tc.general+`')`,
				`INSERT INTO kv(key,value) VALUES('provider_currency:gone','EUR')`)
			if err := StageImport(ctx, ImportOptions{Src: e.src, DataDir: e.cur}); err != nil {
				t.Fatal(err)
			}
			if err := ApplyStaged(ctx, e.cur); err != nil {
				t.Fatal(err)
			}
			st, err := db.Open(filepath.Join(e.cur, DBName))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			set, err := settings.Open(ctx, st, nil)
			if err != nil {
				t.Fatal(err)
			}
			g := set.General()
			raw, _, _ := st.GetKV(ctx, model.KVSettingsGeneral)
			gone, ok, _ := st.GetKV(ctx, "provider_currency:gone")
			t.Logf("after the import: %+v (stored %s); provider_currency:gone=%q (%v)", g, raw, gone, ok)
			if !maps.Equal(g.DailyBudgets, tc.want) || g.DailyBudgetsConfirmed != tc.confirmed {
				t.Errorf("budgets %v confirmed %v, want %v confirmed %v", g.DailyBudgets, g.DailyBudgetsConfirmed, tc.want, tc.confirmed)
			}
			if !ok || gone != "EUR" {
				t.Errorf("a deleted provider's recorded currency did not come along: %q %v", gone, ok)
			}
		})
	}
}
