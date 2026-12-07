// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
// Exercise the actual settings page. All inputs (including fetch, storage and
// time) are local fixtures; this file neither runs a CLI nor simulates its billing decision.
import { readFile } from 'node:fs/promises';
import { test } from 'node:test';

process.argv[2] ||= new URL('../', import.meta.url).href;
const { assert, base, body, clock, dialogs, doc, El, event, net, sent, told, until } = await import('./r7_dom.mjs');
const { setLocale, t } = await import('../i18n.js');
const { fmtDateTime, fmtMoney, fmtPercent } = await import('../util.js');
const { mountSettings } = await import('../view_settings.js');
const fixture = async (name) => JSON.parse(await readFile(new URL(`../testdata/api/${name}.json`, base), 'utf8'));
const [v11, { providers }, { provider_types: types }] = await Promise.all(['v11_settings', 'claude_cli_examples', 'oai_examples'].map(fixture));
const id = 'notice-fixture';
const url = `/api/providers/${id}`;
const at = '2030-01-01T00:00:00Z';
const later = '2030-01-01T05:00:00Z';
clock.now = Date.parse(at);
const wait = { reason: 'plan_limit', waiting_for: 'plan_limit:overage', detail: 'overage', since: at };
const unknown = { passive: true, available: false };
const ok = (body) => ({ status: 200, body });
const by = (el, key) => el.querySelector(`[data-fkey="${key}"]`);
const key = (suffix) => `set:prov:${id}:${suffix}`;
const a = (suffix) => t('provider.anthropic.' + suffix);
// textContent also includes hidden fieldsets. Prefer the IDL property when
// production set it explicitly (the stand-in does not reflect it to attrs).
function visible(el) {
  if (!el || (el.hidden ?? el.hasAttribute?.('hidden')) || el.getAttribute?.('aria-hidden') === 'true') return '';
  return el instanceof El ? el.children.map(visible).filter(Boolean).join(' ') : el.textContent;
}
async function page(tc, { locale = 'zh-CN', hold = null, allow = false, usage = unknown, post } = {}) {
  await setLocale(locale);
  localStorage.clear();
  sent.length = 0;
  const p = { ...providers.signed_in, id, name: 'CLI fixture', allow_paid_overage: allow, wait: hold };
  const resource = { id, today: { requests: 1, prompt_tokens: 12, completion_tokens: 3 }, equiv_cost_today: 1.75, equiv_currency: 'USD', equiv_partial: false, plan_usage: usage };
  net.answer = (method, path, input) => {
    if (method === 'GET' && path === '/api/settings') return ok({ ...v11, providers: [...v11.providers, p] });
    if (method === 'GET' && path === '/api/provider-types') return ok(types);
    if (method === 'GET' && path === '/api/onboarding') return ok({ step: 'done', done: true, data: {} });
    if (method === 'POST' && post) return post(path, input, p);
    return { status: 404, body: { error: { code: 'api.not_found' } } };
  };
  const el = doc.createElement('main');
  body.append(el);
  const view = mountSettings(el, { resources: () => ({ providers: [resource] }), system: () => null, subscribe: () => () => {} }, null);
  tc.after(() => {
    for (const d of dialogs.filter((d) => d.open && d.isConnected)) d.dispatchEvent(event('cancel', { cancelable: false }));
    view.destroy(); el.remove(); told();
  });
  await until(() => by(el, key('edit')), 'the saved CLI provider');
  const row = () => by(el, key('edit')).closest('.pv-row');
  return { el, row, resource, update: () => view.onResources({ providers: [resource] }), writes: () => sent.filter((s) => !s.startsWith('GET ')) };
}
test('G7r-02 paid status without an amount: omitting the last window must not erase an explicit in-use report', async (tc) => {
  const usage = { available: true, passive: true, fetched_at: at, overage: 'in_use', windows: [{ id: 'five_hour', used_percent: 3 }] };
  const { row, resource, update } = await page(tc, { usage, allow: true });
  const account = () => row().querySelector('[data-cell="account"]');
  const active = () => /正在使用付费超额|付费超额：使用中/.test(visible(account()));
  assert.ok(active(), 'positive control: explicitly in use with one window');
  resource.plan_usage = { ...usage, windows: [] }; // Valid CLI payload: no percentages, credits or charge given.
  update();
  assert.ok(visible(account()).includes(t('provider.sub.usage.unavailable')) && !account().querySelector('.meter') && !account().querySelector('.pu-money'));
  assert.deepEqual(sent.filter(s => !s.startsWith('GET ')), []);
  assert.ok(active(), `known paid status must survive missing amounts: ${visible(account())}`);
});

