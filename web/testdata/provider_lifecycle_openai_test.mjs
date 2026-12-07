// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

import test from 'node:test';
process.argv[2] ||= new URL('../', import.meta.url).href;
const { assert, body, doc, dialogs, event, fireWindow, net, settle, until } = await import('./r7_dom.mjs');
const { setLocale, t } = await import('../i18n.js');
await setLocale('en');
const { authBlock, signInChanged, stopSignIns } = await import('../provider_sub.js');
await import('../provider_openai.js');
const { settingsPlanAccounts } = await import('../provider_codex_account.js');
const { providerView, takeSettings } = await import('../provider_usage.js');

function defer() {
  let finish;
  const promise = new Promise((resolve) => { finish = resolve; });
  return { finish, promise };
}
const ok = (body) => ({ status: 200, body });
const opts = { timeout: 5000 };

await test('a completed login poll cannot show a welcome dialog on the next page', opts, async () => {
  const id = 'fixture-poll';
  const login = { state: 'waiting', started_at: '2026-02-01T00:00:00Z' };
  const reply = defer();
  let started = false;
  net.answer = (method, path) => {
    assert.equal(method, 'GET');
    assert.equal(path, `/api/providers/${id}/auth/login`);
    started = true;
    return reply.promise;
  };
  const row = authBlock({ id, auth: { state: 'none' }, capabilities: { auth: 'oauth_siwc' }, login });
  body.append(row);
  try {
    signInChanged({ kind: 'provider_auth', id });
    await until(() => started, 'the read-only login poll');
    stopSignIns();
    row.remove();
    reply.finish(ok({ ...login, state: 'done' }));
    await settle();
    const open = dialogs.filter((d) => d.open && d.getAttribute('aria-label') === t('provider.openai.welcome.title'));
    assert.equal(open.length, 0, `welcome dialogs on the next page: ${open.length}, seen=${localStorage.getItem('lectureflow.chatgpt_plan.welcome_seen')}`);
    assert.equal(localStorage.getItem('lectureflow.chatgpt_plan.welcome_seen'), null);
  } finally {
    stopSignIns();
    row.remove();
    for (const d of dialogs.filter((d) => d.open)) d.dispatchEvent(event('cancel'));
  }
});

await test('reconnecting while an account read is pending catches up once', opts, async () => {
  const id = 'fixture-reconnect';
  const auth = { state: 'signed_in', account_label: 'Fixture', since: '2026-02-01T00:00:00Z' };
  const provider = { id, auth, capabilities: { auth: 'oauth_codex', account_usage: 'plan_windows' } };
  const usage = (pct) => ok({ auth, plan_usage: { available: true, windows: [{ used_percent: pct }] } });
  const first = defer();
  let reads = 0;
  net.answer = (method, path) => {
    assert.equal(method, 'GET');
    assert.equal(path, `/api/providers/${id}/account`);
    reads++;
    return reads === 1 ? first.promise : usage(91);
  };
  const accounts = settingsPlanAccounts();
  accounts.sync([provider]);
  const row = accounts.block(id);
  body.append(row);
  try {
    await until(() => reads === 1, 'the pre-disconnect snapshot');
    doc.visibilityState = 'hidden';
    fireWindow('lectureflow:window-visibility');
    doc.visibilityState = 'visible';
    fireWindow('lectureflow:window-visibility');
    accounts.sync([provider]);
    accounts.refresh(); // the settings page's event-stream reconnection
    first.finish(usage(17));
    await until(() => row.querySelector('.pu-win-pct') && !row.querySelector('button').hasAttribute('aria-disabled'), 'the account is idle');
    assert.equal(reads, 2, `account reads: ${reads}, displayed ${row.querySelector('.pu-win-pct').textContent}`);
    assert.ok(row.querySelector('.pu-win-pct').textContent.includes('91%'));
  } finally { accounts.clear(); row.remove(); doc.visibilityState = 'visible'; }
});

await test('a shared account read cannot replace a newer settings snapshot', opts, async () => {
  const id = 'fixture-views';
  const view = (label) => ({ id, capabilities: { auth: 'oauth_codex' }, auth: { state: 'signed_in', account_label: label } });
  const initial = defer();
  let started = false;
  net.answer = (method, path) => {
    assert.equal(method, 'GET');
    assert.equal(path, '/api/settings');
    started = true;
    return initial.promise;
  };
  providerView(id);
  await until(() => started, 'the shared settings read');
  takeSettings({ providers: [view('Fixture B')] });
  assert.equal(providerView(id, { read: false }).auth.account_label, 'Fixture B');
  initial.finish(ok({ providers: [view('Fixture A')] }));
  await settle();
  assert.equal(providerView(id, { read: false }).auth.account_label, 'Fixture B');
});
