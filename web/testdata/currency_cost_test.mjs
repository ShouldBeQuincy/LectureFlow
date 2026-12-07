// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
import test from 'node:test';
import { strict as assert } from 'node:assert';
import './r7_dom.mjs';
import { useTestCatalogs } from './oai_test_catalogs.mjs';

const base = new URL('../', import.meta.url);
useTestCatalogs(base, []);
const U = await import('../util.js');
const { lastRun } = await import('../update_confirm.js');
const { setLocale } = await import('../i18n.js');
await setLocale('en');

test('mixed costs keep both currency symbols', () => {
  const usage = { estimated_cost: null, cost_by_currency: { CNY: 0.26, USD: 0.59 } };
  assert.equal(U.fmtCurrencyCosts(usage), `${U.fmtMoney(0.26, 'CNY')} + ${U.fmtMoney(0.59, 'USD')}`);
  assert.ok(U.usageText({ ...usage, prompt_tokens: 1, completion_tokens: 1, cache_hit_tokens: 0 }).includes(U.fmtCurrencyCosts(usage)));
});

test('one currency has one amount', () => {
  assert.equal(U.fmtCurrencyCosts({ estimated_cost: 0.26, cost_by_currency: { CNY: 0.26 } }), U.fmtMoney(0.26, 'CNY'));
});

test('Chinese mixed amount names both currencies', async () => {
  await setLocale('zh-CN');
  assert.equal(U.fmtCurrencyCosts({ estimated_cost: null, cost_by_currency: { CNY: 0.26, USD: 0.59 } }), '¥0.26 + US$0.59');
});

test('update confirmation keeps mixed amounts separate', () => {
  const stages = [
    { stats: { prompt_tokens: 1, completion_tokens: 1, estimated_cost: 0.26, cost_by_currency: { CNY: 0.26 } } },
    { stats: { prompt_tokens: 1, completion_tokens: 1, estimated_cost: 0.59, cost_by_currency: { USD: 0.59 } } },
  ];
  const { usage } = lastRun(stages);
  assert.equal(usage.estimated_cost, null);
  assert.deepEqual(usage.cost_by_currency, { CNY: 0.26, USD: 0.59 });
});
