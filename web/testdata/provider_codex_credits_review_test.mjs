// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Review finding 5 (2026-11-28). The service gave a definite answer
// (reset), and removing the stored copy of the request from the tab's
// sessionStorage failed for a while. Closed and opened again on the same
// page, the dialog must not show that request as unknown with a retry of
// the redemption.
//
// The first part is the review's reproducer (its fake and its assertion
// unchanged; removeItem fails until failRemoval is turned off, the sign-in
// stays `since`). The rest holds what the dialog shows instead: the definite
// result, a note that its record could not be removed, and a button that
// only removes the record again (it sends nothing); removed, the dialog
// lists the credits anew. Last, the sign-in changes while the record is
// stored: never the request as unknown with a retry either.
const web = new URL(process.argv[2]);
const { assert, dialogs, event, net, until } = await import(new URL('testdata/r7_dom.mjs', web));
location.search = '?mock=oai_codex';
const records = new Map();
let failedRemovals = 0, writes = 0, spent = false, failRemoval = true, since = '2026-01-01T00:00:00Z';
globalThis.sessionStorage = {
  getItem: k => records.get(k) ?? null,
  setItem: (k, v) => records.set(k, v),
  removeItem: k => {
    if (failRemoval) { failedRemovals++; throw Error('temporary storage failure'); }
    records.delete(k);
  },
};
const ok = body => ({ status: 200, body });
const credit = { id: 'test-card', status: 'available', title: 'Test card' };
net.answer = (method, url, body) => {
  const path = url.split('?')[0];
  if (method === 'GET' && path.endsWith('/account')) return ok({ auth: { state: 'signed_in', since, account_label: 'test' } });
  if (method === 'GET' && path.endsWith('/reset-credits')) return ok({ account_binding: 'mock-binding', available: spent ? 0 : 1, available_exact: true, total_earned_known: false, credits: [{ ...credit, status: spent ? 'redeemed' : 'available' }] });
  if (method === 'POST' && path.endsWith('/consume')) { writes++; spent = true; return ok({ code: 'reset', windows_reset: 2, windows_reset_known: true, plan_usage_refreshed: true }); }
  throw Error('unexpected fake request');
};
const { setLocale, t } = await import(new URL('i18n.js', web)); await setLocale('en');
const { openCodexCredits } = await import(new URL('provider_codex_credits.js', web));
const dlg = () => dialogs.filter(x => x.open).at(-1);
const text = k => t('provider.codex.credits.' + k);
const button = label => dlg()?.querySelectorAll('button').find(b => b.textContent === label);
const click = label => { const b = button(label); assert.ok(b && !b.disabled, 'button missing'); b.click(); };

// The review's reproducer.
let closed = openCodexCredits('test-provider'); await until(() => !!dlg()?.querySelector('input'), 'loaded list');
dlg().querySelector('input').dispatchEvent(event('change')); click(text('review')); click(text('use'));
await until(() => dlg()?.textContent.includes(text('reset')), 'known success'); assert.equal(writes, 1); assert.equal(failedRemovals, 1);
dlg().dispatchEvent(event('cancel')); await closed;
closed = openCodexCredits('test-provider'); await until(() => dlg()?.textContent.includes(t('errors.codexusage.consume_unknown')) || dlg()?.textContent.includes(text('reset')) || dlg()?.textContent.includes(text('storage_unavailable')) || dlg()?.querySelector('input'), 'reopen');
const unknown = dlg().textContent.includes(t('errors.codexusage.consume_unknown')), retry = !!button(t('common.retry'));
console.log(`definite success before close, clear failures=${failedRemovals}, reopened as unknown=${unknown}, offers redemption retry=${retry}, posts before further user action=${writes}`);
dlg().dispatchEvent(event('cancel')); await closed;
assert.ok(!(unknown && retry), 'an explicitly successful redemption must not turn into a retryable unknown merely by closing/reopening the dialog');

// What the dialog shows instead, opened again while the removal still fails.
const shows = msg => !!dlg()?.textContent.includes(msg);
const unsure = t('errors.codexusage.consume_unknown');
const removeAgain = text('clear_retry');
const noRedemption = (what) => {
  assert.ok(!shows(unsure), `${what}: not unknown`);
  assert.ok(!button(t('common.retry')) && !button(text('use')) && !button(text('review')), `${what}: no redemption to retry`);
};
closed = openCodexCredits('test-provider');
await until(() => shows(text('reset')) || shows(unsure) || !!dlg()?.querySelector('input'), 'opened again');
assert.ok(shows(text('reset')) && shows(t('provider.codex.credits.windows', { value: '2' })), 'the definite result is shown');
assert.ok(shows(text('clear_failed')) && button(removeAgain), 'the record still stored is named, with a button that removes it again');
assert.ok(!dlg().querySelector('input'), 'no credit list while the record is stored');
noRedemption('opened again');
let tries = failedRemovals;
click(removeAgain);
await until(() => failedRemovals > tries, 'removal tried again');
assert.ok(shows(text('reset')) && shows(text('clear_failed')) && button(removeAgain), 'still stored: the same result, note and button');
noRedemption('removal failed again');
assert.equal(records.size, 1);
assert.equal(writes, 1, 'removing the record sends nothing');
dlg().dispatchEvent(event('cancel')); await closed;

