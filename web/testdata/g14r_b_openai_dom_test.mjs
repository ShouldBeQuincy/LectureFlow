// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
// Local synthetic DOM, clock, storage and fetch only. This checks rendered
// semantics and application focus calls, not an AT implementation or Chromium.
import test from 'node:test';
import { readFile } from 'node:fs/promises';
process.argv[2] ||= new URL('../', import.meta.url).href;
const { assert, El, body, doc, dialogs, event, fk, net, sent, settle, until, told, toastsEl, base } = await import('./r7_dom.mjs');
const { setLocale, t } = await import('../i18n.js');
const { providerWaitActions } = await import('../provider_usage.js');
const { mountSettings } = await import('../view_settings.js');
const { codexRiskDialog } = await import('../provider_openai.js');
const { settingsPlanAccounts } = await import('../provider_codex_account.js');
await setLocale('zh-CN');
const fixture = (name) => readFile(new URL(`../testdata/api/${name}.json`, base), 'utf8').then(JSON.parse);
const [seed, ex] = await Promise.all(['v11_settings', 'oai_examples'].map(fixture));
El.prototype.scrollIntoView ??= function () {};
const make = doc.createElement;
doc.createElement = (tag) => { const e = make(tag); if (/^(input|textarea|select)$/i.test(tag)) e.value = ''; return e; };
toastsEl.setAttribute('aria-live', 'polite'); // same live host as index.html
const options = { timeout: 8000 }, ok = (body) => ({ status: 200, body });
const unavailable = () => ({ status: 503, body: { error: { code: 'codexusage.temporary', params: {} } } });
const dialog = () => dialogs.filter(d => d.open && d.isConnected).at(-1);
const focused = () => `${doc.activeElement.isConnected ? '' : 'detached:'}${doc.activeElement.dataset.fkey || doc.activeElement.tagName}`;
const stopDialog = async (p) => { if (dialog()) dialog().dispatchEvent(event('cancel', { cancelable: true })); await p; body.focus(); told(); };
const defer = () => { let finish; const promise = new Promise(resolve => { finish = resolve; }); return { promise, finish }; };
const check = box => { box.checked = true; box.dispatchEvent(event('change')); };
let external = 0;
globalThis.open = () => { external++; throw Error('an external page is outside this test'); };
const auth = { state: 'signed_in', since: '2026-01-01T00:00:00Z', account_label: 'Fixture account A' };
const usage = (percent, extra = {}) => ({ available: true, windows: [{ label: 'Fixture window', used_percent: percent }], ...extra });
const textsByID = (el, attr) => (el.getAttribute(attr) || '').split(/\s+/).filter(Boolean).map(id => doc.getElementById(id)?.textContent || '').join(' ');
// The sources used by these controls (IDREFs, author label, native label,
// button text, title). Not a general implementation of accessible names.
function nameOf(el) {
  return textsByID(el, 'aria-labelledby') || el.getAttribute('aria-label') || el.closest('label')?.textContent || el.textContent || el.getAttribute('title') || '';
}
function description(el) {
  const parts = [];
  for (let p = el, depth = 0; p && depth < 30; p = p.parentNode, depth++) {
    if (p !== el && !['FIELDSET', 'DIALOG'].includes(p.tagName) && !['group', 'dialog', 'alertdialog'].includes(p.getAttribute?.('role'))) continue;
    parts.push(textsByID(p, 'aria-describedby'), textsByID(p, 'aria-details'), p.getAttribute('aria-description') || '');
    if (p !== el) parts.push(textsByID(p, 'aria-labelledby'), p.getAttribute('aria-label') || '');
  }
  return parts.filter(Boolean).join(' ');
}
function signed(id, name) { return { ...structuredClone(ex.providers.codex), id, name, auth: { ...auth, account_label: `${name} account` }, used_by_roles: [] }; }
async function mount(providers, other = () => null) {
  const live = structuredClone(seed);
  live.providers = providers;
  live.experimental = { codex_compat: { ...ex.experimental.codex_compat, acked: providers.every(p => p.experimental_acked) } };
  net.answer = (method, path, data) => {
    const r = other(method, path, data, live);
    if (r) return r;
    if (method !== 'GET') throw Error(`unexpected fixture write ${method} ${path}`);
    if (path === '/api/settings') return ok(live);
    if (path === '/api/provider-types') return ok(ex.provider_types);
    if (path === '/api/onboarding') return ok({ step: 'done', done: true, data: {} });
    const p = providers.find(p => `/api/providers/${p.id}/account` === path);
    return p ? ok({ auth: p.auth, plan_usage: usage(37) }) : { status: 404, body: {} };
  };
  const root = new El('main'); body.append(root);
  const view = mountSettings(root, { resources: () => null, system: () => null, subscribe: () => () => {} }, null);
  await until(() => root.querySelector('.pv-row'), 'settings rows'); await settle(40);
  return { root, live, end() {
    for (const d of dialogs.filter(d => d.open).reverse()) d.dispatchEvent(event('cancel', { bubbles: false, cancelable: false }));
    view.destroy(); root.remove(); body.focus(); told(); assert.equal(external, 0);
  } };
}

