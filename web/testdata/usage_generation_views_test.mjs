// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

import test from 'node:test';
import { assert, El, body, sent } from './r7_dom.mjs';
import { useTestCatalogs } from './oai_test_catalogs.mjs';

const base = new URL('../', import.meta.url);
useTestCatalogs(base, []);
const { setLocale } = await import('../i18n.js');
const { subApi } = await import('../provider_sub.js');
const { settingsPlanAccounts } = await import('../provider_codex_account.js');
const { takeSettings } = await import('../provider_usage.js');
const { mountInspector } = await import('../resources.js');
await setLocale('en');

// Only decoded display inputs. One provider and one label throughout.
function view(since, used, fetchedAt, passive = false) {
  return {
    id: 'fixture', name: 'Fixture', type: 'codex_compat', experimental_acked: true,
    capabilities: { auth: 'oauth_codex', account_usage: 'plan_windows', experimental: true, equiv_cost: true },
    auth: { state: 'signed_in', account_label: 'Fixture', since },
    plan_usage: { available: true, passive, fetched_at: fetchedAt, windows: [{ id: 'primary', used_percent: used }] },
  };
}

const g1 = view('g1', 17, '2026-01-01T12:00:00Z');
const g1Update = view('g1', 29, '2026-01-01T12:00:01Z');
const g2 = view('g2', 73, '2026-01-01T12:00:02Z', true);

function expectPercent(el, percent, stage) {
  const shown = el.querySelector('span.pu-win-pct')?.textContent || '(missing)';
  assert.equal(shown, `${percent}% used`, stage);
}

function resourceSnapshot(v) {
  return {
    sampled_at: v.plan_usage.fetched_at,
    gpu: { available: false, paused: false, asr_slots_used: 0, asr_slots_max: 1, util_history: [], temp_history: [] },
    providers: [{ id: v.id, name: v.name, inflight: 0, max: 1, plan_usage: v.plan_usage }],
  };
}

for (const late of [false, true]) {
  const order = late ? 'g1_late' : 'g1_on_time';
  test(`settings manual refresh ${order}`, async (t) => {
    let current = g1;
    const pending = Promise.withResolvers();
    let clicks = 0;
    t.mock.method(subApi, 'account', async () => current);
    t.mock.method(subApi, 'refreshAccount', () => { clicks++; return pending.promise; });
    const unexpected = () => assert.ok(false, 'unexpected reload');
    const settings = settingsPlanAccounts(unexpected, unexpected);
    t.after(() => settings.clear());
    const host = new El('section');
    body.append(host);
    t.after(() => host.remove());

    const show = async (v) => {
      current = v;
      settings.sync([v]);
      host.replaceChildren(settings.block(v.id));
      await Promise.resolve();
    };
    await show(g1);
    expectPercent(host, 17, 'g1 shown before the click');
    const button = host.querySelector('[data-fkey="set:prov:fixture:account:refresh"]');
    assert.ok(button, 'manual refresh button');
    button.click();
    assert.equal(clicks, 1, 'one manual refresh');
    if (!late) {
      pending.resolve(g1Update);
      await pending.promise;
      expectPercent(host, 29, 'g1 refresh delivered on time');
    }
    await show(g2);
    expectPercent(host, 73, 'g2 shown before any delayed delivery');
    if (late) {
      pending.resolve(g1Update);
      await pending.promise;
    }
    expectPercent(host, 73, 'g2 after the g1 refresh settled');
    assert.equal(sent.length, 0, 'view reads stay in memory');
  });

  test(`resource panel ${order}`, (t) => {
    const opens = [];
    t.mock.method(subApi, 'account', async (id) => { opens.push(id); });
    takeSettings({ providers: [g1] });
    const host = new El('aside');
    body.append(host);
    t.after(() => host.remove());
    const panel = mountInspector(host, { system: () => null });
    panel.setResources(resourceSnapshot(g1));
    expectPercent(host, 17, 'g1 resource sample');
    const older = resourceSnapshot(g1Update);
    if (!late) {
      panel.setResources(older);
      expectPercent(host, 29, 'g1 resource update delivered on time');
    }
    takeSettings({ providers: [g2] });
    panel.setResources(resourceSnapshot(g2));
    expectPercent(host, 73, 'g2 resource sample');
    if (late) panel.setResources(older);
    assert.deepEqual(opens, ['fixture', 'fixture'], 'one panel read per generation');
    assert.equal(sent.length, 0, 'resource snapshots stay in memory');
    expectPercent(host, 73, 'g2 after the older resource snapshot');
  });
}

test('G9-4 a passive-only report keeps an explicit account refresh available', async tc => {
  const pending = Promise.withResolvers();
  let reads = 0, refreshes = 0;
  tc.mock.method(subApi, 'account', async () => { reads++; return g2; });
  tc.mock.method(subApi, 'refreshAccount', () => { refreshes++; return pending.promise; });
  const settings = settingsPlanAccounts(); tc.after(() => settings.clear());
  settings.sync([g2]);
  const host = settings.block(g2.id); body.append(host); tc.after(() => host.remove());
  await Promise.resolve();
  expectPercent(host, 73, 'passive report');
  const button = () => host.querySelector('[data-fkey="set:prov:fixture:account:refresh"]');
  assert.equal(reads, 1);
  assert.equal(refreshes, 0);
  assert.ok(button() && !button().disabled && !button().hasAttribute('aria-disabled'), 'explicitly available for a passive report');
  button().click(); button().click();
  assert.equal(refreshes, 1);
  assert.equal(button().getAttribute('aria-disabled'), 'true');
  pending.resolve({ ...g2, plan_usage: { ...g2.plan_usage, passive: false, windows: [{ used_percent: 86 }] } });
  await pending.promise;
  expectPercent(host, 86, 'new active report');
  assert.ok(button() && !button().hasAttribute('aria-disabled'));
});
