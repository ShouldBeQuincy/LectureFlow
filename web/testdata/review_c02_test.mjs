// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
// Independent review evidence for C02: each test states the behaviour the
// change should have; a failing test is a review finding.
import test from 'node:test';
import { strict as assert } from 'node:assert';
import './r7_dom.mjs';
import { useTestCatalogs } from './oai_test_catalogs.mjs';

const base = new URL('../', import.meta.url);
useTestCatalogs(base, []);
const U = await import('../util.js');
const { setLocale, t } = await import('../i18n.js');
await setLocale('zh-CN');

// The real POST /syllabus/format answer (handlers_syllabus.go) has
// estimated_cost and no currency fields: the wizard line "本次整理用量".
test('R-wizard: an amount without its currency is not shown as CNY', () => {
  const usage = { prompt_tokens: 221, cache_hit_tokens: 0, completion_tokens: 86, estimated_cost: 0.0011 };
  const text = U.usageText(usage);
  assert.ok(!text.includes('¥'), `usageText of an amount whose currency the server did not send: ${text}`);
});

// A stage card's wait line (pipeline.js liveLine card-wait →
// stageWaitingText) for a stage held by one currency's budget.
test('R-wait: the stage card names the currency whose budget holds it', () => {
  const text = U.stageWaitingText({ stage: 'translate', status: 'queued', waiting_for: 'budget', budget_currency: 'USD' }, null, null);
  assert.ok(text.includes('USD') || text.includes('US$') || text.includes('美元'), `stage card wait line: ${text}`);
});

// Diagnostics "今日用量": the API's map for a day of unpriced requests.
test('R-zero: an unknown amount is not formatted as ¥0.00', () => {
  const text = U.fmtCurrencyCosts({ estimated_cost: null, cost_by_currency: { CNY: 0 } });
  assert.ok(text !== U.fmtMoney(0, 'CNY'), `formatted ${text}`);
});

// The mock's diagnostics (testdata/api/mock_system_ok.json, served by
// mockserve for /api/system): usage_today 2.71 is ¥2.1415 + US$0.57 of
// v11_usage_today.json added up, and the fixture was not updated.
test('R-mock: the mock diagnostics total is not a cross-currency sum shown as ¥', async () => {
  const { readFile } = await import('node:fs/promises');
  const sys = JSON.parse(await readFile(new URL('../testdata/api/mock_system_ok.json', base), 'utf8'));
  const text = U.fmtCurrencyCosts(sys.usage_today);
  assert.ok(!(text.includes('¥') && sys.usage_today.cost_by_currency == null), `mock diagnostics today: ${text} (usage_today ${JSON.stringify(sys.usage_today)})`);
});

test('guard: mixed currencies stay apart (zh-CN)', () => {
  assert.equal(U.fmtCurrencyCosts({ estimated_cost: null, cost_by_currency: { USD: 0.59, CNY: 0.26 } }), '¥0.26 + US$0.59');
  assert.ok(t('notes.stage.budget_paused_currency', { currency: 'USD' }).includes('USD'));
});
