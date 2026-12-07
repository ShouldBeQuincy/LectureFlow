-- SPDX-License-Identifier: AGPL-3.0-or-later
-- Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
-- Subscription providers (oai-step1, .claude/oai-brief.md B; user decision
-- 2026-11-23): the provider types of both subscription families, a per
-- provider paid-overage switch, the OAuth credentials of the sign-in
-- providers (db.OAuthCredential: sealed bound to provider id and track) and
-- the usage_daily columns of the shared contract (API-equivalent cost,
-- requests without usage data).

-- provider is rebuilt (SQLite cannot alter a CHECK constraint) with the
-- same columns, defaults, constraints and rows (rowids included), the type
-- CHECK extended and allow_overage added. role_setting references it, and
-- the migration runs in a transaction on a connection with foreign_keys on,
-- which cannot be turned off inside a transaction. So the foreign keys are
-- deferred to the commit (defer_foreign_keys switches itself off at COMMIT
-- or ROLLBACK), and the rows are staged in a temporary table, the old table
-- dropped and the new one created under the same name before they are put
-- back. The order matters: DROP TABLE deletes the rows first, and with the
-- foreign keys deferred every role_setting row that referenced one counts
-- as a pending violation; only rows inserted into the table named provider
-- clear them again. Building the new table under another name and renaming
-- it (the usual way, and 009's) leaves them pending and the commit fails.
-- role_setting has no ON DELETE action, so the drop changes none of its
-- rows; its REFERENCES provider(id) names the new table.
--
-- A later migration that rebuilds provider must keep oauth_credential's
-- rows itself: its ON DELETE CASCADE deletes them when provider is dropped
-- with the foreign keys on, deferred or not.
PRAGMA defer_foreign_keys = ON;

CREATE TEMP TABLE provider_016 AS SELECT rowid AS rowid_016, * FROM provider;
DROP TABLE provider;
CREATE TABLE provider (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  type TEXT NOT NULL CHECK (type IN ('openai','anthropic','chatgpt_plan','codex_compat','claude_cli')),
  base_url TEXT NOT NULL,
  api_key TEXT NOT NULL,
  max_concurrency INTEGER NOT NULL DEFAULT 4,
  rpm INTEGER NOT NULL DEFAULT 60,
  balance_api TEXT NOT NULL DEFAULT 'none' CHECK (balance_api IN ('none','deepseek')),
  price_input REAL, price_cache_hit REAL, price_output REAL,   -- 每百万 token，可空
  currency TEXT,
  created_at TEXT NOT NULL,
  tariff TEXT,
  offpeak_only INTEGER NOT NULL DEFAULT 0,
  allow_overage INTEGER NOT NULL DEFAULT 0
);
INSERT INTO provider (rowid, id, name, type, base_url, api_key, max_concurrency, rpm, balance_api,
                      price_input, price_cache_hit, price_output, currency, created_at, tariff, offpeak_only)
  SELECT rowid_016, id, name, type, base_url, api_key, max_concurrency, rpm, balance_api,
         price_input, price_cache_hit, price_output, currency, created_at, tariff, offpeak_only
  FROM temp.provider_016 ORDER BY rowid_016;
DROP TABLE temp.provider_016;

-- The OAuth credential of a sign-in provider (one per provider). sealed is
-- an enc:v2: value bound to the provider id and the track (plain only while
-- there is no data key, like provider.api_key); a backup without
-- credentials deletes these rows.
CREATE TABLE oauth_credential (
  provider_id TEXT PRIMARY KEY REFERENCES provider(id) ON DELETE CASCADE,
  track TEXT NOT NULL CHECK (track IN ('siwc','codex')),
  sealed TEXT NOT NULL,
  updated_at TEXT NOT NULL               -- UTC RFC3339
);

-- Shared contract §3, §4: the API-equivalent cost (NULL = unavailable) and
-- its currency, and the requests whose response carried no usage.
ALTER TABLE usage_daily ADD COLUMN equiv_cost REAL;
ALTER TABLE usage_daily ADD COLUMN equiv_currency TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_daily ADD COLUMN usage_missing_requests INTEGER NOT NULL DEFAULT 0;
