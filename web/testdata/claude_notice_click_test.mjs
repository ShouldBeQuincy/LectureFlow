// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

import test from 'node:test';
import { readFile } from 'node:fs/promises';

process.argv[2] ||= new URL('../', import.meta.url).href;
const { assert, base, body, doc, El, event, fk, net, sent, told, until } = await import('./r7_dom.mjs');
location.search = '?mock=oai_cli_all';
El.prototype.scrollIntoView ??= function () {};
// r7_dom's click() has no native default action. Model just the submit button
// used here (its form has novalidate). A disabled click emits no event, and a
// cancelled click or a detached/disabled submitter cannot activate the form.
class Button extends El {
  click() {
    if (this.disabled || !this.isConnected) return;
    const allowed = this.dispatchEvent(event('click', { cancelable: true }));
    if (allowed && !this.disabled && this.isConnected && this.getAttribute('type') === 'submit') {
      this.closest('form')?.dispatchEvent(event('submit', { cancelable: true, submitter: this }));
    }
  }
}
const nativeCreate = doc.createElement;
doc.createElement = (tag) => {
  const el = tag === 'button' ? new Button(tag) : nativeCreate(tag);
  if (/^(input|textarea|select)$/.test(tag)) el.value = '';
  return el;
};
const { setLocale } = await import('../i18n.js');
await setLocale('en');
const { setHandlers } = await import('../api.js');
const { toast } = await import('../dom.js');
setHandlers({ onError: (err) => toast(err.message, 'error') });
const { mountSettings } = await import('../view_settings.js');
const settings = JSON.parse(await readFile(new URL('../testdata/api/v11_settings.json', base), 'utf8'));
const { provider_types: types } = JSON.parse(await readFile(new URL('../testdata/api/oai_examples.json', base), 'utf8'));
const createRoute = 'POST /api/providers?mock=oai_cli_all';
// Count at fake fetch entry, not form events, button state, or mock responses.
const countCreates = () => sent.filter((route) => route === createRoute).length;
const refuse = (message) => ({ status: 409, body: { error: message } });
function change(el, checked) {
  assert.ok(el && el.isConnected && !el.disabled, 'change an available control only');
  el.checked = checked;
  el.dispatchEvent(event('change'));
}

async function firstUse(ctx, replies) {
  const start = sent.length;
  let answered = 0;
  net.answer = (method, url, data) => {
    if (method === 'GET') {
      const path = url.split('?')[0];
      if (path === '/api/settings') return { status: 200, body: settings };
      if (path === '/api/provider-types') return { status: 200, body: types };
      if (path === '/api/onboarding') return { status: 200, body: { done: true, step: 'done', data: {} } };
      return { status: 404, body: {} };
    }
    assert.equal(method + ' ' + url, createRoute);
    assert.equal(data.type, 'claude_cli');
    assert.ok(answered < replies.length, 'only the scripted refusals are available');
    return replies[answered++].promise;
  };
  const page = doc.createElement('main');
  body.append(page);
  const view = mountSettings(page, { resources: () => null, system: () => null, subscribe: () => () => {} }, null);
  let dialog;
  ctx.after(() => {
    if (dialog?.open) dialog.dispatchEvent(event('cancel', { cancelable: false }));
    view.destroy(); page.remove(); told();
    assert.ok(sent.slice(start).every((r) => r.startsWith('GET /api/') || r === createRoute), 'nothing else written');
  });
  await until(() => fk('set:prov:add'), 'add provider');
  fk('set:prov:add').click();
  dialog = doc.querySelector('dialog');
  change(fk('dlg-ptype:anthropic'), true);
  await until(() => fk('dlg-ptype-opt:claude_cli'), 'CLI option');
  change(fk('dlg-ptype-opt:claude_cli'), true);
  const button = dialog.querySelector('button[type="submit"]');
  const ack = fk('set:cli:ack');
  assert.ok(dialog.open && !dialog.querySelector('.ccli-notice').hidden && !ack.checked && button.disabled);
  return { ack, button, dialog, error: dialog.querySelector('.set-dlg-error'), answered: () => answered };
}

test('withdrawing the first notice during a refused save: normal retry must not send a create', { timeout: 5000 }, async (ctx) => {
  const first = Promise.withResolvers(), second = Promise.withResolvers();
  const { ack, button, dialog, error, answered } = await firstUse(ctx, [first, second]);
  const initial = countCreates();
  change(ack, true);
  assert.ok(!button.disabled);
  button.click();
  await until(() => answered() === 1, 'first checked click waiting at the mock');
  assert.ok(button.disabled && !ack.disabled);
  change(ack, false);
  const beforeFailure = countCreates();
  assert.equal(beforeFailure, initial + 1, 'first checked click reached fake fetch once');
  first.resolve(refuse('fixture: first save refused'));
  await until(() => error.textContent === 'fixture: first save refused', 'the first refusal was rendered');
  told(); // do not count the first mock response as a notice rejecting the next click
  const beforeClick = countCreates();
  assert.equal(beforeClick, beforeFailure, 'no automatic retry');
  const clicked = button.isConnected && !button.disabled;
  assert.ok(dialog.open && !ack.checked);
  if (clicked) button.click();
  await new Promise(setImmediate);
  const afterClick = countCreates();
  const alerts = dialog.querySelectorAll('[role="alert"]').map((el) => el.textContent).filter(Boolean);
  const newAlerts = alerts.filter((msg) => msg !== 'fixture: first save refused').concat(told());
  // Capture counts and UI rejection BEFORE giving the mock any second reply.
  const observation = { initial, beforeFailure, beforeClick, afterClick, clicked, checked: !!ack.checked, newAlerts };
  ctx.diagnostic(JSON.stringify(observation));
  if (afterClick > beforeClick) {
    second.resolve(refuse('fixture: second save refused'));
    await until(() => error.textContent === 'fixture: second save refused', 'second synthetic refusal, not a created provider');
  }
  assert.equal(localStorage.getItem('lectureflow.claude_cli.notice.v1'), null);
  assert.equal(afterClick - beforeClick, 0, 'unchecked retry must not reach the create transport: ' + JSON.stringify(observation));
  assert.ok(button.disabled, 'the unchecked button stays disabled after the refusal');
});

test('submit checks the live checkbox even before a change notification', async (ctx) => {
  const { ack, button } = await firstUse(ctx, []);
  const start = countCreates();
  change(ack, true);
  ack.checked = false;
  button.click();
  assert.ok(button.disabled);
  assert.equal(countCreates(), start);
});

test('click controls: disabled emits no click; checked increases the same fake fetch counter by one', { timeout: 5000 }, async (ctx) => {
  const response = Promise.withResolvers();
  const { ack, button, error, answered } = await firstUse(ctx, [response]);
  let clicks = 0;
  button.addEventListener('click', () => { clicks++; });
  const start = countCreates();
  button.click();
  assert.equal(clicks, 0);
  assert.equal(countCreates(), start);
  change(ack, true);
  assert.ok(!button.disabled);
  button.click();
  await until(() => answered() === 1, 'a normal checked click');
  assert.equal(clicks, 1);
  assert.equal(countCreates(), start + 1);
  ctx.diagnostic(JSON.stringify({ controlBefore: start, controlAfter: countCreates(), delta: 1 }));
  response.resolve(refuse('fixture: checked control refused'));
  await until(() => error.textContent === 'fixture: checked control refused', 'control received only a synthetic refusal');
});
