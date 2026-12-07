// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package db

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
)

// Migration 017 on a schema-16 database with data: usage_daily keeps every
// row and column as it was (by storage class, rowids included), the new
// column holds 0, every other table is untouched.
func TestMigration017UpgradeFrom16(t *testing.T) {
	ctx := context.Background()
	d := v15DB(t, filepath.Join(t.TempDir(), "v16.db"))
	if err := migrateUpTo(ctx, d, 16); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO provider (id, name, type, base_url, api_key, created_at, allow_overage)
		VALUES ('s1','Plan','chatgpt_plan','','','2026-11-23T00:00:00Z',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO usage_daily (provider_id, day, requests, prompt_tokens, cache_hit_tokens, completion_tokens,
		equiv_cost, equiv_currency, usage_missing_requests) VALUES ('s1','2026-11-23',4,900,100,80,0.125,'USD',1),
		('s1','2026-11-22',2,10,0,1,NULL,'',0)`); err != nil {
		t.Fatal(err)
	}
	const cols16 = usageOldCols + `, equiv_cost, equiv_currency, usage_missing_requests`
	usageBefore := typedRows(t, d, `SELECT `+cols16+` FROM usage_daily ORDER BY rowid`)
	othersBefore := otherTables(t, d, "usage_daily")
	if len(usageBefore) != 6 {
		t.Fatalf("built %d usage rows", len(usageBefore))
	}

	if err := migrateUpTo(ctx, d, 17); err != nil {
		t.Fatal(err)
	}
	var v int
	d.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != 17 {
		t.Fatalf("user_version %d", v)
	}
	if got := typedRows(t, d, `SELECT `+cols16+` FROM usage_daily ORDER BY rowid`); !slices.Equal(got, usageBefore) {
		t.Errorf("usage_daily rows changed:\nbefore %v\nafter  %v", usageBefore, got)
	}
	if got := typedRows(t, d, `SELECT DISTINCT equiv_unpriced_requests FROM usage_daily`); !slices.Equal(got, []string{"equiv_unpriced_requests=int64:0"}) {
		t.Errorf("equiv_unpriced_requests %v", got)
	}
	if got := otherTables(t, d, "usage_daily"); !slices.Equal(got, othersBefore) {
		t.Errorf("other tables changed:\nbefore %v\nafter  %v", othersBefore, got)
	}
	want := "name=string:equiv_unpriced_requests type=string:INTEGER notnull=int64:1 dflt_value=string:0 pk=int64:0"
	cols := typedRows(t, d, `SELECT name, type, "notnull", dflt_value, pk FROM pragma_table_info('usage_daily') ORDER BY cid`)
	if len(cols) == 0 || cols[len(cols)-1] != want {
		t.Errorf("usage_daily columns %v", cols)
	}
	assertCleanFK(t, d)

	// The store reads it.
	st := New(d)
	rows, err := st.ListUsageDaily(ctx, "2026-11-23")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.ProviderID == "s1" && (r.EquivCost == nil || *r.EquivCost != 0.125 || r.EquivUnpricedRequests != 0 || r.UsageMissingRequests != 1) {
			t.Errorf("read %+v", r)
		}
	}
}
