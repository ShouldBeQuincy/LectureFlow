// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// Third review of the compact Settings page. These checks render the real
// views on r7_dom.mjs's DOM stand-in and operate their controls; they are
// deliberately not source-text assertions. The separate
// settings_trim_layout_browser.mjs checks the two geometry-only contracts.

import { readFile } from 'node:fs/promises';
import { assert, El, body, doc, dialogs, event, settle, until, fk, net, told, base } from './r7_dom.mjs';

process.on('unhandledRejection', (e) => {
  console.error('unhandled rejection:', e && e.stack ? e.stack : String(e));
  process.exit(1);
});

El.prototype.scrollIntoView ??= function () {};
if (!Object.getOwnPropertyDescriptor(El.prototype, 'parentElement')) {
  Object.defineProperty(El.prototype, 'parentElement', { get() { return this.parentNode instanceof El ? this.parentNode : null; } });
}
const resizeObservers = [];
globalThis.ResizeObserver = class {
  constructor(fn) {
    this.fn = fn;
    this.disconnected = false;
    resizeObservers.push(this);
  }
  observe() {}
  unobserve() {}
  disconnect() { this.disconnected = true; }
};
// Browser form controls start with an empty value. The stand-in keeps values
// as ordinary properties so input/change handlers see what a user entered.
{
  const createElement = doc.createElement;
  doc.createElement = (tag) => {
    const e = createElement(tag);
    if (/^(input|textarea|select)$/i.test(tag)) e.value = '';
    return e;
  };
}

const clone = (x) => JSON.parse(JSON.stringify(x));
const fixture = JSON.parse(await readFile(new URL('../testdata/api/v11_settings.json', base), 'utf8'));
const currentYear = new Date().getFullYear();
const kinds = [
  ['lecture', 'LEC', 'session', true],
  ['tutorial', 'TUT', 'session', true],
  ['seminar', 'SEM', 'session', true],
  ['past_lecture', 'PAST', 'material', true],
  ['material', 'MAT', 'material', true],
  ['lab', 'LAB', 'session', false],
].map(([id, code, group, builtin], order) => ({ id, code, group, builtin, order, name: builtin ? '' : 'Lab' }));

let live = clone(fixture);
let holidayView = { years: { [currentYear]: ['01-01'] }, edited: false, source: 'builtin' };
let componentView = { components: [{ id: 'asr-cuda', state: 'available', kind: 'runtime', version: '1.0', download_bytes: 1000, install_bytes: 2000 }], tasks: [] };
let componentSources = {
  pypi: { mode: 'default' },
  models: { mode: 'default' },
  options: { pypi: [{ id: 'campus', label: 'Campus mirror' }], models: [] },
  suggest_mirror: false,
};
let appSettings = { close_behavior: 'ask', prevent_sleep: true, update_channel: 'stable', download_concurrency: 3, download_connections: 4 };
let failDownloadSave = false;
let coursePlan = null;
let resources = { providers: [] };

