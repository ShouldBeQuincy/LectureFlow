// SPDX-License-Identifier: AGPL-3.0-or-later
import { readFile } from 'node:fs/promises';

const base = new URL('../', import.meta.url);
const scenario = process.argv[2];
process.argv[2] = base.href;
const { assert, El, body, net, settle } = await import('./r7_dom.mjs');
const U = await import('../util.js');
const { setLocale, t } = await import('../i18n.js');
await setLocale('zh-CN');

const row = { provider_id: 'edited', name: 'Metered', requests: 2, prompt_tokens: 1000,
  completion_tokens: 10, cache_hit_tokens: 0, cost: null, currency: null };
switch (scenario) {
  case 'free': row.cost_by_currency = { USD: 0, CNY: 0 }; break;
  case 'unpriced': row.cost_unpriced_requests = 2; break;
  case 'partial': Object.assign(row, { cost: 2, currency: 'USD', cost_by_currency: { USD: 2 }, cost_unpriced_requests: 1 }); break;
  case 'idle': Object.assign(row, { requests: 0, prompt_tokens: 0, completion_tokens: 0, cost: 0, currency: 'USD' }); break;
  default: throw new Error('unknown scenario ' + scenario);
}
const idlePeer = { provider_id: 'idle', name: 'Idle', requests: 0, cost: 0, currency: 'USD' };
const course = { id: 'c1', code: 'C1', name: 'Course', lecture_count: 1, term_count: 0,
  draft_count: 0, running_count: 0, review_count: 0, stale_count: 0, courses: [] };
const dashboard = { courses: [course], in_progress: [], draft_total: 0, drafts: [], review_total: 0,
  reviews: [], stale_total: 0, stale: [], failures: [], recent_done: [], device_prompts: [], usage_today: [row, idlePeer] };
const general = { daily_budgets: { USD: 5 }, daily_budgets_confirmed: true };
net.answer = (_, url) => ({ status: 200, body: url.startsWith('/api/dashboard') ? dashboard
  : url.startsWith('/api/settings') ? { general, providers: [], roles: [] } : {} });

const context = { resources: () => null, courses: () => [course], newCourse() {}, coursesLoaded: () => true,
  subscribe: () => () => {} };
const dashboardPage = new El('main');
body.append(dashboardPage);
const { mountDashboard } = await import('../view_dashboard.js');
const dashView = mountDashboard(dashboardPage, { ...context, system: () => null });
await settle();
await dashView.refresh();
await settle(60);
const cost = dashboardPage.querySelector('.urow-cost')?.textContent;
const budget = dashboardPage.querySelector('.usage-budget');
assert.ok(budget && (scenario === 'idle' || cost), 'dashboard renders the budget and active provider row');
if (scenario === 'free') {
  assert.ok(cost.includes(U.fmtMoney(0, 'USD')) && cost.includes(U.fmtMoney(0, 'CNY')), 'both confirmed zero estimates are visible');
}
function checkBudget(element, used, unavailable, meterSelector) {
  assert.ok(element, 'budget row is rendered');
  if (scenario === 'unpriced') {
    assert.ok(!element.textContent.includes(used) && element.textContent.includes(unavailable), element.textContent);
    assert.ok(!element.querySelector(meterSelector), 'no progress bar for unknown spending');
  } else {
    assert.ok(element.textContent.includes(used), element.textContent);
    assert.ok(element.querySelector(meterSelector), 'measured budget progress is visible');
    if (scenario === 'partial') assert.ok(element.textContent.includes(t('common.budget_partial')));
  }
}
const pct = scenario === 'partial' ? 40 : 0;
checkBudget(budget, t('dashboard.usage.used', { pct }), t('dashboard.usage.no_prices'), '.meter');
dashView.destroy?.();
dashboardPage.remove();

const { mountSystem } = await import('../view_system.js');
const sys = JSON.parse(await readFile(new URL('../testdata/api/system.json', base), 'utf8'));
sys.config = { ...sys.config, general };
sys.usage_today = { ...row, estimated_cost: row.cost, budget_requests: row.requests };
const systemPage = new El('main');
body.append(systemPage);
const systemView = mountSystem(systemPage, { ...context, system: () => sys, setSystem() {}, refreshSystem: async () => sys });
await settle(80);
const budgetLabel = t('system.usage.budget', { budget: U.fmtMoney(5, 'USD') });
const metric = systemPage.querySelectorAll('.sys-metric').find((el) => el.textContent.includes(budgetLabel));
checkBudget(metric, t('system.usage.used', { pct: U.fmtPercent(pct / 100, 0) }), t('system.usage.no_price'), '.meter');
systemView.destroy?.();
