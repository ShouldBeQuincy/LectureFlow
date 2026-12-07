// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package db

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"lectureflow/internal/model"
)

// typedRows renders every row of query as "type:value" per column, so two
// states compare by storage class as well as value.
func typedRows(t *testing.T, d *sql.DB, query string, args ...any) []string {
	t.Helper()
	r, err := d.Query(query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer r.Close()
	cols, err := r.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for r.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := r.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		parts := make([]string, len(vals))
		for i, v := range vals {
			parts[i] = fmt.Sprintf("%s=%T:%v", cols[i], v, v)
		}
		out = append(out, strings.Join(parts, " "))
	}
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// otherTables renders the rows of every table but skip, in a fixed order.
func otherTables(t *testing.T, d *sql.DB, skip ...string) []string {
	t.Helper()
	var names []string
	for _, row := range typedRows(t, d, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`) {
		name := strings.TrimPrefix(row, "name=string:")
		if !slices.Contains(skip, name) {
			names = append(names, name)
		}
	}
	var out []string
	for _, n := range names {
		for _, row := range typedRows(t, d, `SELECT rowid AS _rowid, * FROM "`+n+`" ORDER BY rowid`) {
			out = append(out, n+" "+row)
		}
	}
	return out
}

// providerSchema renders provider's columns, its indexes and their columns.
func providerSchema(t *testing.T, d *sql.DB) []string {
	t.Helper()
	out := typedRows(t, d, `SELECT cid, name, type, "notnull", dflt_value, pk FROM pragma_table_info('provider') ORDER BY cid`)
	for _, ix := range typedRows(t, d, `SELECT name, "unique", origin, partial FROM pragma_index_list('provider') ORDER BY name`) {
		out = append(out, ix)
		name := strings.TrimPrefix(strings.Fields(ix)[0], "name=string:")
		out = append(out, typedRows(t, d, `SELECT seqno, name FROM pragma_index_info(?) ORDER BY seqno`, name)...)
	}
	return out
}

const providerOldCols = `rowid, id, name, type, base_url, api_key, max_concurrency, rpm, balance_api,
	price_input, price_cache_hit, price_output, currency, created_at, tariff, offpeak_only`

const usageOldCols = `rowid, provider_id, day, requests, prompt_tokens, cache_hit_tokens, completion_tokens, estimated_cost`

// v15DB is oldDB(15) with providers using every column, role settings that
// reference them and usage rows (one of a provider that is gone: usage_daily
// has no foreign key).
func v15DB(t *testing.T, path string) *sql.DB {
	t.Helper()
	d := oldDB(t, path, 15)
	for _, q := range []string{
		// every column set, prices with and without a fraction
		`INSERT INTO provider (id, name, type, base_url, api_key, max_concurrency, rpm, balance_api,
			price_input, price_cache_hit, price_output, currency, created_at, tariff, offpeak_only)
			VALUES ('p3','DeepSeek off-peak','openai','https://api.deepseek.com/v1','` + upgSealed + `',2,30,'deepseek',
			2,0.5,8.25,'CNY','2026-10-02T08:30:00Z','{"periods":[{"from":"00:30","to":"08:30","factor":0.5}]}',1)`,
		// a local server: no key, no base_url restrictions
		`INSERT INTO provider (id, name, type, base_url, api_key, created_at) VALUES ('p4','Local','openai','','','2026-10-03T00:00:00Z')`,
		`INSERT INTO role_setting (role, provider_id, model, params) VALUES
			('translate','p1','deepseek-chat','{"window":8}'),
			('repair','p3','deepseek-reasoner','{}'),
			('glossary','p2','claude-test',  '{"temperature":0.2}'),
			('summary', NULL, NULL, '{}'),
			('organizer','p1','deepseek-chat','{}')`,
		`INSERT INTO usage_daily (provider_id, day, requests, prompt_tokens, cache_hit_tokens, completion_tokens, estimated_cost) VALUES
			('p1','2026-11-01',3,1200,200,450,0.0123),
			('p3','2026-11-01',1,10,0,5,0),
			('p1','2026-11-02',7,9000,8000,1000,1.5),
			('gone','2026-10-20',2,20,0,10,0.25)`,
	} {
		if _, err := d.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// assertCleanFK: no foreign key violation, integrity ok, the foreign keys
// enforced and no longer deferred on this connection.
func assertCleanFK(t *testing.T, d *sql.DB) {
	t.Helper()
	if v := typedRows(t, d, `PRAGMA foreign_key_check`); len(v) > 0 {
		t.Errorf("foreign key violations: %v", v)
	}
	var ok string
	if err := d.QueryRow(`PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
		t.Errorf("integrity_check %q %v", ok, err)
	}
	var fk, deferred int
	d.QueryRow(`PRAGMA foreign_keys`).Scan(&fk)
	d.QueryRow(`PRAGMA defer_foreign_keys`).Scan(&deferred)
	if fk != 1 || deferred != 0 {
		t.Errorf("foreign_keys %d, defer_foreign_keys %d after the migration", fk, deferred)
	}
}

// Migration 016 on a schema-15 database with data: every row is kept as it
// was (provider and usage_daily column by column, by storage class, rowids
// included; role_setting and every other table untouched), the new columns
// hold their defaults, and the foreign keys are clean and still enforced.
func TestMigration016UpgradeFrom15(t *testing.T) {
	ctx := context.Background()
	d := v15DB(t, filepath.Join(t.TempDir(), "v15.db"))

	provBefore := typedRows(t, d, `SELECT `+providerOldCols+` FROM provider ORDER BY rowid`)
	usageBefore := typedRows(t, d, `SELECT `+usageOldCols+` FROM usage_daily ORDER BY rowid`)
	roleBefore := typedRows(t, d, `SELECT rowid, * FROM role_setting ORDER BY rowid`)
	othersBefore := otherTables(t, d, "provider", "usage_daily")
	schemaBefore := providerSchema(t, d)
	if len(provBefore) != 4 || len(roleBefore) != 5 || len(usageBefore) != 4 {
		t.Fatalf("built %d providers, %d role settings, %d usage rows", len(provBefore), len(roleBefore), len(usageBefore))
	}

	if err := migrateUpTo(ctx, d, 16); err != nil {
		t.Fatal(err)
	}
	var v int
	d.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != 16 {
		t.Fatalf("user_version %d", v)
	}

	if got := typedRows(t, d, `SELECT `+providerOldCols+` FROM provider ORDER BY rowid`); !slices.Equal(got, provBefore) {
		t.Errorf("provider rows changed:\nbefore %v\nafter  %v", provBefore, got)
	}
	if got := typedRows(t, d, `SELECT DISTINCT allow_overage FROM provider`); !slices.Equal(got, []string{"allow_overage=int64:0"}) {
		t.Errorf("allow_overage %v", got)
	}
	if got := typedRows(t, d, `SELECT rowid, * FROM role_setting ORDER BY rowid`); !slices.Equal(got, roleBefore) {
		t.Errorf("role_setting changed:\nbefore %v\nafter  %v", roleBefore, got)
	}
	if got := typedRows(t, d, `SELECT `+usageOldCols+` FROM usage_daily ORDER BY rowid`); !slices.Equal(got, usageBefore) {
		t.Errorf("usage_daily rows changed:\nbefore %v\nafter  %v", usageBefore, got)
	}
	if got := typedRows(t, d, `SELECT DISTINCT equiv_cost, equiv_currency, usage_missing_requests FROM usage_daily`); !slices.Equal(got,
		[]string{"equiv_cost=<nil>:<nil> equiv_currency=string: usage_missing_requests=int64:0"}) {
		t.Errorf("new usage_daily columns %v", got)
	}
	if got := otherTables(t, d, "provider", "usage_daily", "oauth_credential"); !slices.Equal(got, othersBefore) {
		t.Errorf("other tables changed:\nbefore %v\nafter  %v", othersBefore, got)
	}
	if got := typedRows(t, d, `SELECT count(*) AS n FROM oauth_credential`); got[0] != "n=int64:0" {
		t.Errorf("oauth_credential %v", got)
	}

	// the same columns, defaults and indexes, and allow_overage last
	schemaAfter := providerSchema(t, d)
	wantCol := "cid=int64:15 name=string:allow_overage type=string:INTEGER notnull=int64:1 dflt_value=string:0 pk=int64:0"
	if len(schemaAfter) != len(schemaBefore)+1 || !slices.Equal(schemaAfter[:15], schemaBefore[:15]) ||
		schemaAfter[15] != wantCol || !slices.Equal(schemaAfter[16:], schemaBefore[15:]) {
		t.Errorf("provider schema:\nbefore %v\nafter  %v", schemaBefore, schemaAfter)
	}
	// role_setting still references provider; oauth_credential cascades
	if got := typedRows(t, d, `SELECT "table", "from", "to", on_delete FROM pragma_foreign_key_list('role_setting')`); !slices.Equal(got,
		[]string{"table=string:provider from=string:provider_id to=string:id on_delete=string:NO ACTION"}) {
		t.Errorf("role_setting foreign key %v", got)
	}
	if got := typedRows(t, d, `SELECT "table", "from", "to", on_delete FROM pragma_foreign_key_list('oauth_credential')`); !slices.Equal(got,
		[]string{"table=string:provider from=string:provider_id to=string:id on_delete=string:CASCADE"}) {
		t.Errorf("oauth_credential foreign key %v", got)
	}
	// nothing of the staging is left
	if got := typedRows(t, d, `SELECT name FROM sqlite_temp_master UNION ALL SELECT name FROM sqlite_master WHERE name LIKE '%016%'`); len(got) > 0 {
		t.Errorf("left behind: %v", got)
	}
	assertCleanFK(t, d)

	// the foreign key is enforced at once again
	if _, err := d.Exec(`INSERT INTO role_setting (role, provider_id) VALUES ('chapters', 'missing')`); err == nil ||
		!strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
		t.Errorf("a role setting of a missing provider: %v", err)
	}
	if _, err := d.Exec(`DELETE FROM provider WHERE id = 'p1'`); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
		t.Errorf("deleting a provider a role uses: %v", err)
	}

	// the Store reads it as before
	st := New(d)
	ps, err := st.ListProviders(ctx)
	if err != nil || len(ps) != 4 {
		t.Fatalf("ListProviders %d %v", len(ps), err)
	}
	byID := map[string]model.Provider{}
	for _, p := range ps {
		byID[p.ID] = p
		if p.AllowOverage {
			t.Errorf("%s: AllowOverage after the upgrade", p.ID)
		}
	}
	p3 := byID["p3"]
	if byID["p1"].APIKey != upgFakeKey || p3.MaxConcurrency != 2 || p3.RPM != 30 || p3.BalanceAPI != "deepseek" ||
		p3.PriceInput == nil || *p3.PriceInput != 2 || p3.PriceOutput == nil || *p3.PriceOutput != 8.25 ||
		p3.Currency == nil || *p3.Currency != "CNY" || p3.Tariff == nil || !p3.OffpeakOnly || p3.CreatedAt != "2026-10-02T08:30:00Z" {
		t.Errorf("read back %+v / %+v", byID["p1"], p3)
	}
	if rs, err := st.ListRoleSettings(ctx); err != nil || len(rs) != 5 {
		t.Errorf("ListRoleSettings %d %v", len(rs), err)
	}
	if err := Migrate(ctx, d); err != nil { // and on to the newest
		t.Fatal(err)
	}
}

