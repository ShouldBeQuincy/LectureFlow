-- SPDX-License-Identifier: AGPL-3.0-or-later
-- Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
-- Subscription providers, part 2 (oai-step4, lead ruling after review R106):
-- the requests whose usage was recorded but whose API-equivalent cost was
-- not added to equiv_cost (the model is not in the public price list, or the
-- cost was in another currency than the day's), so a reader can tell that
-- equiv_cost is a partial sum. A request without usage counts in
-- usage_missing_requests only. A column added, nothing rebuilt.
ALTER TABLE usage_daily ADD COLUMN equiv_unpriced_requests INTEGER NOT NULL DEFAULT 0;
