// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// Independent review, round 4 (2026-12-02, task/p4-tier), on the DOM stand-in
// of r7_dom.mjs (a <select> answers its selected option and a checkbox its
// checked attribute until set, as in a browser):
//   M  the manual model field's cancel: whatever happened before the focus
//      (a draft or none, a value committed half-way), the shown value, the
//      draft, the unsaved mark and the next save are what they were then;
//   D  the retry dialog sends what its box shows; the back end's refusal is
//      shown in the dialog; unticked, the retry goes through;
//   T  the switch on a model / provider change: one rule for both
//      subscription types (kept only where the new model declares the tier),
//      redrawn, never turned on by itself, never refused by the back end.
// Every check is collected; the run fails at the end listing all.
// web/review_tier_r4_test.go starts it.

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
    if (/^input$/i.test(tag)) {
      let explicitChecked = null;
      Object.defineProperty(e, 'checked', {
        get: () => (explicitChecked !== null ? explicitChecked : 'checked' in e.attrs),
        set: (v) => {
          // the radios of one group exclude each other, as in a browser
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
A.setHandlers({ onError: () => {} });
const ACT = await import(new URL('actions.js', base).href);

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
// the back end's rule (settings.checkRoleCaps): fast_response only where the
// model's catalog entry declares priority
function declares(pid, modelName) {
  const p = live.providers.find((x) => x.id === pid);
  const c = p && Array.isArray(p.catalog) ? p.catalog.find((x) => x.id === modelName) : null;
  return !!(c && Array.isArray(c.service_tiers) && c.service_tiers.some((x) => x && x.id === 'priority'));
}
const writes = [];
function baseRoutes() {
  writes.length = 0;
  routes = {
    'GET /api/settings': () => ({ status: 200, body: live }),
    'GET /api/provider-types': ex.provider_types,
    'GET /api/providers/codex/account': ex.codex_accounts.codex,
    'GET /api/onboarding': { step: 'done', done: true, data: {} },
  };
  for (const r of live.roles) {
    routes[`PUT /api/settings/roles/${r.role}`] = (b) => {
      writes.push({ role: r.role, ...b });
      if (b.params && b.params.fast_response === true && !declares(b.provider_id, b.model)) {
        return { status: 400, body: { error: { code: 'settings.fast_response_unsupported', params: { model: b.model } } } };
      }
      return { status: 200, body: live };
    };
  }
}
globalThis.open = () => null;

const S = await import(new URL('view_settings.js', base).href);
let view = null;
let page = null;
async function mount() {
  page = new El('main');
  body.append(page);
  view = S.mountSettings(page, { resources: () => null, system: () => null, subscribe: () => () => {} }, null);
  await until(() => page.querySelector('.pv-row'), 'the provider rows');
  await settle(60);
  const u = fk('set:roles:undo');
  if (u && !u.hidden) {
    u.click();
    await settle(30);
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
const dirty = (role) => row(role).classList.contains('is-dirty');
const shown = (role) => {
  const sw = fk(`set:role:${role}:fast`);
  return sw ? sw.getAttribute('aria-checked') === 'true' : null;
};
const saveEnabled = () => {
  const b = fk('set:roles:save');
  return !!b && !b.disabled;
};
async function save() {
  const before = writes.length;
  const b = fk('set:roles:save');
  if (!b || b.disabled) return [];
  b.click();
  await until(() => writes.length > before, 'a save');
  await settle(40);
  return writes.slice(before);
}
async function manualField(role) {
  const sel = fk(`set:role:${role}:model`);
  if (sel.tagName === 'SELECT') {
    sel.value = '__manual__';
    sel.dispatchEvent(event('change'));
    await settle(25);
  }
  const f = fk(`set:role:${role}:model`);
  f.focus();
  f.dispatchEvent(event('focus'));
  return f;
}
function typeKeys(f, text, from = '') {
  for (let i = from.length + 1; i <= text.length; i++) {
    f.value = text.slice(0, i);
    f.dispatchEvent(event('input'));
  }
}
async function commitAndAnswer(f, answer) {
  f.dispatchEvent(event('change'));
  await until(() => lastDialog() && /模型不适合处理讲座/.test(lastDialog().getAttribute('aria-label') || ''), 'the risk question');
  const d = lastDialog();
  if (answer === 'esc') d.dispatchEvent(event('cancel', { bubbles: false }));
  else if (answer === 'backdrop') d.dispatchEvent(event('mousedown', { clientX: -10, clientY: -10 }));
  else d.querySelectorAll('button')[answer === 'ok' ? 1 : 0].click();
  await settle(40);
}
const RISK = 'claude-mythos-5-2';

// ---- M. the manual field's cancel ----
for (const how of ['cancel', 'esc', 'backdrop']) {
  // M1: no draft before the focus, typed key by key
  live = settingsWith();
  baseRoutes();
  await mount();
  const saved = live.roles.find((r) => r.role === 'chapters').model;
  let f = await manualField('chapters');
  typeKeys(f, RISK);
  await commitAndAnswer(f, how);
  f = fk('set:role:chapters:model');
  check(f.value === saved, `M1 ${how}: no draft before, typed key by key: the field is back on ${saved} (${f.value})`);
  check(!dirty('chapters') && !saveEnabled(), `M1 ${how}: no unsaved mark, nothing to save`);
  check(doc.activeElement === f, `M1 ${how}: the focus is back on the field`);
  unmount();
}
{
  // M2: a draft before the focus (another field of the role changed)
  live = settingsWith();
  baseRoutes();
  await mount();
  const eff = fk('set:role:chapters:effort');
  eff.value = 'low';
  eff.dispatchEvent(event('change'));
  await settle(25);
  check(dirty('chapters'), 'M2 the effort change is a draft');
  const saved = live.roles.find((r) => r.role === 'chapters').model;
  let f = await manualField('chapters');
  typeKeys(f, RISK);
  await commitAndAnswer(f, 'cancel');
  f = fk('set:role:chapters:model');
  check(f.value === saved, `M2 draft before: the field is back on ${saved} (${f.value})`);
  check(dirty('chapters'), 'M2 the earlier draft is still unsaved');
  const w = (await save()).find((x) => x.role === 'chapters');
  check(!!w && w.model === saved && w.params && w.params.effort === 'low', `M2 the save sends the earlier draft (model ${w && w.model}, effort ${w && w.params && w.params.effort})`);
  unmount();
}
{
  // M3: half of the name committed (blur), back, the rest typed, cancelled
  live = settingsWith();
  baseRoutes();
  await mount();
  let f = await manualField('chapters');
  typeKeys(f, 'claude-myth');
  f.dispatchEvent(event('change'));
  await settle(30);
  check(openDialogs().length === 0, 'M3 a non-risk half name commits without a question');
  f = fk('set:role:chapters:model');
  f.focus();
  f.dispatchEvent(event('focus'));
  typeKeys(f, RISK, 'claude-myth');
  await commitAndAnswer(f, 'cancel');
  f = fk('set:role:chapters:model');
  check(f.value === 'claude-myth', `M3 the field is back on the value before this focus (${f.value})`);
  const w = (await save()).find((x) => x.role === 'chapters');
  check(!!w && w.model === 'claude-myth', `M3 the save sends the value before this focus (${w && w.model})`);
  unmount();
}
{
  // M4: pasted whole, cancelled; then an ordinary name typed and saved
  live = settingsWith();
  baseRoutes();
  await mount();
  const saved = live.roles.find((r) => r.role === 'chapters').model;
  let f = await manualField('chapters');
  f.value = RISK;
  f.dispatchEvent(event('input'));
  await commitAndAnswer(f, 'cancel');
  f = fk('set:role:chapters:model');
  check(f.value === saved && !dirty('chapters'), `M4 pasted, cancelled: back on ${saved}, no unsaved mark (${f.value})`);
  f.focus();
  f.dispatchEvent(event('focus'));
  typeKeys(f, 'gpt-6.1-terra');
  f.dispatchEvent(event('change'));
  await settle(30);
  check(openDialogs().length === 0, 'M4 an ordinary name: no question');
  const w = (await save()).find((x) => x.role === 'chapters');
  check(!!w && w.model === 'gpt-6.1-terra', `M4 then an ordinary name is saved (${w && w.model})`);
  unmount();
}
{
  // M5: confirmed: the risk model is kept and saved
  live = settingsWith();
  baseRoutes();
  await mount();
  let f = await manualField('chapters');
  typeKeys(f, RISK);
  await commitAndAnswer(f, 'ok');
  f = fk('set:role:chapters:model');
  check(f.value === RISK, `M5 confirmed: the field keeps ${RISK} (${f.value})`);
  const w = (await save()).find((x) => x.role === 'chapters');
  check(!!w && w.model === RISK, `M5 confirmed: saved (${w && w.model})`);
  unmount();
}

{
  // M6: the manual field already drawn; another field of the role changed
  // afterwards without a redraw (the effort select); then the risk name typed
  // and cancelled: the later change is part of "before the focus" and stays
  live = settingsWith();
  baseRoutes();
  await mount();
  const saved = live.roles.find((r) => r.role === 'chapters').model;
  let f = await manualField('chapters');
  f.blur();
  const eff = fk('set:role:chapters:effort');
  eff.value = 'low';
  eff.dispatchEvent(event('change'));
  await settle(25);
  f = fk('set:role:chapters:model');
  f.focus();
  f.dispatchEvent(event('focus'));
  typeKeys(f, RISK);
  await commitAndAnswer(f, 'cancel');
  f = fk('set:role:chapters:model');
  check(f.value === saved && dirty('chapters'), `M6 back on ${saved} with the effort change still unsaved (${f.value}, dirty ${dirty('chapters')})`);
  const w = (await save()).find((x) => x.role === 'chapters');
  check(!!w && w.model === saved && w.params && w.params.effort === 'low', `M6 the save keeps the effort change made after the field was drawn (model ${w && w.model}, effort ${w && w.params && w.params.effort})`);
  unmount();
}

// ---- D. the retry dialog sends what it shows ----
{
  const codex = clone(ex.providers.codex);
  codex.catalog.find((c) => c.id === 'gpt-6.2-sol').service_tiers = [];
  const providers = [codex];
  const role = { role: 'translate', configured: true, provider_id: 'codex', model: 'gpt-6.2-sol', temperature: 0.3, thinking: 'off' };
  const snapModel = { provider_id: 'codex', provider_name: 'Codex', model: 'gpt-6.2-sol', params: { fast_response: true } };
  const lec = { id: 'L7', title: 'L', stages: [{ stage: 'translate', status: 'failed', model: snapModel }] };
  const posts = [];
  const refusal = { error: { code: 'settings.fast_response_unsupported', params: { model: 'gpt-6.2-sol' } } };
  routes = {
    'POST /api/lectures/L7/stages/translate/retry': (b) => {
      posts.push(b);
      return b.manual && b.manual.fast_response ? { status: 400, body: refusal } : { status: 200, body: { id: 'L7' } };
    },
  };
  const before = openDialogs().length;
  const run = ACT.retryModelDialog({ lec, stage: 'translate', st: lec.stages[0], diff: null, settings: { providers, roles: [role] } });
  const d = lastDialog();
  const radio = d.querySelectorAll('input').find((i) => i.getAttribute('type') === 'radio' && i.value === 'manual');
  radio.checked = true;
  radio.dispatchEvent(event('change'));
  const box = d.querySelectorAll('input').find((i) => i.getAttribute('type') === 'checkbox');
  check(box.checked && !box.disabled, `D1 stale snapshot: the box shows ticked and can be changed (checked ${box.checked} disabled ${box.disabled})`);
  d.querySelector('form').dispatchEvent(event('submit'));
  await until(() => posts.length === 1, 'D1 sent');
  await settle(40);
  check(posts[0].manual && posts[0].manual.fast_response === true, 'D1 ticked: fast_response sent');
  const err = d.querySelectorAll('p').find((p) => p.className === 'dlg-field-error');
  const want = t('errors.settings.fast_response_unsupported', { model: 'gpt-6.2-sol' });
  check(d.open && err && err.textContent === want, `D1 the refusal is shown in the dialog (${err && err.textContent})`);
  box.checked = false;
  box.dispatchEvent(event('change'));
  d.querySelector('form').dispatchEvent(event('submit'));
  await until(() => posts.length === 2, 'D2 sent');
  await settle(40);
  check(!('fast_response' in (posts[1].manual || {})), 'D2 unticked: no fast_response sent');
  check(!d.open || !d.isConnected, 'D2 unticked: the retry went through and the dialog closed');
  await run.catch(() => null);
  while (openDialogs().length > before) {
    lastDialog().dispatchEvent(event('cancel', { bubbles: false }));
    await settle(10);
  }
}

// ---- T. one rule for a model / provider change ----
const extra = [
  { id: 'r4-none', service_tiers: [] },
  { id: 'r4-unknown' },
  { id: 'r4-yes', service_tiers: [{ id: 'priority', description: '1.5x speed' }] },
];
function settingsT() {
  const s = settingsWith();
  for (const pid of ['codex', 'chatgpt-signed-in']) {
    const p = s.providers.find((x) => x.id === pid);
    p.catalog.push(...clone(extra));
    p.models.push(...extra.map((c) => c.id));
  }
  return s;
}
const table = [];
for (const [role, kind] of [['chapters', 'codex_compat'], ['summary', 'chatgpt_plan']]) {
  for (const [target, wantOn, label] of [['r4-yes', true, 'declares'], ['r4-none', false, 'does not declare'], ['r4-unknown', false, 'catalog unknown'], ['typed-by-hand', false, 'typed by hand']]) {
    live = settingsT();
    baseRoutes();
    await mount();
    fk(`set:role:${role}:fast`).click();
    await settle(20);
    if (target === 'typed-by-hand') {
      const f = await manualField(role);
      typeKeys(f, 'gpt-typed-by-hand');
      f.dispatchEvent(event('change'));
      await settle(30);
    } else {
      const sel = fk(`set:role:${role}:model`);
      sel.value = target;
      sel.dispatchEvent(event('change'));
      await settle(30);
    }
    const s = shown(role);
    const hintOk = target === 'r4-yes' ? row(role).textContent.includes(t('provider.sub.fast.speed', { speed: '1.5' })) : !row(role).textContent.includes(t('provider.sub.fast.speed', { speed: '2' }));
    const w = (await save()).find((x) => x.role === role);
    const refused = writes.length > 0 && !!w && w.params && w.params.fast_response === true && !declares(w.provider_id, w.model);
    table.push(`${kind} on → model that ${label}: shown ${s}, sent ${w ? w.params.fast_response : 'nothing'}, refused ${refused}`);
    check(s === wantOn, `T ${kind}: on, then a model that ${label}: shown ${s}, want ${wantOn}`);
    check(hintOk, `T ${kind}: the switch text follows the model that ${label}`);
    check(!w || w.params.fast_response === s, `T ${kind}: shown is sent (${label})`);
    check(!refused, `T ${kind}: the save is not refused (${label})`);
    unmount();
  }
  // never on by itself: off, then a model that declares the tier, then another provider
  live = settingsT();
  baseRoutes();
  await mount();
  const sel = fk(`set:role:${role}:model`);
  sel.value = 'r4-yes';
  sel.dispatchEvent(event('change'));
  await settle(30);
  check(shown(role) === false, `T ${kind}: off stays off on a model that declares the tier`);
  unmount();
}
{
  // provider changes: on, to a provider listing the same model with / without the tier, and to an API-key provider
  for (const [toProv, tiers, wantOn] of [['chatgpt-signed-in', true, true], ['chatgpt-signed-in', false, false], ['deepseek', null, null]]) {
    live = settingsT();
    if (tiers === false) live.providers.find((p) => p.id === 'chatgpt-signed-in').catalog.find((c) => c.id === 'gpt-6.2-sol').service_tiers = [];
    baseRoutes();
    await mount();
    fk('set:role:chapters:fast').click();
    await settle(20);
    const prov = fk('set:role:chapters:provider');
    prov.value = toProv;
    prov.dispatchEvent(event('change'));
    await settle(30);
    const s = shown('chapters');
    table.push(`codex_compat on → provider ${toProv}${tiers === false ? ' (model without the tier)' : ''}: shown ${s}`);
    check(s === wantOn, `T provider change to ${toProv}${tiers === false ? ' (model without the tier)' : ''}: shown ${s}, want ${wantOn}`);
    unmount();
  }
}
for (const line of table) note(`TABLE ${line}`);

if (failures.length) {
  console.log(`review round-4: ${failures.length} failed:\n - ${failures.join('\n - ')}`);
  process.exit(1);
}
console.log('review round-4 checks: ok');
process.exit(0);