// The provider type CHECK takes the five types and nothing else; the new
// columns default as declared; balance_api's CHECK is unchanged; an empty
// base_url and api_key are still allowed.
func TestMigration016Constraints(t *testing.T) {
	d, err := OpenDB(filepath.Join(t.TempDir(), "lectureflow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for i, typ := range []string{"openai", "anthropic", "chatgpt_plan", "codex_compat", "claude_cli"} {
		if _, err := d.Exec(`INSERT INTO provider (id, name, type, base_url, api_key, created_at) VALUES (?, ?, ?, '', '', ?)`,
			fmt.Sprintf("t%d", i), "Provider "+typ, typ, Now()); err != nil {
			t.Errorf("type %s: %v", typ, err)
		}
	}
	if got := typedRows(t, d, `SELECT DISTINCT allow_overage, max_concurrency, rpm, balance_api, offpeak_only FROM provider`); !slices.Equal(got,
		[]string{"allow_overage=int64:0 max_concurrency=int64:4 rpm=int64:60 balance_api=string:none offpeak_only=int64:0"}) {
		t.Errorf("defaults %v", got)
	}
	for _, typ := range []string{"gemini", "OpenAI", "chatgpt", "", "claude_code"} {
		_, err := d.Exec(`INSERT INTO provider (id, name, type, base_url, api_key, created_at) VALUES ('bad', 'Bad', ?, '', '', ?)`, typ, Now())
		if err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
			t.Errorf("type %q: %v", typ, err)
		}
	}
	if _, err := d.Exec(`INSERT INTO provider (id, name, type, base_url, api_key, balance_api, created_at) VALUES ('bad', 'Bad', 'openai', '', '', 'openai', ?)`, Now()); err == nil {
		t.Error("balance_api outside its CHECK accepted")
	}
	if _, err := d.Exec(`INSERT INTO provider (id, name, type, base_url, api_key, allow_overage, created_at) VALUES ('ov', 'Overage', 'codex_compat', '', '', 1, ?)`, Now()); err != nil {
		t.Fatal(err)
	}
	if got := typedRows(t, d, `SELECT allow_overage FROM provider WHERE id = 'ov'`); !slices.Equal(got, []string{"allow_overage=int64:1"}) {
		t.Errorf("allow_overage %v", got)
	}
	// oauth_credential: the two tracks, an existing provider, a value
	for _, track := range []string{"siwc", "codex"} {
		if _, err := d.Exec(`INSERT INTO oauth_credential (provider_id, track, sealed, updated_at) VALUES ('t2', ?, 'x', ?)
			ON CONFLICT(provider_id) DO UPDATE SET track = excluded.track`, track, Now()); err != nil {
			t.Errorf("track %s: %v", track, err)
		}
	}
	bad := map[string]string{
		"track":    `INSERT INTO oauth_credential (provider_id, track, sealed, updated_at) VALUES ('t3', 'chatgpt', 'x', '2026-11-23T00:00:00Z')`,
		"provider": `INSERT INTO oauth_credential (provider_id, track, sealed, updated_at) VALUES ('missing', 'siwc', 'x', '2026-11-23T00:00:00Z')`,
		"sealed":   `INSERT INTO oauth_credential (provider_id, track, sealed, updated_at) VALUES ('t3', 'siwc', NULL, '2026-11-23T00:00:00Z')`,
		"time":     `INSERT INTO oauth_credential (provider_id, track, sealed, updated_at) VALUES ('t3', 'siwc', 'x', NULL)`,
	}
	for name, q := range bad {
		if _, err := d.Exec(q); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// usage_daily's new columns from AddUsageDaily (which does not write them yet)
	st := New(d)
	if err := st.AddUsageDaily(context.Background(), model.UsageDaily{ProviderID: "t2", Day: "2026-11-23", Requests: 1}); err != nil {
		t.Fatal(err)
	}
	if got := typedRows(t, d, `SELECT equiv_cost, equiv_currency, usage_missing_requests FROM usage_daily`); !slices.Equal(got,
		[]string{"equiv_cost=<nil>:<nil> equiv_currency=string: usage_missing_requests=int64:0"}) {
		t.Errorf("usage_daily %v", got)
	}
}

// Migrate also runs on connections without foreign_keys (relocate builds
// the app's schema in memory that way, a copy is opened without the app's
// pragmas): the rows are kept the same.
func TestMigration016WithoutForeignKeys(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v15.db")
	v15DB(t, path).Close()
	d, err := openFile(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var fk int
	d.QueryRow(`PRAGMA foreign_keys`).Scan(&fk)
	if fk != 0 {
		t.Fatalf("control: foreign_keys %d", fk)
	}
	prov := typedRows(t, d, `SELECT `+providerOldCols+` FROM provider ORDER BY rowid`)
	roles := typedRows(t, d, `SELECT rowid, * FROM role_setting ORDER BY rowid`)
	if err := Migrate(ctx, d); err != nil {
		t.Fatal(err)
	}
	if got := typedRows(t, d, `SELECT `+providerOldCols+` FROM provider ORDER BY rowid`); !slices.Equal(got, prov) {
		t.Errorf("provider rows changed: %v", got)
	}
	if got := typedRows(t, d, `SELECT rowid, * FROM role_setting ORDER BY rowid`); !slices.Equal(got, roles) {
		t.Errorf("role_setting changed: %v", got)
	}
	if v := typedRows(t, d, `PRAGMA foreign_key_check`); len(v) > 0 {
		t.Errorf("foreign key violations: %v", v)
	}

	mem, err := sql.Open("sqlite", "file:migration016-schema?mode=memory")
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	mem.SetMaxOpenConns(1)
	if err := Migrate(ctx, mem); err != nil {
		t.Fatalf("an empty in-memory database: %v", err)
	}
}

// A role setting that already pointed at a missing provider (written
// without foreign keys) does not stop the migration; it is the only
// violation afterwards, as before.
func TestMigration016KeepsAnEarlierOrphan(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v15.db")
	v15DB(t, path).Close()
	nofk, err := openFile(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nofk.Exec(`INSERT INTO role_setting (role, provider_id, model) VALUES ('chapters', 'deleted-long-ago', 'm')`); err != nil {
		t.Fatal(err)
	}
	nofk.Close()
	d, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	before := typedRows(t, d, `PRAGMA foreign_key_check`)
	if len(before) != 1 {
		t.Fatalf("control: %v", before)
	}
	if err := Migrate(ctx, d); err != nil {
		t.Fatal(err)
	}
	if got := typedRows(t, d, `PRAGMA foreign_key_check`); !slices.Equal(got, before) {
		t.Errorf("violations before %v, after %v", before, got)
	}
	if got := typedRows(t, d, `SELECT count(*) AS n FROM role_setting`); got[0] != "n=int64:6" {
		t.Errorf("role_setting %v", got)
	}
}

// Why 016 stages the rows (see its comment): on this SQLite, rebuilding a
// table that role_setting references by building it under another name
// and renaming it fails at the commit when the foreign keys are deferred,
// because the drop's pending violations are never cleared. The database is
// left as it was. (A later migration that rebuilds provider must stage too.)
func TestRebuildingProviderByRenameFailsAtCommit(t *testing.T) {
	ctx := context.Background()
	d := v15DB(t, filepath.Join(t.TempDir(), "v15.db"))
	schema := typedRows(t, d, `SELECT sql FROM sqlite_master WHERE name = 'provider'`)
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.ExecContext(ctx, `PRAGMA defer_foreign_keys = ON;
CREATE TABLE provider_new AS SELECT * FROM provider;
DROP TABLE provider;
ALTER TABLE provider_new RENAME TO provider;`)
	if err != nil {
		tx.Rollback()
		t.Fatalf("the statements themselves: %v", err)
	}
	err = tx.Commit()
	if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
		t.Fatalf("commit: %v", err)
	}
	d.Exec(`ROLLBACK`) // the failed COMMIT may leave the transaction open
	if got := typedRows(t, d, `SELECT sql FROM sqlite_master WHERE name = 'provider'`); !slices.Equal(got, schema) {
		t.Errorf("provider changed: %v", got)
	}
	if got := typedRows(t, d, `SELECT count(*) AS n FROM role_setting`); got[0] != "n=int64:5" {
		t.Errorf("role_setting %v", got)
	}
}

// 016 failing part way (review R99): after DROP TABLE provider (a table
// named oauth_credential is in the way of its CREATE) and at its last
// statement (the column usage_missing_requests exists). The whole migration
// is rolled back: user_version stays 15, the schema and every row are as
// before, no temporary table is left, the foreign keys are no longer
// deferred, and the one pooled connection is not left in a transaction (a
// write on it is committed and seen by another connection). Without the
// obstacle the migration then goes through.
func TestMigration016FailureRollsBack(t *testing.T) {
	for _, c := range []struct{ name, add, remove, fails string }{
		{"after the drop", `CREATE TABLE oauth_credential (x TEXT)`, `DROP TABLE oauth_credential`,
			"table oauth_credential already exists"},
		{"at the last statement", `ALTER TABLE usage_daily ADD COLUMN usage_missing_requests INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE usage_daily DROP COLUMN usage_missing_requests`, "duplicate column name: usage_missing_requests"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "v15.db")
			d := v15DB(t, path)
			if _, err := d.Exec(c.add); err != nil {
				t.Fatal(err)
			}
			const master = `SELECT type, name, tbl_name, sql FROM sqlite_master ORDER BY type, name`
			schema := typedRows(t, d, master)
			rows := otherTables(t, d)
			prov := typedRows(t, d, `SELECT `+providerOldCols+` FROM provider ORDER BY rowid`)
			roles := typedRows(t, d, `SELECT rowid, * FROM role_setting ORDER BY rowid`)

			err := Migrate(ctx, d)
			if err == nil || !strings.Contains(err.Error(), "016_subscription_providers.sql") || !strings.Contains(err.Error(), c.fails) {
				t.Fatalf("migration with the obstacle: %v (want it to fail with %q)", err, c.fails)
			}
			var v int
			d.QueryRow(`PRAGMA user_version`).Scan(&v)
			if v != 15 {
				t.Errorf("user_version %d", v)
			}
			if got := typedRows(t, d, master); !slices.Equal(got, schema) {
				t.Errorf("schema changed:\nbefore %v\nafter  %v", schema, got)
			}
			if got := otherTables(t, d); !slices.Equal(got, rows) {
				t.Errorf("rows changed:\nbefore %v\nafter  %v", rows, got)
			}
			if got := typedRows(t, d, `SELECT name FROM sqlite_temp_master`); len(got) > 0 {
				t.Errorf("temporary tables left: %v", got)
			}
			assertCleanFK(t, d)

			// the connection is usable and not inside a transaction
			if _, err := d.Exec(`INSERT INTO kv (key, value) VALUES ('test.after_failure', '1')`); err != nil {
				t.Fatal(err)
			}
			other, err := openRaw(path)
			if err != nil {
				t.Fatal(err)
			}
			var n int
			err = other.QueryRow(`SELECT count(*) FROM kv WHERE key = 'test.after_failure'`).Scan(&n)
			other.Close()
			if err != nil || n != 1 {
				t.Errorf("a write after the failure is not committed: %d %v", n, err)
			}

			// without the obstacle it goes through
			if _, err := d.Exec(c.remove); err != nil {
				t.Fatal(err)
			}
			if err := Migrate(ctx, d); err != nil {
				t.Fatalf("again: %v", err)
			}
			d.QueryRow(`PRAGMA user_version`).Scan(&v)
			if v != SchemaVersion() {
				t.Errorf("user_version %d after the retry", v)
			}
			if got := typedRows(t, d, `SELECT `+providerOldCols+` FROM provider ORDER BY rowid`); !slices.Equal(got, prov) {
				t.Errorf("provider rows after the retry: %v", got)
			}
			if got := typedRows(t, d, `SELECT rowid, * FROM role_setting ORDER BY rowid`); !slices.Equal(got, roles) {
				t.Errorf("role_setting after the retry: %v", got)
			}
			assertCleanFK(t, d)
		})
	}
}

