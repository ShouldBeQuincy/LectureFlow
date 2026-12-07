// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// oai-step5 (W5b): the settings page with the subscription providers, on
// the views of testdata/api/oai_examples.json: the sign-in rows by state,
// the sign-in (the page opened from the click only, the authorization URL
// never shown as text, "another sign-in runs", a sign-out OpenAI did not
// confirm), the provider dialog's "family → option" (a sign-in type sends
// no address, key, balance query, prices or tariff; Codex Compatibility
// locked until its risk notice is confirmed, the notice's "enable" only
// once ticked), the roles (temperature and output limit greyed out and not
// sent, the effort per model from the catalog) and the API-key providers
// as before. The DOM stand-in is r7_dom.mjs's; web/oai_settings_test.go
// starts it with the web directory as a file: URL. Stand-in nodes are
// compared by identity; every wait is bounded. No key or token is typed.

import { assert, El, body, doc, dialogs, event, settle, until, fk, net, sent, told, base } from './r7_dom.mjs';
import { readFile } from 'node:fs/promises';

process.on('unhandledRejection', (e) => {
  console.error('unhandled rejection:', e && e.stack ? e.stack : String(e));
  process.exit(1);
});

// a page scrolls to a section (jump): nothing to move in the stand-in
El.prototype.scrollIntoView ??= function () {};

// a form field starts with an empty value, as in a browser (as a11y_test.mjs)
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
const PS = await import(new URL('provider_sub.js', base).href);

// A family without an extra note must not pass null to replaceChildren:
// browsers would render the word "null" under DeepSeek or Other.
{
  const families = [
    { id: 'deepseek', label: 'DeepSeek', options: [{ id: 'deepseek', label: 'DeepSeek' }] },
    { id: 'other', label: 'Other', options: [{ id: 'other', label: 'Other' }] },
  ];
  const picker = PS.familyOptions({ families, family: 'deepseek', option: 'deepseek' });
  assert.ok(!picker.el.textContent.includes('null'), 'DeepSeek has no literal null');
  picker.update({ family: 'other', option: 'other' });
  assert.ok(!picker.el.textContent.includes('null'), 'Other has no literal null');
}

const ex = JSON.parse(await readFile(new URL('../testdata/api/oai_examples.json', base), 'utf8'));
const v11 = JSON.parse(await readFile(new URL('../testdata/api/v11_settings.json', base), 'utf8'));
const clone = (x) => JSON.parse(JSON.stringify(x));

// ---- the server: routes by "METHOD /path"; every request recorded ----

const calls = [];
let routes = {};
net.answer = async (method, url, body) => {
  const path = url.split('?')[0];
  calls.push({ method, path, body });
  let a = routes[`${method} ${path}`];
  if (typeof a === 'function') a = await a(body);
  else if (a !== undefined) a = { status: 200, body: a };
  else a = { status: 404, body: { error: { code: 'api.not_found', params: {} } } };
  return a;
};
const sentTo = (method, path) => calls.filter((c) => c.method === method && c.path === path);

const STATES = ['signed_in', 'none', 'expired', 'unreadable', 'login_failed', 'waiting', 'no_plan', 'warning'];
let live = null;
function settingsWith({ acked = true } = {}) {
  const s = clone(v11);
  s.providers = [...s.providers, ...STATES.map((k) => clone(ex.providers[k])), { ...clone(ex.providers.codex), experimental_acked: acked }];
  s.experimental = { codex_compat: { ...clone(ex.experimental.codex_compat), acked, ...(acked ? {} : { acked_version: undefined, at: undefined }) } };
  s.public_prices = clone(ex.public_prices);
  s.roles = s.roles.map((r) => {
    const o = ex.roles.find((x) => x.role === r.role);
    return o ? { ...r, ...clone(o) } : r;
  });
  return s;
}
function baseRoutes() {
  routes = {
    'GET /api/settings': () => ({ status: 200, body: live }),
    'GET /api/provider-types': ex.provider_types,
    'GET /api/providers/codex/account': ex.codex_accounts.codex,
    'GET /api/onboarding': { step: 'done', done: true, data: {} },
  };
}

// window.open: the pages the sign-in opened (the desktop shell is absent)
const opened = [];
globalThis.open = (url) => {
  opened.push(String(url));
  return null;
};