net.answer = async (method, url, request) => {
  const path = String(url).split('?')[0];
  if (method === 'GET' && path === '/api/settings') return { status: 200, body: live };
  if (method === 'GET' && path === '/api/provider-types') return { status: 200, body: [] };
  if (method === 'GET' && path === '/api/onboarding') return { status: 200, body: { step: 'done', done: true, data: {} } };
  if (method === 'GET' && path === '/api/settings/holidays') return { status: 200, body: holidayView };
  if (method === 'GET' && path === '/api/lecture-kinds') return { status: 200, body: kinds };
  if (method === 'GET' && path === '/api/components') return { status: 200, body: componentView };
  if (method === 'GET' && path === '/api/components/sources') return { status: 200, body: componentSources };
  if (method === 'POST' && path === '/api/components/plan') {
    return { status: 200, body: { ids: request.ids || [], download_bytes: 1000, install_bytes: 2000, free_bytes: 100, enough_space: false } };
  }
  if (method === 'GET' && path === '/api/app/settings') return { status: 200, body: appSettings };
  if (method === 'PATCH' && path === '/api/app/settings') {
    if (failDownloadSave && 'download_connections' in request) {
      return { status: 400, body: { error: { code: 'downloads.connections_invalid', params: { min: 1, max: 16, value: request.download_connections } } } };
    }
    appSettings = { ...appSettings, ...request };
    return { status: 200, body: appSettings };
  }
  if (method === 'GET' && path === '/api/app') return { status: 200, body: { mode: 'web', version: '3.2.0', data_dir: 'test-data' } };
  if (method === 'GET' && path === '/api/app/storage') return { status: 200, body: { data_dir: 'test-data', used_bytes: 1e9, free_bytes: 20e9 } };
  if (method === 'POST' && /^\/api\/courses\/[^/]+\/rerun$/.test(path) && coursePlan) return { status: 200, body: coursePlan };
  return { status: 404, body: { error: { code: 'api.not_found', params: { method, path } } } };
};

const I = await import(new URL('i18n.js', base).href);
await I.setLocale('zh-CN');
const t = I.t;
const U = await import(new URL('util.js', base).href);
const D = await import(new URL('dom.js', base).href);
const A = await import(new URL('api.js', base).href);
A.setHandlers({ onError: (e) => D.toast(e.message, 'error') });
const S = await import(new URL('view_settings.js', base).href);

const openNow = (fold) => !!fold && (fold.open === true || fold.hasAttribute('open'));
function toggleFold(fold, open) {
  fold.open = open;
  if (open) fold.setAttribute('open', '');
  else fold.removeAttribute('open');
  fold.dispatchEvent(event('toggle', { bubbles: false }));
}
const section = (page, name) => page.querySelector(`section[id="set-${name}"]`);
const fkeyWithin = (root, key) => root.querySelector(`[data-fkey="${key}"]`);
const visibleDialogs = () => dialogs.filter((d) => d.open && d.isConnected);

async function mount(route = null) {
  const page = new El('main');
  body.append(page);
  const observerCount = resizeObservers.length;
  const view = S.mountSettings(page, { resources: () => resources, system: () => null, subscribe: () => () => {} }, route);
  await until(() => section(page, 'roles')?.querySelector('details.rl-advanced'), 'the Settings roles');
  await until(() => section(page, 'components')?.querySelector('details[data-fold="components.add"]'), 'the Components section');
  await until(() => section(page, 'downloads')?.querySelector('details[data-fold="downloads"]'), 'the Fetching section');
  await until(() => section(page, 'holidays')?.querySelector('details[data-fold="holidays"]'), 'the Holidays section');
  await until(() => section(page, 'kinds')?.querySelector('details[data-fold="kinds"]'), 'the Lecture types section');
  const tocObserver = resizeObservers[observerCount];
  assert.ok(tocObserver, 'R9: the Settings directory observes its rendered height');
  return {
    page,
    view,
    end() {
      for (const d of visibleDialogs()) d.dispatchEvent(event('cancel', { bubbles: false }));
      view.destroy();
      assert.ok(tocObserver.disconnected, 'R9: destroying Settings disconnects the directory observer');
      page.remove();
      told();
    },
  };
}

