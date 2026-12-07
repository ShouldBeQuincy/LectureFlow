// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
process.argv[2] = new URL('../', import.meta.url).href;
const { body, doc, El, event, net, until, settle } = await import('./r7_dom.mjs');
const { setLocale, t } = await import('../i18n.js');
const { fmtMoney } = await import('../util.js');
const { mountSettings } = await import('../view_settings.js');
const { mountSystem } = await import('../view_system.js');
await setLocale('en');

async function library() {
  const settings = JSON.parse(await readFile(new URL('../testdata/api/v11_settings.json', process.argv[2]), 'utf8'));
  Object.assign(settings.general, { daily_budget: 100, daily_budgets: { CNY: 100, USD: 100 }, daily_budgets_confirmed: true });
  const writes = [];
  const resources = { providers: [{ id: settings.providers[0].id, currency: 'USD', cost_today: 2, cost_by_currency: { USD: 2 }, today: { requests: 1 } }] };
  net.answer = (method, url, payload) => {
    if (method === 'PUT' && url === '/api/settings/general') {
      writes.push(payload);
      Object.assign(settings.general.daily_budgets, payload.daily_budgets);
      return { status: 200, body: settings };
    }
    if (url === '/api/settings') return { status: 200, body: settings };
    if (url === '/api/onboarding') return { status: 200, body: { step: 'done', done: true, data: {} } };
    if (url === '/api/components/sources') return { status: 200, body: { pypi: { mode: 'default' }, models: { mode: 'default' }, options: {}, suggest_mirror: false } };
    return { status: 404, body: { error: { code: 'api.not_found', params: {} } } };
  };
  const mount = async (system = null) => {
    const page = new El('main');
    body.append(page);
    const view = mountSettings(page, { resources: () => resources, system: () => system, subscribe: () => () => {} }, null);
    const control = k => page.querySelector('[data-fkey="' + k + '"]');
    await until(() => control('set:gen:budget:USD'), 'budget form');
    return { view, page, control, edit(key, amount) {
      const input = control(key);
      input.value = String(amount);
      input.dispatchEvent(event('input'));
    }, save() { control('set:general:save').click(); }, close() { view.destroy(); page.remove(); } };
  };
  return { mount, settings, writes, resources };
}

for (const reload of [false, true]) test('saving one limit preserves the other (settings reloaded: ' + reload + ')', async () => {
  const { mount, settings, writes } = await library();
  const a = await mount();
  try {
    a.edit('set:gen:budget', 90);
    // The other window has finished its PUT. The mounted page still
    // holds the preceding GET, as it can before receiving changed/settings.
    settings.general.daily_budgets.USD = 1;
    assert.equal(settings.general.daily_budgets.USD, 1);
    // A submits before its debounced settings-change read arrives.
    if (reload) await a.view.refresh(); // an SSE reload can arrive while the local edit is still open
    a.save();
    await until(() => writes.length === 1, 'CNY saved');
    assert.deepEqual(writes[0].daily_budgets, { CNY: 90 });
    assert.equal(settings.general.daily_budgets.CNY, 90);
    assert.equal(settings.general.daily_budgets.USD, 1, 'UI PUT=' + JSON.stringify(writes[0]));
  } finally { a.close(); }
});

test('today estimate on the provider list follows new usage snapshots', async () => {
  const { mount, resources } = await library();
  const a = await mount();
  const summary = () => a.page.querySelector('.set-budget-summary').textContent;
  try {
    assert.ok(summary().includes(fmtMoney(2, 'USD')), summary());
    const input = a.control('set:gen:budget');
    input.focus();
    a.edit('set:gen:budget', 83);
    const original = a.page.querySelector('.set-budget-summary');
    Object.assign(resources.providers[0], { cost_today: 7, cost_by_currency: { USD: 7 }, today: { requests: 2 } });
    a.view.onResources(resources);
    await settle(100);
    assert.ok(summary().includes(fmtMoney(7, 'USD')), summary());
    assert.ok(a.page.querySelector('.set-budget-summary') === original);
    assert.ok(doc.activeElement === input && input.value === '83');
    Object.assign(resources.providers[0], { cost_unpriced_requests: 1 });
    a.view.onResources(resources);
    assert.ok(summary().includes(t('common.budget_partial')), 'coverage changes without an amount change');
    a.edit('set:gen:budget', 100);
  } finally { a.close(); }
});

test('budget summary labels a partially priced total on its initial render', async () => {
  const { mount, resources } = await library();
  Object.assign(resources.providers[0], { today: { requests: 2 }, cost_unpriced_requests: 1 });
  const a = await mount();
  try {
    const summary = a.page.querySelector('.set-budget-summary').textContent;
    assert.ok(summary.includes(fmtMoney(2, 'USD')), summary);
    assert.ok(summary.includes(t('common.budget_partial')), summary);
  } finally { a.close(); }
});

