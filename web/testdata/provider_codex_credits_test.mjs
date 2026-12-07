// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

import { readFile } from 'node:fs/promises';
import { randomUUID } from 'node:crypto';
import test from 'node:test';
process.argv[2] ||= new URL('../', import.meta.url).href;
const { assert, doc, dialogs, event, net, sent, settle, until, base } = await import('./r7_dom.mjs');
// The DOM records fetch before decoding the body or calling the mock. An
// invalid send must still count even if the mock later rejects its contents.
const rawPosts = () => sent.filter((entry) => entry.startsWith('POST ')).length;
location.search = '?mock=oai_codex';
const mockFetch = globalThis.fetch;
// On a release checkout strings are in the catalog; before integration they
// live in the three translation parts. No production locale files are edited.
globalThis.fetch = async (url, init) => {
  const res = await mockFetch(url, init);
  if (!String(url).startsWith('i18n/')) return res;
  const catalog = await res.json();
  if (!catalog['provider.codex.credits.title']) {
    const lang = String(url).slice(5, -5);
    const part = JSON.parse(await readFile(new URL(`i18n/_parts/oai-t7b-credits.${lang}.json`, base), 'utf8'));
    Object.assign(catalog, part);
  }
  return { ok: true, json: async () => catalog };
};
const { setLocale, t } = await import('../i18n.js');
await setLocale('en');
const { openCodexCredits } = await import('../provider_codex_credits.js');
const id = 'mock/credits';
const prefix = '/api/providers/mock%2Fcredits';
const c = (key, params) => t('provider.codex.credits.' + key, params);
const na = t('provider.sub.usage.unavailable');
const unsure = t('errors.codexusage.consume_unknown');
const ok = (body) => ({ status: 200, body });
const rejected = () => ({ status: 409, body: { error: { code: 'codexusage.rejected', params: { status: 400 } } } });
let auth = { state: 'signed_in', account_label: 'Test account A', since: '2026-01-01T03:00:00Z' };
const available = { id: 'fake-first', status: 'available', granted_at: '2026-01-01T00:00:00Z', expires_at: '2026-02-02T00:00:00Z', title: '<em>Mock credit</em>', description: '<img src=x>' };
const initialList = { account_binding: 'mock-list-binding', available: 1, available_exact: false, total_earned_known: false, credits: [available,
  { id: 'fake-spent', status: 'redeemed' }, { id: 'fake-progress', status: 'redeeming' }, { id: 'fake-unknown', status: 'unexpected' }] };
let list = initialList;
const requests = [], posts = [], uuids = [];
Object.defineProperty(globalThis, 'crypto', { configurable: true, value: { randomUUID() { const id = randomUUID(); uuids.push(id); return id; } } });
// The tab's sessionStorage (provider_credit_attempt_store.js): fail makes a
// read, a write or a removal throw, or a write vanish ('ignore').
class MemoryStorage {
  entries = new Map();
  fail = '';
  getItem(key) { if (this.fail === 'read') throw Error('read failed'); return this.entries.get(key) ?? null; }
  setItem(key, value) { if (this.fail === 'write') throw Error('write failed'); if (this.fail !== 'ignore') this.entries.set(key, value); }
  removeItem(key) { if (this.fail === 'clear') throw Error('clear failed'); this.entries.delete(key); }
}
const storage = new MemoryStorage();
globalThis.sessionStorage = storage;
const stored = () => [...storage.entries.values()].map((v) => JSON.parse(v));
let accountReply = () => ok({ auth }), listReply = () => ok(list), postReply = () => ok({ code: 'reset', windows_reset: 0, windows_reset_known: true, plan_usage_refreshed: false });
net.answer = (method, url, body) => {
  assert.ok(url.endsWith('?mock=oai_codex'), 'all routes stay on the mock');
  const route = url.split('?')[0];
  requests.push(method + ' ' + route);
  if (method === 'GET' && route === prefix + '/account') return accountReply();
  if (method === 'GET' && route === prefix + '/reset-credits') return listReply();
  if (method === 'POST' && route === prefix + '/reset-credits/consume') {
    const rec = stored().find((r) => r.redeem_request_id === body.redeem_request_id);
    assert.ok(rec && rec.credit_id === body.credit_id && rec.account_binding === body.account_binding, 'recorded and read back before it is sent');
    posts.push(body);
    return postReply();
  }
  throw Error('Unexpected request');
};
let notifications = 0, closed;
const open = () => { closed = openCodexCredits(id, () => { notifications++; throw Error('refresh failed'); }); };
const dialog = () => dialogs.filter(d => d.open).at(-1);
const includes = msg => dialog()?.textContent.includes(msg);
const button = label => dialog()?.querySelectorAll('button').find(b => b.textContent === label);
const click = label => { const b = button(label); assert.ok(b && !b.disabled, label); b.click(); };
const wait = msg => until(() => includes(msg), msg);
const close = async () => { dialog().dispatchEvent(event('cancel')); await closed; };
const ready = async () => { open(); await wait(c('available', { value: c('at_least', { n: 1 }) })); };
const choose = () => {
  const radio = dialog().querySelector('input');
  radio.dispatchEvent(event('change'));
  click(c('review'));
  assert.ok(doc.activeElement === button(t('wizard.foot.back')), 'confirmation defaults to Back');
};
const submit = () => click(c('use'));
const deferred = () => { let resolve; const promise = new Promise(r => { resolve = r; }); return { resolve, promise }; };