// R1/R2/R3/R4, S1/S2/S3/S4/S13/S14/S18: real Settings folds, summaries,
// controls and navigation on one page.
{
  localStorage.clear();
  localStorage.setItem('settings.fold.holidays', '0');
  localStorage.setItem('settings.fold.kinds', '0');
  live = clone(fixture);
  live.general = { ...live.general, daily_budget: 20, daily_budgets: { USD: 7 }, daily_budgets_confirmed: false };
  holidayView = { years: { [currentYear]: ['01-01'] }, edited: false, source: 'builtin' }; // next year is deliberately missing
  componentView = { components: [{ id: 'asr-cuda', state: 'available', kind: 'runtime', version: '1.0', download_bytes: 1000, install_bytes: 2000 }], tasks: [] };
  failDownloadSave = false;
  const m = await mount();

  // A saved non-default value opens advanced role fields once, but the user
  // can close them and that automatic opening is not written to localStorage.
  let roleFold = section(m.page, 'roles').querySelector('details[data-fold="role.summary"]');
  assert.ok(openNow(roleFold), 'R2: a non-default output limit opens the Summary role');
  assert.equal(localStorage.getItem('settings.fold.role.summary'), null, 'R2: automatic role opening is not remembered');
  toggleFold(roleFold, false);
  assert.equal(openNow(roleFold), false, 'R2: a non-default role can be collapsed by the user');

  // An edit is different: it forces the fold open, marks its summary, and a
  // close attempt cannot hide the unsaved control.
  const maxTokens = fkeyWithin(section(m.page, 'roles'), 'set:role:summary:max_tokens');
  maxTokens.value = '6100';
  maxTokens.dispatchEvent(event('input'));
  roleFold = section(m.page, 'roles').querySelector('details[data-fold="role.summary"]');
  assert.ok(openNow(roleFold), 'R1: an unsaved role edit forces advanced fields open');
  assert.ok(roleFold.querySelector('summary').textContent.includes(t('settings.unsaved')), 'R1: the role summary marks the unsaved edit');
  toggleFold(roleFold, false);
  assert.ok(openNow(roleFold), 'R1: a dirty role fold cannot hide its control');

  // A validation error refused on save stays marked on the summary while an
  // in-place edit keeps the value invalid; a valid value clears only that mark.
  let maxNow = fkeyWithin(section(m.page, 'roles'), 'set:role:summary:max_tokens');
  maxNow.value = '99999999';
  maxNow.dispatchEvent(event('input'));
  fkeyWithin(section(m.page, 'roles'), 'set:roles:save').click();
  await until(() => section(m.page, 'roles').querySelector('.rl-row[data-role="summary"]')?.classList.contains('is-error'), 'the invalid output limit refused on save');
  maxNow = fkeyWithin(section(m.page, 'roles'), 'set:role:summary:max_tokens');
  maxNow.value = '99999998';
  maxNow.dispatchEvent(event('input'));
  roleFold = section(m.page, 'roles').querySelector('details[data-fold="role.summary"]');
  const errSummary = roleFold.querySelector('summary').textContent;
  assert.ok(errSummary.includes(t('settings.toc.err')) && errSummary.includes(t('settings.unsaved')), `R1: an in-place edit keeps the row's error on the summary: ${errSummary}`);
  maxNow.value = '6100';
  maxNow.dispatchEvent(event('input'));
  const fixedSummary = roleFold.querySelector('summary').textContent;
  assert.ok(!fixedSummary.includes(t('settings.toc.err')) && fixedSummary.includes(t('settings.unsaved')), `R1: a valid value clears the error mark only: ${fixedSummary}`);

  const holidayFold = section(m.page, 'holidays').querySelector('details[data-fold="holidays"]');
  assert.ok(holidayFold.querySelector('.hol-missing'), 'R3: the rendered holiday data says which year is missing');
  assert.ok(openNow(holidayFold), 'R3: missing annual holiday data forces the section open');
  toggleFold(holidayFold, false);
  assert.ok(openNow(holidayFold), 'R3: the missing-data notice cannot be collapsed');
  assert.equal(localStorage.getItem('settings.fold.holidays'), '0', 'R4: forced holiday opening does not overwrite remembered state');

  const kindFold = section(m.page, 'kinds').querySelector('details[data-fold="kinds"]');
  assert.equal(openNow(kindFold), false, 'lecture types start collapsed when remembered closed');
  assert.ok(kindFold.querySelector('summary').textContent.includes(t('settings.kinds.summary', { n: 6, custom: 1 })), 'S18: the summary reports total and custom lecture types');
  fkeyWithin(m.page, 'set:toc:kinds').click();
  assert.ok(openNow(kindFold), 'S1: a table-of-contents jump opens the section needed to reach its content');
  // Browsers emit toggle after the programmatic `open = true`; the stand-in
  // needs that delivery explicitly.
  kindFold.dispatchEvent(event('toggle', { bubbles: false }));
  assert.equal(localStorage.getItem('settings.fold.kinds'), '0', 'S2: navigation opening does not become a stored preference');

  // The unconfirmed legacy budget fills every priced currency that has no
  // per-currency value. The page-top summary and General controls show the
  // same values, and never borrow the subscription equivalent-cost note.
  const budgetSummary = section(m.page, 'providers').querySelector('.set-budget-summary').textContent;
  const budgetInputs = section(m.page, 'general').querySelectorAll('input').filter((input) => input.dataset.fkey?.startsWith('set:gen:budget'));
  const shownBudgets = Object.fromEntries(budgetInputs.map((input) => [input.getAttribute('aria-label').split(' ').at(-1), Number(input.value)]));
  assert.equal(shownBudgets.CNY, 20, 'S3: CNY falls back to the legacy unconfirmed budget');
  assert.equal(shownBudgets.USD, 7, 'S3: an explicit per-currency budget wins over the legacy value');
  for (const [currency, amount] of Object.entries(shownBudgets)) assert.ok(budgetSummary.includes(U.fmtMoney(amount, currency)), `S3: the top summary matches General for ${currency}`);
  assert.ok(!budgetSummary.includes(t('provider.sub.usage.equiv_note')), 'S11: the spending/budget summary has no API-equivalent-cost disclaimer');

  // Every real non-Simplified-Chinese option visibly carries the adjacent
  // AI translation/review tag required by SPEC-v2 P14.8.3.
  for (const code of ['en', 'zh-TW', 'yue-Hant-HK', 'ru', 'hi']) {
    const option = fkeyWithin(section(m.page, 'display'), `set:locale:${code}`);
    const tag = option?.querySelector('.set-lang-ai');
    assert.ok(tag && !tag.hasAttribute('hidden') && tag.textContent.trim(), `S13: ${code} has a visible AI tag`);
  }
  assert.equal(fkeyWithin(section(m.page, 'display'), 'set:locale:zh-CN').querySelector('.set-lang-ai'), null, 'Simplified Chinese is the source option');

  // Selecting a component redraws the disclosure open. Once the no-space
  // plan arrives, its warning remains visible and installation is disabled.
  let addFold = section(m.page, 'components').querySelector('details[data-fold="components.add"]');
  assert.equal(openNow(addFold), false, 'R10: Install more starts compact without attention state');
  const pick = fkeyWithin(section(m.page, 'components'), 'cu:pick:asr-cuda');
  pick.checked = true;
  pick.dispatchEvent(event('change'));
  await until(() => openNow(section(m.page, 'components').querySelector('details[data-fold="components.add"]')), 'selected components force Install more open');
  await until(() => section(m.page, 'components').querySelector('details[data-fold="components.add"]')?.querySelector('.is-warn'), 'the insufficient-space component plan');
  addFold = section(m.page, 'components').querySelector('details[data-fold="components.add"]');
  assert.ok(addFold.querySelector('.is-warn'), 'R10: insufficient disk space is rendered in the open disclosure');
  assert.ok(fkeyWithin(addFold, 'comp:install').disabled, 'R10: insufficient space disables installation');

  // Changing a download source shows the restored, behavior-level unsaved
  // marker rather than relying on a removed explanatory string.
  const source = fkeyWithin(section(m.page, 'components'), 'cu:src:pypi');
  source.value = 'mirror:campus';
  source.dispatchEvent(event('change'));
  const dirtyTag = section(m.page, 'components').querySelector('.comp-sources-foot').querySelector('.chip-warn');
  assert.equal(dirtyTag.hidden, false, 'S14: a changed source shows the unsaved marker');
  assert.equal(fkeyWithin(section(m.page, 'components'), 'comp:sources:save').hidden, false, 'S14: the changed source exposes its save action');

  // A failed Fetching save redraws its disclosure open, marks the summary,
  // and cannot be hidden while the error is current.
  failDownloadSave = true;
  const connections = fkeyWithin(section(m.page, 'downloads'), 'set:dl:connections');
  connections.value = '5';
  connections.dispatchEvent(event('change'));
  await until(() => section(m.page, 'downloads').querySelector('[role="alert"]'), 'the Fetching save error');
  const downloadFold = section(m.page, 'downloads').querySelector('details[data-fold="downloads"]');
  assert.ok(openNow(downloadFold), 'R11: a Fetching save error forces its disclosure open');
  assert.ok(downloadFold.querySelector('summary').textContent.includes(t('settings.toc.err')), 'R11: the Fetching summary marks the error');
  toggleFold(downloadFold, false);
  assert.ok(openNow(downloadFold), 'R11: the save error cannot be collapsed away');

  m.end();
}