test('clearing a limit blocks saving until the user enters an explicit zero', async () => {
  const { mount, writes, settings } = await library();
  const a = await mount();
  try {
    a.edit('set:gen:budget:USD', '');
    a.save();
    await settle();
    assert.equal(writes.length, 0);
    assert.ok(a.page.textContent.includes(t('errors.settings.budget_invalid')));
    assert.equal(settings.general.daily_budgets.USD, 100);
    a.edit('set:gen:budget:USD', '0');
    a.save();
    await until(() => writes.length === 1, 'explicit zero saved');
    assert.deepEqual(writes[0].daily_budgets, { USD: 0 });
  } finally { a.close(); }
});

test('clearing an already unlimited budget is an invalid edit, even after a settings refresh', async () => {
  const { mount, writes, settings } = await library();
  settings.general.daily_budgets.USD = 0;
  const a = await mount();
  try {
    a.edit('set:gen:budget:USD', '');
    settings.general.daily_budgets.CNY = 80;
    await a.view.refresh();
    assert.equal(a.control('set:gen:budget:USD').value, '');
    a.save();
    await settle();
    assert.equal(writes.length, 0);
    assert.ok(a.page.textContent.includes(t('errors.settings.budget_invalid')));
  } finally {
    a.edit('set:gen:budget:USD', 0);
    a.close();
  }
});

test('an empty budget blocks confirming the legacy table', async () => {
  const { mount, writes, settings } = await library();
  settings.general.daily_budgets_confirmed = false;
  const a = await mount();
  try {
    a.edit('set:gen:budget:USD', '');
    a.control('set:gen:confirm_budget').click();
    await settle();
    assert.equal(writes.length, 0);
    assert.ok(a.page.textContent.includes(t('errors.settings.budget_invalid')));
  } finally {
    a.edit('set:gen:budget:USD', 100);
    a.close();
  }
});

test('confirming a legacy budget submits the whole migration', async () => {
  const { mount, settings, writes } = await library();
  settings.general.daily_budgets_confirmed = false;
  const a = await mount();
  try {
    a.control('set:gen:confirm_budget').click();
    await until(() => writes.length, 'old limits confirmed');
    assert.deepEqual(writes[0].daily_budgets, { CNY: 100, USD: 100 });
  } finally { a.close(); }
});

test('an idle priced provider does not mask an unpriced one; unknown amounts stay separate', async () => {
  const { mount, resources } = await library();
  Object.assign(resources.providers[0], { cost_today: null, cost_by_currency: {}, cost_unpriced_requests: 1 });
  resources.providers.push({ id: 'idle', today: { requests: 0 }, cost_by_currency: { USD: 0 } });
  const a = await mount();
  try {
    const summary = () => a.page.querySelector('.set-budget-summary').textContent;
    assert.ok(summary().includes(t('system.usage.no_price')), summary());
    Object.assign(resources.providers[0], { cost_unpriced_requests: 0, unknown_costs: [3] });
    a.view.onResources(resources);
    assert.ok(summary().includes(t('common.currency_unknown')), summary());
    Object.assign(resources.providers[0], { cost_by_currency: { USD: 0 }, unknown_costs: [] });
    a.view.onResources(resources);
    assert.ok(summary().includes(fmtMoney(0, 'USD')), summary());
    assert.ok(!summary().includes(t('common.budget_partial')));
  } finally { a.close(); }
});

// Review: the rows are GET /api/resources of a day on which only a
// subscription was used (its tokens are not unpriced pay-per-use usage).
test('a subscription-only day keeps the measured zero; an unreadable ledger is not a zero', async () => {
  const { mount, resources } = await library();
  Object.assign(resources.providers[0], { usage_today_available: true, cost_today: 0, cost_by_currency: { USD: 0 }, today: { requests: 0 } });
  resources.providers.unshift({ id: 'plan', usage_today_available: true, today: { requests: 1, prompt_tokens: 100, completion_tokens: 10 }, cost_today: null, currency: null, equiv_partial: false, usage_missing_requests: 0, plan_usage: { available: false } });
  const a = await mount();
  try {
    const summary = () => a.page.querySelector('.set-budget-summary').textContent;
    assert.ok(summary().includes(fmtMoney(0, 'USD')) && !summary().includes(t('system.usage.no_price')), summary());
    for (const row of resources.providers) row.usage_today_available = false;
    a.view.onResources(resources);
    assert.ok(summary().includes(t('system.usage.no_price')) && !summary().includes(fmtMoney(0, 'USD')), summary());
  } finally { a.close(); }
});

