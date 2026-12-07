// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// Review (2026-12-01, paid-overage capability gate): in the new-provider
// dialog a paid-overage choice made for the Claude CLI never travels with a
// switch to Codex Compatibility — the switch is not offered there, and even
// a box left ticked (forced here, the user cannot reach it) is not sent.
// The DOM stand-in is r7_dom.mjs's, as in oai_settings_test.mjs.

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

import { useTestCatalogs } from './oai_test_catalogs.mjs';
useTestCatalogs(base, ['oai-t7b-account']);
const I = await import(new URL('i18n.js', base).href);
await I.setLocale('zh-CN');
const D = await import(new URL('dom.js', base).href);
const A = await import(new URL('api.js', base).href);
A.setHandlers({ onError: (e) => D.toast(e.message, 'error') });

const ex = JSON.parse(await readFile(new URL('../testdata/api/oai_examples.json', base), 'utf8'));
const v11 = JSON.parse(await readFile(new URL('../testdata/api/v11_settings.json', base), 'utf8'));
const clone = (x) => JSON.parse(JSON.stringify(x));

let routes = {};
net.answer = async (method, url, b) => {
  const path = url.split('?')[0];
  let a = routes[`${method} ${path}`];
  if (typeof a === 'function') a = await a(b);
  else if (a !== undefined) a = { status: 200, body: a };
  else a = { status: 404, body: { error: { code: 'api.not_found', params: {} } } };
  return a;
};
const live = clone(v11);
live.providers = [...live.providers, { ...clone(ex.providers.codex), experimental_acked: true }];
live.experimental = { codex_compat: { ...clone(ex.experimental.codex_compat), acked: true } };
live.public_prices = clone(ex.public_prices);
routes = {
  'GET /api/settings': () => ({ status: 200, body: live }),
  'GET /api/provider-types': ex.provider_types,
  'GET /api/providers/codex/account': ex.codex_accounts.codex,
  'GET /api/onboarding': { step: 'done', done: true, data: {} },
};
globalThis.open = () => null;

const S = await import(new URL('view_settings.js', base).href);
const openDialogs = () => dialogs.filter((d) => d.open && d.isConnected);
const choose = async (d, key) => {
  const r = d.querySelector(`[data-fkey="${key}"]`);
  assert.ok(r && !r.disabled, `${key} can be chosen`);
  r.checked = true;
  r.dispatchEvent(event('change'));
  await settle(30);
};

for (const forced of [false, true]) {
  let created = null;
  routes['POST /api/providers'] = (b) => {
    created = b;
    return { status: 201, body: { ...clone(ex.providers.codex), id: 'p-new', name: b.name } };
  };
  const page = new El('main');
  body.append(page);
  const view = S.mountSettings(page, { resources: () => null, system: () => null, subscribe: () => () => {} }, null);
  await until(() => page.querySelector('.pv-row'), 'the provider rows');
  await settle(60);
  fk('set:prov:add').click();
  await settle(60);
  const d = openDialogs().at(-1);
  assert.ok(d && d.className.includes('dlg-provider'), 'the provider dialog');
  await choose(d, 'dlg-ptype:anthropic');
  await choose(d, 'dlg-ptype-opt:claude_cli');
  const box = d.querySelector('[data-fkey="set:prov:overage"]');
  assert.ok(box && !box.closest('.dlg-field').hidden, 'the CLI offers the switch');
  box.checked = true;
  box.dispatchEvent(event('change'));
  await choose(d, 'dlg-ptype:openai');
  await choose(d, 'dlg-ptype-opt:codex_compat');
  assert.equal(d.querySelector('[data-fkey="set:prov:overage"]'), null, 'no switch for Codex');
  assert.equal(box.checked, false, 'leaving the CLI cleared its choice');
  if (forced) box.checked = true; // a stale tick the user cannot see
  d.querySelector('form').dispatchEvent(event('submit'));
  await until(() => created, 'created');
  assert.equal(created.type, 'codex_compat');
  assert.ok(!('allow_paid_overage' in created), `forced=${forced}: sent ${JSON.stringify(created)}`);
  view.destroy();
  page.remove();
  told();
}

console.log('review overage switch checks: ok');
process.exit(0);
