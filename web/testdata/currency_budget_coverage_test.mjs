// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
import { readFile } from 'node:fs/promises';

const base = new URL('../', import.meta.url);
process.argv[2] = base.href;
const { assert, El, body, settle } = await import('./r7_dom.mjs');
const { mountSystem } = await import('../view_system.js');
const { setLocale, t } = await import('../i18n.js');
const U = await import('../util.js');
await setLocale('zh-CN');

// Same day's ledger for two providers: a fully priced CNY request and a
// USD request on a provider with a currency but without a model price.
const sys = JSON.parse(await readFile(new URL('../testdata/api/system.json', base), 'utf8'));
sys.config.general = { daily_budgets: { CNY: 10, USD: 5, EUR: 8, CAD: 4 }, daily_budgets_confirmed: true };
sys.usage_today_available = true;
sys.usage_today = { budget_requests: 2, prompt_tokens: 40, completion_tokens: 20,
  cache_hit_tokens: 0, cost_unpriced_requests: 1, cost_by_currency: { CNY: 2 },
  estimated_cost: 2, currency: 'CNY' };
const page = new El('main');
body.append(page);
const view = mountSystem(page, { system: () => sys, setSystem() {}, refreshSystem: async () => sys,
  resources: () => null, courses: () => [{ id: 'c1' }], coursesLoaded: () => true, subscribe: () => () => {} });
await settle(80);
const metric = cur => page.querySelectorAll('.sys-metric').find(el => el.textContent.includes(
  t('system.usage.budget', { budget: U.fmtMoney(sys.config.general.daily_budgets[cur], cur) })));
try {
  assert.ok(metric('CNY')?.textContent.includes('20%'), 'CNY estimate is measurable');
  const usd = metric('USD');
  assert.ok(usd, 'USD budget rendered');
  assert.ok(!usd.textContent.includes('0%') && !usd.querySelector('.meter'), usd.textContent);
  sys.usage_today.cost_unpriced_by_currency = { USD: 1 };
  sys.usage_today.cost_by_currency.CAD = 0;
  await view.refresh();
  await settle();
  assert.ok(!metric('CNY').textContent.includes(t('common.budget_partial')));
  assert.ok(!metric('USD').querySelector('.meter') && metric('USD').textContent.includes(t('system.usage.no_price')));
  for (const c of ['EUR', 'CAD']) {
    assert.ok(metric(c).textContent.includes('0%') && metric(c).querySelector('.meter'), c);
  }
  sys.usage_today = { budget_requests: 1, cost_unpriced_requests: 1, cost_by_currency: { USD: 0 } };
  await view.refresh();
  await settle();
  assert.ok(metric('USD').textContent.includes(t('system.usage.no_price')) && !metric('USD').querySelector('.meter'));
  sys.usage_today = { budget_requests: 0, estimated_cost: 0 };
  await view.refresh();
  await settle();
  assert.ok(metric('USD').textContent.includes('0%') && metric('USD').querySelector('.meter'));
  sys.usage_today = { prompt_tokens: 10 };
  await view.refresh();
  await settle();
  assert.ok(metric('USD').textContent.includes(t('system.usage.no_price')) && !metric('USD').querySelector('.meter'));
} finally {
  view.destroy?.();
}