await ready();
assert.equal(uuids.length, 0);
assert.ok(includes(c('earned', { value: na })) && includes(c('no_expiry')) && includes(c('granted', { when: na })));
assert.ok(includes(available.title) && includes(available.description));
assert.ok(!dialog().querySelector('img') && !dialog().querySelector('em'), 'raw service copy is text, not markup');
assert.deepEqual(dialog().querySelectorAll('input').map(input => input.disabled), [false, true, true, true]);
assert.ok(button(c('review')).disabled);
choose(); click(t('wizard.foot.back')); choose();
assert.equal(uuids.length, 2, 'one UUID per entry into confirmation');
assert.equal(posts.length, 0);
assert.equal(rawPosts(), 0, 'listing and selecting are read-only');
const use = button(c('use')); use.click(); use.click();
await wait(c('reset')); assert.ok(includes(c('windows', { value: '0' }))); assert.ok(includes(c('usage_pending')));
assert.equal(rawPosts(), 1, 'a valid double-click sends one raw POST');
console.log(`valid double-click: raw POST count=${rawPosts()}`);
assert.equal(posts.length, 1); assert.equal(posts[0].account_binding, initialList.account_binding); assert.equal(posts[0].credit_id, available.id); assert.equal(posts[0].redeem_request_id, uuids[1]);
assert.equal(notifications, 1); assert.ok(!button(t('common.retry')), 'an outer refresh failure cannot offer redemption again');
assert.equal(storage.entries.size, 0, 'a definite answer leaves nothing stored');
use.click(); await settle(); assert.equal(posts.length, 1, 'stale confirm events cannot dispatch again'); await close();

// An exact zero, an empty lower bound and a missing numeric field are distinct.
for (const [available, exact, total, known, want, earned] of [[0, true, 0, true, '0', '0'], [0, false, 0, false, na, na], [null, true, null, true, na, na]]) {
  list = { available, available_exact: exact, total_earned: total, total_earned_known: known, credits: [] };
  open(); await wait(c('empty')); assert.ok(includes(c('available', { value: want })) && includes(c('earned', { value: earned })));
  assert.ok(!button(c('review'))); await close();
}
list = { available: 0, available_exact: false, credits: [{ id: 'fake-spent', status: 'redeemed' }] };
open(); await wait(c('available', { value: c('at_least', { n: 0 }) })); assert.ok(!button(c('review'))); await close();
list = initialList;
for (const code of ['nothing_to_reset', 'no_credit', 'already_redeemed']) {
  const refreshed = code !== 'no_credit';
  postReply = () => ok({ code, windows_reset_known: false, plan_usage_refreshed: refreshed });
  await ready(); choose(); submit(); await wait(c(code));
  assert.equal(includes(c('usage_pending')), !refreshed);
  if (code === 'already_redeemed') assert.ok(includes(c('windows', { value: na })));
  await close();
}

