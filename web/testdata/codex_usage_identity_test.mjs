// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

import test from 'node:test';
import { readFile } from 'node:fs/promises';
import { assert, body, El } from './r7_dom.mjs';
import { useTestCatalogs } from './oai_test_catalogs.mjs';

const web = new URL('../', import.meta.url);
useTestCatalogs(web, []);
const { setLocale, t } = await import('../i18n.js');
await setLocale('zh-CN');
const { mountSettings } = await import('../view_settings.js');
const { mountDashboard } = await import('../view_dashboard.js');
const { mountInspector } = await import('../resources.js');
const { takeSettings } = await import('../provider_usage.js');
const { subApi } = await import('../provider_sub.js');
const fixture = async (name) => JSON.parse(await readFile(new URL(`../testdata/api/${name}.json`, web), 'utf8'));
const examples = await fixture('oai_examples');
const settingsBase = await fixture('v11_settings');
const provider = examples.providers.codex;

// These are presentation generations and opaque display markers, not accounts.
const a = { generation: 'view-3ca', label: 'label-4da', plan: 'tier-9e3', since: '2026-01-04T01:03:00Z', fetched: '2026-01-05T05:19:00Z', reset: '2026-01-06T03:41:00Z', window: 'window-c74', percent: 17, balance: '71.25' };
const b = { generation: 'view-5df', label: 'label-c43', plan: 'tier-11a', since: '2026-02-08T02:02:00Z', fetched: '2026-02-09T11:33:00Z', reset: '2026-02-10T04:27:00Z', window: 'window-8aa', percent: 83, balance: '34.62' };
const auth = (p) => p ? { state: 'signed_in', login_binding: p.generation, account_label: p.label, plan: p.plan, since: p.since } : { state: 'none' };
const usage = (p) => ({
  available: true, plan: p.plan, fetched_at: p.fetched,
  windows: [{ id: 'primary', label: p.window, window_seconds: 18000, used_percent: p.percent, resets_at: p.reset }],
  credits: { has_credits: true, balance: p.balance },
});
const { fmtDateTime } = await import('../util.js');
const markers = (p) => [p.label, p.plan, p.window, `${p.percent}%`, p.balance, t('provider.sub.usage.credits', { balance: p.balance }), ...[p.since, p.fetched, p.reset].map(fmtDateTime)];
const shown = (root) => [root.textContent, ...root.querySelectorAll('[title]').map(n => n.getAttribute('title'))].join(' ');
const detail = (p) => ({ auth: auth(p), plan_usage: usage(p) });
const rendered = () => new Promise((done) => setImmediate(done)); // drain resolved in-memory replies
function deferred() {
  let resolve;
  const promise = new Promise((done) => { resolve = done; });
  return { promise, resolve };
}

