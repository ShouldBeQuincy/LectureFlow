// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// Independent review, round 3 (2026-12-01, task/p4-tier): the "快速回应"
// switch under adversarial use — what the page shows must be what a save
// sends, at every step — and the confirmation's cancel when the risk model
// name is typed one key at a time; the retry dialog's box for a snapshot
// whose model no longer declares the tier. DOM stand-in of r7_dom.mjs.
// Every check is collected; the run fails at the end listing all.
// web/review_tier_switch_r3_test.go starts it.

import { El, body, doc, dialogs, event, settle, until, fk, net, told, base } from './r7_dom.mjs';
import { readFile } from 'node:fs/promises';

process.on('unhandledRejection', (e) => {
  console.error('unhandled rejection:', e && e.stack ? e.stack : String(e));
  process.exit(1);
});
El.prototype.scrollIntoView ??= function () {};
{
  const createElement = doc.createElement;
  doc.createElement = (tag) => {
    const e = createElement(tag);
    if (/^(input|textarea)$/i.test(tag)) e.value = '';
    // a checkbox is checked from its attribute until set, as in a browser
    if (/^input$/i.test(tag)) {
      let explicitChecked = null;
      Object.defineProperty(e, 'checked', {
        get() {
          return explicitChecked !== null ? explicitChecked : 'checked' in e.attrs;
        },
        set(v) {
          if (v && e.getAttribute('type') === 'radio') {
            for (const peer of body.querySelectorAll('input')) {
              if (peer !== e && peer.getAttribute('type') === 'radio' && peer.getAttribute('name') === e.getAttribute('name')) peer.checked = false;
            }
          }
          explicitChecked = !!v;
        },
        configurable: true,
      });
    }
    // a <select> answers its selected option's value until one is set, as a browser does
    if (/^select$/i.test(tag)) {
      let explicit = null;
      Object.defineProperty(e, 'value', {
        get() {
          if (explicit !== null) return explicit;
          const opts = e.querySelectorAll('option');
          const o = opts.find((x) => 'selected' in x.attrs) || opts[0];
          return o ? String(o.value ?? '') : '';
        },
        set(v) {
          explicit = String(v);
        },
        configurable: true,
      });
    }
    return e;
  };
}
import { useTestCatalogs } from './oai_test_catalogs.mjs';
useTestCatalogs(base, ['oai-t7b-account']);
const I = await import(new URL('i18n.js', base).href);
await I.setLocale('zh-CN');
const t = I.t;
const D = await import(new URL('dom.js', base).href);
const A = await import(new URL('api.js', base).href);
A.setHandlers({ onError: (e) => D.toast(e.message, 'error') });
const ACT = await import(new URL('actions.js', base).href);
const U = await import(new URL('util.js', base).href);

const ex = JSON.parse(await readFile(new URL('../testdata/api/oai_examples.json', base), 'utf8'));
const v11 = JSON.parse(await readFile(new URL('../testdata/api/v11_settings.json', base), 'utf8'));
const clone = (x) => JSON.parse(JSON.stringify(x));

const failures = [];
const check = (cond, label) => {
  if (!cond) failures.push(label);
  console.log(`${cond ? 'ok  ' : 'FAIL'} ${label}`);
};
const note = (label) => console.log(`NOTE ${label}`);

let routes = {};
net.answer = async (method, url, b) => {
  const path = url.split('?')[0];
  let a = routes[`${method} ${path}`];
  if (typeof a === 'function') a = await a(b);
  else if (a !== undefined) a = { status: 200, body: a };
  else a = { status: 404, body: { error: { code: 'api.not_found', params: {} } } };
  return a;
};

