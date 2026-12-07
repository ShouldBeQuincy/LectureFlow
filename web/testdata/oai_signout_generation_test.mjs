// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
import test from 'node:test';
import { setImmediate as nextTurn } from 'node:timers/promises';
import { assert, body, dialogs, doc, event, told } from './r7_dom.mjs';
import { useTestCatalogs } from './oai_test_catalogs.mjs';

// The two fields are opaque UI fixtures. The DELETE stand-in only counts and
// records a request shape: it cannot revoke an identity or change page state.
useTestCatalogs(new URL('../', import.meta.url), []);
const catalogs = globalThis.fetch;
const notice = 'Fixture: the displayed sign-in changed.';
globalThis.fetch = async (url, init) => {
  if (!String(url).startsWith('i18n/')) throw Error('unexpected transport');
  const res = await catalogs(url, init);
  const catalog = { ...await res.json(), 'errors.subauth.login_changed': notice };
  return { ok: true, json: async () => catalog, text: async () => JSON.stringify(catalog) };
};
const { setLocale } = await import('../i18n.js');
await setLocale('en');
const { signInBlock, stopSignIns } = await import('../provider_sub.js');
const id = 'fixture-provider';
const g1 = 'display-1ae', g2 = 'display-24c';

for (const [name, first, current, status, expected] of [
  ['a newer generation cancels the original confirmation', g1, g2, 200, 0],
  ['same generation sends only the original binding', g1, g1, 200, 1],
  ['legacy data sends no body', undefined, undefined, 200, 1],
  ['a changed-login 412 rereads the view and explains it without resubmitting', g1, g1, 412, 1],
]) test(name, async tc => {
  const calls = [];
  tc.mock.method(globalThis, 'fetch', async (url, init) => {
    calls.push({ url, method: init.method, body: init.body });
    const error = { error: { code: 'subauth.login_changed', detail: 'fixture-detail-not-for-display' } };
    return { ok: status === 200, status, text: async () => JSON.stringify(status === 412 ? error : null) };
  });
  const host = doc.createElement('section'); body.append(host);
  tc.after(() => { stopSignIns(); host.remove(); told(); });
  let reads = 0;
  function render(binding) {
    const provider = { id, name: 'Fixture', capabilities: { auth: 'oauth_codex' }, auth: {
      state: 'signed_in', account_label: 'fixture-label', since: '2000-01-01T00:00:00Z', login_binding: binding,
    } };
    host.replaceChildren(signInBlock({ provider, fkey: 'fixture', onChange() { reads++; render(g2); } }));
  }
  render(first);
  const opener = host.querySelector('[data-fkey="fixture:sign_out"]');
  assert.ok(opener && !opener.disabled);
  opener.click();
  const dialog = dialogs.at(-1);
  assert.ok(dialog.open && dialog.isConnected);
  tc.after(() => { if (dialog.open) dialog.dispatchEvent(event('cancel')); });
  const approve = dialog.querySelectorAll('button').find(b => b.textContent === opener.textContent);
  assert.ok(approve && !approve.disabled);
  render(current);
  assert.equal(calls.length, 0);
  if (dialog.open && approve.isConnected && !approve.disabled) approve.click();
  await nextTurn();
  assert.ok(!dialog.open);
  assert.equal(calls.length, expected);
  if (expected) {
    assert.equal(calls[0].method, 'DELETE');
    assert.equal(calls[0].url, `/api/providers/${id}/auth`);
    assert.equal(calls[0].body, first ? JSON.stringify({ login_binding: first }) : undefined);
  }
  assert.equal(reads, status === 412 ? 1 : 0);
  if (status === 412) {
    const feedback = host.textContent + told().join(' ');
    assert.ok(feedback.includes(notice) && !feedback.includes('fixture-detail-not-for-display'), 'only the localized notice survives the reread');
  }
});