// S4: zero is a real budget value and is rendered as Unlimited in both the
// providers summary and the General decision point.
{
  localStorage.clear();
  live = clone(fixture);
  live.general = { ...live.general, daily_budget: 0, daily_budgets: { CNY: 0 }, daily_budgets_confirmed: true };
  holidayView = { years: { [currentYear]: [], [currentYear + 1]: [] }, edited: false, source: 'builtin' };
  componentView = { components: [], tasks: [] };
  failDownloadSave = false;
  const m = await mount();
  const unlimited = t('settings.general.unlimited');
  assert.ok(section(m.page, 'providers').querySelector('.set-budget-summary').textContent.includes(`CNY ${unlimited}`), 'S4: zero budget reads Unlimited in the top summary');
  const input = fkeyWithin(section(m.page, 'general'), 'set:gen:budget');
  assert.equal(Number(input.value), 0, 'S4: the General control keeps the zero value');
  assert.ok(input.parentNode.textContent.includes(unlimited), 'S4: the General control labels zero as Unlimited');
  // R4: with every year's data present the holiday section is not forced
  // open; it carries the peak-pricing notice, so a user's toggle stays in
  // this page session only and never becomes a stored preference.
  const holidays = section(m.page, 'holidays').querySelector('details[data-fold="holidays"]');
  assert.equal(holidays.querySelector('.hol-missing'), null, 'R4: complete holiday data (not forced)');
  toggleFold(holidays, true);
  toggleFold(holidays, false);
  assert.equal(localStorage.getItem('settings.fold.holidays'), null, 'R4: the holiday notice fold is never stored');
  m.end();
}