// Unknown on disconnect, close/reopen *during* the write, then a 4xx on
// the user's manual retry. Neither reopening nor error handling can spend.
await ready(); choose();
const first = posts.length, key = uuids.at(-1), lost = deferred();
postReply = () => lost.promise.then(() => { throw TypeError('mock disconnect'); });
submit(); await until(() => posts.length === first + 1, 'first dispatch'); await close();
open(); await settle(); assert.equal(posts.length, first + 1); lost.resolve();
await wait(unsure); assert.equal(posts.length, first + 1); await close();
accountReply = rejected; open(); await wait(unsure);
assert.ok(!includes(t('errors.codexusage.rejected', { status: 400 })), 'a refused account read says nothing about the earlier consume');
accountReply = () => ok({ auth }); click(t('common.retry')); await wait(available.title); assert.ok(includes(unsure));
assert.equal(posts.length, first + 1, 'retrying the read never posts'); assert.ok(!button(c('use'))); postReply = rejected;
click(t('common.retry')); await wait(unsure); assert.equal(posts.length, first + 2);
assert.ok(!includes(t('errors.codexusage.rejected', { status: 400 }))); await close();
open(); await wait(unsure); postReply = () => ok({ code: 'nothing_to_reset', plan_usage_refreshed: false });
click(t('common.retry')); await wait(c('nothing_to_reset')); assert.ok(includes(unsure));
postReply = () => ok({ code: 'already_redeemed', plan_usage_refreshed: true });
click(t('common.retry')); await wait(c('already_redeemed')); assert.ok(!includes(unsure));
assert.equal(posts.length, first + 4);
assert.ok(posts.slice(first).every(body => body.redeem_request_id === key && body.credit_id === available.id));
assert.equal(uuids.at(-1), key); await close();

// The selected ID (not the first credit), even with an absent response body.
// A later definitive reset may resolve the same request. In the meantime the
// stale 'available' badge from the list must not appear on the retry screen.
list = { ...initialList, available: 2, credits: [available, { ...available, id: 'fake-second', title: 'Second test credit' }] };
open(); await wait(c('available', { value: c('at_least', { n: 2 }) }));
const radios = dialog().querySelectorAll('input'); radios[1].dispatchEvent(event('change')); click(c('review'));
assert.ok(includes('Second test credit')); postReply = () => ok(null); submit(); await wait(unsure);
assert.equal(posts.at(-1).credit_id, 'fake-second'); assert.ok(!includes(c('status_available')));
const secondKey = posts.at(-1).redeem_request_id;
postReply = () => ok({ code: 'reset', windows_reset_known: false, windows_reset: 0, plan_usage_refreshed: true });
click(t('common.retry')); await wait(c('reset')); assert.ok(includes(c('windows', { value: na })));
assert.equal(posts.at(-1).redeem_request_id, secondKey); await close(); list = initialList;

// A definite early refusal still offers a deliberate retry with the same
// key, but closing that refusal does not lock the user to this credit.
await ready(); choose(); postReply = rejected; submit();
await wait(t('errors.codexusage.rejected', { status: 400 })); assert.ok(!includes(unsure));
const refusedKey = posts.at(-1).redeem_request_id;
click(t('common.retry')); await wait(t('errors.codexusage.rejected', { status: 400 }));
assert.equal(posts.at(-1).redeem_request_id, refusedKey); await close();

// A coded unknown is retained even if the next list is empty. A new login
// on the same provider (including the same visible label) cannot retry it.
postReply = () => ({ status: 502, body: { error: { code: 'codexusage.consume_unknown', params: {} } } });
await ready(); choose(); submit(); await wait(unsure); await close();
list = { available_exact: true, available: 0, credits: [] };
open(); await wait(unsure);
const beforeSwitch = posts.length;
auth = { ...auth, since: '2026-02-02T00:00:00Z' };
click(t('common.retry')); await wait(c('account_changed')); assert.equal(posts.length, beforeSwitch); await close();
open(); await wait(c('empty')); assert.ok(!includes(unsure) && !button(t('common.retry'))); await close();
list = initialList;
await ready(); choose(); const savedAuth = auth; auth = { state: 'none' }; submit();
await wait(c('account_changed')); assert.equal(posts.length, beforeSwitch); await close(); auth = savedAuth;
await ready(); choose(); accountReply = () => ok({ auth, login: { state: 'exchanging' } }); submit();
await wait(c('account_changed')); assert.equal(posts.length, beforeSwitch); await close(); accountReply = () => ok({ auth });
await ready(); choose(); auth = { ...savedAuth, since: '2026-03-01T00:00:00Z', account_label: 'Updated fixture label' }; submit();
await wait(c('account_changed')); assert.equal(posts.length, beforeSwitch); await close(); auth = savedAuth;

