// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

import test from 'node:test';
import { setImmediate as nextTurn } from 'node:timers/promises';
process.argv[2] ||= new URL('../', import.meta.url).href;
const { assert, base, body, clock, doc, El, event, fireWindow, net, sent, sources, until, tick } = await import('./r7_dom.mjs');

const I = await import(new URL('i18n.js', base));
const U = await import(new URL('util.js', base));
const PS = await import(new URL('provider_sub.js', base));
const PU = await import(new URL('provider_usage.js', base));
const { mountInspector } = await import(new URL('resources.js', base));
await I.setLocale('zh-CN');

const suite = process.argv[3] || 'all';
assert.ok(['login', 'events', 'readings', 'all'].includes(suite), 'known test suite');
const reads = (path) => sent.filter((s) => s.split('?')[0] === `GET ${path}`).length;
const iso = (ms) => new Date(ms).toISOString();
const gpu = { available: false, paused: false, asr_slots_used: 0, asr_slots_max: 1 };
function timerClock(t) {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  return async (ms) => {
    clock.now += ms;
    t.mock.timers.tick(ms);
    await nextTurn();
    // The shared fetch stand-in answers after 2 ms of virtual time.
    clock.now += 2;
    t.mock.timers.tick(2);
    await nextTurn();
  };
}

function tabVisible(visible) {
  doc.visibilityState = visible ? 'visible' : 'hidden';
  doc.hidden = !visible;
  const e = event('visibilitychange', { target: doc });
  for (const fn of [...(doc.listeners.visibilitychange || [])]) fn.call(doc, e);
}

const windowVisible = (visible) => fireWindow('lectureflow:window-visibility', { detail: { visible } });

if (suite === 'login' || suite === 'all') test('Login status polling', async (t) => {
  const advance = timerClock(t);
  const id = 'pending-provider';
  const path = `/api/providers/${id}/auth/login`;
  const login = { state: 'waiting', started_at: iso(clock.now) };
  let state = 'waiting';
  let completions = 0;
  net.answer = (method, url) => method === 'GET' && url === path
    ? { status: 200, body: { ...login, state } }
    : { status: 404, body: {} };
  const block = PS.signInBlock({ provider: { id, auth: { state: 'none' }, login }, onChange: (e) => { if (e.type === 'signed_in') completions++; } });
  body.append(block);
  t.after(() => { PS.stopSignIns(); block.remove(); tabVisible(true); windowVisible(true); });

  const start = reads(path);
  await advance(1000);
  const foreground = reads(path);
  await t.test('visible waiting login reads once per poll', () => assert.equal(foreground - start, 1));

  tabVisible(false);
  await advance(1100);
  await advance(1100);
  const hiddenTab = reads(path);
  await t.test('a hidden tab stops the already scheduled poll', () => assert.equal(hiddenTab - foreground, 0));

  windowVisible(false);
  tabVisible(true); // The shell is still hidden. The stream stays connected.
  state = 'done'; // The external sign-in completed while the app was hidden.
  for (let i = 0; i < 3; i++) {
    PS.signInChanged({ kind: 'provider_auth', id });
    await advance(250);
  }
  const hiddenWindow = reads(path);
  const completedWhileHidden = completions;
  await t.test('auth events with only the shell hidden defer their reads', () => assert.equal(hiddenWindow - hiddenTab, 0));

  windowVisible(true);
  tabVisible(true);
  await advance(1200);
  await advance(1500);
  await t.test('visibility restoration reads and delivers the terminal state once', () => assert.deepEqual([reads(path) - hiddenWindow, completions - completedWhileHidden], [1, 1]));
  await t.test('the terminal result is delivered exactly once in total', () => assert.equal(completions, 1));
});

function resourcePanel(t) {
  clock.now = Date.UTC(2026, 4, 10, 10, 30);
  const id = 'passive-provider';
  const view = { id, type: 'claude_cli', name: 'Local fixture', family: 'anthropic', capabilities: { auth: 'cli_login', account_usage: 'plan_windows', equiv_cost: true }, auth: { state: 'signed_in' } };
  PU.takeSettings({ providers: [view] });
  const el = new El('aside');
  body.append(el);
  t.after(() => el.remove());
  const inspector = mountInspector(el, {});
  const fetched = iso(clock.now - 17 * 60000);
  const later = iso(clock.now - 60000);
  const report = { available: true, passive: true, fetched_at: fetched, windows: [{ window_seconds: 18000, used_percent: 37 }] };
  function show(requests, missing, input, output, sampled = later, available = true) {
    const today = { requests, prompt_tokens: input, cache_hit_tokens: 0, completion_tokens: output };
    const total = { requests: requests + 5, prompt_tokens: input + 401, cache_hit_tokens: 0, completion_tokens: output + 89 };
    inspector.setResources({ sampled_at: sampled, gpu, providers: [{ id, name: view.name, usage_today_available: available, max: 1, inflight: 0, today, total, usage_missing_requests: missing, equiv_partial: false, plan_usage: report }] });
    return el.querySelector('.prov.is-sub');
  }
  return { show, report, fetched, later };
}