let live = null;
function settingsWith() {
  const s = clone(v11);
  s.providers = [...s.providers, clone(ex.providers.signed_in), { ...clone(ex.providers.codex), experimental_acked: true }];
  s.experimental = { codex_compat: clone(ex.experimental.codex_compat) };
  s.public_prices = clone(ex.public_prices);
  s.roles = s.roles.map((r) => {
    const o = ex.roles.find((x) => x.role === r.role);
    return o ? { ...r, ...clone(o) } : r;
  });
  return s;
}
const writes = [];
let failSaves = 0;
function baseRoutes() {
  writes.length = 0;
  failSaves = 0;
  routes = {
    'GET /api/settings': () => ({ status: 200, body: live }),
    'GET /api/provider-types': ex.provider_types,
    'GET /api/providers/codex/account': ex.codex_accounts.codex,
    'GET /api/onboarding': { step: 'done', done: true, data: {} },
  };
  for (const r of live.roles) {
    routes[`PUT /api/settings/roles/${r.role}`] = (b) => {
      writes.push({ role: r.role, ...b });
      if (failSaves > 0) {
        failSaves--;
        return { status: 500, body: { error: { code: 'api.internal', params: {} } } };
      }
      return { status: 200, body: live };
    };
  }
}
globalThis.open = () => null;

const S = await import(new URL('view_settings.js', base).href);
let view = null;
let page = null;
async function mount({ keepDrafts = false } = {}) {
  page = new El('main');
  body.append(page);
  view = S.mountSettings(page, { resources: () => null, system: () => null, subscribe: () => () => {} }, null);
  await until(() => page.querySelector('.pv-row'), 'the provider rows');
  await settle(60);
  if (!keepDrafts) {
    const u = fk('set:roles:undo');
    if (u && !u.hidden) {
      u.click();
      await settle(30);
    }
  }
}
function unmount() {
  for (const d of dialogs.filter((x) => x.open)) d.dispatchEvent(event('cancel', { bubbles: false }));
  view.destroy();
  page.remove();
  told();
}
const openDialogs = () => dialogs.filter((d) => d.open && d.isConnected);
const lastDialog = () => openDialogs().at(-1) || null;
const row = (role) => page.querySelector(`.rl-row[data-role="${role}"]`);
const shown = (role) => {
  const sw = fk(`set:role:${role}:fast`);
  return sw ? sw.getAttribute('aria-checked') === 'true' : null;
};
const click = async (role) => {
  fk(`set:role:${role}:fast`).click();
  await settle(15);
};
const pick = async (role, model) => {
  const sel = fk(`set:role:${role}:model`);
  sel.value = model;
  sel.dispatchEvent(event('change'));
  await settle(25);
};
// saves the roles block and answers what was sent for each role, with what
// the switches showed when the save was pressed
let shownAtSave = {};
async function save() {
  shownAtSave = {};
  for (const r of live.roles) shownAtSave[r.role] = shown(r.role);
  const before = writes.length;
  const b = fk('set:roles:save');
  if (!b || b.disabled) return null;
  b.click();
  await until(() => writes.length > before, 'a save');
  await settle(40);
  const out = {};
  for (const w of writes.slice(before)) out[w.role] = w.params ? w.params.fast_response === true : false;
  return out;
}
// "what is shown is what is sent": the shown switch of role against the saved value
function same(label, role, sent) {
  const s = shownAtSave[role];
  check(sent !== null && sent[role] !== undefined && sent[role] === s, `${label}: shown ${s}, sent ${sent ? sent[role] : 'nothing'}`);
}

// ---- R1. fast clicks: 3 → on, sent on; 4 → back to the saved value, nothing to save ----
{
  live = settingsWith();
  baseRoutes();
  await mount();
  for (let i = 0; i < 3; i++) await click('chapters');
  check(shown('chapters') === true, 'R1 three clicks show on');
  same('R1 three clicks', 'chapters', await save());
  unmount();
  live = settingsWith();
  baseRoutes();
  await mount();
  for (let i = 0; i < 4; i++) await click('chapters');
  check(shown('chapters') === false, 'R1 four clicks show off');
  check(!row('chapters').classList.contains('is-dirty'), 'R1 four clicks: no unsaved mark');
  unmount();
}