// Values of unexpected storage classes (written into the database by hand
// or by an older bug: a blob, text in a number column, a number in a text
// column, a negative zero) and rowids with gaps and above 2^32 come through
// 016 exactly, compared by typeof() and quote() column by column (review
// R99).
func TestMigration016KeepsOddValues(t *testing.T) {
	ctx := context.Background()
	d := v15DB(t, filepath.Join(t.TempDir(), "v15.db"))
	for _, q := range []string{
		`INSERT INTO provider (rowid, id, name, type, base_url, api_key, max_concurrency, rpm, balance_api,
			price_input, price_cache_hit, price_output, currency, created_at, tariff, offpeak_only)
			VALUES (9000000000, 'odd', 'Odd', 'openai', x'00ff', 12, 2.5, 'many', 'none', 'abc', 3, -0.0, x'c3a9', 20261123, 5, 'yes')`,
		`INSERT INTO provider (rowid, id, name, type, base_url, api_key, created_at) VALUES (77, 'gap', 'Gap', 'anthropic', '', '', '')`,
		`DELETE FROM provider WHERE id = 'p4'`,
		`INSERT INTO role_setting (role, provider_id) VALUES ('chapters', 'odd')`,
	} {
		if _, err := d.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	var sel []string
	for _, col := range strings.Split(`id, name, type, base_url, api_key, max_concurrency, rpm, balance_api, price_input, price_cache_hit, price_output, currency, created_at, tariff, offpeak_only`, ", ") {
		sel = append(sel, "typeof("+col+")", "quote("+col+")")
	}
	q := `SELECT rowid, ` + strings.Join(sel, ", ") + ` FROM provider ORDER BY rowid`
	before := typedRows(t, d, q)
	roles := typedRows(t, d, `SELECT rowid, * FROM role_setting ORDER BY rowid`)
	if len(before) != 5 || !strings.Contains(before[4], "typeof(base_url)=string:blob") || !strings.HasPrefix(before[4], "rowid=int64:9000000000") {
		t.Fatalf("control: %v", before)
	}
	if err := Migrate(ctx, d); err != nil {
		t.Fatal(err)
	}
	if after := typedRows(t, d, q); !slices.Equal(after, before) {
		t.Errorf("changed:\nbefore %v\nafter  %v", before, after)
	}
	if got := typedRows(t, d, `SELECT rowid, * FROM role_setting ORDER BY rowid`); !slices.Equal(got, roles) {
		t.Errorf("role_setting changed: %v", got)
	}
	assertCleanFK(t, d)
}

// Guard for any later migration that rebuilds provider (review R99): with
// the foreign keys on, DROP TABLE provider deletes the oauth_credential
// rows through their ON DELETE CASCADE, deferred foreign keys or not, so
// staging provider's rows (as 016 does) is not enough. Such a migration
// must stage the oauth_credential rows too and insert them again after the
// new provider rows; the second half shows that this keeps them, and the
// credential still opens (its binding does not change).
func TestDroppingProviderDeletesOAuthCredentials(t *testing.T) {
	ctx := context.Background()
	withKey(t, dataKey(40))
	path := filepath.Join(t.TempDir(), "lectureflow.db")
	st := openAt(t, path)
	for _, p := range []model.Provider{oauthProvider("p1"), provider("k1", fakeKeyA)} {
		if err := st.InsertProvider(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpsertRoleSetting(ctx, model.RoleSetting{Role: "translate", ProviderID: sp("k1")}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutOAuthCredential(ctx, OAuthCredential{ProviderID: "p1", Track: OAuthTrackSIWC, Secret: oauthSecret(oauthTok1)}); err != nil {
		t.Fatal(err)
	}
	d := st.db
	var createProvider string
	if err := d.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'provider'`).Scan(&createProvider); err != nil {
		t.Fatal(err)
	}
	count := func(q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}) int {
		t.Helper()
		var n int
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM oauth_credential`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// the fact: staging provider alone loses the credentials
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys = ON;
CREATE TEMP TABLE provider_stage AS SELECT rowid AS rowid_stage, * FROM provider;
DROP TABLE provider;`); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	n := count(tx)
	tx.Rollback()
	if n != 0 {
		t.Fatalf("DROP TABLE provider left %d OAuth credentials: the guard's premise no longer holds", n)
	}
	if count(d) != 1 {
		t.Fatal("the rollback did not bring the credential back")
	}

	// the way: stage both, put provider back first, then the credentials
	tx, err = d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.ExecContext(ctx, `PRAGMA defer_foreign_keys = ON;
CREATE TEMP TABLE provider_stage AS SELECT rowid AS rowid_stage, * FROM provider;
CREATE TEMP TABLE oauth_stage AS SELECT rowid AS rowid_stage, * FROM oauth_credential;
DROP TABLE provider;
`+createProvider+`;
INSERT INTO provider (rowid, `+providerCols+`) SELECT rowid_stage, `+providerCols+` FROM temp.provider_stage;
INSERT INTO oauth_credential (rowid, provider_id, track, sealed, updated_at)
  SELECT rowid_stage, provider_id, track, sealed, updated_at FROM temp.oauth_stage;
DROP TABLE temp.provider_stage;
DROP TABLE temp.oauth_stage;`)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if c, err := st.GetOAuthCredential(ctx, "p1", OAuthTrackSIWC); err != nil || !bytes.Equal(c.Secret, oauthSecret(oauthTok1)) {
		t.Fatalf("the credential after the rebuild: %v", err)
	}
	if rs, err := st.ListRoleSettings(ctx); err != nil || len(rs) != 1 || rs[0].ProviderID == nil || *rs[0].ProviderID != "k1" {
		t.Fatalf("role settings after the rebuild: %v %v", rs, err)
	}
	assertCleanFK(t, d)
}
