// SPDX-License-Identifier: AGPL-3.0-or-later
// Reviewer (C02 round 2): the new texts as the pages render them in each language.
import test from 'node:test';
import { strict as assert } from 'node:assert';
import './r7_dom.mjs';
import { useTestCatalogs } from './oai_test_catalogs.mjs';

const base = new URL('../', import.meta.url);
useTestCatalogs(base, []);
const U = await import('../util.js');
const { setLocale, t } = await import('../i18n.js');

const KEYS = [
  ['lecture.notice.budget_wait_currency', { currency: 'USD' }],
  ['settings.general.confirm_budgets', {}],
  ['waiting.budget_currency', { wait: 'W', currency: 'USD' }],
  ['resources.budget_hit_currency', { currency: 'USD' }],
  ['system.usage.budget_hit_currency', { currency: 'USD' }],
  ['settings.general.budget_migration_notice', {}],
  ['common.currency_unknown', {}],
];
for (const loc of ['zh-CN', 'zh-TW', 'yue-Hant-HK', 'en', 'ru', 'hi']) {
  test(`R2-i18n ${loc}: the new texts render without "?" in place of letters`, async () => {
    await setLocale(loc);
    const bad = [];
    for (const [k, p] of KEYS) {
      const s = t(k, p);
      console.log(`${loc} ${k}: ${s}`);
      if (/\?{2,}/.test(s) || /[^\x00-\x7F]\?|\?[^\x00-\x7F ]|\}\?/.test(s)) bad.push(`${k} = ${s}`);
    }
    assert.ok(bad.length === 0, `${loc}: ${bad.join(' | ')}`);
  });
}
