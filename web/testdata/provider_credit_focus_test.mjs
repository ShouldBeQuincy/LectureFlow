// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

import test from 'node:test';
import { useTestCatalogs } from './oai_test_catalogs.mjs';

process.argv[2] ||= new URL('../', import.meta.url).href;
const { assert, base, body, doc, event, net, sent, until } = await import('./r7_dom.mjs');
location.search = '?mock=oai_codex';
useTestCatalogs(base, ['oai-t7b-credits']);
const { setLocale, t } = await import('../i18n.js');
await setLocale('en');
const { openCodexCredits } = await import('../provider_codex_credits.js');
const { createProviderCreditAttemptStore } = await import('../provider_credit_attempt_store.js');
const account = { auth: { state: 'signed_in', since: '2026-01-01T00:00:00Z', account_label: 'Fixture A' } };
const ledger = { account_binding: 'fixture-binding', available: 1, available_exact: true, credits: [{ id: 'fixture-credit', status: 'available' }] };
const ok = (body) => ({ status: 200, body });
const refused = { status: 503, body: { error: { code: 'server.unavailable', params: {} } } };
const closeLabel = t('common.close');
const retryLabel = t('common.retry');
const button = (d, label) => d.querySelectorAll('button').find((b) => b.textContent === label);

// Only these reads can be answered. Check every intercepted method and route,
// even if the UI catches an exception from an unexpected request.
function open(ctx, id, routes, store) {
  const start = sent.length;
  const expected = routes.map((route) => `GET /api/providers/${id}/${route}?mock=oai_codex`);
  const reads = routes.map(() => Promise.withResolvers());
  let received = 0;
  net.answer = (method, url) => {
    const i = received++;
    assert.equal(method + ' ' + url, expected[i], 'only the scripted reads are allowed');
    return reads[i].promise;
  };
  const opener = doc.createElement('button');
  body.append(opener);
  opener.focus();
  const closed = openCodexCredits(id, undefined, { store });
  const dialog = doc.querySelector('dialog');
  ctx.after(() => {
    if (dialog.open) dialog.dispatchEvent(event('cancel'));
    opener.remove();
    assert.deepEqual(sent.slice(start), expected, 'GET requests only, no redemption');
  });
  return { dialog, closed, opener, reads, waitForRead: (n) => until(() => received === n, `read ${n} is pending`) };
}

function checkFocus(dialog, allowed, state) {
  const active = doc.activeElement;
  const inside = !!active?.isConnected && dialog.contains(active);
  const available = allowed.filter((el) => el?.isConnected && dialog.contains(el) && !el.disabled && !el.hidden && !el.closest('[hidden]') && el.getAttribute('aria-disabled') !== 'true');
  assert.ok(available.length, `${state}: no available alternative`);
  assert.ok(available.includes(active), `${state}: active=${active?.tagName} ${active?.textContent?.slice(0, 45)}, inside dialog=${inside}, available=${available.map((el) => el.textContent || el.tagName).join(',')}`);
}

test('credit reads preserve a usable keyboard target through loading, failure and retry', async (ctx) => {
  const { dialog, closed, opener, reads, waitForRead } = open(ctx, 'fixture-reads', ['account', 'reset-credits', 'account', 'account', 'reset-credits', 'account']);
  await waitForRead(1);
  // r7_dom does not implement native dialog autofocus. Start from an explicit
  // keyboard focus inside the open dialog before allowing either read to finish.
  button(dialog, closeLabel).focus();
  reads[0].resolve(ok(account));
  await waitForRead(2);
  checkFocus(dialog, [button(dialog, closeLabel)], 'waiting for the credit list');
  reads[1].resolve(refused);
  await until(() => button(dialog, retryLabel), 'list read failed');
  await ctx.test('focused Close survives the list failure or reaches a safe read control', () => {
    checkFocus(dialog, [button(dialog, closeLabel), button(dialog, retryLabel)], 'list read refused');
  });

  const retry = button(dialog, retryLabel);
  retry.focus();
  checkFocus(dialog, [retry], 'before the read retry');
  retry.click();
  await waitForRead(3);
  await ctx.test('retry keeps focus inside while the account read is pending', () => {
    checkFocus(dialog, [retry, button(dialog, closeLabel)], 'retry pending');
  });
  // Move to the available Close while the read is pending. This isolates the
  // failure redraw from any focus already lost on entry into the working view.
  button(dialog, closeLabel).focus();
  reads[2].resolve(refused);
  await until(() => button(dialog, retryLabel) && dialog.querySelector('[role="alert"]'), 'retried account read failed');
  await ctx.test('a keyboard move to Close during the retry survives its failure', () => {
    checkFocus(dialog, [button(dialog, closeLabel), button(dialog, retryLabel)], 'account read refused');
  });

  button(dialog, retryLabel).focus();
  button(dialog, retryLabel).click();
  await waitForRead(4);
  reads[3].resolve(ok(account));
  await waitForRead(5);
  reads[4].resolve(ok(ledger));
  await waitForRead(6);
  reads[5].resolve(ok(account));
  await until(() => dialog.querySelector('input'), 'successful list read');
  await ctx.test('successful selection, confirmation and closing have safe focus', async () => {
    const radio = dialog.querySelector('input');
    checkFocus(dialog, [radio], 'first available credit');
    radio.checked = true;
    radio.dispatchEvent(event('change'));
    const review = button(dialog, t('provider.codex.credits.review'));
    assert.ok(review && !review.disabled);
    review.focus();
    review.click();
    checkFocus(dialog, [button(dialog, t('wizard.foot.back'))], 'confirmation starts on Back');
    dialog.dispatchEvent(event('cancel'));
    await closed;
    assert.ok(doc.activeElement === opener && opener.isConnected, 'close restores the opener');
  });
});

test('an unresolved synthetic credit attempt focuses Close with its retry available', async (ctx) => {
  const id = 'fixture-pending';
  const store = createProviderCreditAttemptStore(sessionStorage);
  const record = { redeem_request_id: '00000000-0000-4000-8000-000000000001', account_binding: ledger.account_binding, credit_id: ledger.credits[0].id };
  assert.equal(store.retain(id, record).status, 'stored');
  const { dialog, reads, waitForRead } = open(ctx, id, ['account', 'reset-credits', 'account'], store);
  await waitForRead(1);
  reads[0].resolve(ok(account));
  await waitForRead(2);
  reads[1].resolve(ok(ledger));
  await waitForRead(3);
  reads[2].resolve(ok(account));
  await until(() => button(dialog, retryLabel), 'the stored attempt is shown');
  assert.ok(!button(dialog, retryLabel).disabled, 'the manual action is available');
  checkFocus(dialog, [button(dialog, closeLabel)], 'opening the unresolved attempt');
  assert.equal(store.lookup(id).status, 'pending', 'looking at an unresolved attempt does not settle it');
});

test('leaving during an outstanding read restores the opener even after a late failure', async (ctx) => {
  const { dialog, closed, opener, reads, waitForRead } = open(ctx, 'fixture-late', ['account']);
  await waitForRead(1);
  const close = button(dialog, closeLabel);
  close.focus();
  close.click();
  await closed;
  assert.ok(!dialog.open && doc.activeElement === opener && opener.isConnected);
  reads[0].resolve(refused);
  // The already-dispatched in-memory reply and its handlers settle before the next turn.
  await new Promise(setImmediate);
  assert.ok(!doc.querySelector('dialog') && doc.activeElement === opener && opener.isConnected);
});
