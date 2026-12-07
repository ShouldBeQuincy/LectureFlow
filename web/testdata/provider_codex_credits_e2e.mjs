// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// The reset credit dialog (provider_codex_credits.js) against the real API
// handlers: internal/api/codex_credit_dialog_e2e_test.go starts them over
// loopback with a fake sign-in and a fake upstream that counts the
// consumes, then runs this script:
//   node --import safe_assert.mjs provider_codex_credits_e2e.mjs <web dir URL> <server URL> <provider id>
// The dialog runs in the stand-in DOM (r7_dom.mjs); every request it makes
// goes to the server unchanged. /test/* are the Go test's own controls (a
// new sign-in, a renewed token, a lost answer) and its upstream counters.
// Every wait is bounded.

const realFetch = globalThis.fetch; // node's own, before the stand-in replaces it
const { assert, dialogs, event, net, settle, until } = await import('./r7_dom.mjs');
const [server, id] = process.argv.slice(3);
assert.ok(server && id, 'usage: <web dir URL> <server URL> <provider id>');

// sessionStorage of the tab (provider_credit_attempt_store.js)
class MemoryStorage {
  entries = new Map();
  fail = '';
  getItem(key) { return this.entries.get(key) ?? null; }
  setItem(key, value) { if (this.fail === 'write') throw Error('write failed'); this.entries.set(key, value); }
  removeItem(key) { this.entries.delete(key); }
}
const storage = new MemoryStorage();
globalThis.sessionStorage = storage;