test('passive account: a missing percentage is not zero or money, and available credits are not active charges', async (tc) => {
  const usage = { available: true, passive: true, fetched_at: at, overage: 'available', windows: [
    { id: 'five_hour', status: 'rejected' }, { id: 'seven_day', status: 'allowed_warning', used_percent: 0 },
  ] };
  const { row, writes } = await page(tc, { usage });
  const el = row(), account = el.querySelector('[data-cell="account"]'), [missing, zero] = account.querySelectorAll('.pu-win');
  assert.ok(visible(missing).includes(t('provider.sub.usage.unavailable')) && !missing.querySelector('.meter'));
  assert.ok(visible(zero).includes(fmtPercent(0, 0)) && !!zero.querySelector('.meter'));
  assert.ok(visible(account).includes(a('usage.overage.available')) && !visible(account).includes(t('provider.sub.usage.overage_in_use')));
  const price = fmtMoney(1.75, 'USD');
  assert.ok(visible(el.querySelector('[data-cell="equiv"]')).includes(price) && !visible(account).includes(price));
  assert.ok(!el.querySelector('[data-cell="charges"]') && !account.querySelector('button'));
  assert.deepEqual(writes(), []);
});

test('passive account: a reported zero belongs to its own warning window', async (tc) => {
  // TestClaudeCLIUsageApp: CLI windows have id/status, no duration or label.
  const { row } = await page(tc, { usage: { available: true, passive: true, fetched_at: at, windows: [
    { id: 'five_hour', status: 'allowed', used_percent: 3, resets_at: later },
    { id: 'seven_day', status: 'allowed_warning', used_percent: 0 },
    { id: 'seven_day_sonnet', status: 'rejected' },
  ] } });
  const [five, week, model] = row().querySelectorAll('.pu-win');
  assert.ok(visible(model).includes(a('usage.window.seven_day_sonnet')) && visible(model).includes(a('usage.status.rejected')) && visible(model).includes(t('provider.sub.usage.unavailable')) && !model.querySelector('.meter'));
  assert.ok(visible(five).includes(a('usage.status.allowed')));
  assert.ok(visible(five).includes(fmtPercent(0.03, 0)) && visible(week).includes(fmtPercent(0, 0)));
  assert.ok(!visible(week).includes(fmtDateTime(later)), 'the other window has no reset time');
  assert.ok(visible(five).includes(a('usage.window.five_hour')) && visible(week).includes(a('usage.window.seven_day')) && visible(week).includes(a('usage.status.allowed_warning')),
    `the reported windows and warning must not be indistinguishable: ${visible(five)} / ${visible(week)}`);
});