// Leaving between confirmation and the read-only account check cancels the
// unsent action. Listing errors can only retry a read.
await ready(); choose(); const checking = deferred(); accountReply = () => checking.promise;
submit(); await settle(); await close(); checking.resolve(ok({ auth })); await settle(); assert.equal(posts.length, beforeSwitch);
accountReply = () => ok({ auth }); listReply = rejected; open(); await wait(t('errors.codexusage.rejected', { status: 400 }));
listReply = () => ok(list); click(t('common.retry')); await wait(c('earned', { value: na })); assert.equal(posts.length, beforeSwitch); await close();
// A missing list binding never enables a write. A switch after the final
// account read is refused by the backend; closing is the only action.
list = { ...initialList, account_binding: '' }; open(); await wait(c('account_changed'));
assert.ok(!button(c('review'))); await close(); list = initialList;
postReply = () => ({ status: 412, body: { error: { code: 'request.bad_param', params: { name: 'account_binding' } } } });
await ready(); choose(); submit(); await wait(c('account_changed')); assert.ok(!button(t('common.retry'))); await close();
assert.equal(storage.entries.size, 0, 'nothing is left of a request whose sign-in is gone');
postReply = () => ok({ code: 'reset', windows_reset: 0, windows_reset_known: true, plan_usage_refreshed: true });

// The request is recorded and read back before it can be sent: a storage
// that throws or drops the write sends nothing; one that cannot be read
// when the dialog opens offers nothing to use.
for (const fail of ['write', 'ignore']) {
  storage.fail = fail;
  const before = posts.length, rawBefore = rawPosts();
  await ready(); choose(); submit(); await wait(c('storage_unavailable'));
  assert.equal(posts.length, before, `${fail}: nothing sent`); assert.ok(!button(t('common.retry')) && !button(c('use')));
  await close(); await settle();
  assert.equal(rawPosts() - rawBefore, 0, `${fail}: not even a rejected POST reached fetch`);
  console.log(`storage ${fail}: raw POST delta=${rawPosts() - rawBefore}`);
  storage.fail = '';
}
const rawBeforeRead = rawPosts();
storage.fail = 'read'; open(); await wait(c('storage_unavailable'));
assert.ok(!button(c('review')) && dialog().querySelectorAll('input').every((i) => i.disabled)); await close(); await settle();
assert.equal(rawPosts() - rawBeforeRead, 0, 'unreadable storage: no raw POST');
console.log(`storage read: raw POST delta=${rawPosts() - rawBeforeRead}`);
storage.fail = '';
assert.equal(storage.entries.size, 0);
// Replay the real Go mock's wire fixtures as well as the synthetic edge
// cases above. Ordering (including a credit with no expiry) is the API's.
const examples = JSON.parse(await readFile(new URL('../testdata/api/oai_examples.json', base), 'utf8'));
const { fmtDateTime } = await import('../util.js');
accountReply = () => ok(examples.accounts.codex);
list = examples.reset_credits.codex;
postReply = () => ok(examples.consume.reset);
open(); await wait(c('available', { value: '4' })); assert.ok(includes(c('earned', { value: '6' })));
const labels = dialog().querySelectorAll('label'); assert.equal(labels.length, list.credits.length);
list.credits.forEach((credit, i) => {
  assert.ok(labels[i].textContent.includes(credit.title));
  assert.ok(labels[i].textContent.includes(credit.expires_at ? fmtDateTime(credit.expires_at) : c('no_expiry')));
});
choose(); submit(); await wait(c('reset'));
assert.ok(includes(c('windows', { value: String(examples.consume.reset.windows_reset) })));
assert.ok(!includes(c('usage_pending'))); await close();
assert.equal(posts.length, notifications, 'one invalidation per consume response or transport failure');
assert.ok(requests.every(r => r.endsWith('/account') || r.endsWith('/reset-credits') || r.endsWith('/consume')));