const posts = [];
let beforeConsume = null; // runs once right before the next consume is forwarded
net.answer = async (method, url, body) => {
  if (method === 'POST' && url.endsWith('/reset-credits/consume')) {
    posts.push(body);
    if (beforeConsume) {
      const f = beforeConsume;
      beforeConsume = null;
      await f();
    }
  }
  const res = await realFetch(server + url, { method, headers: body === undefined ? {} : { 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await res.text();
  return { status: res.status, body: text ? JSON.parse(text) : null };
};
const control = async (what) => {
  const res = await realFetch(server + '/test/' + what, { method: 'POST' });
  assert.equal(res.status, 200, 'control ' + what);
  return res.json();
};
const writes = async () => (await control('state')).writes;

const { setLocale, t } = await import('../i18n.js');
await setLocale('en');
let module = await import('../provider_codex_credits.js');
let reloads = 0;
const reload = async () => { module = await import('../provider_codex_credits.js?reload=' + ++reloads); };

const c = (key, params) => t('provider.codex.credits.' + key, params);
const unsure = t('errors.codexusage.consume_unknown');
const dialog = () => dialogs.filter((d) => d.open).at(-1);
const includes = (msg) => !!dialog()?.textContent.includes(msg);
const button = (label) => dialog()?.querySelectorAll('button').find((b) => b.textContent === label);
const click = (label) => { const b = button(label); assert.ok(b && !b.disabled, label); b.click(); };
const wait = (msg) => until(() => includes(msg), msg, 500);
let closed;
const open = () => { closed = module.openCodexCredits(id, () => {}); };
const close = async () => { dialog().dispatchEvent(event('cancel')); await closed; };
const listed = () => until(() => dialog()?.querySelector('input[type="radio"]') && !dialog().querySelector('input').disabled, 'the credit list', 500);
const choose = () => { dialog().querySelector('input').dispatchEvent(event('change')); click(c('review')); };
const same = (a, b) => a.redeem_request_id === b.redeem_request_id && a.credit_id === b.credit_id && a.account_binding === b.account_binding;

// 1. List, select, confirm: one write, with the list's binding.
open(); await listed(); choose(); click(c('use'));
await wait(c('reset'));
assert.equal(await writes(), 1);
assert.ok(posts.length === 1 && typeof posts[0].account_binding === 'string' && posts[0].account_binding.length >= 32, 'the list binding is sent');
assert.equal(storage.entries.size, 0); await close();

// 2. A token renewed within the same sign-in between the list and the
// confirmation is not refused.
open(); await listed(); choose(); await control('renew'); click(c('use'));
await wait(c('reset'));
assert.equal(await writes(), 2, 'an ordinary renewal is not blocked'); await close();

// 3, 4. A new sign-in of the same account, or of another account, after the
// dialog's last account check: refused locally (412), nothing reaches the
// service, and the dialog says the account changed.
for (const who of ['same', 'other']) {
  open(); await listed(); choose();
  beforeConsume = () => control('relogin?account=' + who);
  click(c('use'));
  await wait(c('account_changed'));
  assert.equal(await writes(), 2, `${who}: no write after the sign-in changed`);
  assert.ok(!button(t('common.retry')), `${who}: no retry of a confirmation whose sign-in is gone`);
  assert.equal(storage.entries.size, 0); await close();
}

// 5. A list that finished after a new sign-in is refused (no binding, no
// confirmation; the dialog says the account changed); opened again, it
// lists under the new sign-in.
await control('relogin-during-next-list');
open(); await wait(c('account_changed'));
assert.ok(!dialog().querySelector('input') && !button(t('common.retry')), 'no credit to select from a late list');
await close(); open(); await listed(); choose(); click(c('use'));
await wait(c('reset'));
assert.equal(await writes(), 3); await close();

// 6. An explicit empty or null binding is not the legacy omission.
const consume = (body) => realFetch(`${server}/api/providers/${encodeURIComponent(id)}/reset-credits/consume`,
  { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
for (const binding of ['', null]) {
  const res = await consume({ redeem_request_id: '9c0d1d2e-3f40-4a51-8b62-7c83d94e05f6', credit_id: 'test-credit', account_binding: binding });
  assert.equal(res.status, 412, `binding ${JSON.stringify(binding)}`);
}
assert.equal(await writes(), 3);

// 7. The answer is lost after the service took the write: exactly one
// write, shown as unknown; nothing is sent again by itself — not after a
// while, not on reopening, not after a page reload — and the user's retry
// sends the same request ID, credit and binding.
await control('lose-next-reply');
open(); await listed(); choose(); click(c('use'));
await wait(unsure);
const lost = posts.at(-1);
assert.equal(await writes(), 4); await settle(100); assert.equal(await writes(), 4, 'no automatic retry');
await close(); open(); await wait(unsure); await settle(50);
assert.equal(await writes(), 4, 'reopening sends nothing'); await close();
await reload(); open(); await wait(unsure); await settle(50);
assert.equal(await writes(), 4, 'a reloaded page sends nothing by itself');
assert.ok(!button(c('review')) && button(t('common.retry')), 'only a retry the user starts');
const sentBefore = posts.length;
click(t('common.retry')); await wait(c('already_redeemed'));
assert.ok(posts.length === sentBefore + 1 && same(posts.at(-1), lost), 'the retry reuses the request ID, credit and binding');
assert.equal(await writes(), 5, 'one write for the retry (the service saw the same request ID)');
assert.equal(storage.entries.size, 0); await close();

// 8. The recovered record alone does not establish the login's generation.
// A different list binding explains the change and offers no request to retry.
const { sent } = await import('./r7_dom.mjs');
const rawPosts = () => sent.filter(entry => entry.startsWith('POST ')).length;
await control('lose-next-reply');
open(); await listed(); choose(); click(c('use'));
await wait(unsure); await close();
assert.equal(await writes(), 6);
const beforeChange = rawPosts(), oldRecord = [...storage.entries.values()][0];
assert.ok(oldRecord);
await control('relogin?account=same');
const listsBefore = (await control('state')).lists;
let newBinding;
const answer = net.answer;
net.answer = async (method, url, body) => {
  const reply = await answer(method, url, body);
  if (method === 'GET' && url.endsWith('/reset-credits')) newBinding = reply.body.account_binding;
  return reply;
};
try { await reload(); open(); await wait(unsure); } finally { net.answer = answer; }
assert.ok((await control('state')).lists > listsBefore, 'listed again under the new sign-in');
assert.ok(newBinding && newBinding !== JSON.parse(oldRecord).account_binding, 'the new list has a distinct binding');
assert.ok(includes(c('account_changed')) && !button(t('common.retry')), 'a mismatched list cannot offer the old confirmation');
assert.ok(includes(unsure), 'still unknown, never "not used"');
assert.equal(rawPosts() - beforeChange, 0, 'no POST reaches fake fetch during reopening');
assert.equal(await writes(), 6, 'the old confirmation wrote nothing');
assert.deepEqual([...storage.entries.values()], [oldRecord], 'the original unknown record stays intact');
assert.equal(JSON.parse(oldRecord).redeem_request_id, posts.at(-1).redeem_request_id);
await close(); open(); await wait(unsure);
assert.ok(includes(c('account_changed')) && !button(t('common.retry')), 'the original tab still cannot retry the old request');
assert.equal(rawPosts() - beforeChange, 0);
assert.deepEqual([...storage.entries.values()], [oldRecord]);
console.log(`changed list: two opens, raw POST delta=${rawPosts() - beforeChange}, original records=${storage.entries.size}, can select=${dialog().querySelectorAll('input').some(el => !el.disabled)}`);
await close();

// The following independent checks begin in a new tab, not by removing the old record.
const freshTab = new MemoryStorage();
globalThis.sessionStorage = freshTab;
await reload(); // The new tab also has its own in-memory dialog state.
assert.equal(freshTab.entries.size, 0);
assert.deepEqual([...storage.entries.values()], [oldRecord]);

// 9. A double click sends once.
open(); await listed(); choose();
const use = button(c('use')); use.click(); use.click();
await wait(c('reset'));
assert.equal(await writes(), 7, 'one write for a double click'); await close();

// 10. A tab that cannot record the request first sends nothing.
freshTab.fail = 'write';
open(); await listed(); choose(); click(c('use'));
await wait(c('storage_unavailable'));
assert.equal(await writes(), 7, 'no write without the record'); await close();
freshTab.fail = '';
assert.deepEqual([...storage.entries.values()], [oldRecord], 'later activity in the new tab left the original record unchanged');

console.log('reset credit dialog end-to-end checks passed');