for (const surface of ['settings', 'dashboard', 'inspector']) {
  test(`G11-5b ${surface}: API-equivalent cost is not a charge or a credit`, async tc => {
    const { mountDashboard } = await import('../view_dashboard.js');
    const { mountInspector } = await import('../resources.js');
    const { takeSettings, usageCells } = await import('../provider_usage.js');
    const p = { ...providers.signed_in, id, name: 'CLI fixture' };
    const usage = { available: true, windows: [{ id: 'five_hour', used_percent: 18 }] };
    const m = await page(tc, { usage });
    const root = new El('section'); body.append(root); tc.after(() => root.remove());
    const r = { ...m.resource, name: p.name, total: m.resource.today, max: 1, inflight: 0 };
    const snapshot = { sampled_at: at, gpu: { available: false }, providers: [r] };
    const ctx = { system: () => null, resources: () => snapshot, courses: () => [], newCourse() {}, subscribe: () => () => {} };
    let scope = m.row();
    takeSettings({ providers: [p] });
    if (surface === 'dashboard') {
      const dashboard = { courses: [{ id: 'course', name: 'Fixture', course_actions: [] }], in_progress: [], recent_done: [], drafts: [], reviews: [], stale: [], failures: [], usage_today: [{ ...r, ...r.today, provider_id: id }] };
      net.answer = (method, path) => ok(path === '/api/dashboard' ? dashboard : { providers: [p] });
      const view = mountDashboard(root, ctx); tc.after(() => view.destroy());
      await until(() => root.querySelector('.urow.is-sub'), 'local usage row');
      scope = root.querySelector('.urow.is-sub');
    } else if (surface === 'inspector') {
      mountInspector(root, ctx).setResources(snapshot);
      scope = root.querySelector('.prov.is-sub');
    }
    const account = scope.querySelector('[data-cell="account"]');
    assert.ok(account.textContent.includes('18%') && !account.textContent.includes(t('provider.sub.usage.credits', { balance: t('provider.sub.usage.unavailable') })));
    const equiv = scope.querySelector('[data-cell="equiv"]').textContent;
    assert.ok(equiv.includes(fmtMoney(1.75, 'USD')) && equiv.includes(t('provider.sub.usage.equiv_note')));
    assert.ok(!scope.querySelector('[data-cell="charges"]'), `${surface} has no actual charge amount or placeholder`);
    // Even when a shared input has a balance, a CLI row does not support credits.
    const other = { ...r, plan_usage: { ...usage, credits: { has_credits: true, balance: '18.32' } } };
    const cells = caps => usageCells(other, { equiv_cost: true, ...caps });
    const cli = cells(p.capabilities);
    assert.ok(!cli.some(node => node.textContent.includes('18.32') || node.dataset.cell === 'charges'));
    const codex = cells({ auth: 'oauth_codex', account_usage: 'plan_windows' });
    assert.ok(codex.some(node => node.dataset.cell === 'charges' && node.textContent.includes(t('provider.sub.usage.unavailable'))));
    assert.ok(codex.some(node => node.dataset.cell === 'account' && node.textContent.includes('18.32')));
    const official = cells({ auth: 'oauth_siwc', account_usage: 'manage_link' });
    assert.ok(!official.some(node => ['charges', 'account'].includes(node.dataset.cell)));
  });
}

for (const [auth, status] of [['cli_login', 204], ['oauth_codex', 204], ['cli_login', 503]]) {
  test(`G7r-06 ${auth} ${status}: resume feedback follows the evidence`, async tc => {
    await setLocale('zh-CN');
    const { providerWaitActions } = await import('../provider_usage.js');
    let posts = 0, updated = 0;
    net.answer = (method, path) => {
      assert.equal(method, 'POST'); assert.equal(path, `${url}/resume`); posts++;
      return { status, body: status === 204 ? null : { error: { code: 'codexusage.temporary' } } };
    };
    const key = 'fixture:resume';
    const actions = providerWaitActions({ waiting_for: 'plan_limit' }, { provider: { id, name: 'Fixture', capabilities: { auth } }, fkey: key, onResume: () => updated++ });
    const button = actions.find(b => b.dataset.fkey === key + ':resume');
    const root = new El('div'); root.append(button); body.append(root); told(); tc.after(() => { root.remove(); told(); });
    button.click(); button.click();
    await until(() => posts === 1 && !button.hasAttribute('aria-disabled'), 'one settled local resume');
    const messages = told().join(' ');
    assert.equal(updated, status === 204 ? 1 : 0);
    const started = t('provider.sub.usage.resumed', { provider: 'Fixture' });
    assert.equal(messages.includes(started), auth !== 'cli_login' && status === 204, 'a CLI 204 permits work but does not say that a request started');
    if (status === 503) assert.ok(messages.includes(t('errors.codexusage.temporary')));
  });
}
