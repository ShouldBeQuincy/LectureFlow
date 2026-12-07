// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// Review: the workbench's budget rows by currency. The usage rows are GET
// /api/dashboard of a day with one priced CNY request, one USD request on
// a provider without a model price, and an idle priced USD provider.
const base = new URL('../', import.meta.url);
process.argv[2] = base.href;
const { assert, El, body, net, settle } = await import('./r7_dom.mjs');
const U = await import('../util.js');
const { setLocale, t } = await import('../i18n.js');
const { mountDashboard } = await import('../view_dashboard.js');
await setLocale('zh-CN');

const usage = [
  { provider_id: 'idle', name: 'OpenAI', requests: 0, prompt_tokens: 0, cache_hit_tokens: 0, completion_tokens: 0, cache_hit_rate: null, cost: 0, cost_by_currency: { USD: 0 }, currency: 'USD' },
  { provider_id: 'bare', name: 'No model price', requests: 1, prompt_tokens: 10, cache_hit_tokens: 0, completion_tokens: 0, cache_hit_rate: 0, cost: null, currency: null, cost_unpriced_requests: 1, cost_unpriced_by_currency: { USD: 1 } },
  { provider_id: 'deepseek', name: 'deepseek', requests: 1, prompt_tokens: 1000000, cache_hit_tokens: 0, completion_tokens: 0, cache_hit_rate: 0, cost: 2, cost_by_currency: { CNY: 2 }, currency: 'CNY' },
];
const course = { id: 'c1', code: 'C1', name: 'Course', lecture_count: 1, term_count: 0, draft_count: 0, running_count: 0, review_count: 0, stale_count: 0, courses: [] };
const dashboard = { courses: [course], in_progress: [], draft_total: 0, drafts: [], review_total: 0, reviews: [], stale_total: 0, stale: [], failures: [], recent_done: [], device_prompts: [], usage_today: usage };
const general = { daily_budgets: { CNY: 10, USD: 5, EUR: 8 }, daily_budgets_confirmed: true };
net.answer = (_, url) => ({ status: 200, body: url.startsWith('/api/dashboard') ? dashboard : url.startsWith('/api/settings') ? { general, providers: [], roles: [] } : {} });

const page = new El('main');
body.append(page);
const view = mountDashboard(page, { resources: () => null, system: () => null, courses: () => [course], newCourse() {}, coursesLoaded: () => true, subscribe: () => () => {} });
await settle();
await view.refresh();
await settle(60);
const row = (cur) => page.querySelectorAll('.usage-budget').find((el) => el.textContent.includes(t('dashboard.usage.budget', { amount: U.fmtMoney(general.daily_budgets[cur], cur) })));
try {
  const cny = row('CNY');
  assert.ok(cny && cny.textContent.includes(t('dashboard.usage.used', { pct: 20 })) && cny.querySelector('.meter'), 'CNY is measured');
  assert.ok(!cny.textContent.includes(t('common.budget_partial')), 'the unpriced USD request does not make CNY partial');
  const usd = row('USD');
  assert.ok(usd && usd.textContent.includes(t('dashboard.usage.no_prices')) && !usd.querySelector('.meter'), usd && usd.textContent);
  assert.ok(!usd.textContent.includes(t('dashboard.usage.used', { pct: 0 })), 'no percentage for a currency without a priced request');
  const eur = row('EUR');
  assert.ok(eur && eur.textContent.includes(t('dashboard.usage.used', { pct: 0 })) && eur.querySelector('.meter'), 'a currency without requests is at 0%');
  // an older server: the unpriced request has no currency, so it may be CNY's
  delete usage[1].cost_unpriced_by_currency;
  await view.refresh();
  await settle(60);
  assert.ok(row('CNY').textContent.includes(t('common.budget_partial')), 'unassigned: CNY covers only the priced part');
  assert.ok(row('USD').textContent.includes(t('dashboard.usage.no_prices')) && !row('USD').querySelector('.meter'));
  const paid = usage[2];
  const plan = { provider_id: 'plan', name: 'Plan', requests: 1, prompt_tokens: 100, completion_tokens: 10,
    equiv_partial: false, equiv_cost_today: 50, equiv_currency: 'EUR' };
  usage.splice(1, 2, plan); // the USD provider is still idle
  await view.refresh();
  await settle();
  assert.ok(!page.querySelector('.usage-total'), 'the workbench keeps its subscription-only presentation');
  assert.ok(row('USD').textContent.includes(t('dashboard.usage.used', { pct: 0 })) && row('USD').querySelector('.meter'));
  usage.push(paid);
  await view.refresh();
  await settle();
  assert.equal(page.querySelector('.usage-money').textContent, U.fmtMoney(2, 'CNY'));
  assert.ok(row('CNY').textContent.includes(t('dashboard.usage.used', { pct: 20 })));
  usage.splice(2, 1, { provider_id: 'old', name: 'Old', requests: 1, cost: 3, unknown_costs: [3] });
  await view.refresh();
  await settle();
  assert.equal(page.querySelector('.usage-money').textContent, U.fmtMoney(3, '') + ' (' + t('common.currency_unknown') + ')');
  assert.ok(!row('USD').querySelector('.meter') && row('USD').textContent.includes(t('dashboard.usage.no_prices')));
} finally {
  view.destroy?.();
  page.remove();
}