// A18, A22b and N4: a stored on value is shown, described and sent on an unrelated edit.
{
  live = settingsWith();
  live.roles.find((r) => r.role === 'chapters').fast_response = true;
  baseRoutes();
  await mount();
  const sw = fk('set:role:chapters:fast');
  check(shown('chapters') === true, 'A18 stored on is shown on the settings page');
  const described = sw.getAttribute('aria-describedby');
  check(!!described && !!page.querySelectorAll('span').find((x) => x.getAttribute('id') === described), 'N4 switch describes its cost and availability');
  const max = fk('set:role:chapters:max_tokens');
  max.value = '2048';
  max.dispatchEvent(event('input'));
  const sent = await save();
  check(sent && sent.chapters === true, 'A22b unrelated save preserves the shown on value');
  unmount();
}

// A22b: a stale on value is still sent instead of silently filtering it.
{
  live = settingsWith();
  live.providers.find((p) => p.id === 'codex').catalog.find((c) => c.id === 'gpt-6.2-sol').service_tiers = [];
  live.roles.find((r) => r.role === 'chapters').fast_response = true;
  baseRoutes();
  await mount();
  const max = fk('set:role:chapters:max_tokens');
  max.value = '2048';
  max.dispatchEvent(event('input'));
  check(shown('chapters') === true, 'A22b stale tier remains visibly on');
  const sent = await save();
  check(sent && sent.chapters === true, 'A22b stale on is submitted for backend validation');
  unmount();
}

// ---- R2. on, then another model: with the tier / without it (codex, per-model effort) ----
{
  live = settingsWith();
  const codex = live.providers.find((p) => p.id === 'codex');
  codex.catalog.push({ id: 'gpt-none', service_tiers: [] });
  codex.models.push('gpt-none');
  baseRoutes();
  await mount();
  await click('chapters');
  await pick('chapters', 'gpt-6.1-terra');
  note(`R2 codex on → gpt-6.1-terra (has the tier): shown ${shown('chapters')}`);
  same('R2 codex on → model with the tier', 'chapters', await save());
  unmount();
  live = settingsWith();
  live.providers.find((p) => p.id === 'codex').catalog.push({ id: 'gpt-none', service_tiers: [] });
  live.providers.find((p) => p.id === 'codex').models.push('gpt-none');
  baseRoutes();
  await mount();
  await click('chapters');
  await pick('chapters', 'gpt-none');
  same('R2 codex on → model without the tier', 'chapters', await save());
  unmount();
}

// ---- R3. on, then another model on chatgpt_plan (effort not per model) ----
{
  live = settingsWith();
  baseRoutes();
  await mount();
  await click('summary');
  check(shown('summary') === true, 'R3 summary on');
  await pick('summary', 'gpt-6.2-astra');
  check(shown('summary') === true, 'A23 chatgpt_plan keeps on when the new model supports it');
  note(`R3 chatgpt_plan on → gpt-6.2-astra (has the tier): shown ${shown('summary')}`);
  check(row('summary').textContent.includes(t('provider.sub.fast.speed', { speed: '1.5' })), 'R3 the switch text follows the new model (1.5倍)');
  same('R3 chatgpt_plan on → another model', 'summary', await save());
  unmount();
}

// ---- R4. on, then another provider ----
{
  live = settingsWith();
  baseRoutes();
  await mount();
  await click('chapters');
  const prov = fk('set:role:chapters:provider');
  prov.value = 'chatgpt-signed-in';
  prov.dispatchEvent(event('change'));
  await settle(25);
  await pick('chapters', 'gpt-6.2-sol');
  check(shown('chapters') === true, 'A24 provider change keeps on when the new provider and model support it');
  same('R4 on → another provider', 'chapters', await save());
  unmount();
}

