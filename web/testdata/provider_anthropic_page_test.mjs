// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// ccli-step4: the settings page with Claude Code CLI providers, wired
// through provider_sub.js (registerTypeOption('claude_cli'),
// registerAuthBlock('cli_login')): the rows by state, "Check again" (one
// POST .../cli/recheck), the overage wait, the account cell, the provider
// dialog's Anthropic family (the CLI option, its notice, its limits, what a
// new CLI provider sends) and the waiting codes of util.js. The DOM
// stand-in is r7_dom.mjs's; web/provider_anthropic_page_test.go starts it
// with the web directory as a file: URL. Every wait is bounded; stand-in
// nodes are compared by identity.

import { assert, El, body, doc, dialogs, event, settle, until, fk, net, told, base } from './r7_dom.mjs';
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

const I = await import(new URL('i18n.js', base).href);
await I.setLocale('zh-CN');
const t = I.t;
const a = (key, params) => t('provider.anthropic.' + key, params);
const D = await import(new URL('dom.js', base).href);
const A = await import(new URL('api.js', base).href);
A.setHandlers({ onError: (e) => D.toast(e.message, 'error') });
const U = await import(new URL('util.js', base).href);

const ex = JSON.parse(await readFile(new URL('../testdata/api/oai_examples.json', base), 'utf8'));
const cli = JSON.parse(await readFile(new URL('../testdata/api/claude_cli_examples.json', base), 'utf8'));
const v11 = JSON.parse(await readFile(new URL('../testdata/api/v11_settings.json', base), 'utf8'));
const clone = (x) => JSON.parse(JSON.stringify(x));

// ---- the waiting codes: a queued stage of a waiting CLI provider waits ----
for (const code of ['llm.cli.plan_limit', 'llm.cli.signed_out', 'llm.cli.wrong_billing', 'llm.cli.not_installed', 'llm.cli.too_old', 'llm.cli.hooks_active', 'llm.cli.incompatible']) {
  assert.ok(U.providerWaitStage({ status: 'queued', error_info: { code } }), `${code}: a wait, not the last error`);
}
for (const code of ['llm.cli.crashed', 'llm.cli.bad_model', 'llm.cli.model_needs_credits', 'llm.cli.bad_output']) {
  assert.ok(!U.providerWaitStage({ status: 'queued', error_info: { code } }), `${code}: an error`);
}
assert.ok(!U.providerWaitStage({ status: 'failed', error_info: { code: 'llm.cli.plan_limit' } }), 'a failed stage does not wait');

// ---- the server: routes by "METHOD /path"; every request recorded ----
const calls = [];
let routes = {};
net.answer = async (method, url, b) => {
  const path = url.split('?')[0];
  calls.push({ method, path, body: b });
  let r = routes[`${method} ${path}`];
  if (typeof r === 'function') r = await r(b);
  else if (r !== undefined) r = { status: 200, body: r };
  else r = { status: 404, body: { error: { code: 'api.not_found', params: {} } } };
  return r;
};
const sentTo = (method, path) => calls.filter((c) => c.method === method && c.path === path);

const overageWait = { reason: 'plan_limit', waiting_for: 'plan_limit:overage', detail: 'overage', since: '2026-11-24T10:00:00Z' };
let live = null;
function settingsWith() {
  const s = clone(v11);
  s.providers = [
    ...s.providers,
    { ...clone(cli.providers.signed_in), id: 'cli-ready', name: 'CLI ready' },
    { ...clone(cli.providers.none), id: 'cli-none', name: 'CLI none' },
    { ...clone(cli.providers.signed_in), id: 'cli-paid', name: 'CLI paid', wait: overageWait },
  ];
  s.public_prices = clone(ex.public_prices);
  return s;
}
function baseRoutes() {
  routes = {
    'GET /api/settings': () => ({ status: 200, body: live }),
    'GET /api/provider-types': ex.provider_types,
    'GET /api/onboarding': { step: 'done', done: true, data: {} },
  };
}
const opened = [];
globalThis.open = (url) => {
  opened.push(String(url));
  return null;
};