test('an unparsable amount is refused; the form follows the other window while an edit is open', async () => {
  const { mount, settings, writes } = await library();
  const a = await mount();
  try {
    const input = a.control('set:gen:budget:USD');
    input.value = ''; // what a number field reports for "1e"
    input.validity = { badInput: true };
    input.dispatchEvent(event('input'));
    a.save();
    await settle(60);
    assert.equal(writes.length, 0);
    assert.ok(a.page.textContent.includes(t('errors.settings.budget_invalid')));
    input.validity = { badInput: false };
    a.edit('set:gen:budget:USD', 100);
    a.edit('set:gen:budget', 90);
    settings.general.daily_budgets.USD = 1;
    await a.view.refresh();
    await settle();
    assert.equal(String(a.control('set:gen:budget:USD').value), '1');
    assert.equal(String(a.control('set:gen:budget').value), '90');
    a.edit('set:gen:budget', 100);
  } finally { a.close(); }
});

test('daily estimates on settings and system use the measured currencies', async (suite) => {
  await setLocale('zh-CN');
  const sys = JSON.parse(await readFile(new URL('../testdata/api/system.json', process.argv[2]), 'utf8'));
  const yuan = { id: 'yuan', cost_today: 0, cost_by_currency: { CNY: 0 }, today: { requests: 0 } };
  const dollar = { id: 'dollar', cost_today: 0, currency: 'USD', today: { requests: 0 } }; // legacy scalar
  const plan = { id: 'plan', equiv_partial: false, equiv_cost_today: 50, equiv_currency: 'EUR', today: { requests: 1, prompt_tokens: 100 } };
  const zero = { budget_requests: 0, estimated_cost: 0 };
  const unknown = fmtMoney(3, '') + ' (' + t('common.currency_unknown') + ')';
  const unavailable = t('system.usage.no_price');
  const paid = { ...yuan, today: { requests: 1 }, cost_today: 2, cost_by_currency: { CNY: 2 } };
  const cases = [
    ['idle', zero, [yuan], fmtMoney(0, 'CNY')],
    ['subscription only', { ...zero, prompt_tokens: 100 }, [plan, yuan, dollar], [fmtMoney(0, 'CNY'), fmtMoney(0, 'USD')].join(' · ')],
    ['no currency evidence', zero, [], fmtMoney(0, ''), unavailable],
    ['legacy resource zero without a currency', zero, [{ id: 'legacy', cost_today: 0, today: { requests: 0 } }], fmtMoney(0, '')],
    ['legacy nonzero without a currency', { budget_requests: 1, estimated_cost: 3 },
      [yuan, { id: 'old', cost_today: 3, today: { requests: 1 } }], unknown],
    ['different resource snapshot', zero, [paid], fmtMoney(0, ''), fmtMoney(2, 'CNY')],
    ['nonzero unknown currency', { budget_requests: 1, estimated_cost: null, unknown_costs: [3] },
      [dollar, { id: 'old', today: { requests: 1 }, unknown_costs: [3] }], unknown],
    ['unpriced only', { budget_requests: 1, estimated_cost: null, cost_unpriced_requests: 1 },
      [yuan, { id: 'unpriced', today: { requests: 1 }, cost_unpriced_requests: 1 }], unavailable],
    ['subscription and metered', { budget_requests: 1, estimated_cost: 2, cost_by_currency: { CNY: 2 }, prompt_tokens: 120 },
      [plan, paid, dollar], fmtMoney(2, 'CNY')],
    ['unreadable', zero, [{ ...yuan, usage_today_available: false }], unavailable],
  ];
  try {
    for (const [name, aggregate, rows, amount, providerAmount = amount] of cases) await suite.test(name, async () => {
      const { mount, resources, settings } = await library();
      resources.providers = rows;
      sys.usage_today = aggregate;
      sys.usage_today_available = name !== 'unreadable';
      sys.config.general = settings.general;
      const a = await mount(sys);
      const page = new El('main');
      body.append(page);
      const view = mountSystem(page, { system: () => sys, setSystem() {}, refreshSystem: async () => sys,
        resources: () => resources, courses: () => [], coursesLoaded: () => true, subscribe: () => () => {} });
      try {
        assert.equal(page.querySelector('.sys-usage-money').textContent, amount, 'system daily estimate');
        const note = a.page.querySelectorAll('.set-note').find(el => el.textContent.startsWith(t('settings.general.spent_today', { amount: '' })));
        assert.equal(note?.textContent, t('settings.general.spent_today', { amount }), 'settings daily estimate');
        const budget = [fmtMoney(100, 'CNY'), fmtMoney(100, 'USD')].join(' · ');
        assert.equal(a.page.querySelector('.set-budget-text').textContent, t('settings.general.budget_summary', { spent: providerAmount, budget }));
      } finally { view.destroy(); page.remove(); a.close(); }
    });
  } finally { await setLocale('en'); }
});