// A24: a provider without this capability clears the switch on the change.
{
  live = settingsWith();
  baseRoutes();
  await mount();
  await click('chapters');
  const prov = fk('set:role:chapters:provider');
  prov.value = 'deepseek';
  prov.dispatchEvent(event('change'));
  await settle(25);
  check(shown('chapters') === null || shown('chapters') === false, 'A24 unsupported provider cannot inherit on');
  unmount();
}

// A17/A27b: stage cards and retry comparisons use the structured snapshot flag.
{
  const m = { provider_name: 'Codex', model: 'gpt-6.2-sol', params: { fast_response: true } };
  check(U.modelLabel(m).includes(t('common.model.fast_response')), 'A17 stage snapshot shows the fast response label');
  check(!U.modelLabel({ ...m, params: { fast_response: false } }).includes(t('common.model.fast_response')), 'A27b retry comparison only labels an enabled snapshot');
}

// ---- R5. on in one role, an edit in another role, back ----
{
  live = settingsWith();
  baseRoutes();
  await mount();
  await click('chapters');
  await click('summary');
  await click('summary');
  const temp = fk('set:role:translate:temp');
  if (temp) {
    temp.value = '0.5';
    temp.dispatchEvent(event('input'));
    await settle(15);
  }
  check(shown('chapters') === true && shown('summary') === false, `R5 chapters on, summary back off (shown ${shown('chapters')} ${shown('summary')})`);
  const sent = await save();
  same('R5 chapters', 'chapters', sent);
  check(!sent || sent.summary === undefined || sent.summary === false, 'R5 summary not sent on');
  unmount();
}

// ---- R6. two roles on ----
{
  live = settingsWith();
  baseRoutes();
  await mount();
  await click('chapters');
  await click('summary');
  const sent = await save();
  same('R6 two roles: chapters', 'chapters', sent);
  same('R6 two roles: summary', 'summary', sent);
  unmount();
}

// ---- R7. the save fails, then again ----
{
  live = settingsWith();
  baseRoutes();
  await mount();
  await click('chapters');
  failSaves = 1;
  const first = await save();
  check(first && first.chapters === true, 'R7 the failed save sent on');
  check(shown('chapters') === true, `R7 after the failure the switch still shows on (${shown('chapters')})`);
  const second = await save();
  same('R7 the save again', 'chapters', second);
  unmount();
}

// ---- R8. unsaved, the page drawn again (route away and back: drafts are kept for the page session) ----
{
  live = settingsWith();
  baseRoutes();
  await mount();
  await click('chapters');
  unmount();
  await mount({ keepDrafts: true });
  check(shown('chapters') === true, `R8 drawn again: the unsaved on is shown (${shown('chapters')})`);
  same('R8 drawn again then saved', 'chapters', await save());
  unmount();
}

// ---- R9. stale: saved on, the catalog no longer lists the tier ----
{
  live = settingsWith();
  live.providers.find((p) => p.id === 'codex').catalog.find((c) => c.id === 'gpt-6.2-sol').service_tiers = [];
  live.roles.find((r) => r.role === 'chapters').fast_response = true;
  baseRoutes();
  await mount();
  check(shown('chapters') === true, 'R9 stale: shown on');
  const temp = fk('set:role:chapters:temp');
  note(`R9 stale on, another field edited: temperature control ${temp ? (temp.disabled ? 'disabled' : 'enabled') : 'absent'}`);
  await click('chapters');
  same('R9 stale turned off', 'chapters', await save());
  unmount();
}

