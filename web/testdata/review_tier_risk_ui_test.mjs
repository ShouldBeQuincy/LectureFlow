// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// Independent review (2026-12-01, task/p4-tier): the settings page's
// "快速回应" switch and the Daybreak / Mythos confirmation on the settings
// page and in the retry dialog, on the DOM stand-in of r7_dom.mjs (as
// oai_settings_test.mjs). Every check is collected; the run fails at the end
// when one failed, listing all. Lines starting with NOTE are observations.
// web/review_tier_risk_test.go starts it with the web directory as a file:
// URL.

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
    if (/^(input|textarea|select)$/i.test(tag)) e.value = '';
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
const { effortLabel } = await import(new URL('provider_sub.js', base).href);

const ex = JSON.parse(await readFile(new URL('../testdata/api/oai_examples.json', base), 'utf8'));
const v11 = JSON.parse(await readFile(new URL('../testdata/api/v11_settings.json', base), 'utf8'));
const clone = (x) => JSON.parse(JSON.stringify(x));

const failures = [];
const check = (cond, label) => {
  if (!cond) failures.push(label);
  console.log(`${cond ? 'ok  ' : 'FAIL'} ${label}`);
};
const note = (label) => console.log(`NOTE ${label}`);

const calls = [];
let routes = {};
net.answer = async (method, url, b) => {
  const path = url.split('?')[0];
  calls.push({ method, path, body: b });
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
function baseRoutes() {
  writes.length = 0;
  routes = {
    'GET /api/settings': () => ({ status: 200, body: live }),
    'GET /api/provider-types': ex.provider_types,
    'GET /api/providers/codex/account': ex.codex_accounts.codex,
    'GET /api/onboarding': { step: 'done', done: true, data: {} },
  };
  for (const r of live.roles) routes[`PUT /api/settings/roles/${r.role}`] = (b) => (writes.push({ role: r.role, ...b }), { status: 200, body: live });
}
globalThis.open = () => null;

const S = await import(new URL('view_settings.js', base).href);
async function mount() {
  const page = new El('main');
  body.append(page);
  const view = S.mountSettings(page, { resources: () => null, system: () => null, subscribe: () => () => {} }, null);
  await until(() => page.querySelector('.pv-row'), 'the provider rows');
  await settle(60);
  await fresh();
  return {
    page,
    end() {
      for (const d of dialogs.filter((x) => x.open)) d.dispatchEvent(event('cancel', { bubbles: false }));
      view.destroy();
      page.remove();
      told();
    },
  };
}
// drafts are kept for the page session (view_settings.js): each scenario
// starts from the saved settings
async function fresh() {
  const u = fk('set:roles:undo');
  if (u && !u.hidden) {
    u.click();
    await settle(30);
  }
}
const openDialogs = () => dialogs.filter((d) => d.open && d.isConnected);
const lastDialog = () => openDialogs().at(-1) || null;
const row = (page, role) => page.querySelector(`.rl-row[data-role="${role}"]`);
const DAYBREAK = 'gpt-daybreak-blue-latest';
const withRisk = (p) => {
  p.models.push(DAYBREAK);
  p.catalog.push({ id: DAYBREAK, display_name: 'Daybreak Blue', model_specialty: 'cyber', service_tiers: [] });
};

// ---- 1. the fast switch on the settings page: shown state, second click, what is saved ----
{
  live = settingsWith();
  baseRoutes();
  const m = await mount();
  let sw = fk('set:role:chapters:fast');
  check(!!sw, 'S1 chapters (codex, gpt-6.2-sol lists priority): the switch is there');
  check(sw && sw.getAttribute('aria-checked') === 'false' && !sw.disabled, 'S1 starts off and enabled');
  check(row(m.page, 'chapters').textContent.includes(t('provider.sub.fast.speed', { speed: '2' })), 'S1 the 2x text from the catalog');
  check(!!fk('set:role:summary:fast'), 'S1 summary (chatgpt_plan) has the switch too');
  sw.click();
  await settle(20);
  sw = fk('set:role:chapters:fast');
  check(sw.getAttribute('aria-checked') === 'true', `S1 one click shows the switch on (aria-checked=${sw.getAttribute('aria-checked')}, text "${sw.textContent}")`);
  sw.click();
  await settle(20);
  sw = fk('set:role:chapters:fast');
  check(sw.getAttribute('aria-checked') === 'false', `S1 a second click shows it off again (aria-checked=${sw.getAttribute('aria-checked')})`);
  check(!row(m.page, 'chapters').classList.contains('is-dirty'), 'S1 reverting the switch clears the unsaved mark');
  // a temperature-free edit elsewhere would be the usual way to get here; the save button is enabled when the row is dirty
  const save = fk('set:roles:save');
  check(!save || save.disabled, 'S1 reverting the switch leaves nothing to save');
  if (save && !save.disabled) {
    save.click();
    await until(() => writes.length > 0, 'saved');
    const w = writes.find((x) => x.role === 'chapters');
    check(!w || w.params.fast_response !== true, `S1 after on+off the saved switch is off (sent fast_response=${w && w.params.fast_response}, shown aria-checked=${sw.getAttribute('aria-checked')})`);
  } else note('S1 the save button stayed disabled after two clicks');
  m.end();
}

// ---- 2. availability texts: 1.5x, no number, old cache, no tier, API key ----
{
  live = settingsWith();
  const codex = live.providers.find((p) => p.id === 'codex');
  codex.catalog.push({ id: 'gpt-nonum', service_tiers: [{ id: 'priority', description: 'faster, increased usage' }] });
  codex.catalog.push({ id: 'gpt-oldcache' });
  codex.catalog.push({ id: 'gpt-none', service_tiers: [] });
  codex.catalog.push({ id: 'gpt-ultra', service_tiers: [{ id: 'ultrafast', description: '5x speed' }] });
  codex.models.push('gpt-nonum', 'gpt-oldcache', 'gpt-none', 'gpt-ultra');
  baseRoutes();
  const m = await mount();
  const pick = async (model) => {
    const sel = fk('set:role:chapters:model');
    sel.value = model;
    sel.dispatchEvent(event('change'));
    await settle(20);
    return fk('set:role:chapters:fast');
  };
  let sw = await pick('gpt-6.1-terra');
  check(sw && !sw.disabled && row(m.page, 'chapters').textContent.includes(t('provider.sub.fast.speed', { speed: '1.5' })), 'S2 1.5x model: enabled, 1.5倍');
  sw = await pick('gpt-nonum');
  check(sw && !sw.disabled && row(m.page, 'chapters').textContent.includes(t('provider.sub.fast.no_speed')), 'S2 no number: enabled, 回应更快');
  sw = await pick('gpt-oldcache');
  check(sw && sw.disabled && row(m.page, 'chapters').textContent.includes(t('provider.sub.fast.refresh')), 'S2 old cache: disabled, refresh hint');
  sw = await pick('gpt-none');
  check(sw && sw.disabled && row(m.page, 'chapters').textContent.includes(t('provider.sub.fast.unsupported')), 'S2 [] : disabled, unsupported');
  sw = await pick('gpt-ultra');
  check(sw && sw.disabled, 'S2 ultrafast only: disabled');
  check(!fk('set:role:translate:fast'), 'S2 an API-key role has no switch');
  m.end();
}

// ---- 2b. chatgpt_plan (effort not per model): a model change redraws the switch ----
{
  live = settingsWith();
  baseRoutes();
  const m = await mount();
  check(row(m.page, 'summary').textContent.includes(t('provider.sub.fast.speed', { speed: '2' })), 'S2b summary on gpt-6.2-sol: 2倍');
  const sel = fk('set:role:summary:model');
  sel.value = 'gpt-6.2-astra';
  sel.dispatchEvent(event('change'));
  await settle(20);
  const txt = row(m.page, 'summary').textContent;
  check(txt.includes(t('provider.sub.fast.speed', { speed: '1.5' })) && !txt.includes(t('provider.sub.fast.speed', { speed: '2' })),
    `S2b after choosing gpt-6.2-astra (1.5x) the switch text follows (shows 1.5倍: ${txt.includes(t('provider.sub.fast.speed', { speed: '1.5' }))}, still 2倍: ${txt.includes(t('provider.sub.fast.speed', { speed: '2' }))})`);
  m.end();
}

// ---- 3. stored on, the catalog no longer lists the tier ----
{
  live = settingsWith();
  const codex = live.providers.find((p) => p.id === 'codex');
  codex.catalog.find((c) => c.id === 'gpt-6.2-sol').service_tiers = [];
  live.roles.find((r) => r.role === 'chapters').fast_response = true;
  baseRoutes();
  const m = await mount();
  const sw = fk('set:role:chapters:fast');
  note(`S3 stored fast_response=true, catalog without priority: switch aria-checked=${sw && sw.getAttribute('aria-checked')} disabled=${sw && sw.disabled}; row text has unsupported hint=${row(m.page, 'chapters').textContent.includes(t('provider.sub.fast.unsupported'))}`);
  check(sw && sw.getAttribute('aria-checked') === 'true' && !sw.disabled, 'S3 stale enabled switch remains visibly on and can be turned off');
  check(row(m.page, 'chapters').textContent.includes(t('provider.sub.fast.unsupported')), 'S3 stale tier explains why it is unavailable');
  sw.click();
  await settle(20);
  check(fk('set:role:chapters:fast').getAttribute('aria-checked') === 'false', 'S3 user can turn off the stale switch');
  const save = fk('set:roles:save');
  check(save && !save.disabled, 'S3 turning off the stale switch enables saving');
  if (save && !save.disabled) {
    save.click();
    await until(() => writes.some((w) => w.role === 'chapters'), 'S3 saved');
    check(writes.find((w) => w.role === 'chapters').params.fast_response === false, 'S3 the saved value is off');
  }
  m.end();
}

// ---- 4. the settings select: Esc, the backdrop, focus, no dirty mark, not remembered ----
{
  live = settingsWith();
  withRisk(live.providers.find((p) => p.id === 'codex'));
  baseRoutes();
  const m = await mount();
  const before = live.roles.find((r) => r.role === 'chapters').model;
  let sel = fk('set:role:chapters:model');
  const opts = sel.querySelectorAll('option').map((o) => o.value);
  check(opts.indexOf(DAYBREAK) === opts.length - 2, `S4 Daybreak listed last before "手动输入" (${opts.join(',')})`);
  for (const how of ['esc', 'backdrop', 'cancel']) {
    sel = fk('set:role:chapters:model');
    sel.focus();
    sel.value = DAYBREAK;
    sel.dispatchEvent(event('change'));
    await until(() => lastDialog()?.getAttribute('aria-label') === t('model_risk.daybreak.title'), `S4 ${how}: the Daybreak question`);
    const dlg = lastDialog();
    const btns = dlg.querySelectorAll('button');
    check(btns[0].textContent === t('model_risk.daybreak.cancel') && 'autofocus' in btns[0].attrs && !('autofocus' in btns[1].attrs), `S4 ${how}: "改用其他模型" first with the initial focus`);
    check(dlg.textContent.includes(t('model_risk.daybreak.p1')) && dlg.textContent.includes(t('model_risk.daybreak.p2')), `S4 ${how}: both paragraphs`);
    if (how === 'esc') dlg.dispatchEvent(event('cancel', { bubbles: false }));
    else if (how === 'backdrop') dlg.dispatchEvent(event('mousedown', { clientX: -10, clientY: -10 }));
    else btns[0].click();
    await settle(30);
    const now = fk('set:role:chapters:model');
    check(!dlg.open, `S4 ${how}: the question closed`);
    check(now.value === before, `S4 ${how}: the select is back on ${before} (${now.value})`);
    check(!row(m.page, 'chapters').classList.contains('is-dirty'), `S4 ${how}: no unsaved mark`);
    check(doc.activeElement === now, `S4 ${how}: the focus is back on the model select`);
  }
  check(writes.length === 0, 'S4 nothing saved');
  // confirmed once: the note; an ordinary model again; Daybreak again asks again
  sel = fk('set:role:chapters:model');
  sel.value = DAYBREAK;
  sel.dispatchEvent(event('change'));
  await until(() => lastDialog()?.getAttribute('aria-label') === t('model_risk.daybreak.title'), 'S4 the question');
  lastDialog().querySelectorAll('button')[1].click();
  await until(() => row(m.page, 'chapters')?.textContent.includes(t('model_risk.daybreak.note')), 'S4 the note');
  sel = fk('set:role:chapters:model');
  sel.value = 'gpt-6.1-terra';
  sel.dispatchEvent(event('change'));
  await settle(20);
  sel = fk('set:role:chapters:model');
  sel.value = DAYBREAK;
  sel.dispatchEvent(event('change'));
  await settle(30);
  check(lastDialog()?.getAttribute('aria-label') === t('model_risk.daybreak.title'), 'S4 a confirmation is for that one choice: asked again');
  m.end();
}

// ---- 5. typed by hand: cancel leaves no draft, no unsaved mark ----
{
  live = settingsWith();
  baseRoutes();
  const m = await mount();
  const before = live.roles.find((r) => r.role === 'chapters').model;
  const mode = fk('set:role:chapters:model');
  mode.value = '__manual__';
  mode.dispatchEvent(event('change'));
  await settle(20);
  let typed = fk('set:role:chapters:model');
  typed.dispatchEvent(event('focus'));
  typed.value = 'claude-mythos-5-2';
  typed.dispatchEvent(event('input'));
  typed.dispatchEvent(event('change'));
  await until(() => lastDialog()?.getAttribute('aria-label') === t('model_risk.mythos.title'), 'S5 the Mythos question');
  const dlg = lastDialog();
  check(['p1', 'p2', 'p3'].every((k) => dlg.textContent.includes(t(`model_risk.mythos.${k}`))), 'S5 the three paragraphs');
  dlg.dispatchEvent(event('cancel', { bubbles: false }));
  await settle(30);
  typed = fk('set:role:chapters:model');
  check(typed.value === before, `S5 the field is back on ${before} (${typed.value})`);
  check(doc.activeElement === typed, 'S5 cancelling returns focus to the manual model field');
  check(!row(m.page, 'chapters').classList.contains('is-dirty'), 'S5 no unsaved mark after the cancel');
  const save = fk('set:roles:save');
  check(!save || save.disabled, 'S5 nothing to save after the cancel');
  m.end();
}

// ---- 6. the provider changes: a risk model is not carried over, nothing risky is picked ----
{
  live = settingsWith();
  withRisk(live.providers.find((p) => p.id === 'codex'));
  withRisk(live.providers.find((p) => p.id === 'chatgpt-signed-in'));
  live.roles.find((r) => r.role === 'chapters').model = DAYBREAK; // saved before the notice existed
  baseRoutes();
  const m = await mount();
  check(row(m.page, 'chapters').textContent.includes(t('model_risk.daybreak.note')), 'S6 the saved Daybreak role shows the note');
  check(openDialogs().length === 0, 'S6 no question for a saved choice');
  const prov = fk('set:role:chapters:provider');
  prov.value = 'chatgpt-signed-in';
  prov.dispatchEvent(event('change'));
  await settle(30);
  const sel = fk('set:role:chapters:model');
  check(sel && sel.tagName === 'SELECT', 'S6 the model list of the new provider');
  const selected = sel.querySelectorAll('option').find((o) => 'selected' in o.attrs);
  check(!selected || selected.value === '', `S6 no model picked for the new provider (selected ${selected && selected.value})`);
  check(!row(m.page, 'chapters').textContent.includes(t('model_risk.daybreak.note')), 'S6 the note is gone with the model');
  check(openDialogs().length === 0, 'S6 the provider change asked nothing');
  m.end();
}

check(effortLabel('max') === t('provider.sub.effort.level.max'), 'known highest effort uses its label');
check(effortLabel('future-level') === 'future-level', 'unrecognized catalog efforts keep their own name');

// ---- 7. the retry dialog: Enter on a typed risk model asks once ----
{
  const providers = [clone(ex.providers.codex), { id: 'ds', name: 'DeepSeek', type: 'openai', base_url: 'https://api.deepseek.com', key_hint: 'sk-…abcd', models: ['deepseek-chat'] }];
  withRisk(providers[0]);
  const role = { role: 'translate', configured: true, provider_id: 'codex', model: 'gpt-6.2-sol', temperature: 0.3, thinking: 'off' };
  const lec = { id: 'L1', title: 'L', stages: [{ stage: 'translate', status: 'failed', model: { provider_id: 'codex', provider_name: 'Codex', model: 'gpt-6.2-sol' } }] };
  const posts = [];
  routes = { 'POST /api/lectures/L1/stages/translate/retry': (b) => (posts.push(b), { status: 200, body: { id: 'L1' } }) };
  const before = openDialogs().length;
  const run = ACT.retryModelDialog({ lec, stage: 'translate', st: lec.stages[0], diff: null, settings: { providers, roles: [role] } });
  const d = lastDialog();
  const radio = d.querySelectorAll('input').find((i) => i.getAttribute('type') === 'radio' && i.value === 'manual');
  radio.checked = true;
  radio.dispatchEvent(event('change'));
  // the stand-in's <select> has no value of its own: name the provider as a browser would show it
  const prov0 = d.querySelectorAll('select').find((s) => s.getAttribute('aria-label') === t('common.model_choice.f_provider'));
  prov0.value = 'codex';
  prov0.dispatchEvent(event('change'));
  const model = d.querySelectorAll('input').find((i) => i.getAttribute('aria-label') === t('common.model_choice.f_model'));
  const fast = d.querySelectorAll('input').find((i) => i.getAttribute('type') === 'checkbox');
  check(!!fast && !fast.closest('.dlg-field').hidden, 'S7 the fast checkbox is offered for Codex');
  fast.checked = true;
  model.value = DAYBREAK;
  model.dispatchEvent(event('input'));
  // a browser commits the value (change) and submits the form on Enter
  model.dispatchEvent(event('change'));
  d.querySelector('form').dispatchEvent(event('submit'));
  await settle(40);
  const risk = openDialogs().filter((x) => x.getAttribute('aria-label') === t('model_risk.daybreak.title'));
  check(risk.length === 1, `S7 Enter on a typed Daybreak model asks once (${risk.length} questions open)`);
  for (const q of [...risk].reverse()) q.dispatchEvent(event('cancel', { bubbles: false }));
  await settle(40);
  check(model.value === 'gpt-6.2-sol', `S7 cancelled: the field is back (${model.value})`);
  check(posts.length === 0, 'S7 cancelled: nothing sent');
  check(!fast.disabled && fast.checked, 'S7 cancelling restores the capability and selection for the accepted model');
  // Committing an unsupported model turns the choice off even if the next one supports it.
  model.value = 'model-without-priority';
  model.dispatchEvent(event('input'));
  model.dispatchEvent(event('change'));
  check(!fast.checked && fast.disabled, 'S7 the committed model cannot use fast response');
  model.value = 'gpt-6.1-terra';
  model.dispatchEvent(event('input'));
  check(!fast.checked && !fast.disabled, 'S7 a supported model does not restore a discarded choice');
  fast.checked = true;
  model.value = 'gpt-6.';
  model.dispatchEvent(event('input'));
  check(!fast.checked && fast.disabled, 'S7 an unfinished model name cannot request fast response');
  model.value = 'gpt-6.2-sol';
  model.dispatchEvent(event('input'));
  check(fast.checked && !fast.disabled, 'S7 input keeps fast response on another supported model');
  model.dispatchEvent(event('change'));
  check(fast.checked && !fast.disabled, 'S7 committing a supported model keeps fast response');
  model.value = DAYBREAK;
  model.dispatchEvent(event('input'));
  check(fast.disabled && !fast.checked, 'S7 a model without the tier: the box off and disabled');
  // provider change with a risk model in the field: emptied
  const prov = d.querySelectorAll('select').find((s) => s.getAttribute('aria-label') === t('common.model_choice.f_provider'));
  prov.value = 'ds';
  prov.dispatchEvent(event('change'));
  check(model.value === '', `S7 another provider: the risk model is not kept (${model.value})`);
  check(fast.closest('.dlg-field').hidden, 'S7 an API-key provider: no fast box');
  prov.value = 'codex';
  prov.dispatchEvent(event('change'));
  model.value = 'gpt-6.1-terra';
  model.dispatchEvent(event('input'));
  model.dispatchEvent(event('change'));
  await settle(20);
  check(!fast.checked && !fast.disabled, 'S7 a supported model does not switch fast response on');
  fast.checked = true;
  model.value = 'gpt-6.2-sol';
  model.dispatchEvent(event('input'));
  model.dispatchEvent(event('change'));
  d.querySelector('form').dispatchEvent(event('submit'));
  await until(() => posts.length === 1, 'S7 the retry sent');
  const sentModel = posts[0] && (posts[0].model || posts[0].manual || posts[0]);
  note(`S7 retry body: ${JSON.stringify(posts[0])}`);
  check(JSON.stringify(posts[0]).includes('"fast_response":true'), 'S7 the checked box is sent for a model with the tier');
  await run.catch(() => null);
  while (openDialogs().length > before) {
    lastDialog().dispatchEvent(event('cancel', { bubbles: false }));
    await settle(10);
  }
  void sentModel;
}

if (failures.length) {
  console.log(`review tier/risk UI: ${failures.length} failed:\n - ${failures.join('\n - ')}`);
  process.exit(1);
}
console.log('review tier/risk UI checks: ok');
process.exit(0);