await test('G14-3 two accounts: credit opener names distinguish the provider', options, async tc => {
  const rows = [signed('fixture-a', 'Fixture North'), signed('fixture-b', 'Fixture South')];
  const m = await mount(rows);
  try {
    await until(() => rows.every(p => fk(`set:prov:${p.id}:account:credits`)), 'both credit controls');
    const names = rows.map(p => nameOf(fk(`set:prov:${p.id}:account:credits`)));
    const edits = rows.map(p => nameOf(fk(`set:prov:${p.id}:edit`)));
    for (const [i, p] of rows.entries()) {
      assert.ok(fk(`set:prov:${p.id}:account:credits`).closest('.pv-row').textContent.includes(p.name), 'visible row name');
      assert.ok(edits[i].includes(p.name), 'control: neighbouring Edit has its own provider name');
    }
    tc.diagnostic(`credit names=${names.join(' | ')}; Edit names=${edits.join(' | ')}`);
    assert.ok(names[0] !== names[1] && rows.every((p, i) => names[i].includes(p.name) || names[i].includes(p.auth.account_label)), 'a button list must distinguish which account owns the action');
  } finally { m.end(); }
});

await test('G14-5 Codex risk checkbox or its group refers to the actual risk paragraphs', options, async tc => {
  const closed = codexRiskDialog({ textVersion: 'fixture' });
  try {
    const d = dialog(), box = fk('sub:risk:confirm');
    const ps = [1, 2, 3, 4, 5].map(i => t(`provider.openai.risk.p${i}`));
    assert.ok(ps.every(s => d.textContent.includes(s)), 'five real localized paragraphs in the DOM');
    assert.equal(nameOf(box), t('provider.openai.risk.confirm'), 'positive native for/label');
    const ctx = `${nameOf(box)} ${description(box)}`;
    const linked = ps.filter(s => ctx.includes(s)).length;
    tc.diagnostic(`visible=5/5, linked=${linked}/5, native label=true, dialog name=${d.getAttribute('aria-label')}`);
    assert.equal(linked, 5, 'key risk guidance must be associated, not just sibling text');
  } finally { await stopDialog(closed); }
});