const S = await import(new URL('view_settings.js', base).href);
let snapshot = null;
async function mount() {
  const page = new El('main');
  body.append(page);
  const view = S.mountSettings(page, { resources: () => snapshot, system: () => null, subscribe: () => () => {} }, null);
  await until(() => page.querySelector('.pv-row'), 'the provider rows');
  await settle(60);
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
const rowOf = (page, id) => {
  const e = page.querySelector(`[data-fkey="set:prov:${id}:edit"]`);
  return e ? e.closest('.pv-row') : null;
};
const openDialogs = () => dialogs.filter((d) => d.open && d.isConnected);
const lastDialog = () => openDialogs().at(-1) || null;
const textOf = (n) => (n ? n.textContent : '');

// ---- the rows ----
{
  live = settingsWith();
  baseRoutes();
  snapshot = { providers: [{ id: 'cli-ready', today: { requests: 0 }, plan_usage: { available: false, manage_url: 'https://claude.ai/settings/usage' } }] };
  const m = await mount();
  const { page } = m;

  const ready = rowOf(page, 'cli-ready');
  assert.ok(ready && ready.classList.contains('is-sub'), 'a CLI provider: a sign-in row');
  assert.ok(ready.querySelector('.ccli-auth'), "the cli_login block (provider_anthropic.js's)");
  assert.ok(textOf(ready).includes(a('state.ready.chip')) && textOf(ready).includes('team') && textOf(ready).includes('2.1.330'), 'signed in: the plan and version');
  assert.equal(fk('set:prov:cli-ready:auth:sign_in'), null, 'no sign-in button: the user signs in in a terminal');
  assert.ok(fk('set:prov:cli-ready:auth:recheck'), '"Check again"');
  assert.ok(textOf(ready).includes(a('check_note')), 'a check uses none of the plan');
  assert.ok(ready.querySelector('.sub-mark-terminal'), 'the terminal line icon');
  // the account cell: nothing reported yet is said so (never a 0), no
  // charges cell (LectureFlow knows no actual charges)
  const box = ready.querySelector('[data-usage="cli-ready"]');
  assert.ok(box && !box.hidden, 'the usage cells');
  assert.ok(textOf(box).includes(a('usage.empty')), 'no data yet');
  assert.ok(!box.querySelectorAll('[data-cell]').some((c) => c.dataset.cell === 'charges'), 'no charges cell');

  const none = rowOf(page, 'cli-none');
  assert.ok(textOf(none).includes(a('state.signed_out.chip')) && textOf(none).includes('claude auth login'), 'not signed in: the terminal command');

  const paid = rowOf(page, 'cli-paid');
  assert.ok(textOf(paid).includes(a('state.overage.text')) && !textOf(paid).includes(t('errors.llm.cli.overage')), 'saved hold does not claim current charges');
  assert.ok(textOf(paid).includes(a('state.overage.probe')), 'paused for paid overage: what the buttons do');
  assert.ok(textOf(paid).includes(a('state.overage.chip')), 'the wait line');
  assert.ok(fk('set:prov:cli-paid:wait:resume'), '"Retry now" on the CLI overage wait');
  assert.equal(calls.filter((c) => c.path.includes('/cli/recheck') || c.path.includes('/resume')).length, 0, 'drawing sends no check');

  // "Check again": one request, the answer drawn
  let finish;
  routes['POST /api/providers/cli-none/cli/recheck'] = () => new Promise((resolve) => (finish = resolve));
  fk('set:prov:cli-none:auth:recheck').click();
  fk('set:prov:cli-none:auth:recheck').click();
  await until(() => !!finish, 'the recheck sent');
  assert.equal(sentTo('POST', '/api/providers/cli-none/cli/recheck').length, 1, 'once');
  finish({ status: 200, body: { auth: clone(cli.providers.signed_in.auth) } });
  await until(() => textOf(rowOf(page, 'cli-none')).includes(a('state.ready.chip')), 'signed in after the check');
  m.end();
}

// Closing an edited draft still asks before discarding it while the first
// CLI notice is unchecked. No creation request is involved.
if (process.argv[3] === 'discard-unconfirmed-draft') {
  live = settingsWith();
  baseRoutes();
  const m = await mount();
  fk('set:prov:add').click();
  await until(() => fk('dlg-ptype:anthropic'), 'the provider form');
  const d = lastDialog();
  for (const key of ['dlg-ptype:anthropic', 'dlg-ptype-opt:claude_cli']) {
    const radio = fk(key);
    radio.checked = true;
    radio.dispatchEvent(event('change'));
  }
  const name = d.querySelectorAll('input')[0];
  name.value = 'Fixture draft';
  name.dispatchEvent(event('input'));
  assert.ok(d.querySelector('button[type="submit"]').disabled);
  const creates = sentTo('POST', '/api/providers').length;
  d.dispatchEvent(event('cancel', { cancelable: true }));
  const question = lastDialog();
  const asks = question?.getAttribute('aria-label') === t('settings.provider.discard_title');
  assert.ok(d.open && asks, `unchecked, edited CLI draft after Esc: form open=${d.open}, discard question=${asks}`);
  assert.equal(sentTo('POST', '/api/providers').length, creates);
  question.querySelectorAll('button').find((b) => b.textContent === t('wizard.close.discard')).click();
  await until(() => !d.open, 'the confirmed draft dismissal');
  m.end();
  console.log('claude cli settings page checks: ok');
  process.exit(0);
}

// ---- the dialog: the Anthropic family, a new CLI provider ----
{
  live = settingsWith();
  baseRoutes();
  snapshot = null;
  let created = null;
  routes['POST /api/providers'] = (b) => {
    created = b;
    return { status: 201, body: { ...clone(cli.providers.signed_in), id: 'cli-new', name: b.name } };
  };
  const m = await mount();
  fk('set:prov:add').click();
  await settle(60);
  const d = lastDialog();
  assert.ok(d && d.className.includes('dlg-provider'), 'the provider dialog');
  const fam = d.querySelector('[data-fkey="dlg-ptype:anthropic"]');
  fam.checked = true;
  fam.dispatchEvent(event('change'));
  await settle(30);
  const optAPI = d.querySelector('[data-fkey="dlg-ptype-opt:anthropic"]');
  const optCLI = d.querySelector('[data-fkey="dlg-ptype-opt:claude_cli"]');
  assert.ok(optAPI && optCLI, 'two options under Anthropic');
  assert.ok(textOf(d).includes(a('add.api_tag')) && textOf(d).includes(a('add.credit_extra')), 'the API card tag and the credits note');
  optCLI.checked = true;
  optCLI.dispatchEvent(event('change'));
  await settle(30);
  const inputs = () => d.querySelectorAll('input');
  assert.ok(inputs().find((x) => x.getAttribute('type') === 'url').parentNode.hidden, 'no address');
  assert.ok(d.querySelector('input[id="pv-key"]').parentNode.hidden, 'no key');
  assert.equal(inputs()[0].value, a('name.cli'), 'the suggested name');
  const conc = inputs().find((x) => x.getAttribute('type') === 'number');
  assert.equal(conc.value, '2', 'two at a time');
  const overage = d.querySelector('[data-fkey="set:prov:overage"]');
  assert.ok(overage && !overage.checked && !overage.closest('.dlg-field').hidden, 'the paid-overage switch, off');
  assert.ok(textOf(overage.closest('.dlg-field')).includes(a('overage.desc')), 'what it does for the CLI');
  const notice = d.querySelector('.ccli-notice');
  assert.ok(notice && !notice.hidden, 'the notice before the first CLI provider');
  const submit = d.querySelector('button[type="submit"]');
  assert.ok(submit.disabled, 'held until the notice is confirmed');
  d.querySelector('form').dispatchEvent(event('submit'));
  await settle(30);
  assert.equal(created, null, 'nothing sent unconfirmed');
  const ack = d.querySelector('[data-fkey="set:cli:ack"]');
  ack.checked = true;
  ack.dispatchEvent(event('change'));
  assert.ok(!submit.disabled, 'confirmed');

  // A creation failure must re-evaluate the current checkbox. Inspect the
  // button without dispatching an unconfirmed creation request.
  const acceptCreate = routes['POST /api/providers'];
  let refuseCreate;
  routes['POST /api/providers'] = () => new Promise((resolve) => { refuseCreate = resolve; });
  d.querySelector('form').dispatchEvent(event('submit'));
  await until(() => !!refuseCreate, 'the confirmed creation request');
  ack.checked = false;
  ack.dispatchEvent(event('change'));
  refuseCreate({ status: 409, body: { error: { code: 'request.bad_param', params: { name: 'name' } } } });
  await until(() => !!d.querySelector('.set-dlg-error').textContent, 'the creation error');
  assert.equal(sentTo('POST', '/api/providers').length, 1);
  assert.ok(submit.disabled && !ack.checked, `after refused creation: checked=${ack.checked}, disabled=${submit.disabled}`);
  routes['POST /api/providers'] = acceptCreate;
  ack.checked = true;
  ack.dispatchEvent(event('change'));
  d.querySelector('form').dispatchEvent(event('submit'));
  await until(() => created, 'created');
  // (the overage switch is sent only when turned on: off is the default)
  assert.deepEqual(Object.keys(created).sort(), ['max_concurrency', 'name', 'rpm', 'type'], 'only the name, limits and type');
  assert.equal(created.type, 'claude_cli');
  assert.equal(created.max_concurrency, 2);
  m.end();
}

// ---- an existing CLI provider: its type fixed, no notice ----
{
  live = settingsWith();
  baseRoutes();
  const m = await mount();
  fk('set:prov:cli-ready:edit').click();
  await settle(60);
  const d = lastDialog();
  assert.equal(d.querySelector('[data-fkey="dlg-ptype:anthropic"]'), null, 'no family choice');
  const notice = d.querySelector('.ccli-notice');
  assert.ok(!notice || notice.hidden, 'no notice when editing');
  assert.ok(!d.querySelector('button[type="submit"]').disabled, 'saving is open');
  m.end();
}

console.log('claude cli settings page checks: ok');
process.exit(0);