function counts(row, label) {
  const k = row.querySelectorAll('.ptab-k').find((n) => n.textContent === I.t(label));
  assert.ok(k, `token table has ${label}`);
  return [k.nextSibling.textContent, k.nextSibling.nextSibling.textContent];
}

if (suite === 'readings' || suite === 'all') {
  test('Resource inspector with all reports missing today', (t) => {
    const row = resourcePanel(t).show(2, 2, 0, 0);
    assert.deepEqual(counts(row, 'resources.row.total'), ['401', '89'], 'earlier known tokens survive');
    const na = I.t('provider.sub.usage.unavailable');
    assert.deepEqual(counts(row, 'resources.row.today'), [na, na], 'today input and output');
  });
  test('Ledger read failure keeps the reported account window', t => {
    const { show, later } = resourcePanel(t);
    const row = show(0, 0, 0, 0, later, false);
    const na = I.t('provider.sub.usage.unavailable');
    for (const label of ['resources.row.today', 'resources.row.total']) assert.deepEqual(counts(row, label), [na, na]);
    assert.ok(row.querySelector('[data-cell="account"]').textContent.includes('37%'));
    assert.ok(row.querySelector('[data-cell="equiv"]').textContent.includes(na));
    const cells = PU.usageCells({ usage_today_available: false, equiv_partial: false, today: { requests: 0 } });
    assert.equal(cells.find(c => c.dataset.cell === 'tokens').querySelector('.pu-v').textContent, na);
    assert.deepEqual(counts(show(0, 0, 0, 0), 'resources.row.today'), ['0', '0']);
  });
  test('Metered ledger cells recover from unavailable to measured zero', t => {
    const el = new El('aside');
    body.append(el);
    const inspector = mountInspector(el, {});
    t.after(() => el.remove());
    const zero = { requests: 0, prompt_tokens: 0, cache_hit_tokens: 0, completion_tokens: 0 };
    for (const available of [false, true]) {
      inspector.setResources({ gpu, providers: [{ id: 'metered', name: 'Metered', usage_today_available: available, today: zero, total: zero, max: 1, inflight: 0 }] });
      const expected = available ? '0' : I.t('provider.sub.usage.unavailable');
      for (const label of ['resources.row.today', 'resources.row.total']) assert.deepEqual(counts(el, label), [expected, expected]);
    }
  });
  test('Resource inspector with reported tokens', async (t) => {
    const { show } = resourcePanel(t);
    const missingText = (row) => row.querySelector('[data-cell="missing"]')?.textContent || '';
    await t.test('explicit zero input and output', () => {
      const row = show(1, 0, 0, 0);
      assert.deepEqual(counts(row, 'resources.row.today'), ['0', '0']);
      assert.equal(missingText(row), '', 'no missing report');
    });
    await t.test('a mixed day keeps the known subtotal and counts the omitted reports', () => {
      const row = show(3, 2, 73, 19);
      assert.deepEqual(counts(row, 'resources.row.today'), ['73', '19']);
      assert.equal(missingText(row), I.t('provider.sub.usage.missing', { n: U.count(2) }));
    });
  });
}