// R10's independent update condition: an installed component with an update
// opens Install more even when no new component was selected.
{
  localStorage.clear();
  live = clone(fixture);
  holidayView = { years: { [currentYear]: [], [currentYear + 1]: [] }, edited: false, source: 'builtin' };
  componentView = { components: [{ id: 'asr-cuda', state: 'installed', kind: 'runtime', version: '1.0', installed_version: '1.0', update_version: '1.1' }], tasks: [] };
  const m = await mount();
  assert.ok(openNow(section(m.page, 'components').querySelector('details[data-fold="components.add"]')), 'R10: an available update forces Install more open');
  m.end();
}

// B.2: the catalog plural mechanism is exercised in all six shipped
// languages. English and Russian are the two languages whose old literal
// strings produced visible grammatical errors.
{
  for (const loc of ['zh-CN', 'en', 'zh-TW', 'yue-Hant-HK', 'ru', 'hi']) {
    await I.setLocale(loc);
    for (const n of [1, 2, 5]) {
      const text = t('settings.kinds.summary', { n, custom: 1 });
      assert.ok(text.includes(String(n)) && !text.includes('{'), `${loc}: lecture-type summary renders n=${n}`);
    }
  }
  await I.setLocale('en');
  assert.ok(t('settings.kinds.summary', { n: 1, custom: 0 }).startsWith('1 type ('), 'English uses singular “type”');
  assert.ok(t('settings.kinds.summary', { n: 2, custom: 0 }).startsWith('2 types ('), 'English uses plural “types”');
  await I.setLocale('ru');
  assert.ok(t('settings.kinds.summary', { n: 1, custom: 0 }).startsWith('1 тип ('), 'Russian one form');
  assert.ok(t('settings.kinds.summary', { n: 2, custom: 0 }).startsWith('2 типа ('), 'Russian few form');
  assert.ok(t('settings.kinds.summary', { n: 5, custom: 0 }).startsWith('5 типов ('), 'Russian many form');
  await I.setLocale('zh-CN');
}