const S = await import(new URL('view_settings.js', base).href);
// the resource snapshot the page reads (ctx.resources())
let snapshot = null;
async function mount() {
  const page = new El('main');
  body.append(page);
  const view = S.mountSettings(page, { resources: () => snapshot, system: () => null, subscribe: () => () => {} }, null);
  await until(() => page.querySelector('.pv-row'), 'the provider rows');
  await settle(60);
  return {
    page,
    view,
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
function assertNoOverageField(dialog) {
  assert.equal(dialog.querySelector('[data-fkey="set:prov:overage"]'), null, 'no paid-overage checkbox');
  assert.ok(!textOf(dialog).includes(t('provider.sub.overage.hint')), 'no promise to pause');
}

// ---- the rows ----
{
  live = settingsWith();
  baseRoutes();
  routes['GET /api/providers/chatgpt-waiting/auth/login'] = ex.logins.waiting;
  const m = await mount();
  const { page } = m;

  // API-key providers: their form as before; the vendor's mark for
  // DeepSeek (and OpenAI's own address, Anthropic's type), the letter for
  // another compatible service (R114 should-1)
  const ds = rowOf(page, 'deepseek');
  assert.ok(ds && !ds.classList.contains('is-sub'), 'DeepSeek: an API-key row');
  const dsMark = ds.querySelector('.pv-avatar-mark');
  assert.ok(dsMark && dsMark.querySelectorAll('img').every((i) => i.getAttribute('src').startsWith('vendor/brand/deepseek/')), "DeepSeek's mark");
  const other = rowOf(page, '01JPRV0000000000000000000B');
  assert.ok(other && other.querySelector('.pv-avatar').textContent.length === 1 && !other.querySelector('.pv-avatar-mark'), 'another service: its letter avatar');
  const an = rowOf(page, '01JPRV0000000000000000000A');
  assert.ok(an.querySelector('.pv-avatar-mark') && an.querySelector('.pv-avatar-mark').querySelectorAll('img').length === 0, "Anthropic's type: a line icon, no image");
  assert.ok(ds.querySelector('.pv-url'), 'its address');
  assert.equal(ds.querySelector('.sub-signin'), null, 'no sign-in block');

  // signed in: the account, the plan badge, sign out; test and the model list
  const si = rowOf(page, 'chatgpt-signed-in');
  assert.ok(si && si.classList.contains('is-sub'), 'a sign-in row');
  const mark = si.querySelector('.pv-avatar-mark');
  assert.ok(mark && mark.querySelector('img.sub-brand-on-light'), 'the OpenAI mark (light theme image)');
  assert.ok(mark.querySelector('img.sub-brand-on-dark'), 'and the dark theme image');
  assert.equal(si.querySelector('.pv-url'), null, 'no address');
  assert.ok(textOf(si).includes(t('provider.sub.connected', { account: 'you@example.com' })), 'the account label');
  assert.ok(si.querySelector('.oai-plan-badge'), '"Using ChatGPT plan"');
  assert.ok(fk('set:prov:chatgpt-signed-in:auth:sign_out'), 'sign out');
  assert.equal(fk('set:prov:chatgpt-signed-in:auth:sign_in'), null, 'no sign-in button');
  assert.ok(fk('set:prov:chatgpt-signed-in:test') && fk('set:prov:chatgpt-signed-in:probe'), 'test and update the model list');
  assert.ok(textOf(si).includes(t('provider.sub.catalog.count', { n: 3 })), 'the catalog size');
  assert.ok(textOf(si).includes(t('provider.openai.option.plan.name')) && textOf(si).includes(t('provider.openai.badge.official')), 'type and "official"');
  assert.equal(si.querySelector('.pv-facts').querySelectorAll('.pv-fact').length, 2, 'concurrency and per minute only');

  // not signed in: the lead, OpenAI's white button, its hint
  const none = rowOf(page, 'chatgpt-none');
  const btnNone = fk('set:prov:chatgpt-none:auth:sign_in');
  assert.ok(btnNone && btnNone.className.includes('oai-continue'), "OpenAI's button");
  assert.ok(btnNone.querySelector('img.oai-continue-mark'), 'with the ChatGPT mark');
  assert.ok(textOf(btnNone).includes(t('provider.openai.continue')), '"Continue with ChatGPT"');
  assert.ok(textOf(none).includes(t('provider.openai.plan.lead')), 'the official sentence');

  // expired: why, and the button again
  const exp = rowOf(page, 'chatgpt-expired');
  assert.ok(textOf(exp).includes(t('errors.subauth.reauth')), 'expired: the reason');
  assert.ok(fk('set:prov:chatgpt-expired:auth:sign_in'), 'expired: sign in again');

  // cannot be read now: said so, no button (signing in would not help)
  const unr = rowOf(page, 'chatgpt-unreadable');
  assert.ok(textOf(unr).includes(t('errors.subauth.data_key_unavailable', { provider: 'chatgpt-unreadable' })), 'unreadable: the reason');
  assert.equal(fk('set:prov:chatgpt-unreadable:auth:sign_in'), null, 'unreadable: no sign-in button');

  // the sign-in failed with a registration to redo: "register again"
  const lf = rowOf(page, 'chatgpt-login-failed');
  assert.ok(textOf(lf).includes(t('errors.subauth.config', { provider: 'chatgpt-login-failed' })), 'failed: the reason');
  assert.ok(fk('set:prov:chatgpt-login-failed:auth:reset'), 'failed: register again');

  // no plan usage allowed: said, with a sign-in to grant it
  const np = rowOf(page, 'chatgpt-no-plan');
  assert.ok(textOf(np).includes(t('errors.subauth.missing_plan_scope', { provider: 'chatgpt-no-plan' })), 'no plan: said');
  assert.equal(np.querySelector('.oai-plan-badge'), null, 'no plan: no badge');

  // a warning of a signed-in provider
  assert.ok(textOf(rowOf(page, 'chatgpt-warning')).includes(t('warnings.subauth.rotated_unsaved', { provider: 'chatgpt-warning' })), 'the warning');

  // waiting for the browser: the fallback link, never the URL as text
  const wt = rowOf(page, 'chatgpt-waiting');
  const link = fk('set:prov:chatgpt-waiting:auth:link');
  assert.ok(link && link.tagName === 'BUTTON', 'the fallback: a button (R114 M1)');
  assert.ok(!textOf(page).includes('mock-oauth'), 'the authorization URL is not visible text');
  // nor in any attribute of any element (nothing to copy or show on hover)
  const all = (n, out = []) => {
    for (const c of n.children || []) {
      if (c.attrs) out.push(c);
      all(c, out);
    }
    return out;
  };
  const carrying = all(doc.documentElement).filter((e) => Object.values(e.attrs).some((v) => String(v).includes(ex.logins.waiting.auth_url)) || Object.values(e.dataset || {}).some((v) => String(v).includes('mock-oauth')));
  assert.equal(carrying.length, 0, 'no attribute holds the authorization URL');
  // clicked: opened through openExternal, as the page's own click
  opened.length = 0;
  link.click();
  assert.equal(opened.length, 1, 'the fallback opens the page');
  assert.equal(opened[0], ex.logins.waiting.auth_url);
  assert.ok(fk('set:prov:chatgpt-waiting:auth:cancel'), 'cancel');
  assert.ok(textOf(wt).includes(t('provider.openai.waiting')), 'waiting');
  await until(() => sentTo('GET', '/api/providers/chatgpt-waiting/auth/login').length > 0, 'the waiting sign-in is followed', 300);

  // The current example is a real signed-in view, not the old unavailable
  // placeholder. Its account and service-provided plan are shown as given.
  const cx = rowOf(page, 'codex');
  assert.ok(textOf(cx).includes(ex.providers.codex.auth.account_label));
  assert.ok(textOf(cx).includes(t('provider.openai.codex.plan', { plan: ex.providers.codex.auth.plan })));
  assert.ok(fk('set:prov:codex:auth:sign_out') && !cx.querySelector('.oai-continue'));
  assert.ok(!textOf(page.querySelector('.set-alerts')).includes(t('provider.sub.alert_sign_in', { names: t('settings.quote', { name: 'Codex' }) })), 'the signed-in provider can run');
  assert.ok(textOf(cx).includes(t('provider.openai.badge.experimental')), 'codex: "experimental"');
  assert.ok(!textOf(cx).includes(t('provider.openai.badge.official')), 'never "official"');
  assert.equal(fk('set:prov:codex:auth:sign_in'), null, 'codex: no sign-in button');

  // Preserve the unavailable-provider case explicitly: an unavailable
  // sign-in gives its reason, no sign-in control and a role warning.
  live.providers.find((p) => p.id === 'codex').auth = { state: 'error', error: { code: 'subauth.unavailable', params: { provider: 'codex', type: 'codex_compat' } } };
  await m.view.refresh();
  const unusable = rowOf(page, 'codex');
  assert.ok(textOf(unusable).includes(t('errors.subauth.unavailable', { provider: 'codex', type: 'codex_compat' })));
  assert.ok(!fk('set:prov:codex:auth:sign_in') && !fk('set:prov:codex:auth:sign_out'));
  // no keyless banner for a sign-in provider; one that a role uses and
  // cannot run is said once
  const alerts = page.querySelector('.set-alerts');
  assert.ok(!textOf(alerts).includes('ChatGPT'), 'no API-key warning about the sign-in providers');
  assert.ok(textOf(alerts).includes(t('provider.sub.alert_sign_in', { names: t('settings.quote', { name: 'Codex' }) })), 'Codex (chapters) cannot run');
  m.end();
}

// ---- sign in: opened from the click; another sign-in running ----
{
  live = settingsWith();
  baseRoutes();
  const url = 'https://auth.openai.com/api/accounts/authorize?client_id=dynamic_agent_client&state=test-state';
  let loginState = { state: 'idle' };
  routes['POST /api/providers/chatgpt-none/auth/login'] = (b) => {
    assert.equal(b.lang, 'zh-CN', 'the interface language goes with the sign-in');
    loginState = { state: 'waiting', auth_url: url, started_at: '2026-11-24T10:00:00Z' };
    return { status: 202, body: loginState };
  };
  routes['GET /api/providers/chatgpt-none/auth/login'] = () => ({ status: 200, body: loginState });
  routes['DELETE /api/providers/chatgpt-none/auth/login'] = () => ((loginState = { state: 'cancelled', started_at: loginState.started_at }), { status: 200, body: loginState });
  routes['POST /api/providers/chatgpt-expired/auth/login'] = () => ({ status: 409, body: { error: { code: 'subauth.login_running', params: { provider: 'chatgpt-expired', running: 'ChatGPT · 登录等待中' } } } });
  const m = await mount();
  opened.length = 0;
  fk('set:prov:chatgpt-none:auth:sign_in').click();
  await until(() => opened.length === 1, 'the authorization page opened');
  assert.equal(opened[0], url, 'the URL the server gave');
  await until(() => fk('set:prov:chatgpt-none:auth:cancel'), 'waiting: cancel');
  assert.ok(!textOf(m.page).includes('auth.openai.com'), 'never shown as text');
  // the event stream moves it on at once; then done → the views again
  loginState = { state: 'exchanging', started_at: loginState.started_at };
  m.view.onChanged({ kind: 'provider_auth', id: 'chatgpt-none' });
  await until(() => textOf(rowOf(m.page, 'chatgpt-none')).includes(t('provider.sub.exchanging')), 'completing');
  const reads = sentTo('GET', '/api/settings').length;
  loginState = { state: 'done', started_at: loginState.started_at };
  live = settingsWith();
  live.providers.find((p) => p.id === 'chatgpt-none').auth = clone(ex.providers.signed_in.auth);
  m.view.onChanged({ kind: 'provider_auth', id: 'chatgpt-none' });
  await until(() => sentTo('GET', '/api/settings').length > reads, 'the settings read again');
  await until(() => textOf(rowOf(m.page, 'chatgpt-none')).includes(t('provider.sub.connected', { account: 'you@example.com' })), 'signed in');
  // the first sign-in: the welcome dialog, once
  await until(() => openDialogs().some((d) => d.getAttribute('aria-label') === t('provider.openai.welcome.title')), 'the welcome dialog');
  const w = lastDialog();
  assert.ok(textOf(w).includes(t('provider.openai.welcome.body')), 'its text');
  w.querySelector('button').click();
  await settle(30);
  assert.equal(localStorage.getItem('lectureflow.chatgpt_plan.welcome_seen'), '1', 'remembered');

  // another sign-in runs: said with its provider's name, nothing opened
  opened.length = 0;
  fk('set:prov:chatgpt-expired:auth:sign_in').click();
  await until(() => textOf(rowOf(m.page, 'chatgpt-expired')).includes(t('errors.subauth.login_running', { provider: 'chatgpt-expired', running: 'ChatGPT · 登录等待中' })), 'another sign-in runs');
  assert.equal(opened.length, 0, 'nothing opened');
  m.end();
}

// ---- sign out: OpenAI did not confirm the revocation ----
{
  live = settingsWith();
  baseRoutes();
  routes['DELETE /api/providers/chatgpt-signed-in/auth'] = () => {
    live = settingsWith();
    live.providers.find((p) => p.id === 'chatgpt-signed-in').auth = { state: 'none' };
    return { status: 200, body: clone(ex.logout.not_confirmed) };
  };
  const m = await mount();
  told();
  fk('set:prov:chatgpt-signed-in:auth:sign_out').click();
  await until(() => lastDialog() && lastDialog().getAttribute('aria-label') === t('provider.sub.sign_out_title', { name: live.providers.find((p) => p.id === 'chatgpt-signed-in').name }), 'the sign-out question');
  // the focus starts on cancel
  const q = lastDialog();
  const cancelBtn = q.querySelectorAll('button').find((b) => b.textContent === t('common.cancel'));
  assert.ok(cancelBtn && 'autofocus' in cancelBtn.attrs, 'cancel has the first focus');
  q.querySelector('.btn-primary').click();
  await until(() => sentTo('DELETE', '/api/providers/chatgpt-signed-in/auth').length === 1, 'signed out');
  await until(() => told().some((x) => x.startsWith('warn: ') && x.includes(t('provider.openai.revoke_unconfirmed', { names: t('settings.quote', { name: 'ChatGPT · 已登录' }) }))), 'the revocation not confirmed: said');
  m.end();
}

// ---- signed out, the last sign-in still listed as done: the account is
// what auth says (lead's note 2026-11-24 3); a deleted provider and the
// experimental type switched off say a revocation OpenAI did not confirm ----
{
  live = settingsWith();
  const n = live.providers.find((p) => p.id === 'chatgpt-none');
  n.login = { state: 'done', started_at: '2026-11-24T09:00:00Z' };
  // nobody uses Codex here: it can be switched off
  live.roles = live.roles.map((r) => (r.role === 'chapters' ? { ...r, provider_id: 'deepseek', model: 'deepseek-chat', effort: undefined, effort_levels: undefined } : r));
  live.providers.find((p) => p.id === 'codex').used_by_roles = [];
  baseRoutes();
  routes['DELETE /api/providers/chatgpt-warning'] = { snapshot_refs: 0, sign_out: { had_credential: true, revoked: false, revoke_error: { code: 'subauth.temporary', params: { provider: 'chatgpt-warning', reason: 'network' } } } };
  routes['DELETE /api/providers/chatgpt-expired'] = { snapshot_refs: 0 };
  routes['DELETE /api/experimental/codex_compat/ack'] = { sign_outs: [{ provider: 'Codex', had_credential: true, revoked: false }, { provider: 'Other', had_credential: false, revoked: false }] };
  const m = await mount();
  const row = rowOf(m.page, 'chatgpt-none');
  assert.ok(fk('set:prov:chatgpt-none:auth:sign_in'), 'signed out: the sign-in button');
  assert.ok(!textOf(row).includes(t('provider.sub.connected_plain')), 'never "connected" from the sign-in alone');
  told();
  // a signed-in provider deleted: signed out first, said in the question
  fk('set:prov:chatgpt-warning:menu').click();
  await settle(30);
  const del = doc.querySelectorAll('[role="menuitem"]').find((x) => x.textContent.includes(t('common.delete')));
  assert.ok(del, 'delete offered (no role uses it)');
  del.click();
  await until(() => lastDialog() && textOf(lastDialog()).includes(t('provider.sub.delete_signs_out')), 'the question says it signs out');
  lastDialog().querySelector('.btn-danger-solid').click();
  await until(() => sentTo('DELETE', '/api/providers/chatgpt-warning').length === 1, 'deleted');
  await until(() => told().some((x) => x.startsWith('warn: ') && x.includes(t('provider.openai.revoke_unconfirmed', { names: t('settings.quote', { name: 'ChatGPT · 带警告' }) }))), 'the revocation not confirmed: said');
  // without sign_out: nothing more than the deletion
  fk('set:prov:chatgpt-expired:menu').click();
  await settle(30);
  doc.querySelectorAll('[role="menuitem"]').find((x) => x.textContent.includes(t('common.delete'))).click();
  await until(() => lastDialog() && lastDialog().querySelector('.btn-danger-solid'), 'the question');
  lastDialog().querySelector('.btn-danger-solid').click();
  await until(() => sentTo('DELETE', '/api/providers/chatgpt-expired').length === 1, 'deleted');
  await settle(60);
  assert.ok(!told().some((x) => x.startsWith('warn: ')), 'no revocation note without sign_out');
  // the experimental type switched off (200 with sign_outs)
  fk('set:prov:codex:menu').click();
  await settle(30);
  doc.querySelectorAll('[role="menuitem"]').find((x) => x.textContent.includes(t('provider.openai.codex.turn_off'))).click();
  await until(() => lastDialog() && textOf(lastDialog()).includes(t('provider.openai.codex.turn_off_message', { names: t('settings.quote', { name: 'Codex' }) })), 'the question names its providers');
  lastDialog().querySelector('.btn-danger-solid').click();
  await until(() => sentTo('DELETE', '/api/experimental/codex_compat/ack').length === 1, 'switched off');
  await until(() => {
    const said = told();
    return said.some((x) => x.includes(t('provider.openai.revoke_unconfirmed', { names: t('settings.quote', { name: 'Codex' }) })));
  }, 'the revocation of Codex not confirmed: said (only the provider that had a sign-in)');
  m.end();
}

// ---- the dialog: family → option; a sign-in type's request ----
{
  live = settingsWith({ acked: false });
  baseRoutes();
  let created = null;
  routes['POST /api/providers'] = (b) => {
    created = b;
    return { status: 201, body: { ...clone(ex.providers.none), id: 'p-new', name: b.name } };
  };
  routes['POST /api/experimental/codex_compat/ack'] = (b) => {
    assert.equal(b.text_version, ex.experimental.codex_compat.text_version, 'the notice version shown');
    live = settingsWith({ acked: true });
    return { status: 204 };
  };
  const m = await mount();
  fk('set:prov:add').click();
  await settle(60);
  const d = lastDialog();
  assert.ok(d && d.className.includes('dlg-provider'), 'the provider dialog');
  for (const f of ['openai', 'anthropic', 'deepseek', 'other']) assert.ok(d.querySelector(`[data-fkey="dlg-ptype:${f}"]`), `the family ${f}`);
  const inputs = () => d.querySelectorAll('input');
  assert.equal(inputs()[0].getAttribute('maxlength'), '64', 'the name field first');
  const optPlan = d.querySelector('[data-fkey="dlg-ptype-opt:chatgpt_plan"]');
  const optCodex = d.querySelector('[data-fkey="dlg-ptype-opt:codex_compat"]');
  assert.ok(d.querySelector('[data-fkey="dlg-ptype-opt:openai"]') && optPlan && optCodex, 'three options under OpenAI');
  assert.ok(optCodex.disabled, 'Codex Compatibility locked');
  assert.ok(d.querySelector('.sub-credit'), 'the Credit-first note');
  assert.ok(textOf(d).includes(t('provider.sub.credit_first.title')), '(its title)');
  // the risk notice: "enable" only once ticked; the focus on the official choice
  d.querySelector('[data-fkey="oai:codex_compat:enable"]').click();
  await until(() => openDialogs().length === 2, 'the risk notice');
  const r = lastDialog();
  for (const k of ['p1', 'p2', 'p3', 'p4', 'p5']) assert.ok(textOf(r).includes(t(`provider.openai.risk.${k}`)), `paragraph ${k}`);
  const enable = r.querySelector('[data-fkey="sub:risk:enable"]');
  const official = r.querySelector('[data-fkey="sub:risk:official"]');
  assert.ok(enable.disabled, '"enable" waits for the box');
  assert.ok('autofocus' in official.attrs && official.className.includes('btn-primary'), 'the official integration is the main action');
  enable.click();
  await settle(30);
  assert.equal(sentTo('POST', '/api/experimental/codex_compat/ack').length, 0, 'nothing sent unticked');
  const box = r.querySelector('[data-fkey="sub:risk:confirm"]');
  box.checked = true;
  box.dispatchEvent(event('change'));
  assert.ok(!enable.disabled, '"enable" once ticked');
  enable.click();
  await until(() => sentTo('POST', '/api/experimental/codex_compat/ack').length === 1, 'the confirmation sent');
  await until(() => {
    const o = d.querySelector('[data-fkey="dlg-ptype-opt:codex_compat"]');
    return o && !o.disabled;
  }, 'Codex Compatibility unlocked and chosen');
  assertNoOverageField(d);
  // the official option: no address, key, balance, prices or tariff
  const plan = d.querySelector('[data-fkey="dlg-ptype-opt:chatgpt_plan"]');
  plan.checked = true;
  plan.dispatchEvent(event('change'));
  assertNoOverageField(d);
  const baseField = inputs().find((x) => x.getAttribute('type') === 'url');
  assert.ok(baseField.parentNode.hidden, 'the address hidden');
  assert.ok(d.querySelector('input[id="pv-key"]').parentNode.hidden, 'the key hidden');
  assert.equal(inputs()[0].value, t('provider.openai.option.plan.default_name'), 'the suggested name');
  d.querySelector('form').dispatchEvent(event('submit'));
  await until(() => created, 'created');
  assert.deepEqual(Object.keys(created).sort(), ['max_concurrency', 'name', 'rpm', 'type'], 'only the name, limits and type');
  assert.equal(created.type, 'chatgpt_plan');
  m.end();
}

// ---- the dialog for an API-key provider: the families keep the old form ----
{
  live = settingsWith();
  baseRoutes();
  const m = await mount();
  fk('set:prov:deepseek:edit').click();
  await settle(60);
  const d = lastDialog();
  const checked = d.querySelectorAll('input').find((x) => x.getAttribute('name') === 'dlg-ptype' && 'checked' in x.attrs);
  assert.ok(checked && checked.dataset.fkey === 'dlg-ptype:deepseek', `DeepSeek starts on its family (${checked ? checked.dataset.fkey : 'none'}, ${d.getAttribute('aria-label')})`);
  assert.equal(d.querySelector('[data-fkey="dlg-ptype-opt:chatgpt_plan"]'), null, 'no sign-in option for an existing API-key provider');
  const baseField = d.querySelectorAll('input').find((x) => x.getAttribute('type') === 'url');
  assert.ok(!baseField.parentNode.hidden, 'the address shown');
  d.dispatchEvent(event('cancel', { bubbles: false }));
  await settle(30);
  // an existing sign-in provider: its type stays
  fk('set:prov:codex:edit').click();
  await settle(60);
  const e = lastDialog();
  assert.equal(e.querySelector('[data-fkey="dlg-ptype:openai"]'), null, 'no family choice');
  assert.ok(textOf(e).includes(t('provider.sub.type_fixed')), 'its type stays, said');
  assertNoOverageField(e);
  m.end();
}

// ---- the roles: capabilities, the effort per model ----
{
  live = settingsWith();
  baseRoutes();
  const writes = [];
  for (const role of ['summary', 'chapters']) routes[`PUT /api/settings/roles/${role}`] = (b) => (writes.push({ role, ...b }), { status: 200, body: live });
  const m = await mount();
  // summary on the official provider: temperature and output limit greyed
  // out, the effort only the model's default (not verified)
  const tSum = fk('set:role:summary:temp');
  assert.ok(tSum.disabled, 'temperature greyed out');
  assert.ok((tSum.getAttribute('aria-describedby') || '').includes('rl-summary-temp_cap-hint'), 'and why');
  assert.ok(fk('set:role:summary:max_tokens').disabled, 'output limit greyed out');
  const effSum = fk('set:role:summary:effort');
  assert.ok(effSum && effSum.disabled, 'effort: the model default only');
  assert.equal(effSum.querySelectorAll('option').length, 1);
  assert.ok(textOf(m.page.querySelector('.rl-row[data-role="summary"]')).includes(t('provider.sub.effort.unverified')), 'not verified, said');
  // the model list from the catalog: display name and id
  const mSum = fk('set:role:summary:model');
  assert.ok(mSum.querySelectorAll('option').some((o) => o.textContent === 'GPT-6.2 Sol · gpt-6.2-sol'), 'the catalog names');
  // chapters on Codex: the model's levels, the saved one chosen
  const effCh = fk('set:role:chapters:effort');
  assert.ok(effCh && !effCh.disabled, 'effort per model');
  const opts = effCh.querySelectorAll('option');
  assert.deepEqual(opts.map((o) => o.value), ['', 'low', 'medium', 'high', 'xhigh'], 'the catalog levels, the default first');
  assert.ok(opts.find((o) => o.value === 'high').attrs.selected !== undefined, 'the saved level');
  assert.equal(opts[0].textContent, t('provider.sub.effort.default_named', { level: t('provider.sub.effort.level.medium') }), "the model's default named");
  effCh.value = 'xhigh';
  effCh.dispatchEvent(event('change'));
  fk('set:roles:save').click();
  await until(() => writes.length === 1, 'saved');
  assert.equal(writes[0].role, 'chapters');
  assert.equal(writes[0].params.effort, 'xhigh', 'the effort sent');
  assert.ok(!('temperature' in writes[0].params) && !('max_tokens' in writes[0].params), 'no temperature or output limit sent');
  m.end();
}

// ---- R114 M2: the last sign-in's outcome whatever the account's state ----
{
  live = settingsWith();
  const set = (id, patch) => Object.assign(live.providers.find((p) => p.id === id), patch);
  const denied = { code: 'subauth.denied', params: { provider: 'x' } };
  set('chatgpt-expired', { login: { state: 'failed', started_at: '2026-11-24T09:00:00Z', error: denied } });
  set('chatgpt-no-plan', { login: { state: 'failed', started_at: '2026-11-24T09:00:00Z', error: { code: 'subauth.timeout', params: {} } } });
  set('chatgpt-unreadable', { auth: { state: 'error', error: { code: 'subauth.config', params: { provider: 'chatgpt-unreadable', reason: 'invalid_client' } }, reset_suggested: true }, login: { state: 'failed', started_at: '2026-11-24T09:00:00Z', error: denied } });
  set('chatgpt-warning', { login: { state: 'cancelled', started_at: '2026-11-24T09:00:00Z' } });
  baseRoutes();
  const m = await mount();
  const ex1 = textOf(rowOf(m.page, 'chatgpt-expired'));
  assert.ok(ex1.includes(t('errors.subauth.reauth')) && ex1.includes(t('errors.subauth.denied', denied.params)), 'expired: the account and the refusal in the browser');
  const np1 = textOf(rowOf(m.page, 'chatgpt-no-plan'));
  assert.ok(np1.includes(t('errors.subauth.missing_plan_scope', { provider: 'chatgpt-no-plan' })) && np1.includes(t('errors.subauth.timeout')), 'no plan usage: the account and the time-out');
  const er1 = rowOf(m.page, 'chatgpt-unreadable');
  assert.ok(textOf(er1).includes(t('errors.subauth.config', { provider: 'chatgpt-unreadable', reason: 'invalid_client' })) && textOf(er1).includes(t('errors.subauth.denied', denied.params)), 'error: the registration and the refusal');
  assert.ok(fk('set:prov:chatgpt-unreadable:auth:reset'), 'error: register again');
  assert.ok(textOf(rowOf(m.page, 'chatgpt-warning')).includes(t('errors.subauth.cancelled')), 'signed in: a cancelled sign-in said');
  // the buttons name where the focus goes once they are gone (R114 should-6)
  const sb = fk('set:prov:chatgpt-none:auth:sign_in');
  assert.ok(sb && sb.dataset.fnext === 'set:prov:chatgpt-none:auth:cancel set:prov:chatgpt-none:auth:sign_out', `sign in: fnext (${sb && sb.dataset.fnext})`);
  assert.ok(fk('set:prov:chatgpt-signed-in:auth:sign_out').dataset.fnext.startsWith('set:prov:chatgpt-signed-in:auth:sign_in'), 'sign out: fnext');
  // the role's provider shows its mark (R114 should-1)
  const provCell = m.page.querySelector('.rl-row[data-role="summary"]').querySelector('.rl-prov-mark');
  assert.ok(provCell && provCell.querySelectorAll('img').length === 2, "the role's provider mark");
  m.end();
}

// ---- R114 M3: an Anthropic provider at DeepSeek's address keeps its type ----
{
  live = settingsWith();
  const an = live.providers.find((p) => p.type === 'anthropic');
  an.base_url = 'https://api.deepseek.com/anthropic';
  baseRoutes();
  const patches = [];
  routes[`PATCH /api/providers/${an.id}`] = (b) => (patches.push(b), { status: 200, body: { ...an, ...b } });
  const m = await mount();
  fk(`set:prov:${an.id}:edit`).click();
  await settle(60);
  const d = lastDialog();
  const checkedFamily = () => d.querySelectorAll('input').find((x) => x.getAttribute('name') === 'dlg-ptype' && x.checked !== false && 'checked' in x.attrs);
  assert.equal(checkedFamily().dataset.fkey, 'dlg-ptype:anthropic', 'opens on the Anthropic family (its type)');
  const pick = (f) => {
    const r = d.querySelector(`[data-fkey="dlg-ptype:${f}"]`);
    r.checked = true;
    r.dispatchEvent(event('change'));
  };
  pick('deepseek');
  pick('anthropic');
  d.querySelector('form').dispatchEvent(event('submit'));
  await until(() => patches.length === 1, 'saved');
  assert.equal(patches[0].type, 'anthropic', 'the type stays Anthropic');
  assert.equal(patches[0].base_url, 'https://api.deepseek.com/anthropic', 'and its address');
  m.end();
}

// ---- R114 should-9: the experimental sign-in in its own words, a plain button ----
{
  live = settingsWith();
  const cx = live.providers.find((p) => p.id === 'codex');
  cx.auth = { state: 'none' };
  baseRoutes();
  const url = 'https://auth.openai.com/oauth/authorize?state=test-state';
  routes['POST /api/providers/codex/auth/login'] = () => ({ status: 202, body: { state: 'waiting', auth_url: url, started_at: '2026-11-24T10:00:00Z' } });
  routes['GET /api/providers/codex/auth/login'] = { state: 'waiting', auth_url: url, started_at: '2026-11-24T10:00:00Z' };
  const m = await mount();
  const row = rowOf(m.page, 'codex');
  const mark = row.querySelector('.pv-avatar-mark');
  assert.ok(mark && mark.querySelectorAll('img').length === 0 && mark.querySelector('.sub-mark-code'), "Codex Compatibility: a line icon, never OpenAI's mark (R114 should-2)");
  const b = fk('set:prov:codex:auth:sign_in');
  assert.ok(b && !b.className.includes('oai-continue'), "a plain button, not OpenAI's");
  opened.length = 0;
  b.click();
  await until(() => textOf(rowOf(m.page, 'codex')).includes(t('provider.openai.codex.waiting')), 'its own waiting line');
  assert.ok(!textOf(rowOf(m.page, 'codex')).includes(t('provider.openai.waiting')), "not the official sign-in's words");
  assert.equal(opened[0], url);
  m.end();
}

// ---- R114 should-4: a locked experimental provider ----
{
  live = settingsWith({ acked: false });
  live.roles = live.roles.map((r) => (r.role === 'chapters' ? { ...r, provider_id: 'deepseek', model: 'deepseek-chat', effort: undefined, effort_levels: undefined } : r));
  baseRoutes();
  const m = await mount();
  const row = rowOf(m.page, 'codex');
  assert.ok(textOf(row).includes(t('provider.sub.locked')), 'locked: said');
  assert.ok(fk('set:prov:codex:enable'), 'locked: "learn more and enable…"');
  assert.equal(fk('set:prov:codex:auth:sign_in'), null, 'locked: no sign-in');
  fk('set:prov:codex:menu').click();
  await settle(30);
  const items = doc.querySelectorAll('[role="menuitem"]').map((x) => x.textContent);
  assert.ok(!items.some((x) => x.includes(t('settings.provider.test')) || x.includes(t('provider.sub.catalog.update'))), `no test or model list in the menu (${items.join(' / ')})`);
  for (const fn of doc.listeners.keydown || []) fn(event('keydown', { key: 'Escape' }));
  for (const mm of doc.querySelectorAll('[role="menu"]')) mm.remove();
  // its edit leads to the risk notice
  fk('set:prov:codex:edit').click();
  await until(() => lastDialog() && lastDialog().getAttribute('aria-label') === t('provider.openai.risk.title'), 'edit: the risk notice first');
  lastDialog().dispatchEvent(event('cancel', { bubbles: false }));
  await settle(30);
  m.end();
}

// An imported provider waiting for a renewed acknowledgement is not sent
// through login or resume. Confirmation is the only action that unlocks it.
{
  live = settingsWith({ acked: false });
  const p = clone(ex.codex_providers.reack);
  p.wait = { waiting_for: 'provider_auth', reason: 'provider_auth' };
  live.providers[live.providers.findIndex((x) => x.id === p.id)] = p;
  baseRoutes();
  routes['POST /api/experimental/codex_compat/ack'] = (b) => {
    assert.equal(b.text_version, live.experimental.codex_compat.text_version);
    live.experimental.codex_compat.acked = true;
    live.providers[live.providers.indexOf(p)] = clone(ex.providers.codex);
    return { status: 204, body: null };
  };
  const start = calls.length;
  const m = await mount();
  assert.ok(fk('set:prov:codex:enable').textContent.includes(t('provider.openai.codex.reack')));
  assert.ok(!fk('set:prov:codex:wait:signin') && !fk('set:prov:codex:wait:resume') && !fk('set:prov:codex:account:credits'));
  fk('set:prov:codex:wait:reack').click();
  await until(() => fk('sub:risk:confirm'), 'risk notice, not a login');
  assert.ok(lastDialog().textContent.includes(t('provider.openai.risk.p2b')), 'new credits warning appears before renewed confirmation');
  assert.ok(lastDialog().textContent.indexOf(t('provider.openai.risk.p2')) < lastDialog().textContent.indexOf(t('provider.openai.risk.p2b')) && lastDialog().textContent.indexOf(t('provider.openai.risk.p2b')) < lastDialog().textContent.indexOf(t('provider.openai.risk.p3')), 'credits warning is between paragraphs 2 and 3');
  assert.ok(!calls.slice(start).some((c) => c.path.startsWith('/api/providers/codex/')), 'no account/probe/login or resume while locked');
  const box = fk('sub:risk:confirm');
  box.checked = true;
  box.dispatchEvent(event('change'));
  fk('sub:risk:enable').click();
  await until(() => fk('set:prov:codex:auth:sign_out'), 'the signed-in state returned after confirmation');
  await until(() => rowOf(m.page, 'codex')?.querySelectorAll('.pu-note').some((n) => n.textContent === t('provider.sub.usage.credits', { balance: '12.5' })), 'the newly unlocked account read completed');
  assert.equal(calls.slice(start).filter((c) => c.method === 'GET' && c.path === '/api/providers/codex/account').length, 1, 'one account read after acknowledgement');
  assert.ok(!calls.slice(start).some((c) => c.path === '/api/providers/codex/auth/login' || c.path === '/api/providers/codex/resume'), 'ack does not sign in or retry in the UI');
  m.end();
}

// Compact summaries keep the facts needed to decide whether to open them.
// Warning-bearing folds are attention notices: they start open and cannot be
// collapsed until the warning has gone away.
{
  live = settingsWith();
  const warningProvider = clone(ex.providers.claude_cli);
  live.providers.push(warningProvider);
  baseRoutes();
  const warningResource = clone(ex.codex_resources.find((r) => r.id === 'codex'));
  warningResource.id = warningProvider.id;
  warningResource.name = warningProvider.name;
  warningResource.plan_usage = {
    available: true,
    windows: [{ id: 'primary', used_percent: 91, window_seconds: 18000 }],
    fetched_at: '2026-10-23T13:58:00Z',
    stale: true,
    overage: 'in_use',
    error: { code: 'codexusage.temporary', params: {} },
  };
  snapshot = {
    providers: [
      ...ex.resources,
      warningResource,
      { id: 'deepseek', balance_error: 'balance query failed', tariff_state: { peak: true } },
    ],
  };
  const m = await mount();

  const factsFold = rowOf(m.page, 'deepseek').querySelector('.pv-facts-fold');
  const factsSummary = factsFold.querySelector('summary').textContent;
  for (const key of ['settings.provider.concurrency', 'settings.provider.rpm', 'settings.provider.balance', 'settings.tariff.fact']) {
    assert.ok(factsSummary.includes(t(key)), `API-key summary includes ${key}`);
  }
  // the current pricing state, not the schedule; the prices stay in the facts
  assert.ok(factsSummary.includes(t('tariff.tag.peak')), `the summary says peak pricing applies now: ${factsSummary}`);
  assert.ok(!factsSummary.includes(t('settings.provider.price')), `the prices are not repeated in the summary: ${factsSummary}`);
  assert.ok(!factsSummary.includes('09:00'), `the tariff schedule is not repeated in the summary: ${factsSummary}`);
  // the old-limits banner: one sentence, the whole explanation (DeepSeek
  // limits only the requests at a time, per account) one click away
  const limitsBanner = rowOf(m.page, 'deepseek').querySelector('.pv-limits');
  const limitsMore = limitsBanner && limitsBanner.querySelector('details');
  assert.ok(limitsMore && !limitsMore.open, 'the old-limits banner shows one sentence with its explanation folded');
  const limitsSummary = limitsMore.querySelector('summary').textContent;
  const limitsFull = limitsMore.querySelector('p').textContent;
  assert.ok(limitsSummary.length < limitsFull.length && !limitsSummary.includes('DeepSeek') && limitsFull.includes('DeepSeek'), `summary: ${limitsSummary} | details: ${limitsFull}`);
  assert.ok(factsFold.hasAttribute('open'), 'a balance error forces the provider facts open');
  factsFold.open = false;
  factsFold.dispatchEvent(event('toggle', { bubbles: false }));
  assert.equal(factsFold.open, true, 'a balance-error provider cannot be collapsed');

  const warningFold = rowOf(m.page, warningProvider.id).querySelector('.pv-sub-usage-fold');
  const warningSummary = warningFold.querySelector('summary').textContent;
  for (const warning of [t('provider.sub.usage.overage_in_use'), t('errors.codexusage.temporary'), t('provider.sub.usage.stale')]) {
    assert.ok(warningSummary.includes(warning), `subscription summary includes ${warning}`);
  }
  assert.ok(warningFold.hasAttribute('open'), 'subscription warnings force the usage fold open');
  warningFold.open = false;
  warningFold.dispatchEvent(event('toggle', { bubbles: false }));
  assert.equal(warningFold.open, true, 'subscription warnings cannot be collapsed');

  m.end();
  snapshot = null;
}

// The examples from the Codex account routes: local resource ticks do not
// ask for the account. Only the matching SSE or an explicit action does.
{
  live = settingsWith();
  baseRoutes();
  const ids = Object.keys(ex.codex_accounts);
  // sent records dispatch synchronously; calls records arrival at the fake
  // server *after* its delay. Count requests this mount actually started.
  const start = sent.length;
  for (const id of ids) {
    if (id !== 'codex') live.providers.push(clone(ex.codex_providers[id]));
    routes[`GET /api/providers/${id}/account`] = ex.codex_accounts[id];
  }
  const m = await mount();
  const account = (id) => rowOf(m.page, id).querySelector('.pv-plan-account');
  const matching = (method, suffix) => sent.slice(start).filter((s) => s.startsWith(`${method} `) && s.endsWith(suffix));
  const before = (method, suffix) => matching(method, suffix).length;
  const refresh = (id) => fk(`set:prov:${id}:account:refresh`);
  const fresh = account('codex');
  assert.equal(fresh.querySelectorAll('.pu-win').length, 3, 'all the reported windows, including the extra labelled one');
  assert.ok(fresh.textContent.includes('37.5%') && fresh.textContent.includes('GPT-6.2 Sol') && fresh.querySelectorAll('.pu-note').some((n) => n.textContent === t('provider.sub.usage.credits', { balance: '12.5' })), 'the reported precision, label and balance');
  assert.equal(fresh.querySelectorAll('.pu-win-reset').length, 2, 'no invented reset time');
  assert.ok(fk('set:prov:codex:account:credits') && refresh('codex'), 'signed in with both capabilities');
  assert.ok(account('codex-unlimited').textContent.includes(t('provider.sub.usage.credits_unlimited')));
  assert.ok(account('codex-failed').textContent.includes(t('errors.codexusage.blocked')) && account('codex-failed').textContent.includes(t('provider.sub.usage.unavailable')));
  assert.ok(account('codex-no-balance').textContent.includes(t('provider.sub.usage.stale')) && account('codex-no-balance').textContent.includes(t('errors.codexusage.temporary')) && account('codex-no-balance').textContent.includes(t('provider.openai.codex.no_balance')));
  assert.ok(account('codex-never').textContent.includes(t('provider.sub.usage.unavailable')) && !account('codex-never').querySelector('.meter') && refresh('codex-never'));
  assert.ok(account('codex-passive').textContent.includes(t('provider.sub.usage.passive', { time: '' }).trim()), 'the existing reading is labelled passive');
  const manual = refresh('codex-passive');
  assert.ok(manual && !manual.disabled && manual.getAttribute('aria-disabled') !== 'true', 'an explicit refresh is available on the capable account');
  assert.equal(before('POST', '/account/refresh'), 0, 'showing the passive report did not force a refresh');
  assert.ok(!fk('set:prov:chatgpt-signed-in:account:refresh') && !fk('set:prov:chatgpt-signed-in:account:credits'));
  assert.equal(before('GET', '/account'), ids.length);
  assert.deepEqual(matching('GET', '/account').sort(), ids.map((id) => `GET /api/providers/${id}/account`).sort(), 'exactly one read per capable account and none for other providers');
  m.view.onResources({ providers: [] });
  m.view.onChanged({ kind: 'provider_usage', id: 'chatgpt-signed-in' });
  await settle(30);
  assert.equal(before('GET', '/account'), ids.length, 'resources and unrelated events do not query accounts');
  // A slow refresh which fails in the 200 body: no optimistic clearing,
  // no automatic forced query, and no second POST if the user clicks twice.
  // The response still belongs to the current row; only its reported usage changes.
  const codexWithUsage = (id) => ({ ...ex.codex_accounts.codex, plan_usage: ex.codex_accounts[id].plan_usage });
  let answer;
  routes['POST /api/providers/codex/account/refresh'] = () => new Promise((done) => { answer = () => done({ status: 200, body: codexWithUsage('codex-no-balance') }); });
  refresh('codex').click();
  await until(() => answer, 'manual refresh');
  refresh('codex').click();
  assert.ok(fresh.querySelectorAll('.pu-note').some((n) => n.textContent === t('provider.sub.usage.credits', { balance: '12.5' })) && refresh('codex').getAttribute('aria-disabled') === 'true');
  answer();
  await until(() => fresh.textContent.includes(t('provider.sub.usage.stale')), 'the returned stale snapshot');
  assert.equal(before('POST', '/account/refresh'), 1);
  routes['GET /api/providers/codex/account'] = codexWithUsage('codex-unlimited');
  doc.visibilityState = 'hidden';
  m.view.onChanged({ kind: 'provider_usage', id: 'codex' });
  await settle(30);
  assert.equal(before('GET', '/account'), ids.length, 'no account queries while the page is hidden');
  doc.visibilityState = 'visible';
  for (const fn of doc.listeners.visibilitychange || []) fn();
  await until(() => fresh.textContent.includes(t('provider.sub.usage.credits_unlimited')), 'the changed account alone');
  assert.equal(before('GET', '/account'), ids.length + 1);
  // A late reply for the old account must never become the new account's reading.
  let oldAnswer;
  routes['GET /api/providers/codex/account'] = () => new Promise((done) => { oldAnswer = () => done({ status: 200, body: ex.codex_accounts.codex }); });
  m.view.onChanged({ kind: 'provider_usage', id: 'codex' });
  await until(() => oldAnswer, 'the old account read');
  const p = live.providers.find((p) => p.id === 'codex');
  p.auth = { ...p.auth, since: '2026-10-24T16:00:00Z' };
  routes['GET /api/providers/codex/account'] = { ...ex.codex_accounts['codex-never'], auth: p.auth };
  await m.view.refresh();
  oldAnswer();
  await settle(40);
  assert.ok(!account('codex').querySelectorAll('.pu-note').some((n) => n.textContent === t('provider.sub.usage.credits', { balance: '12.5' })) && !account('codex').querySelector('.meter'), 'no old balance or windows after switching accounts');
  m.end();
}

// Identical stale usage and display fields: only a different login makes the report unusable.
{
  const { settingsPlanAccounts } = await import(new URL('provider_codex_account.js', base).href);
  const p = clone(ex.providers.codex);
  p.auth.login_binding = crypto.randomUUID();
  const same = { ...ex.codex_accounts.codex, auth: p.auth, plan_usage: ex.codex_accounts['codex-no-balance'].plan_usage };
  const other = { ...same, auth: { ...p.auth, login_binding: crypto.randomUUID() } };
  assert.ok(p.auth.login_binding && other.auth.login_binding && p.auth.login_binding !== other.auth.login_binding);
  baseRoutes();
  routes['GET /api/providers/codex/account'] = same;
  routes['POST /api/providers/codex/account/refresh'] = other;
  let reloads = 0;
  const accounts = settingsPlanAccounts(undefined, () => { reloads++; });
  accounts.sync([p]);
  const host = accounts.block(p.id);
  body.append(host);
  const stale = t('provider.sub.usage.stale'), reason = t('errors.codexusage.temporary');
  try {
    await until(() => host.textContent.includes(stale) && host.textContent.includes(reason) && host.querySelector('.meter'), 'the same login can show stale usage');
    host.querySelector('[data-fkey="set:prov:codex:account:refresh"]').click();
    await until(() => reloads === 1, 'the different login prompted a settings reread');
    assert.ok(host.textContent.includes(t('provider.sub.usage.unavailable')) && !host.textContent.includes(stale) && !host.textContent.includes(reason) && !host.querySelector('.meter'), 'a stale report from another login stays hidden');
  } finally { accounts.clear(); host.remove(); }
}

// ---- R114: a sign-in type's edit sends exactly its own fields ----
{
  live = settingsWith();
  baseRoutes();
  const cli = clone(ex.providers.claude_cli);
  live.providers.push(cli);
  // Even a stale Codex row with the old value must not offer or submit it.
  live.providers.find((p) => p.id === 'codex').allow_paid_overage = true;
  const bodies = {};
  for (const id of ['chatgpt-signed-in', 'codex', cli.id]) routes[`PATCH /api/providers/${id}`] = (b) => ((bodies[id] = b), { status: 200, body: { ...live.providers.find((p) => p.id === id), ...b } });
  const m = await mount();
  fk('set:prov:chatgpt-signed-in:edit').click();
  await settle(60);
  let d = lastDialog();
  assertNoOverageField(d);
  const nameField = d.querySelectorAll('input')[0];
  nameField.value = 'ChatGPT 2';
  nameField.dispatchEvent(event('input'));
  d.querySelector('form').dispatchEvent(event('submit'));
  await until(() => bodies['chatgpt-signed-in'], 'saved');
  assert.deepEqual(Object.keys(bodies['chatgpt-signed-in']).sort(), ['max_concurrency', 'name', 'rpm'], 'name and limits only (no overage field in its view)');
  fk('set:prov:codex:edit').click();
  await settle(60);
  d = lastDialog();
  assertNoOverageField(d);
  d.querySelector('form').dispatchEvent(event('submit'));
  await until(() => bodies.codex, 'Codex saved');
  assert.deepEqual(Object.keys(bodies.codex).sort(), ['max_concurrency', 'name', 'rpm']);
  fk('set:prov:' + cli.id + ':edit').click();
  await settle(60);
  d = lastDialog();
  const box = d.querySelector('input[id="pv-overage"]');
  assert.ok(box && !box.closest('.dlg-field').hidden, 'Claude CLI offers the switch');
  assert.equal(box.closest('.dlg-field').querySelector('.dlg-hint').textContent, t('provider.anthropic.overage.desc'));
  box.checked = true;
  box.dispatchEvent(event('change'));
  d.querySelector('form').dispatchEvent(event('submit'));
  await until(() => bodies[cli.id], 'Claude CLI saved');
  assert.deepEqual(Object.keys(bodies[cli.id]).sort(), ['allow_paid_overage', 'max_concurrency', 'name', 'rpm']);
  assert.equal(bodies[cli.id].allow_paid_overage, true);
  m.end();
}

// ---- R114: the polling stops when the page goes, and with a deleted provider ----
{
  live = settingsWith();
  baseRoutes();
  routes['GET /api/providers/chatgpt-waiting/auth/login'] = ex.logins.waiting;
  let m = await mount();
  await until(() => PS.signInPolling('chatgpt-waiting'), 'the waiting sign-in polled');
  m.end();
  assert.equal(PS.signInCount(), 0, 'the page gone: no sign-in followed');
  live = settingsWith();
  m = await mount();
  await until(() => PS.signInPolling('chatgpt-waiting'), 'polled again');
  live = settingsWith();
  live.providers = live.providers.filter((p) => p.id !== 'chatgpt-waiting');
  m.view.onChanged({ kind: 'settings' });
  await until(() => !PS.signInPolling('chatgpt-waiting'), 'the deleted provider is no longer polled');
  m.end();
}

// ---- R114 should-3, should-7: usage in place; a refused request cleared by a refresh ----
{
  live = settingsWith();
  baseRoutes();
  routes['POST /api/providers/chatgpt-expired/auth/login'] = () => ({ status: 409, body: { error: { code: 'subauth.login_running', params: { provider: 'chatgpt-expired', running: 'ChatGPT · 登录等待中' } } } });
  snapshot = { providers: [{ id: 'chatgpt-signed-in', name: 'x', today: { requests: 1, prompt_tokens: 10, cache_hit_tokens: 0, completion_tokens: 5 }, equiv_cost_today: 0.01, equiv_currency: 'USD', equiv_partial: false, usage_missing_requests: 0 }] };
  const m = await mount();
  const before = rowOf(m.page, 'chatgpt-signed-in');
  snapshot = { providers: [{ ...snapshot.providers[0], today: { requests: 2, prompt_tokens: 99, cache_hit_tokens: 0, completion_tokens: 9 }, equiv_cost_today: 0.02 }] };
  m.view.onResources(snapshot);
  await settle(30);
  assert.ok(rowOf(m.page, 'chatgpt-signed-in') === before && before.isConnected, 'the tokens moved: the row is not drawn anew');
  assert.ok(before.querySelector('.pv-sub-usage'), 'its usage cells have their place');
  // another sign-in running: said; read again, no longer
  fk('set:prov:chatgpt-expired:auth:sign_in').click();
  const running = t('errors.subauth.login_running', { provider: 'chatgpt-expired', running: 'ChatGPT · 登录等待中' });
  await until(() => textOf(rowOf(m.page, 'chatgpt-expired')).includes(running), 'refused: said');
  const reads = sentTo('GET', '/api/settings').length;
  live.providers.find((p) => p.id === 'codex').name = 'Test Codex';
  m.view.onChanged({ kind: 'settings' });
  await until(() => sentTo('GET', '/api/settings').length > reads && textOf(rowOf(m.page, 'codex')).includes('Test Codex'), 'a background redraw for another provider');
  assert.ok(textOf(rowOf(m.page, 'chatgpt-expired')).includes(running), 'a new refusal stays readable after an unrelated settings change');
  live = settingsWith();
  await m.view.refresh();
  await until(() => !textOf(rowOf(m.page, 'chatgpt-expired')).includes(running), 'the settings read again: the old refusal gone');
  snapshot = null;
  m.end();
}

// ---- R114 should-8: switched off from the dialog while a role uses it ----
{
  live = settingsWith();
  baseRoutes();
  const m = await mount();
  const offBefore = sentTo('DELETE', '/api/experimental/codex_compat/ack').length;
  fk('set:prov:add').click();
  await settle(60);
  const d = lastDialog();
  d.querySelector('[data-fkey="oai:codex_compat:off"]').click();
  await until(() => lastDialog() && lastDialog() !== d && textOf(lastDialog()).includes(t('provider.openai.codex.turn_off_in_use', { roles: t('settings.quote', { name: t('role.chapters') }) })), 'in use: said');
  lastDialog().querySelector('.btn-primary').click();
  await until(() => !d.open, 'the provider dialog closed before going to the roles');
  assert.equal(sentTo('DELETE', '/api/experimental/codex_compat/ack').length, offBefore, 'nothing switched off');
  m.end();
}

// ---- R114 follow-up: signed in, the provider waits for provider_auth;
// a mark by the host only ----
{
  live = settingsWith();
  const si = live.providers.find((p) => p.id === 'chatgpt-signed-in');
  si.wait = { waiting_for: 'provider_auth', reason: 'provider_auth', since: '2026-11-24T09:00:00Z' };
  // a relay at another address that queries DeepSeek's balance
  const relay = live.providers.find((p) => p.id === '01JPRV0000000000000000000B');
  relay.balance_api = 'deepseek';
  baseRoutes();
  let posts = 0;
  routes['POST /api/providers/chatgpt-signed-in/auth/login'] = () => (posts++, { status: 202, body: { state: 'waiting', auth_url: 'https://auth.openai.com/api/accounts/authorize?state=test-state', started_at: '2026-11-24T10:00:00Z' } });
  routes['GET /api/providers/chatgpt-signed-in/auth/login'] = { state: 'waiting', auth_url: 'https://auth.openai.com/api/accounts/authorize?state=test-state', started_at: '2026-11-24T10:00:00Z' };
  const m = await mount();
  // the row offers signing in again next to the account
  const again = fk('set:prov:chatgpt-signed-in:auth:sign_in');
  assert.ok(again && textOf(rowOf(m.page, 'chatgpt-signed-in')).includes(t('provider.sub.connected', { account: 'you@example.com' })), 'signed in and waiting for a sign-in: the sign-in button with the account');
  // the wait line's "sign in again" (provider_usage.js onSignIn) starts it
  // as the row's button does: POST …/auth/login
  await PS.signInProvider('chatgpt-signed-in');
  assert.equal(posts, 1, 'signInProvider: POST …/auth/login');
  await until(() => fk('set:prov:chatgpt-signed-in:auth:cancel'), 'the row follows that sign-in (waiting)');
  assert.ok(fk('set:prov:chatgpt-signed-in:auth:link'), 'the page offered again in the waiting line');
  // the relay keeps its letter (the mark by the host only); the dialog's
  // family is still DeepSeek's (as settings.IsDeepSeek)
  const r = rowOf(m.page, '01JPRV0000000000000000000B');
  assert.ok(!r.querySelector('.pv-avatar-mark') && r.querySelector('.pv-avatar').textContent.length === 1, 'a relay with the DeepSeek balance query: its letter, not DeepSeek\'s mark');
  m.end();
  const ic = PS.typeIcon({ type: 'openai', base_url: 'https://openrouter.ai/api/v1', balance_api: 'deepseek', name: 'Router' });
  assert.ok(ic.textContent === 'R' && ic.querySelectorAll('img').length === 0, 'typeIcon: by the host only');
  assert.equal(PS.typeIcon({ type: 'openai', base_url: 'https://api.deepseek.com', balance_api: 'none', name: 'x' }).querySelectorAll('img').length, 2, "DeepSeek's host: its mark");
}

// ---- T7b: the account reads of a settings page, told apart by the page that sent them ----
// Five pages one after another, six capable accounts each: every page reads
// each account exactly once (one account read twice and another not at all
// cannot add up to the right total), every read carries its own page's
// signal, and a page that is gone sends nothing more: not a deferred read,
// not a re-read or a settings read after a late answer.
{
  const reads = []; // {id, signal, aborted at dispatch}
  const inner = globalThis.fetch;
  globalThis.fetch = (url, init = {}) => {
    const hit = /^\/api\/providers\/([^/?]+)\/account(\?|$)/.exec(String(url));
    if (hit && (init.method || 'GET') === 'GET') reads.push({ id: decodeURIComponent(hit[1]), signal: init.signal, aborted: !!init.signal?.aborted });
    return inner(url, init);
  };
  const ids = Object.keys(ex.codex_accounts);
  assert.equal(ids.length, 6);
  const signals = new Set();
  for (let round = 0; round < 5; round++) {
    live = settingsWith();
    baseRoutes();
    for (const id of ids) {
      if (id !== 'codex') live.providers.push(clone(ex.codex_providers[id]));
      routes[`GET /api/providers/${id}/account`] = () => new Promise((done) => setTimeout(() => done({ status: 200, body: ex.codex_accounts[id] }), 20));
    }
    // one answer still on its way when the page goes
    let late;
    routes['GET /api/providers/codex-never/account'] = () => new Promise((done) => { late = () => done({ status: 200, body: ex.codex_accounts['codex-never'] }); });
    const start = reads.length;
    const m = await mount();
    await until(() => reads.length - start >= ids.length && late, `round ${round}: the account reads`);
    await settle(60);
    const mine = reads.slice(start);
    const pages = new Set(mine.map((r) => r.signal));
    assert.ok(pages.size === 1 && mine[0].signal && !signals.has(mine[0].signal) && mine.every((r) => !r.aborted), `round ${round}: every read from this page, none from another`);
    for (const id of ids) assert.equal(mine.filter((r) => r.id === id).length, 1, `round ${round}: ${id} read exactly once`);
    const signal = mine[0].signal;
    signals.add(signal);
    // hidden: a usage event defers its read; then the page goes, its late
    // answer arrives, the window shows again
    doc.visibilityState = 'hidden';
    m.view.onChanged({ kind: 'provider_usage', id: 'codex' });
    const settingsReads = sentTo('GET', '/api/settings').length;
    m.end();
    assert.ok(signal.aborted, `round ${round}: the page's signal ends with it`);
    late();
    doc.visibilityState = 'visible';
    for (const fn of doc.listeners.visibilitychange || []) fn();
    await settle(60);
    assert.equal(reads.length - start, ids.length, `round ${round}: nothing sent after the page went`);
    assert.equal(sentTo('GET', '/api/settings').length, settingsReads, `round ${round}: a late answer reads nothing for a page that is gone`);
  }
  globalThis.fetch = inner;
}

// ---- T7b: a sign-in answered after its page went, or after its provider was locked, opens nothing ----
{
  live = settingsWith();
  baseRoutes();
  let answer;
  routes['POST /api/providers/chatgpt-none/auth/login'] = () => new Promise((done) => { answer = () => done({ status: 202, body: clone(ex.logins.waiting) }); });
  let m = await mount();
  const before = opened.length;
  fk('set:prov:chatgpt-none:auth:sign_in').click();
  await until(() => answer, 'the sign-in request');
  m.end();
  answer();
  await settle(60);
  assert.equal(opened.length, before, 'the page is gone: no authorization page');
  // the same page, the provider locked meanwhile (its notice withdrawn)
  live = settingsWith();
  live.providers.find((p) => p.id === 'codex').auth = { state: 'none' };
  baseRoutes();
  answer = null;
  routes['POST /api/providers/codex/auth/login'] = () => new Promise((done) => { answer = () => done({ status: 202, body: clone(ex.logins.waiting) }); });
  m = await mount();
  fk('set:prov:codex:auth:sign_in').click();
  await until(() => answer, 'the experimental sign-in request');
  live = settingsWith({ acked: false });
  await m.view.refresh();
  await until(() => fk('set:prov:codex:enable'), 'locked meanwhile');
  answer();
  await settle(60);
  assert.equal(opened.length, before, 'locked meanwhile: no authorization page');
  assert.ok(!fk('set:prov:codex:auth:link'), 'and no waiting line for it');
  m.end();
}

// ---- T7b: "use the official integration" while the capability table is still on its way ----
// Both buttons that lead there (the locked row's, the wait line's) open the
// provider dialog on the official plan once the table came, never on the
// Platform API option before it.
for (const entry of ['row', 'wait']) {
  live = settingsWith({ acked: false });
  if (entry === 'wait') {
    const p = clone(ex.codex_providers.reack);
    p.wait = { waiting_for: 'provider_auth', reason: 'provider_auth' };
    live.providers[live.providers.findIndex((x) => x.id === p.id)] = p;
  }
  baseRoutes();
  let types;
  routes['GET /api/provider-types'] = () => new Promise((done) => { types = () => done({ status: 200, body: ex.provider_types }); });
  const m = await mount();
  await until(() => types, `${entry}: the capability table asked for`);
  fk(entry === 'row' ? 'set:prov:codex:enable' : 'set:prov:codex:wait:reack').click();
  await until(() => fk('sub:risk:official'), `${entry}: the risk notice`);
  fk('sub:risk:official').click();
  await settle(60);
  assert.ok(!openDialogs().some((d) => d.getAttribute('aria-label') === t('settings.provider.add')), `${entry}: no provider dialog before the table`);
  types();
  await until(() => fk('dlg-ptype-opt:chatgpt_plan'), `${entry}: the official option once the table came`);
  const d = lastDialog();
  assert.ok('checked' in fk('dlg-ptype-opt:chatgpt_plan').attrs && !('checked' in fk('dlg-ptype-opt:openai').attrs), `${entry}: the official plan chosen, not the Platform API`);
  assert.ok(d.querySelector('input[id="pv-key"]').parentNode.hidden, `${entry}: no API key field`);
  m.end();
}

// Risky catalog choices require an explicit, reversible decision.
{
  live = settingsWith();
  const p = live.providers.find((x) => x.id === 'codex');
  p.models.push('gpt-daybreak-blue-latest');
  p.catalog.push({ id: 'gpt-daybreak-blue-latest', model_specialty: 'cyber' });
  baseRoutes();
  const m = await mount();
  const select = fk('set:role:chapters:model');
  const options = select.querySelectorAll('option').map((o) => o.value);
  assert.equal(options.at(-2), 'gpt-daybreak-blue-latest', 'risk model sorted after ordinary models, before manual input');
  const before = live.roles.find((x) => x.role === 'chapters').model;
  select.value = 'gpt-daybreak-blue-latest';
  select.dispatchEvent(event('change'));
  await until(() => lastDialog()?.getAttribute('aria-label') === t('model_risk.daybreak.title'), 'Daybreak confirmation');
  assert.equal(lastDialog().querySelectorAll('button')[0].textContent, t('model_risk.daybreak.cancel'));
  assert.ok('autofocus' in lastDialog().querySelectorAll('button')[0].attrs, 'choose another model is the default focus');
  lastDialog().querySelectorAll('button')[0].click();
  await settle(20);
  assert.equal(select.value, before, 'cancel restores prior model');
  select.value = 'gpt-daybreak-blue-latest';
  select.dispatchEvent(event('change'));
  await until(() => lastDialog()?.getAttribute('aria-label') === t('model_risk.daybreak.title'), 'Daybreak confirmation again');
  lastDialog().querySelectorAll('button')[1].click();
  await until(() => m.page.querySelector('.rl-row[data-role="chapters"]')?.textContent.includes(t('model_risk.daybreak.note')), 'persistent risk note');
  const normal = fk('set:role:chapters:model');
  normal.value = 'gpt-6.2-sol';
  normal.dispatchEvent(event('change'));
  assert.ok(!m.page.querySelector('.rl-row[data-role="chapters"]').textContent.includes(t('model_risk.daybreak.note')), 'risk note disappears after an ordinary choice');
  const mode = fk('set:role:chapters:model');
  mode.value = '__manual__';
  mode.dispatchEvent(event('change'));
  const typed = fk('set:role:chapters:model');
  typed.value = 'mythos';
  typed.dispatchEvent(event('input'));
  typed.dispatchEvent(event('change'));
  await until(() => lastDialog()?.getAttribute('aria-label') === t('model_risk.mythos.title'), 'manual Mythos confirmation');
  lastDialog().querySelectorAll('button')[0].click();
  await settle(20);
  assert.equal(fk('set:role:chapters:model').value, 'gpt-6.2-sol', 'manual cancellation restores the prior model');
  m.end();
}

// ---- the shared parts on their own ----
{
  // the family marks: official images for OpenAI and DeepSeek, line icons else
  const o = PS.familyIcon('openai');
  assert.equal(o.querySelectorAll('img').length, 2, 'OpenAI: both theme images');
  assert.ok(o.querySelectorAll('img').every((i) => i.getAttribute('src').startsWith('vendor/brand/openai/')), 'the official files');
  assert.equal(PS.familyIcon('anthropic').querySelectorAll('img').length, 0, 'Anthropic: no image (a line icon)');
  assert.equal(PS.typeIcon({ type: 'claude_cli', family: 'anthropic', capabilities: { auth: 'cli_login' } }).className.includes('sub-mark-terminal'), true, 'claude_cli: a terminal');
  assert.ok(PS.typeIcon({ type: 'openai', base_url: 'https://openrouter.ai/api/v1', name: 'Router' }).textContent === 'R', 'another service: its letter');
  PS.registerTypeIcon('x_test', () => new El('i'));
  assert.equal(PS.typeIcon({ type: 'x_test' }).tagName, 'I', 'a registered type icon');
  // capHint: disabled, described
  const inp = new El('input');
  const note = PS.capHint(inp, 'why', { id: 'cap-x' });
  assert.ok(inp.disabled && inp.getAttribute('aria-describedby') === 'cap-x' && note.getAttribute('id') === 'cap-x', 'capHint');
}

console.log('oai settings checks: ok');
process.exit(0);