if (suite === 'readings' || suite === 'all') test('CLI settings and dashboard distinguish zero, partial and all-missing days', async (tc) => {
  const { cliUsageCells } = await import('../provider_anthropic.js');
  const { mountDashboard } = await import('../view_dashboard.js');
  const days = [[1, 0, 0, 0], [2, 34, 2, 1], [1, 0, 0, 1]].map(([requests, prompt_tokens, completion_tokens, usage_missing_requests], i) => ({
    name: `day-${i}`, provider_id: `day-${i}`, requests, prompt_tokens, completion_tokens, usage_missing_requests, cache_hit_tokens: 0, equiv_partial: false,
  }));
  const caps = { auth: 'cli_login', equiv_cost: true, account_usage: 'plan_windows' };
  const cli = days.map(day => {
    const cells = cliUsageCells(day, caps, {});
    return [cells.find(c => c.dataset.cell === 'tokens').textContent, cells.find(c => c.dataset.cell === 'missing')?.textContent || ''];
  });
  const page = new El('main'); body.append(page);
  const dashboard = { courses: [{ id: 'course', name: 'Fixture', course_actions: [] }], in_progress: [], recent_done: [], drafts: [], reviews: [], stale: [], failures: [], usage_today: days };
  net.answer = (method, url) => ({ status: 200, body: url === '/api/dashboard' ? dashboard : { providers: [] } });
  const view = mountDashboard(page, { system: () => null, resources: () => null, courses: () => [], newCourse() {}, subscribe: () => () => {} });
  tc.after(() => { view.destroy(); page.remove(); });
  await until(() => page.querySelectorAll('.urow.is-sub').length === 3, 'three local days');
  const dash = page.querySelectorAll('.urow.is-sub').map(row => [row.querySelector('.urow-nums').textContent, row.querySelector('.pu-missing')?.textContent || '']);
  for (const [surface, values] of [['CLI', cli], ['dashboard', dash]]) {
    await tc.test(surface + ' known zero / mixed / missing', () => {
      const [[zero, noMissing], [mixed, partial], [missing, allMissing]] = values;
      const input = n => I.t('common.usage.input', { tokens: String(n) });
      const output = n => I.t('common.usage.output', { tokens: String(n) });
      const note = I.t('provider.sub.usage.missing', { n: '1' });
      assert.ok(zero.includes(input(0)) && zero.includes(output(0)) && !noMissing);
      assert.ok(mixed.includes(input(34)) && mixed.includes(output(2)) && partial.includes(note));
      assert.ok(allMissing.includes(note) && missing.includes(I.t('provider.sub.usage.unavailable')) && !missing.includes(input(0)) && !missing.includes(output(0)), missing);
    });
  }
});

if (suite === 'events' || suite === 'all') test('Usage SSE through the page shell and mounted dashboard', async (t) => {
  await I.setLocale('zh-CN');
  const advance = timerClock(t);
  function element(tag, id) {
    const n = new El(tag);
    n.setAttribute('id', id);
    return n;
  }
  const app = element('div', 'app');
  const main = element('main', 'main');
  app.append(element('nav', 'nav'), element('div', 'conn-banner'), main, element('aside', 'inspector'));
  body.append(element('button', 'skip-link'), app);
  const course = { id: 'sample', code: 'TEST', name: 'Sample course', lecture_count: 0 };
  const provider = {
    id: 'fixture-provider', type: 'codex_compat', family: 'openai', name: 'Fixture', experimental_acked: true,
    auth: { state: 'signed_in', since: iso(clock.now) }, capabilities: { auth: 'oauth_codex', experimental: true, account_usage: 'plan_windows', equiv_cost: true },
  };
  const accountPath = `/api/providers/${provider.id}/account`;
  const tokens = { requests: 1, prompt_tokens: 41, cache_hit_tokens: 0, completion_tokens: 17 };
  const plan = { available: true, fetched_at: iso(clock.now), windows: [{ window_seconds: 18000, used_percent: 10 }] };
  const usageRow = { provider_id: provider.id, name: provider.name, ...tokens, equiv_partial: false, plan_usage: plan };
  const resourceRow = { id: provider.id, name: provider.name, today: tokens, total: tokens, max: 1, inflight: 0, equiv_partial: false, plan_usage: plan };
  const dashboard = { courses: [course], in_progress: [], recent_done: [], drafts: [], reviews: [], failures: [], stale: [], usage_today: [usageRow] };
  const resources = { sampled_at: iso(clock.now), gpu, providers: [resourceRow] };
  const data = new Map([
    ['/api/settings/ui', { locale: 'zh-CN' }], ['/api/settings', { general: {}, providers: [provider], roles: [] }],
    ['/api/app', { onboarding_done: true }], ['/api/courses', [course]], ['/api/system', { checks: [] }],
    ['/api/resources', resources], ['/api/dashboard', dashboard], ['/api/downloads', { items: [] }],
    [accountPath, { auth: provider.auth, plan_usage: plan }],
  ]);
  net.answer = (method, url) => {
    const path = url.split('?')[0];
    if (method === 'POST' && path === '/api/events/visibility') return { status: 204, body: null };
    return method === 'GET' && data.has(path) ? { status: 200, body: data.get(path) } : { status: 404, body: {} };
  };
  await import(new URL('app.js', base));
  for (let i = 0; i < 30 && !main.querySelector('section.card-usage'); i++) await advance(25);
  assert.ok(sources.length === 1 && main.querySelector('section.card-usage'), 'dashboard rendered and the fake stream connected');
  const stream = sources[0];
  stream.open();
  await advance(1500);
  const totals = () => [reads('/api/resources'), reads('/api/dashboard')];
  const delta = (after, before) => after.map((n, i) => n - before[i]);
  const changed = () => stream.emit('changed', { kind: 'provider_usage', id: provider.id });

  const baseline = totals();
  for (let i = 0; i < 3; i++) changed();
  await advance(750);
  const visible = totals();
  await t.test('visible burst reads one resource snapshot and one dashboard', () => assert.deepEqual(delta(visible, baseline), [1, 1]));

  const beforeAccount = reads(accountPath);
  changed(); // Queued while visible, hidden before the debounce expires.
  tabVisible(false);
  await advance(750);
  changed();
  await advance(750);
  const hiddenTab = totals();
  await t.test('neither the pending nor a new usage event samples a hidden tab', () => assert.deepEqual(delta(hiddenTab, visible), [0, 0]));

  windowVisible(false);
  tabVisible(true);
  changed();
  await advance(750);
  const hiddenWindow = totals();
  await t.test('showing the tab alone keeps reads deferred until the window is visible', () => assert.deepEqual(delta(hiddenWindow, hiddenTab), [0, 0]));
  await t.test('hidden usage events cause no extra account read', () => assert.equal(reads(accountPath) - beforeAccount, 0));

  windowVisible(true);
  tabVisible(true);
  await advance(1000);
  await advance(1000);
  await t.test('both visibility signals coalesce the deferred updates into one read per view', () => assert.deepEqual(delta(totals(), hiddenWindow), [1, 1]));
});