await test('G14-6 pending acknowledgement: official alternative reports its actual availability', options, async tc => {
  const gate = defer(), start = sent.length; let switched = 0, waiting = false;
  net.answer = (m, p) => { assert.equal(m, 'POST'); assert.equal(p, '/api/experimental/codex_compat/ack'); waiting = true; return gate.promise; };
  const closed = codexRiskDialog({ textVersion: 'fixture', onUseOfficial: () => switched++ });
  try {
    const d = dialog(), box = fk('sub:risk:confirm'), enable = fk('sub:risk:enable'), official = fk('sub:risk:official'), cancel = fk('sub:risk:cancel');
    check(box); enable.click(); await until(() => waiting, 'the finite fixture acknowledgement in flight');
    assert.ok(enable.disabled && cancel.disabled, 'positive: submit and cancel really disable');
    const nativeDisabled = official.disabled, ariaDisabled = official.getAttribute('aria-disabled');
    const checkboxDisabled = box.disabled, checkboxAria = box.getAttribute('aria-disabled');
    if (!nativeDisabled) { official.focus(); official.click(); }
    const focusedOfficial = doc.activeElement === official, noOp = d.open && switched === 0;
    d.dispatchEvent(event('cancel', { cancelable: true })); assert.ok(d.open, 'Escape waits too');
    gate.finish({ status: 409, body: { error: { code: 'request.bad_param', params: { name: 'text_version' } } } });
    await until(() => !!d.querySelector('[role="alert"]').textContent, 'settled fixture refusal');
    assert.ok(!cancel.disabled && !enable.disabled, 'controls unlocked after the refusal');
    official.click(); assert.equal(await closed, 'official'); assert.equal(switched, 1, 'positive: the same alternative works when no request is pending');
    assert.equal(sent.slice(start).length, 1);
    tc.diagnostic(`pending enable/cancel disabled=true/true, checkbox nativeDisabled=${checkboxDisabled} aria-disabled=${checkboxAria}, official nativeDisabled=${nativeDisabled} aria-disabled=${ariaDisabled} focused=${focusedOfficial} clickNoOp=${noOp}; after refusal works=true`);
    assert.ok(!noOp || nativeDisabled || ariaDisabled === 'true', 'an inoperative alternative must not present as available');
  } finally { gate.finish(unavailable()); if (dialog()) await stopDialog(closed); }
});

for (const mode of ['row-keyboard', 'wait-keyboard', 'row-moved', 'row-pointer']) {
  await test(`G14-7 acknowledgement redraw focus (${mode})`, options, async tc => {
    const p = { ...structuredClone(ex.codex_providers.reack), wait: { waiting_for: 'provider_auth', reason: 'provider_auth' } };
    const gate = defer(), start = sent.length; let acked = false, reloadWaiting = false;
    const m = await mount([p], (method, path, data, live) => {
      if (method === 'POST' && path === '/api/experimental/codex_compat/ack') {
        assert.equal(data.text_version, live.experimental.codex_compat.text_version);
        acked = true; live.providers[0] = signed(p.id, 'Fixture unlocked'); live.experimental.codex_compat.acked = true; return { status: 204, body: null };
      }
      if (method === 'GET' && path === '/api/settings' && acked) { reloadWaiting = true; return gate.promise; }
    });
    try {
      const key = `set:prov:codex:${mode.startsWith('wait') ? 'wait:reack' : 'enable'}`;
      const opener = fk(key);
      if (mode.endsWith('pointer')) { const matches = opener.matches.bind(opener); opener.matches = q => q === ':focus-visible' ? false : matches(q); }
      opener.focus(); opener.click();
      // When the source is still present, giving back focus already works.
      fk('sub:risk:cancel').focus(); fk('sub:risk:cancel').click(); await settle(45);
      assert.ok(doc.activeElement === opener && opener.isConnected, 'cancel restores original control');
      opener.click(); check(fk('sub:risk:confirm')); fk('sub:risk:enable').focus(); fk('sub:risk:enable').click();
      await until(() => reloadWaiting, 'post-ack settings reload is pending');
      assert.ok(doc.activeElement === opener && opener.isConnected, 'dialog returned focus before the redraw');
      if (mode.endsWith('moved')) fk('set:prov:add').focus();
      gate.finish(ok(m.live)); await until(() => !fk(key) && !!fk('set:prov:codex:auth:sign_out'), 'replaced, unlocked row');
      const row = fk('set:prov:codex:edit').closest('.pv-row'), inside = row.contains(doc.activeElement) && doc.activeElement.isConnected;
      const moved = doc.activeElement === fk('set:prov:add');
      assert.ok(!opener.isConnected, 'original entry is actually gone');
      const writes = sent.slice(start).filter(s => !s.startsWith('GET '));
      assert.deepEqual(writes, ['POST /api/experimental/codex_compat/ack']);
      tc.diagnostic(`cancel restored=true; after redraw original connected=false; in replacement row=${inside}; active=${focused()}`);
      if (mode.endsWith('moved')) assert.ok(moved, 'a deliberate focus move must survive');
      else if (mode.endsWith('pointer')) assert.ok(!inside, 'no keyboard fallback for pointer activation');
      else assert.ok(inside && !doc.activeElement.disabled, 'keyboard focus belongs on a surviving control in the same provider row');
    } finally { gate.finish(ok(m.live)); m.end(); }
  });
}