function pages(tc) {
  const model = { presentation: a, snapshot: a, account: () => detail(a) };
  function settings() {
    const person = model.presentation;
    const wait = person === a ? { waiting_for: 'plan_limit', reason: 'plan_limit', since: a.since } : undefined;
    return { ...settingsBase, roles: [], providers: [{ ...provider, used_by_roles: [], auth: auth(person), wait }] };
  }
  function resources() {
    return {
      gpu: { available: false, asr_slots_used: 0, asr_slots_max: 1, util_history: [], temp_history: [] },
      sampled_at: model.snapshot.fetched,
      providers: [{ ...examples.codex_resources[0], plan_usage: usage(model.snapshot) }],
    };
  }
  function dashboard() {
    return {
      courses: [{ id: 'course', name: 'Fixture course', course_actions: [], lecture_count: 0 }],
      in_progress: [], drafts: [], draft_total: 0, reviews: [], review_total: 0, stale: [], stale_total: 0,
      failures: [], recent_done: [], device_prompts: [],
      usage_today: [{ ...examples.codex_usage_today[0], plan_usage: usage(model.snapshot) }],
    };
  }

  // Replace the data source before mounting any view. The identity transitions
  // below only change the model. No provider endpoint or action may reach fetch.
  const forbidden = [];
  tc.mock.method(subApi, 'account', async (id) => {
    if (id !== provider.id || !model.presentation) forbidden.push('detail without the selected fixture');
    return model.account();
  });
  tc.mock.method(globalThis, 'fetch', async (url, { method = 'GET' } = {}) => {
    let data;
    if (method !== 'GET' || !url.startsWith('/api/') || /\/(?:providers|auth|account|credits)(?:[/?]|$)/.test(url)) {
      forbidden.push(`${method} ${url}`);
    } else if (url === '/api/settings') data = settings();
    else if (url === '/api/dashboard') data = dashboard();
    else if (url === '/api/provider-types') data = examples.provider_types;
    else if (url === '/api/onboarding') data = { done: true, step: 'done', data: {} };
    return { ok: data !== undefined, status: data === undefined ? 404 : 200, text: async () => JSON.stringify(data ?? {}) };
  });
  const ctx = { system: () => null, resources, courses: () => [], newCourse() {}, subscribe: () => () => {} };
  const settingsRoot = new El('main');
  body.append(settingsRoot);
  const settingsView = mountSettings(settingsRoot, ctx, null);
  tc.after(() => {
    settingsView.destroy();
    settingsRoot.remove();
    assert.deepEqual(forbidden, [], 'only local page data was requested');
  });
  return { model, settings, resources, ctx, settingsRoot, settingsView };
}

const cellSelector = '.pu-cell[data-cell="account"]';
function showsUsage(root, person) {
  const cell = root.querySelector(cellSelector);
  assert.ok(cell?.querySelector('.pu-win-name')?.textContent.includes(person.window), `window ${person.window}`);
  assert.ok(cell.querySelector('.pu-win-pct')?.textContent.includes(`${person.percent}%`), `usage ${person.percent}%`);
  assert.ok(cell.querySelector('.meter') && cell.textContent.includes(person.balance), `meter and balance ${person.balance}`);
}
function showsIdentity(root, person) {
  assert.ok(root.querySelector('.sub-account-label')?.textContent.includes(person.label), `account ${person.label}`);
  assert.ok(root.textContent.includes(t('provider.openai.codex.plan', { plan: person.plan })), `plan ${person.plan}`);
}

await test('G4-4 previous usage across settings, dashboard and inspector', { timeout: 10000 }, async (tc) => {
  const page = pages(tc);
  const { model, ctx, settingsRoot, settingsView } = page;
  takeSettings(page.settings());
  const dashboardRoot = new El('main');
  const inspectorRoot = new El('aside');
  body.append(dashboardRoot, inspectorRoot);
  const dash = mountDashboard(dashboardRoot, ctx);
  const inspector = mountInspector(inspectorRoot, ctx);
  inspector.setResources(page.resources());
  tc.after(() => { dash.destroy(); dashboardRoot.remove(); inspectorRoot.remove(); });
  const surfaces = [
    ['settings', settingsRoot, '.pu-wait'], ['dashboard', dashboardRoot, '.dash-sub-warn'], ['inspector', inspectorRoot, '.pu-wait'],
  ];
  async function changeIdentity(presentation) {
    model.presentation = presentation;
    takeSettings(page.settings());
    await settingsView.refresh();
    await rendered();
  }
  async function checkPrevious(phase) {
    for (const [name, root, limit] of surfaces) {
      await tc.test(`${phase} / ${name}`, () => {
        const old = markers(a).filter((s) => shown(root).includes(s));
        if (root.querySelector(limit)) old.push('limit notice');
        const cell = root.querySelector(cellSelector);
        if (cell?.querySelector('.meter')) old.push('account quota meter');
        if (model.presentation === null && root.querySelector('.pv-plan-account')) old.push('signed-out settings account card');
        assert.deepEqual(old, [], 'previous account fields still rendered');
      });
    }
  }

  await rendered();
  showsIdentity(settingsRoot, a);
  for (const [name, root, limit] of surfaces) {
    showsUsage(root, a);
    assert.ok([fmtDateTime(a.fetched), fmtDateTime(a.reset), t('provider.sub.usage.credits', { balance: a.balance })].every(m => shown(root).includes(m)), `${name}: initial account times and credits are present`);
    assert.ok(root.querySelector(limit), `${name} initially shows A's limit notice`);
  }
  await changeIdentity(null); // local resource and dashboard snapshots still describe A
  assert.ok(settingsRoot.querySelector(`[data-fkey="set:prov:${provider.id}:auth:sign_in"]`));
  assert.equal(inspectorRoot.querySelector('.prov-state').textContent, t('errors.check.auth_not_signed_in'));
  await checkPrevious('signed out');

  const next = deferred();
  model.account = () => next.promise;
  await changeIdentity(b); // B is known, but none of B's usage readings has arrived
  showsIdentity(settingsRoot, b);
  assert.equal(inspectorRoot.querySelector('.prov-state').textContent, t('errors.check.auth_signed_in'));
  await checkPrevious('B selected before its readings');
  // The old local sample can be delivered again while the new report is pending.
  inspector.setResources(page.resources());
  await dash.refresh();
  await checkPrevious('old sample delivered while B is pending');

  next.resolve(detail(b));
  model.snapshot = b;
  inspector.setResources(page.resources());
  await dash.refresh();
  await rendered();
  await tc.test('fresh B readings replace A on all three surfaces', () => {
    showsIdentity(settingsRoot, b);
    for (const [, root, limit] of surfaces) {
      showsUsage(root, b);
      assert.ok(!root.querySelector(limit));
      for (const marker of markers(a)) assert.ok(!shown(root).includes(marker), marker);
    }
  });
});