if (suite === 'readings' || suite === 'all') {
  test('Account usage provenance', async (t) => {
    const { show, report, fetched, later } = resourcePanel(t);
    const sourceNote = (account) => account.querySelectorAll('.pu-note').map((node) => node.textContent).find((s) => s.includes(U.relTime(fetched))) || '';
    for (const locale of ['zh-CN', 'en']) {
      await I.setLocale(locale);
      show(1, 0, 73, 19, fetched);
      // A later completed request carried no usage. Only the local count and
      // sampling time moved. The account percentage and its report time did not.
      const row = show(2, 1, 73, 19);
      const note = sourceNote(row.querySelector('[data-cell="account"]'));
      await t.test(`${locale} retains the reported window and its older timestamp`, () => {
        assert.equal(row.querySelector('.pu-win-pct').textContent, I.t('provider.sub.usage.used', { pct: U.fmtPercent(0.37, 0) }));
        assert.ok(note.includes(U.relTime(fetched)) && !note.includes(U.relTime(later)), `report time in ${JSON.stringify(note)}`);
      });
      await t.test(`${locale} names the last usage-bearing report`, () => {
        const last = locale === 'zh-CN' ? /最近|最新|上次|上一次|最后/ : /\b(last|latest|most recent)\b/i;
        const usage = locale === 'zh-CN' ? /用量|额度|限额/ : /\busage\b|\brate limits?\b/i;
        const reported = locale === 'zh-CN' ? /报告|上报|回报|读数|返回|提供|收到|含|附|携带|带有|有用量/ : /\b(report\w*|readings?|returned|provided|received|included|contained|with|carried)\b/i;
        assert.ok(last.test(note) && usage.test(note) && reported.test(note), `visible source label: ${JSON.stringify(note)}`);
      });
      await t.test(`${locale} visible exact report time and relative age follow the original reading`, () => {
        const account = row.querySelector('[data-cell="account"]');
        assert.ok(account.textContent.includes(U.fmtDateTime(fetched)), 'visible even without hover');
        const before = U.relTime(fetched);
        clock.now += 4 * 60000;
        tick();
        assert.ok(!account.textContent.includes(before) && account.textContent.includes(U.relTime(fetched)));
      });
      await t.test(`${locale} active reads still identify the check time`, () => {
        const cells = PU.usageCells({ equiv_partial: false, plan_usage: { ...report, passive: false } }, { auth: 'oauth_codex', account_usage: 'plan_windows' });
        assert.equal(sourceNote(cells.find((cell) => cell.dataset.cell === 'account')), I.t('provider.sub.usage.fetched', { time: U.relTime(fetched) }));
      });
    }
  });
}