// A page reload while the outcome is unknown: the new page shows the
// earlier request as unknown and sends nothing by itself; the user's retry
// sends the original request ID, credit and binding when the list still matches.
// (Last: this page's own memory keeps the unknown attempts made here.)
accountReply = () => ok({ auth }); list = initialList;
postReply = () => ({ status: 502, body: { error: { code: 'codexusage.consume_unknown', params: {} } } });
await ready(); choose(); submit(); await wait(unsure); await close();
const [pending] = stored();
assert.ok(pending && stored().length === 1 && pending.credit_id === available.id && pending.account_binding === initialList.account_binding);
const beforeReload = posts.length;
const reloaded = await import('../provider_codex_credits.js?reload');
list = { ...initialList, credits: [{ ...available, title: 'Updated card on the original binding' }] };
closed = reloaded.openCodexCredits(id, () => { notifications++; });
await wait(unsure); await settle();
assert.equal(posts.length, beforeReload, 'opening after a reload sends nothing');
assert.ok(includes(list.credits[0].title) && button(t('common.retry')) && !button(c('review')), 'the refreshed card from the same binding, with a retry only');
await close(); closed = reloaded.openCodexCredits(id, () => { notifications++; }); await wait(unsure); await settle();
assert.equal(posts.length, beforeReload, 'nor does opening it again');
postReply = () => ok({ code: 'already_redeemed', plan_usage_refreshed: true });
const retry = button(t('common.retry')); retry.click(); retry.click();
await wait(c('already_redeemed'));
const retried = posts.slice(beforeReload);
assert.ok(retried.length === 1 && Object.keys(retried[0]).length === 3 && retried[0].account_binding === pending.account_binding &&
  retried[0].credit_id === pending.credit_id && retried[0].redeem_request_id === pending.redeem_request_id, 'one retry, the stored request');
assert.equal(storage.entries.size, 0); await close();
// The same after a sign-in that ended: the stored binding is refused (412),
// the outcome stays unknown, and the record goes (it cannot be sent again).
postReply = () => ({ status: 502, body: { error: { code: 'codexusage.consume_unknown', params: {} } } });
closed = reloaded.openCodexCredits(id, () => { notifications++; });
await wait(c('available', { value: c('at_least', { n: 1 }) })); choose(); submit(); await wait(unsure); await close();
const again = await import('../provider_codex_credits.js?reload-2');
closed = again.openCodexCredits(id, () => { notifications++; }); await wait(unsure);
postReply = () => ({ status: 412, body: { error: { code: 'codexusage.invalid_request', params: {} } } });
click(t('common.retry')); await wait(c('account_changed'));
assert.ok(includes(unsure), 'still unknown, never "not used"'); assert.ok(!button(t('common.retry')));
assert.equal(storage.entries.size, 0); await close();
list = initialList;
postReply = () => ok({ code: 'reset', windows_reset: 0, windows_reset_known: true, plan_usage_refreshed: true });
console.log('reset credit dialog checks passed');

const lostAnswer = () => ({ status: 502, body: { error: { code: 'codexusage.consume_unknown', params: {} } } });
let pageNumber = 0;
async function freshCreditPage() {
  const page = await import(`../provider_codex_credits.js?pending-case=${++pageNumber}`);
  return () => { closed = page.openCodexCredits(id); };
}

async function pendingCase(name, run) {
  await test(name, { timeout: 8000 }, async (tc) => {
    auth = { state: 'signed_in', since: '2026-01-01T00:00:00Z', account_label: 'Fixture account' };
    list = initialList;
    accountReply = () => ok({ auth });
    listReply = () => ok(list);
    postReply = lostAnswer;
    tc.after(async () => {
      if (dialog()) await close();
      storage.fail = '';
      storage.entries.clear();
    });
    const openPage = await freshCreditPage();
    const before = rawPosts();
    await run(openPage, () => rawPosts() - before, tc);
  });
}

async function confirmFirstCredit(openPage) {
  openPage(); await wait(available.title); choose(); submit();
}

await pendingCase('a refreshed account label keeps the unresolved request on the same login', async (openPage, postCount, tc) => {
  const recorded = new Set();
  postReply = () => {
    recorded.add(posts.at(-1).redeem_request_id);
    return lostAnswer();
  };
  await confirmFirstCredit(openPage); await wait(unsure); await close();
  const [original] = stored();
  auth = { ...auth, account_label: 'Updated fixture label' };
  openPage(); await until(() => includes(unsure) || includes(c('account_changed')), 'reopen after a label update');
  await close();
  openPage(); await until(() => includes(unsure) || button(c('review')), 'stored request or selection');
  const kept = stored().some(r => r.redeem_request_id === original.redeem_request_id);
  tc.diagnostic(`label update: original UUID retained=${kept}, raw POSTs=${postCount()}, records=${storage.entries.size}`);
  assert.deepEqual([kept, postCount(), recorded.size], [true, 1, 1]);
  assert.ok(includes(unsure) && includes(auth.account_label) && !button(c('review')), 'updated label with the original outstanding request');
});

