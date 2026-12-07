// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

import { readFile } from 'node:fs/promises';
import test from 'node:test';

process.argv[2] ||= new URL('../', import.meta.url).href;
const { assert, base, body, doc, El, event, fk, net, sent, until } = await import('./r7_dom.mjs');
location.search = '?mock=oai_cli_all';
El.prototype.scrollIntoView = () => {};
const createElement = doc.createElement;
doc.createElement = (tag) => {
  const el = createElement(tag);
  if (/^(input|textarea|select)$/i.test(tag)) el.value = '';
  return el;
};
const { setLocale } = await import('../i18n.js');
await setLocale('en');
const { api } = await import('../api.js');
const { mountSettings } = await import('../view_settings.js');
const { authBlock } = await import('../provider_sub.js');
const settings = JSON.parse(await readFile(new URL('../testdata/api/v11_settings.json', base), 'utf8'));
const { provider_types: types } = JSON.parse(await readFile(new URL('../testdata/api/oai_examples.json', base), 'utf8'));
const ok = (body) => ({ status: 200, body });
const refused = { status: 403, body: { error: { code: 'settings.claude_cli_path_not_granted' } } };
const pathSettings = { path: 'fixture/cli', ignore_env: false };
const settingsRoute = '/api/settings/claude-cli?mock=oai_cli_all';

function change(box, checked) {
  box.checked = checked;
  box.dispatchEvent(event('change'));
}

for (const withdraw of [false, true]) {
  test(`first notice after a refused save, checkbox ${withdraw ? 'withdrawn' : 'still checked'}`, async (ctx) => {
    const start = sent.length;
    net.answer = (method, url) => {
      assert.equal(method, 'GET', 'the settings page may only read its fixtures');
      const path = url.split('?')[0];
      if (path === '/api/settings') return ok(settings);
      if (path === '/api/provider-types') return ok(types);
      if (path === '/api/onboarding') return ok({ step: 'done', done: true, data: {} });
      return { status: 404, body: {} };
    };
    const page = doc.createElement('main');
    body.append(page);
    const view = mountSettings(page, { resources: () => null, system: () => null, subscribe: () => () => {} }, null);
    let dialog;
    ctx.after(() => {
      if (dialog?.open) dialog.dispatchEvent(event('cancel', { cancelable: false }));
      view.destroy();
      page.remove();
    });
    await until(() => fk('set:prov:add'), 'provider settings');
    fk('set:prov:add').click();
    dialog = doc.querySelector('dialog');
    await until(() => fk('dlg-ptype:anthropic'), 'provider families');
    change(fk('dlg-ptype:anthropic'), true);
    await until(() => fk('dlg-ptype-opt:claude_cli'), 'CLI option');
    change(fk('dlg-ptype-opt:claude_cli'), true);
    const ack = fk('set:cli:ack');
    const submit = dialog.querySelector('button[type="submit"]');
    assert.ok(!ack.checked && submit.disabled && !dialog.querySelector('.ccli-notice').hidden, 'first use holds the form');
    change(ack, true);
    assert.ok(ack.checked && !submit.disabled, 'only checking the notice releases the initial hold');

    // The form consumes an already pending promise in place of the creation
    // adapter. No transport receives a create, even in the mock. The only form
    // event is a checked one; after withdrawal we inspect the control only.
    const pending = Promise.withResolvers();
    const stub = ctx.mock.method(api, 'createProvider', () => pending.promise);
    dialog.querySelector('form').dispatchEvent(event('submit'));
    assert.equal(stub.mock.callCount(), 1, 'checked form entered the local failure fixture');
    assert.ok(submit.disabled, 'the shared form owns the button while pending');
    if (withdraw) change(ack, false);
    pending.reject(new Error('fixture refusal'));
    await until(() => dialog.querySelector('.set-dlg-error').textContent === 'fixture refusal', 'the save failure was rendered');
    const requests = sent.slice(start).filter((r) => !r.startsWith('GET '));
    assert.ok(dialog.open && !dialog.querySelector('.ccli-notice').hidden);
    assert.equal(localStorage.getItem('lectureflow.claude_cli.notice.v1'), null, 'a refusal never remembers first-use consent');
    assert.equal(stub.mock.callCount(), 1);
    assert.deepEqual(requests, [], 'no create or other write reached the mock transport');
    assert.ok(Boolean(ack.checked) === !withdraw && submit.disabled === withdraw,
      `after refusal: checked=${!!ack.checked}, disabled=${submit.disabled}, writes=${requests.length}`);
    if (!withdraw) {
      change(ack, false);
      assert.ok(submit.disabled, 'the opposite order (failure, then withdrawal) does hold the form');
      assert.equal(stub.mock.callCount(), 1);
    }
  });
}

function openPathSettings(ctx, reply) {
  const calls = [];
  net.answer = (method, url, input) => {
    calls.push(method + ' ' + url);
    assert.equal(url, settingsRoute);
    return reply(method, input);
  };
  const row = authBlock({ id: 'fixture', type: 'claude_cli', capabilities: { auth: 'cli_login' }, auth: { state: 'none' } }, { fkey: 'fixture-cli' });
  body.append(row);
  const opener = fk('fixture-cli:settings');
  opener.focus();
  opener.click();
  const dialog = doc.querySelector('dialog');
  ctx.after(() => {
    if (dialog.open) dialog.dispatchEvent(event('cancel', { cancelable: false }));
    row.remove();
  });
  return { dialog, opener, calls };
}