// The storage works again: opened, the dialog removes the record by itself
// (nothing is sent) and shows the result alone; opened once more, it lists
// the credits anew (this one is used).
failRemoval = false;
closed = openCodexCredits('test-provider');
await until(() => shows(text('reset')) || shows(unsure) || !!dlg()?.querySelector('input'), 'opened after the storage came back');
assert.ok(shows(text('reset')) && !shows(text('clear_failed')) && !button(removeAgain), 'the result alone');
noRedemption('removed on opening');
assert.equal(records.size, 0, 'the stored request is gone');
dlg().dispatchEvent(event('cancel')); await closed;
closed = openCodexCredits('test-provider');
await until(() => !!dlg()?.querySelector('input') || shows(unsure) || shows(text('reset')), 'listed anew');
assert.ok(!!dlg().querySelector('input') && dlg().querySelectorAll('input').every(i => i.disabled), 'the list again; the used credit cannot be chosen');
assert.ok(!shows(unsure) && !shows(text('clear_failed')) && !button(t('common.retry')));
dlg().dispatchEvent(event('cancel')); await closed;
assert.equal(writes, 1, 'one redemption');

// The note comes with the answer itself, and the button removes the record
// once the storage works again; the result stays, with nothing to retry.
spent = false; failRemoval = true;
closed = openCodexCredits('test-provider-2'); await until(() => !!dlg()?.querySelector('input'), 'second list');
dlg().querySelector('input').dispatchEvent(event('change')); click(text('review')); click(text('use'));
await until(() => shows(text('reset')) || shows(unsure), 'second answer');
assert.ok(shows(text('reset')) && shows(text('clear_failed')) && button(removeAgain), 'the note with the answer');
noRedemption('second answer');
assert.equal(writes, 2); assert.equal(records.size, 1);
failRemoval = false;
click(removeAgain);
await until(() => !shows(text('clear_failed')), 'record removed by the button');
assert.ok(shows(text('reset')) && !button(removeAgain), 'the result stays');
noRedemption('removed by the button');
assert.equal(records.size, 0);
dlg().dispatchEvent(event('cancel')); await closed;
closed = openCodexCredits('test-provider-2');
await until(() => !!dlg()?.querySelector('input') || shows(unsure) || shows(text('reset')), 'second list anew');
assert.ok(!!dlg().querySelector('input') && !shows(unsure) && !shows(text('clear_failed')));
dlg().dispatchEvent(event('cancel')); await closed;
assert.equal(writes, 2, 'one redemption per provider so far');

// The sign-in changes while the record is still stored. Opened again, as
// often as the user likes, the dialog says the account changed (as for
// any request of an earlier sign-in), never the request as unknown with a
// retry; with the storage back, opening removes the record, and the next
// opening lists the credits of the new sign-in.
spent = false; failRemoval = true;
closed = openCodexCredits('test-provider-3'); await until(() => !!dlg()?.querySelector('input'), 'third list');
dlg().querySelector('input').dispatchEvent(event('change')); click(text('review')); click(text('use'));
await until(() => shows(text('clear_failed')) || shows(unsure), 'third answer');
assert.equal(writes, 3); assert.equal(records.size, 1);
dlg().dispatchEvent(event('cancel')); await closed;
since = '2026-02-02T00:00:00Z';
const settled = () => shows(text('account_changed')) || shows(unsure) || shows(text('reset')) || !!dlg()?.querySelector('input');
for (const n of [1, 2]) {
  closed = openCodexCredits('test-provider-3');
  await until(settled, `opening ${n} after the sign-in changed`);
  assert.ok(shows(text('account_changed')), `opening ${n}: the account changed`);
  noRedemption(`opening ${n} after the sign-in changed`);
  dlg().dispatchEvent(event('cancel')); await closed;
}
assert.equal(records.size, 1);
failRemoval = false;
closed = openCodexCredits('test-provider-3');
await until(settled, 'opened with the storage back');
assert.ok(shows(text('account_changed')));
noRedemption('opened with the storage back');
assert.equal(records.size, 0, 'removed on opening');
dlg().dispatchEvent(event('cancel')); await closed;
closed = openCodexCredits('test-provider-3');
await until(settled, 'listed for the new sign-in');
assert.ok(!!dlg().querySelector('input') && !shows(unsure) && !shows(text('account_changed')), 'the list of the new sign-in');
dlg().dispatchEvent(event('cancel')); await closed;
assert.equal(writes, 3, 'one redemption per provider in all');
console.log('review clear-on-known checks: ok');