await pendingCase('a label update keeps an in-flight confirmation visible across reopen', async (openPage, postCount, tc) => {
  const reply = deferred();
  postReply = () => reply.promise;
  try {
    await confirmFirstCredit(openPage);
    await until(() => postCount() === 1 && stored().length === 1, 'one recorded confirmation reached fake fetch');
    const original = stored()[0].redeem_request_id;
    auth = { ...auth, account_label: 'Refreshed fixture label' };
    for (let i = 0; i < 2; i++) {
      await close(); openPage();
      await until(() => includes(c('sending')) || includes(unsure) || includes(c('account_changed')), 'the previous confirmation is still pending');
      assert.ok(includes(c('sending')) || includes(unsure));
      assert.ok(!button(t('common.retry')) && !button(c('review')), 'only one confirmation while a reply is pending');
      assert.deepEqual([postCount(), storage.entries.size, stored()[0]?.redeem_request_id], [1, 1, original]);
    }
    tc.diagnostic(`in-flight label update: raw POSTs=${postCount()}, records=${storage.entries.size}, pending shown=true`);
  } finally { reply.resolve(lostAnswer()); }
  await wait(unsure);
  assert.ok(includes(auth.account_label));
});

for (const state of ['new login marker', 'signed out']) {
  await pendingCase(`an in-flight confirmation is disclosed on reopen (${state})`, async (openPage, postCount, tc) => {
    const reply = deferred();
    postReply = () => reply.promise;
    try {
      await confirmFirstCredit(openPage);
      await until(() => postCount() === 1, 'fake fetch received the confirmation');
      const original = stored()[0].redeem_request_id;
      await close();
      auth = state === 'signed out' ? { state: 'none' } : { ...auth, since: '2026-02-01T00:00:00Z' };
      for (let i = 0; i < 2; i++) {
        openPage(); await wait(c('account_changed'));
        const disclosed = includes(unsure) || includes(c('sending'));
        tc.diagnostic(`${state}: raw POSTs=${postCount()}, records=${storage.entries.size}, pending shown=${disclosed}`);
        assert.deepEqual([postCount(), storage.entries.size, stored()[0]?.redeem_request_id, disclosed], [1, 1, original, true]);
        assert.ok(!button(t('common.retry')) && !button(c('review')));
        await close();
      }
    } finally { reply.resolve(lostAnswer()); await settle(); }
    openPage(); await wait(c('account_changed'));
    assert.deepEqual([postCount(), storage.entries.size, includes(unsure)], [1, 0, true], 'once the reply settles, the ended login can be cleared');
  });
}

await pendingCase('a reloaded confirmation uses card details only from the recorded list binding', async (openPage, postCount) => {
  await confirmFirstCredit(openPage); await wait(unsure); await close();
  const [original] = stored();
  const matchingPage = await freshCreditPage();
  matchingPage(); await wait(unsure);
  assert.ok(includes(available.title), 'the recorded binding and credit ID both match');
  await close();
  auth = { ...auth, since: '2026-02-01T00:00:00Z', account_label: 'Updated display view' };
  const otherCard = { ...available, title: 'Title unique to the new list' };
  list = { ...initialList, account_binding: 'new-list-binding', credits: [otherCard] };
  const reloadedPage = await freshCreditPage();
  reloadedPage(); await wait(unsure);
  assert.ok(!includes(otherCard.title) && !includes(auth.account_label), 'the new view supplies neither card nor account details for the stored request');
  assert.deepEqual([postCount(), stored()[0].redeem_request_id], [1, original.redeem_request_id]);
});