test('CLI path purpose: the desktop requests one executable; cancelling writes no path', async (ctx) => {
  const picked = [];
  window.lectureflow = { pickFiles: async (opts) => { picked.push(opts); return []; } };
  ctx.after(() => { delete window.lectureflow; });
  const { calls } = openPathSettings(ctx, (method) => { assert.equal(method, 'GET'); return ok(pathSettings); });
  await until(() => fk('set:cli:choose'), 'desktop picker');
  fk('set:cli:choose').click();
  await until(() => picked.length === 1 && !fk('set:cli:choose').disabled, 'cancelled selection');
  assert.equal(picked[0].multiple, false);
  assert.equal(picked[0].purpose, 'executable');
  assert.ok(picked[0].title);
  assert.deepEqual(calls, ['GET ' + settingsRoute]);
});

test('CLI path purpose: the browser still offers no picker or manual input', async (ctx) => {
  const { dialog, calls } = openPathSettings(ctx, (method) => { assert.equal(method, 'GET'); return ok(pathSettings); });
  await until(() => fk('set:cli:ignore'), 'browser settings');
  assert.ok(!fk('set:cli:choose') && !dialog.querySelector('input[type="text"]') && !!fk('set:cli:clear'));
  assert.deepEqual(calls, ['GET ' + settingsRoute]);
});

function checkFocus(dialog, keys, state) {
  const active = doc.activeElement;
  const key = active?.dataset?.fkey || active?.tagName;
  const connected = Boolean(active?.isConnected && dialog.contains(active));
  const available = keys.map(fk).filter((el) => el?.isConnected && dialog.contains(el) && !el.disabled && !el.hidden && !el.closest('[hidden]') && el.getAttribute('aria-disabled') !== 'true');
  assert.ok(available.length, `${state}: no available alternative`);
  assert.ok(available.includes(active), `${state}: active=${key}, inside dialog=${connected}, available=${available.map((el) => el.dataset.fkey).join(',')}`);
}

for (const outcome of ['refused', 'cleared in browser', 'cleared in desktop']) {
  test(`focused manual path control, ${outcome}`, async (ctx) => {
    if (outcome === 'cleared in desktop') {
      window.lectureflow = { pickFiles: () => { throw Error('a clear must never open the picker'); } };
      ctx.after(() => { delete window.lectureflow; });
    }
    const put = Promise.withResolvers();
    const { dialog, opener, calls } = openPathSettings(ctx, (method, input) => {
      if (method === 'GET') return ok(pathSettings);
      assert.equal(method, 'PUT');
      assert.equal(JSON.stringify(input), '{"path":""}');
      return put.promise;
    });
    await until(() => fk('set:cli:clear'), 'manual path');
    const clear = fk('set:cli:clear');
    clear.focus();
    checkFocus(dialog, ['set:cli:clear'], 'before clearing the path');
    clear.click();
    await until(() => calls.length === 2, 'the single path update');
    assert.ok(fk('set:cli:clear').disabled, 'no duplicate clear while the update is pending');
    const failed = outcome === 'refused';
    put.resolve(failed ? refused : ok({ ...pathSettings, path: '' }));
    await until(() => !fk('set:cli:close').disabled, 'path update settled');
    assert.deepEqual(calls, ['GET ' + settingsRoute, 'PUT ' + settingsRoute]);
    assert.equal(!!fk('set:cli:clear'), failed);
    assert.equal(!!fk('set:cli:choose'), outcome === 'cleared in desktop');
    checkFocus(dialog, failed ? ['set:cli:clear'] : ['set:cli:choose', 'set:cli:ignore', 'set:cli:close'], outcome);
    fk('set:cli:close').click();
    assert.ok(doc.activeElement === opener && opener.isConnected, 'closing returns to the settings opener');
  });
}

for (const failed of [false, true]) {
  test(`retrying path settings, ${failed ? 'read fails again' : 'read succeeds'}`, async (ctx) => {
    const first = Promise.withResolvers();
    const retry = Promise.withResolvers();
    const { dialog, calls } = openPathSettings(ctx, (method) => {
      assert.equal(method, 'GET');
      return calls.length === 1 ? first.promise : retry.promise;
    });
    const close = fk('set:cli:close');
    close.focus();
    first.resolve(refused);
    await until(() => fk('set:cli:retry-load'), 'the first read failed');
    checkFocus(dialog, ['set:cli:close'], 'an unaffected close button keeps focus');
    const button = fk('set:cli:retry-load');
    button.focus();
    checkFocus(dialog, ['set:cli:retry-load'], 'before retrying');
    button.click();
    await until(() => calls.length === 2, 'one read retry is pending');
    await ctx.test('pending read keeps an available focus in the dialog', () => {
      checkFocus(dialog, ['set:cli:close', 'set:cli:retry-load'], 'retry pending');
    });
    retry.resolve(failed ? refused : ok(pathSettings));
    await until(() => failed ? fk('set:cli:retry-load') : fk('set:cli:ignore'), 'the retried read settled');
    assert.deepEqual(calls, ['GET ' + settingsRoute, 'GET ' + settingsRoute]);
    await ctx.test('completed read keeps an available focus in the dialog', () => {
      const keys = failed ? ['set:cli:retry-load', 'set:cli:close'] : ['set:cli:choose', 'set:cli:ignore', 'set:cli:close'];
      checkFocus(dialog, keys, 'retry settled');
    });
  });
}