// ---- R10. typed one key at a time, then cancelled ----
{
  live = settingsWith();
  baseRoutes();
  await mount();
  const saved = live.roles.find((r) => r.role === 'chapters').model;
  const mode = fk('set:role:chapters:model');
  mode.value = '__manual__';
  mode.dispatchEvent(event('change'));
  await settle(25);
  let typed = fk('set:role:chapters:model');
  typed.focus();
  typed.dispatchEvent(event('focus'));
  const name = 'claude-mythos-5-2';
  for (let i = 1; i <= name.length; i++) {
    typed.value = name.slice(0, i);
    typed.dispatchEvent(event('input'));
  }
  typed.dispatchEvent(event('change'));
  await until(() => lastDialog()?.getAttribute('aria-label') === t('model_risk.mythos.title'), 'R10 the Mythos question');
  lastDialog().querySelectorAll('button')[0].click();
  await settle(40);
  typed = fk('set:role:chapters:model');
  check(typed.value === saved, `R10 typed key by key, cancelled: the field is back on ${saved} (${typed.value})`);
  check(!row('chapters').classList.contains('is-dirty'), 'R10 no unsaved mark');
  const sent = await save();
  const w = writes.find((x) => x.role === 'chapters');
  check(!sent || !w || w.model === saved, `R10 a save after the cancel keeps the saved model (sent model ${w ? JSON.stringify(w.model) : 'nothing'})`);
  unmount();
}

// ---- R11. retry dialog: a snapshot asking for the tier on a model that no longer declares it ----
{
  const codex = clone(ex.providers.codex);
  codex.catalog.find((c) => c.id === 'gpt-6.2-sol').service_tiers = [];
  codex.models.push('z-mythos', 'a-ordinary');
  codex.catalog.push({ id: 'z-mythos' }, { id: 'a-ordinary' });
  const providers = [codex];
  const role = { role: 'translate', configured: true, provider_id: 'codex', model: 'gpt-6.2-sol', temperature: 0.3, thinking: 'off' };
  const snapModel = { provider_id: 'codex', provider_name: 'Codex', model: 'gpt-6.2-sol', params: { fast_response: true } };
  const lec = { id: 'L9', title: 'L', stages: [{ stage: 'translate', status: 'failed', model: snapModel }] };
  const posts = [];
  routes = { 'POST /api/lectures/L9/stages/translate/retry': (b) => (posts.push(b), { status: 200, body: { id: 'L9' } }) };
  const before = openDialogs().length;
  const run = ACT.retryModelDialog({ lec, stage: 'translate', st: lec.stages[0], diff: null, settings: { providers, roles: [role] } });
  const d = lastDialog();
  const offered = d.querySelector('datalist').querySelectorAll('option').map((o) => o.value);
  check(offered.indexOf('a-ordinary') < offered.indexOf('z-mythos'), 'B25 retry options put ordinary models before risk models');
  const radio = d.querySelectorAll('input').find((i) => i.getAttribute('type') === 'radio' && i.value === 'manual');
  radio.checked = true;
  radio.dispatchEvent(event('change'));
  const box = d.querySelectorAll('input').find((i) => i.getAttribute('type') === 'checkbox');
  check(!box.closest('.dlg-field').hidden, 'R11 the box is offered (the provider select shows Codex as a browser would)');
  const shownBox = !!box.checked;
  note(`R11 stale snapshot: box checked=${box.checked} disabled=${box.disabled}`);
  d.querySelector('form').dispatchEvent(event('submit'));
  await until(() => posts.length === 1 || openDialogs().length > before + 1, 'R11 sent');
  const sentFast = !!(posts[0] && posts[0].manual && posts[0].manual.fast_response === true);
  check(posts.length === 1 && sentFast === shownBox, `R11 the box shown ${shownBox ? 'checked' : 'unchecked'} is what is sent (sent fast_response=${sentFast})`);
  await run.catch(() => null);
  while (openDialogs().length > before) {
    lastDialog().dispatchEvent(event('cancel', { bubbles: false }));
    await settle(10);
  }
}

if (failures.length) {
  console.log(`review round-3 switch: ${failures.length} failed:\n - ${failures.join('\n - ')}`);
  process.exit(1);
}
console.log('review round-3 switch checks: ok');
process.exit(0);