await test('G14-7 wait notice passes its keyboard fallback to the replacement action', () => {
  const p = { ...ex.codex_providers.reack, wait: { waiting_for: 'provider_auth' } };
  const fnext = `set:prov:${p.id}:edit`;
  const action = providerWaitActions(p.wait, { provider: p, fnext: [fnext], onReack() {} })[0];
  assert.equal(action.dataset.fnext, fnext);
});

function announced(text) {
  const nodes = ['[role="status"]', '[role="alert"]', '[aria-live="polite"]', '[aria-live="assertive"]'].flatMap(sel => doc.querySelectorAll(sel));
  return nodes.some(n => n.textContent.includes(text) && n.getAttribute('aria-live') !== 'off');
}
for (const transport of [true, false]) {
  await test(`G14-8 manual refresh ${transport ? 'control: HTTP error' : 'business failure in HTTP 200'}`, options, async tc => {
    const p = signed('fixture-refresh', 'Fixture account'), gate = defer(), start = sent.length;
    let refreshing = false;
    net.answer = (m, path) => {
      if (m === 'GET' && path === `/api/providers/${p.id}/account`) return ok({ auth: p.auth, plan_usage: usage(37) });
      assert.equal(m, 'POST'); assert.equal(path, `/api/providers/${p.id}/account/refresh`);
      refreshing = true; return gate.promise;
    };
    const accounts = settingsPlanAccounts(); accounts.sync([p]); const block = accounts.block(p.id); body.append(block);
    const button = () => fk(`set:prov:${p.id}:account:refresh`);
    const expected = t('errors.codexusage.temporary'), stale = t('provider.sub.usage.stale');
    try {
      await until(() => !!block.querySelector('.pu-win-pct'), 'healthy 37% baseline');
      assert.ok(!announced(expected) && !block.textContent.includes(stale));
      button().focus(); button().click(); await until(() => refreshing, 'explicit forced refresh');
      assert.ok(button().getAttribute('aria-disabled') === 'true', 'busy state modelled');
      button().click();
      gate.finish(transport ? unavailable() : ok({ auth: p.auth, plan_usage: usage(37, { stale: true, error: { code: 'codexusage.temporary', params: {} } }) }));
      await until(() => !button().hasAttribute('aria-disabled') && block.textContent.includes(expected), 'completed refresh with the service error');
      assert.ok(block.textContent.includes(stale) && block.textContent.includes('37%'), 'old reading and both warnings are visible');
      assert.equal(sent.slice(start).filter(s => s.startsWith('POST ')).length, 1, 'a repeated click cannot force a second refresh');
      tc.diagnostic(`old 37%=visible, failure/stale=visible, in live region: failure=${announced(expected)}, stale=${announced(stale)}; manual fake POST=1`);
      assert.ok(announced(expected) || announced(stale), 'a user-requested failure must publish a status, not just redraw old data');
    } finally { gate.finish(unavailable()); accounts.clear(); block.remove(); body.focus(); told(); }
  });
}
