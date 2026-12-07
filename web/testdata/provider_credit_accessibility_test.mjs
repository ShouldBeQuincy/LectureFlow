// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

import test from 'node:test';
process.argv[2] ||= new URL('../', import.meta.url).href;
const { assert, doc, dialogs, event, net, sent, until } = await import('./r7_dom.mjs');
const { setLocale, t } = await import('../i18n.js');
const { openCodexCredits } = await import('../provider_codex_credits.js');
const { createProviderCreditAttemptStore } = await import('../provider_credit_attempt_store.js');
await setLocale('zh-CN');

const options = { timeout: 8000 };
const ok = body => ({ status: 200, body });
const auth = { state: 'signed_in', since: '2026-01-01T00:00:00Z', account_label: 'Fixture account' };
const credit = { id: 'fixture-credit', title: 'Fixture spring credit', status: 'available' };
const list = (credits = [credit]) => ({ account_binding: 'fixture-binding', credits });
const c = (key, params) => t('provider.codex.credits.' + key, params);
const dialog = () => dialogs.findLast(d => d.open && d.isConnected);
const button = (d, text) => d.querySelectorAll('button').find(b => b.textContent === text);
const check = box => { box.checked = true; box.dispatchEvent(event('change')); };
async function close(promise) {
  dialog()?.dispatchEvent(event('cancel'));
  await promise;
}

function referredText(el, attr) {
  return (el.getAttribute(attr) || '').split(/\s+/).filter(Boolean).map(id => doc.getElementById(id)?.textContent || '').join(' ');
}

// Only the name and description sources used by these controls and groups.
function nameOf(el) {
  return referredText(el, 'aria-labelledby') || el.getAttribute('aria-label') || el.closest('label')?.textContent || el.textContent || el.getAttribute('title') || '';
}
function description(el) {
  const parts = [];
  for (let p = el; p; p = p.parentNode) {
    if (p !== el && !['FIELDSET', 'DIALOG'].includes(p.tagName) && !['group', 'dialog', 'alertdialog'].includes(p.getAttribute?.('role'))) continue;
    parts.push(referredText(p, 'aria-describedby'), referredText(p, 'aria-details'), p.getAttribute('aria-description'));
    if (p !== el) parts.push(referredText(p, 'aria-labelledby'), p.getAttribute('aria-label'));
  }
  return parts.filter(Boolean).join(' ');
}

await test('G14-3 confirmation starts on Back with the account, card and consequence associated', options, async tc => {
  const start = sent.length;
  net.answer = (method, path) => { assert.equal(method, 'GET'); return ok(path.endsWith('/account') ? { auth } : list()); };
  const closed = openCodexCredits('fixture-confirm');
  try {
    const d = dialog(); await until(() => d.querySelector('input'), 'credit list');
    const radio = d.querySelector('input'); check(radio);
    assert.ok(nameOf(radio).includes(credit.title));
    button(d, c('review')).click();
    const back = button(d, t('wizard.foot.back')), use = d.querySelector('.btn-primary');
    assert.ok(doc.activeElement === back && back.isConnected);
    const bits = [auth.account_label, credit.title, c('confirm')];
    assert.ok(bits.every(s => d.textContent.includes(s)));
    const linked = el => bits.filter(s => `${nameOf(el)} ${description(el)}`.includes(s)).length;
    tc.diagnostic(`visible=3/3, Back initial focus=true, Back context=${linked(back)}/3, Use context=${linked(use)}/3`);
    assert.ok(sent.slice(start).every(s => s.startsWith('GET ')));
    assert.ok(linked(back) === 3 || linked(use) === 3, 'confirmation controls refer to the full summary');
  } finally { await close(closed); }
});

await test('G14-3 read retry and outstanding request retry have distinct accessible actions', options, async tc => {
  const id = 'fixture-retries', prefix = `/api/providers/${id}`, store = createProviderCreditAttemptStore();
  const record = { account_binding: 'fixture-binding', credit_id: credit.id, redeem_request_id: '11000000-0000-4000-8000-000000000001' };
  assert.equal(store.retain(id, record).status, 'stored');
  const start = sent.length;
  let reads = 0, submitted;
  net.answer = (method, path, data) => {
    if (method === 'GET' && path === `${prefix}/account`) return ok({ auth });
    if (method === 'GET' && path === `${prefix}/reset-credits`) {
      if (++reads === 1) return { status: 503, body: { error: { code: 'codexusage.temporary', params: {} } } };
      return ok(list());
    }
    if (method === 'POST' && path === `${prefix}/reset-credits/consume`) {
      submitted = data;
      return ok({ code: 'already_redeemed', plan_usage_refreshed: true });
    }
    throw Error('unexpected fixture route');
  };
  const closed = openCodexCredits(id, undefined, { store });
  try {
    const d = dialog(), action = () => d.querySelector('.dlg-actions').querySelectorAll('button').at(-1);
    const unknown = t('errors.codexusage.consume_unknown');
    await until(() => reads === 1 && d.textContent.includes(unknown), 'read failed with a pending record');
    const readName = nameOf(action());
    action().click(); await until(() => reads === 2 && d.textContent.includes(credit.title), 'read restored the pending record');
    assert.ok(d.textContent.includes(unknown) && !submitted && sent.slice(start).every(s => s.startsWith('GET ')));
    const submitName = nameOf(action());
    action().click(); await until(() => submitted && d.textContent.includes(c('already_redeemed')), 'original request acknowledged');
    const same = Object.entries(record).every(([k, v]) => submitted[k] === v);
    const writes = sent.slice(start).filter(s => s.startsWith('POST ')).length;
    tc.diagnostic(`read name=${readName}, submit name=${submitName}, read retry writes=0, same record=${same}, raw POSTs=${writes}`);
    assert.ok(same && writes === 1);
    assert.ok(readName !== submitName, 'the two actions have distinct accessible names');
  } finally { await close(closed); store.clear(id, record.redeem_request_id); }
});

await test('G14-11 missing credit titles use the localized list position in every locale', options, async tc => {
  const credits = [credit, { id: 'plain', status: 'redeemed' }, { id: 'typed', status: 'available', type: 'codex_rate_limits' }];
  const failures = [];
  for (const locale of ['zh-CN', 'en', 'zh-TW', 'yue-Hant-HK', 'ru', 'hi']) {
    await setLocale(locale);
    const start = sent.length;
    net.answer = (method, path) => { assert.equal(method, 'GET'); return ok(path.endsWith('/account') ? { auth } : list(credits)); };
    const closed = openCodexCredits('fixture-position-' + locale);
    try {
      const d = dialog(); await until(() => d.querySelectorAll('input').length === 3, 'three fixture cards');
      const labels = d.querySelectorAll('.dlg-choice-label').map(n => n.textContent);
      const ordinal = n => c('untitled', { n: new Intl.NumberFormat(locale).format(n) });
      assert.deepEqual(labels.slice(0, 2), [credit.title, ordinal(2)]);
      check(d.querySelectorAll('input')[2]); button(d, c('review')).click();
      const confirmation = d.querySelector('.dlg-choice-label').textContent;
      tc.diagnostic(`${locale}: list=${labels[2]}, confirmation=${confirmation}, expected=${ordinal(3)}`);
      if (labels[2] !== ordinal(3) || confirmation !== ordinal(3)) failures.push(locale);
      assert.ok(sent.slice(start).every(s => s.startsWith('GET ')));
    } finally { await close(closed); }
  }
  await setLocale('zh-CN');
  assert.deepEqual(failures, [], 'a service type is never a credit title');
});