// S10: a real pipeline stage card receives the provider capability table,
// so a no-temperature integration does not display a temperature value.
{
  const P = await import(new URL('pipeline.js', base).href);
  const provider = { id: 'no-temp', name: 'CLI', capabilities: { temperature: false } };
  const model = { label: 'CLI / claude', provider_id: provider.id, provider_name: provider.name, model: 'claude', params: { temperature: 0.2 } };
  const stage = { stage: 'translate', status: 'done', display_status: 'done', progress: 1, attempt: 0, error: null, allowed_actions: [], model };
  const bar = P.pipelineBar([stage], { key: 'trim-s10', sys: () => null, res: () => ({ providers: [provider] }) });
  body.append(bar);
  assert.ok(bar.textContent.includes('CLI / claude'), 'S10: the stage card renders its model');
  assert.ok(!bar.textContent.includes(t('common.model.temperature', { value: '0.2' })), 'S10: the stage card hides temperature for a no-temperature provider');
  bar.remove();
}

// S9: the course batch-rerun dialog also renders its actual diff with the
// capability table obtained beside the dry run.
{
  const C = await import(new URL('course_ux.js', base).href);
  const provider = { id: 'no-temp', name: 'CLI', capabilities: { temperature: false } };
  const snapshot = { label: 'CLI / old', provider_id: provider.id, provider_name: provider.name, model: 'old', params: { temperature: 0.2 } };
  const current = { label: 'CLI / new', provider_id: provider.id, provider_name: provider.name, model: 'new', params: { temperature: 0.3 } };
  live = { providers: [provider], roles: [] };
  coursePlan = {
    queued: 1,
    skipped: 0,
    results: [{ lecture_id: 'L1', result: 'queued' }],
    diff: [{ lecture_id: 'L1', lecture_title: 'One', stage: 'translate', snapshot, current, snapshot_usable: true }],
  };
  const lecture = { id: 'L1', title: 'One', kind: 'lecture', numbered: false, stages: [{ stage: 'translate', allowed_actions: ['rerun'] }] };
  const running = C.batchRerun('C1', [lecture]);
  await until(() => visibleDialogs().some((d) => d.className.includes('dlg-rerun')), 'the course rerun dialog');
  const dialog = visibleDialogs().find((d) => d.className.includes('dlg-rerun'));
  const stageChoice = dialog.querySelector('input[type="radio"]');
  stageChoice.checked = true;
  stageChoice.dispatchEvent(event('change'));
  await until(() => dialog.querySelector('.rr-model'), 'the rendered course rerun model diff');
  const diffText = dialog.querySelector('.rr-model').textContent;
  assert.ok(diffText.includes('CLI / old') && diffText.includes('CLI / new'), 'S9: the batch comparison renders both models');
  assert.ok(!diffText.includes(t('common.model.temperature', { value: '0.2' })) && !diffText.includes(t('common.model.temperature', { value: '0.3' })), 'S9: the batch comparison hides temperature for a no-temperature provider');
  const cancel = dialog.querySelectorAll('button').find((button) => button.textContent === t('common.cancel'));
  cancel.click();
  await running;
  coursePlan = null;
}

console.log('settings trim behavior checks: ok');
process.exit(0);