// Review (round 4): the system's zero borrows a currency only from a
// resource snapshot that measured nothing but zeros that day.
test('a zero without a currency takes one only from an idle snapshot', async (suite) => {
  const { fmtSystemTodayCost } = await import('../provider_usage.js');
  const zero = { budget_requests: 0, estimated_cost: 0 };
  const idle = (currency, more) => ({ id: currency, cost_today: 0, cost_by_currency: { [currency]: 0 }, today: { requests: 0 }, ...more });
  const paid = { id: 'paid', cost_today: 2, cost_by_currency: { CNY: 2 }, today: { requests: 1 } };
  const bare = fmtMoney(0, '');
  const cases = [
    ['no snapshot yet', zero, null, bare],
    ['another currency was spent since', zero, [paid, idle('USD')], bare],
    ['a request the system counted', { ...zero, budget_requests: 1 }, [idle('CNY')], bare],
    ['an amount beside the zero', zero, [{ ...paid, today: { requests: 0 } }, idle('USD')], bare],
    ['an amount of unknown currency beside the zero', zero, [{ id: 'old', cost_today: 3, today: { requests: 0 } }, idle('CNY')], bare],
    ['an unreadable row', zero, [idle('CNY', { usage_today_available: false })], bare],
    ['an unpriced request on the row', zero, [idle('CNY', { cost_unpriced_requests: 1 })], bare],
    ['tokens on the row', zero, [idle('CNY', { today: { requests: 0, prompt_tokens: 100 } })], bare],
    ['the system names the currency of its zero', { ...zero, cost_by_currency: { CNY: 0 } }, [idle('USD')], fmtMoney(0, 'CNY')],
    ['an older system names it in the scalar', { ...zero, currency: 'USD' }, [idle('CNY')], fmtMoney(0, 'USD')],
  ];
  for (const [name, today, rows, want] of cases) await suite.test(name, () => {
    assert.equal(fmtSystemTodayCost(today, rows && { providers: rows }), want);
  });
  await suite.test('unpriced or unknown amounts keep their labels', () => {
    const rows = { providers: [idle('CNY')] };
    const unpriced = fmtSystemTodayCost({ ...zero, cost_unpriced_requests: 1 }, rows);
    assert.ok(unpriced.includes(t('common.budget_partial')) && !unpriced.includes(fmtMoney(0, 'CNY')), unpriced);
    const unknown = fmtSystemTodayCost({ ...zero, unknown_costs: [3] }, rows);
    assert.ok(unknown.includes(t('common.currency_unknown')) && !unknown.includes(fmtMoney(0, 'CNY')), unknown);
  });
});

// Review: a sign-in provider's usage cells follow usage_today_available
// when nothing else of its row changes.
test('a sign-in provider says its usage is unavailable when only the flag changes', async () => {
  const api = async name => JSON.parse(await readFile(new URL('../testdata/api/' + name, process.argv[2]), 'utf8'));
  const [settings, cli, oai] = await Promise.all([api('v11_settings.json'), api('claude_cli_examples.json'), api('oai_examples.json')]);
  settings.providers.push({ ...cli.providers.signed_in, id: 'cli-ready', name: 'CLI ready' });
  net.answer = (method, url) => {
    const path = url.split('?')[0];
    if (path === '/api/settings') return { status: 200, body: settings };
    if (path === '/api/provider-types') return { status: 200, body: oai.provider_types };
    if (path === '/api/onboarding') return { status: 200, body: { step: 'done', done: true, data: {} } };
    return { status: 404, body: { error: { code: 'api.not_found', params: {} } } };
  };
  const zero = { requests: 0, prompt_tokens: 0, cache_hit_tokens: 0, completion_tokens: 0 };
  const snapshot = available => ({ providers: [{ id: 'cli-ready', usage_today_available: available, today: zero, total: zero, equiv_partial: false, usage_missing_requests: 0, plan_usage: { available: false } }] });
  let resources = snapshot(true);
  const page = new El('main');
  body.append(page);
  const view = mountSettings(page, { resources: () => resources, system: () => null, subscribe: () => () => {} }, null);
  const cell = k => page.querySelector('[data-usage="cli-ready"]')?.querySelectorAll('[data-cell]').find(c => c.dataset.cell === k)?.querySelector('.pu-v')?.textContent;
  try {
    await until(() => cell('tokens'), 'the usage cells');
    assert.equal(cell('tokens'), t('provider.sub.usage.no_requests'));
    resources = snapshot(false);
    view.onResources(resources);
    await settle(30);
    assert.equal(cell('tokens'), t('provider.sub.usage.unavailable'));
    assert.equal(cell('equiv'), t('provider.sub.usage.unavailable'));
    resources = snapshot(true);
    view.onResources(resources);
    await settle(30);
    assert.equal(cell('tokens'), t('provider.sub.usage.no_requests'));
  } finally { view.destroy(); page.remove(); }
});