await pendingCase('an opener copy of an outstanding credit is not attributed to a new sign-in', async (_openPage, postCount, tc) => {
  const { createProviderCreditAttemptStore } = await import('../provider_credit_attempt_store.js');
  const openerTab = new MemoryStorage(), childTab = new MemoryStorage();
  const opener = createProviderCreditAttemptStore(openerTab), child = createProviderCreditAttemptStore(childTab);
  const record = { account_binding: 'fixture-original-list', credit_id: 'fixture-card', redeem_request_id: '11000000-0000-4000-8000-000000000001' };
  assert.equal(opener.retain(id, record).status, 'stored');
  childTab.entries = new Map(openerTab.entries); // A newly opened tab has an independent copy.
  assert.equal(opener.clear(id, record.redeem_request_id).status, 'cleared');
  assert.equal(child.lookup(id).status, 'pending');
  auth = { state: 'signed_in', since: '2026-03-01T00:00:00Z', account_label: 'Current fixture label' };
  list = { account_binding: 'fixture-current-list', credits: [] };
  const start = sent.length;
  closed = openCodexCredits(id, undefined, { store: child });
  await until(() => dialog().querySelector('[role="alert"]'), 'the old record or changed notice');
  assert.ok(sent.slice(start).every(r => r.startsWith('GET ')));
  const retry = !!button(t('common.retry')), changed = includes(c('account_changed')), showsCurrent = includes(auth.account_label);
  tc.diagnostic(`copied record: current label=${showsCurrent}, retry=${retry}, change explained=${changed}, raw POSTs=${postCount()}`);
  assert.ok(!(showsCurrent && retry && !changed), 'the old request is not offered as a request on this login');
  assert.ok(!showsCurrent && !retry && changed && includes(unsure));
  assert.equal(postCount(), 0);
});

await pendingCase('a list read across a login change is not attributed to the earlier account view', async (openPage, postCount) => {
  const firstLabel = t('provider.sub.connected', { account: auth.account_label });
  const nextCard = { ...available, title: 'Card from the updated view' };
  listReply = () => {
    auth = { ...auth, since: '2026-02-01T00:00:00Z', account_label: 'Updated view' };
    return ok({ ...initialList, account_binding: 'new-list-binding', credits: [nextCard] });
  };
  openPage(); await until(() => includes(c('account_changed')) || includes(nextCard.title), 'list or changed marker');
  assert.ok(!(includes(firstLabel) && includes(nextCard.title)), 'the earlier name cannot describe the later list');
  assert.equal(postCount(), 0);
  await close();

  listReply = () => ok(initialList);
  openPage(); await wait(available.title); choose();
  auth = { ...auth, since: '2026-03-01T00:00:00Z' };
  submit(); await wait(c('account_changed'));
  assert.deepEqual([postCount(), storage.entries.size], [0, 0], 'the final read also checks the visible login marker');
});

await pendingCase('an unreadable pending record is reported even when the list is empty', async (openPage, postCount) => {
  await confirmFirstCredit(openPage); await wait(unsure); await close();
  storage.fail = 'read';
  list = { ...initialList, credits: [], available_exact: true, available: 0 };
  const reloadedPage = await freshCreditPage();
  reloadedPage(); await until(() => includes(c('empty')) || includes(c('storage_unavailable')), 'empty list or storage warning');
  assert.ok(includes(c('storage_unavailable')) || includes(unsure), 'an empty list cannot settle the previous request');
  assert.deepEqual([postCount(), storage.entries.size], [1, 1]);
  await close(); storage.fail = '';
  reloadedPage(); await wait(unsure);
  assert.deepEqual([postCount(), storage.entries.size], [1, 1], 'once readable the stored request is shown');
});

await pendingCase('a blocked account check explains what to fix before retrying the original request', async (openPage, postCount) => {
  await confirmFirstCredit(openPage); await wait(unsure);
  const [original] = stored();
  const code = 'settings.experimental_not_acked';
  accountReply = () => ({ status: 409, body: { error: { code, params: {} } } });
  click(t('common.retry')); await wait(unsure);
  assert.ok(includes(t('errors.' + code)), 'show the read prerequisite alongside the still unknown result');
  assert.deepEqual([postCount(), storage.entries.size, stored()[0].redeem_request_id], [1, 1, original.redeem_request_id]);
  accountReply = () => ok({ auth });
  postReply = () => ok({ code: 'already_redeemed', plan_usage_refreshed: true });
  click(t('common.retry')); await wait(c('already_redeemed'));
  assert.deepEqual([postCount(), storage.entries.size, posts.at(-1).redeem_request_id], [2, 0, original.redeem_request_id]);
  assert.ok(!includes(t('errors.' + code)));
});