await test('G4-5 same identity adopts the fresh reported plan', { timeout: 10000 }, async (tc) => {
  const { model, settingsRoot, settingsView } = pages(tc);
  await rendered();
  showsIdentity(settingsRoot, a);
  showsUsage(settingsRoot, a);
  const fresh = { ...a, plan: 'Amber upgraded tier', percent: 52, balance: '59.41' };
  model.account = () => ({ auth: auth(a), plan_usage: usage(fresh) });
  settingsView.onChanged({ kind: 'provider_usage', id: provider.id });
  await rendered();
  showsUsage(settingsRoot, fresh); // the new account response reached this exact row
  assert.ok(settingsRoot.querySelector('.sub-account-label').textContent.includes(a.label));
  const displayed = [a.plan, fresh.plan].filter((p) => settingsRoot.textContent.includes(t('provider.openai.codex.plan', { plan: p })));
  assert.deepEqual(displayed, [fresh.plan], 'the only displayed plan for this identity');
});

await test('G4-3 reconnect catches up after an older in-flight read', { timeout: 10000 }, async (tc) => {
  const { model, settingsRoot, settingsView } = pages(tc);
  await rendered();
  showsUsage(settingsRoot, a);
  const before = { ...a, percent: 29, balance: '68.42' };
  const old = { ...a, percent: 36, balance: '61.93' };
  const fresh = { ...a, percent: 91, balance: '11.07' };
  let reads = 0;
  const held = deferred();
  model.account = () => {
    reads++;
    if (reads === 1) return detail(before);
    if (reads === 2) return held.promise;
    return detail(fresh);
  };
  await settingsView.refresh(); // positive control: reconnect when idle
  await rendered();
  assert.equal(reads, 1);
  showsUsage(settingsRoot, before);
  settingsView.onChanged({ kind: 'provider_usage', id: provider.id });
  assert.equal(reads, 2, 'the older reading started');
  await settingsView.refresh(); // reconnect while the older reply is held; no later event
  held.resolve(detail(old));
  await rendered();
  const result = settingsRoot.querySelector(cellSelector).textContent;
  assert.deepEqual([reads - 2, result.includes(fresh.balance), result.includes(old.balance)], [1, true, false], 'catch-up reads, fresh balance visible, older balance visible');
  showsUsage(settingsRoot, fresh);
});
