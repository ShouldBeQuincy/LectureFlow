// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
// Shared parts of the subscription providers' interface (oai-step5;
// .coordination shared contract §6, .claude/oai-brief-5.md W5b). Both
// families use them: OpenAI (provider_openai.js) and Anthropic (the Claude
// subscription, added by its own session). The export names are frozen:
//   providerFamily(p)             'openai' | 'anthropic' | 'deepseek' | ''
//   familyIcon(family, opts)      the family's mark (official marks of
//                                 OpenAI and DeepSeek, as provided; generic
//                                 line icons otherwise, in the text colour)
//   typeIcon(p, opts)             a provider's mark (registerTypeIcon(ptype, fn)
//                                 overrides it for a type)
//   familyOptions(...)            the provider dialog's "family → option"
//   signInBlock(...)              sign in, signing in, the account, sign out
//   riskAckDialog(...)            the risk notice of an experimental type
//   capHint(...)                  a control greyed out by a capability, with why
// Everything shown comes from the server's views (auth, login, wait,
// capabilities); nothing is changed here before the server says so, and no
// provider is ever switched for the user.

import { h, btn, openDialog, preserveFocus, toast, confirmDialog } from './dom.js';
import { icon } from './icons.js';
import { t, has, getLocale } from './i18n.js';
import * as U from './util.js';
import { ApiError, errorText, MOCK, MOCK_SCENARIO, pageVisible } from './api.js';
import { openExternal } from './onboarding_api.js';
import { providerFamilyOf, markFamilyOf } from './provider_rules.js';

// ---------- requests (kept out of api.js, as downloads.js does) ----------
// The same conventions as api.js (JSON, ApiError with the translated text,
// ?mock= in mock mode); nothing is toasted here: the callers show failures
// where they happen. No authorization URL, token or account label is ever
// logged.

const enc = encodeURIComponent;

function withMock(path) {
  if (!MOCK) return path;
  return path + (path.includes('?') ? '&' : '?') + 'mock=' + enc(MOCK_SCENARIO);
}

// opts.signal: an AbortSignal of the page that asks; an aborted request is
// never sent and rejects with the AbortError (name === 'AbortError').
async function request(method, path, body, opts = {}) {
  const init = { method, cache: 'no-store', headers: {} };
  if (opts.signal) {
    opts.signal.throwIfAborted();
    init.signal = opts.signal;
  }
  if (body !== undefined) {
    init.headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(body);
  }
  let res;
  try {
    res = await fetch(withMock(path), init);
  } catch (e) {
    if (opts.signal?.aborted) throw e;
    throw new ApiError(0, t('common.net.unreachable'));
  }
  if (opts.signal?.aborted) throw opts.signal.reason ?? new DOMException('Aborted', 'AbortError');
  const text = await res.text().catch(() => '');
  let v = null;
  try {
    v = text ? JSON.parse(text) : null;
  } catch {
    v = null;
  }
  if (!res.ok) throw new ApiError(res.status, errorText(res.status, v), v);
  if (res.status === 204 || !text) return null;
  if (v === null && text.trim() !== 'null') throw new ApiError(res.status, t('common.net.bad_response'));
  return v;
}

/** The subscription routes (.claude/research/oai-api-shapes.md). */
export const subApi = {
  providerTypes: () => request('GET', '/api/provider-types'), // {type: {family, capabilities}}
  login: (id, lang) => request('POST', `/api/providers/${enc(id)}/auth/login`, lang ? { lang } : {}), // 202 ProviderLoginView
  loginState: (id) => request('GET', `/api/providers/${enc(id)}/auth/login`), // ProviderLoginView
  cancelLogin: (id) => request('DELETE', `/api/providers/${enc(id)}/auth/login`), // ProviderLoginView
  logout: (id, binding) => request('DELETE', `/api/providers/${enc(id)}/auth`, binding ? { login_binding: binding } : undefined), // {had_credential, revoked, revoke_error?}
  resetRegistration: (id) => request('POST', `/api/providers/${enc(id)}/auth/reset-registration`), // 204
  account: (id, opts) => request('GET', `/api/providers/${enc(id)}/account`, undefined, opts), // {auth, login?, plan_usage, wait?}; opts {signal}
  refreshAccount: (id, opts) => request('POST', `/api/providers/${enc(id)}/account/refresh`, undefined, opts), // opts {signal}
  resume: (id) => request('POST', `/api/providers/${enc(id)}/resume`), // 204
  ack: (type, textVersion) => request('POST', `/api/experimental/${enc(type)}/ack`, { text_version: textVersion }), // 204
  // 204, or 200 {sign_outs?: [{provider, had_credential, revoked, revoke_error?}]}
  revokeAck: (type) => request('DELETE', `/api/experimental/${enc(type)}/ack`),
};

// ---------- families and marks ----------

/** The family a provider belongs to (provider_rules.js providerFamilyOf). */
export function providerFamily(p) {
  return providerFamilyOf(p);
}

// The official marks, as provided (web/vendor/brand/SOURCES.md): the dark
// one on the light theme, the light one on the dark theme (provider_sub.css
// shows one of the two).
const BRAND = {
  openai: { light: 'vendor/brand/openai/OAI_OpenAI-Blossom_Black.svg', dark: 'vendor/brand/openai/OAI_OpenAI-Blossom_White.svg' },
  deepseek: { light: 'vendor/brand/deepseek/logo-mark-light.svg', dark: 'vendor/brand/deepseek/logo-mark-dark.svg' },
};

// Generic line icons drawn here (24×24, stroked in the text colour): a
// server (an API reached over the network), a terminal (a command-line
// tool on this computer) and linked nodes (another compatible service).
// No company's mark.
const LINES = {
  server: [
    ['rect', { x: 3.5, y: 4, width: 17, height: 7, rx: 1.5 }],
    ['rect', { x: 3.5, y: 13, width: 17, height: 7, rx: 1.5 }],
    ['path', { d: 'M7 7.5h.01M7 16.5h.01M11 7.5h6M11 16.5h6' }],
  ],
  terminal: [
    ['rect', { x: 3, y: 4.5, width: 18, height: 15, rx: 2 }],
    ['path', { d: 'm7 10 3 2.5L7 15M12.5 15H17' }],
  ],
  // code brackets: a tool that speaks another program's protocol (the
  // experimental Codex Compatibility; not the company's mark)
  code: [
    ['rect', { x: 3, y: 4, width: 18, height: 16, rx: 2 }],
    ['path', { d: 'm9.5 9.5-3 2.5 3 2.5M14.5 9.5l3 2.5-3 2.5M12.8 8.5l-1.6 7' }],
  ],
  linked: [
    ['circle', { cx: 6, cy: 12, r: 2.5 }],
    ['circle', { cx: 18, cy: 6, r: 2.5 }],
    ['circle', { cx: 18, cy: 18, r: 2.5 }],
    ['path', { d: 'M8.3 10.8l7.4-3.6M8.3 13.2l7.4 3.6' }],
  ],
};

function lineIcon(name, size) {
  const NS = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(NS, 'svg');
  for (const [k, v] of Object.entries({ viewBox: '0 0 24 24', width: size, height: size, fill: 'none', stroke: 'currentColor', 'stroke-width': 1.8, 'stroke-linecap': 'round', 'stroke-linejoin': 'round', 'aria-hidden': 'true', focusable: 'false', class: 'sub-line' })) {
    svg.setAttribute(k, String(v));
  }
  for (const [tag, attrs] of LINES[name] || LINES.linked) {
    const el = document.createElementNS(NS, tag);
    for (const [k, v] of Object.entries(attrs)) el.setAttribute(k, String(v));
    svg.append(el);
  }
  return svg;
}

// A mark box of size px (decorative: the name is always written next to it).
function markBox(kind, size, extra = '') {
  return h('span', { class: `sub-mark sub-mark-${kind}${extra ? ' ' + extra : ''}`, 'aria-hidden': 'true', style: { width: `${size}px`, height: `${size}px` } });
}

function brandMark(family, size, cls) {
  const b = BRAND[family];
  const box = markBox(family, size, cls);
  // each image keeps its own proportions inside the box (object-fit:
  // contain): never stretched, recoloured or cropped
  box.append(
    h('img', { class: 'sub-brand sub-brand-on-light', src: b.light, alt: '', draggable: 'false', decoding: 'async' }),
    h('img', { class: 'sub-brand sub-brand-on-dark', src: b.dark, alt: '', draggable: 'false', decoding: 'async' }),
  );
  return box;
}

function lineMark(name, size, cls) {
  const box = markBox(name, size, cls);
  box.append(lineIcon(name, Math.round(size * 0.9)));
  return box;
}

/**
 * The mark of a family: 'openai' and 'deepseek' their official marks,
 * 'anthropic' a generic server line icon, anything else ('' or 'other')
 * linked nodes. opts: {size (px, default 20), class}.
 */
export function familyIcon(family, opts = {}) {
  const size = opts.size || 20;
  if (BRAND[family]) return brandMark(family, size, opts.class || '');
  return lineMark(family === 'anthropic' ? 'server' : 'linked', size, opts.class || '');
}

// Type overrides (registerTypeIcon): Anthropic's API a server, the Claude
// subscription through the CLI a terminal.
const typeIcons = new Map([
  ['anthropic', (p, opts) => lineMark('server', opts.size || 20, opts.class || '')],
  ['claude_cli', (p, opts) => lineMark('terminal', opts.size || 20, opts.class || '')],
]);

/**
 * One of the generic line icons drawn here as a mark ('server', 'terminal',
 * 'code', 'linked'), in the text colour; for a family module's
 * registerTypeIcon. opts: {size, class}.
 */
export function lineMarkIcon(name, opts = {}) {
  return lineMark(LINES[name] ? name : 'linked', opts.size || 20, opts.class || '');
}

/** Sets the mark of a provider type: fn(p, opts) → Node. */
export function registerTypeIcon(ptype, fn) {
  if (typeof fn === 'function') typeIcons.set(ptype, fn);
}

/**
 * The mark of a provider: its type's (registerTypeIcon), else its family's
 * official mark (OpenAI, DeepSeek), else the first letter of its name (the
 * settings page's letter avatar).
 */
export function typeIcon(p, opts = {}) {
  const fn = p && typeIcons.get(p.type);
  if (fn) return fn(p, opts);
  // (a mark by the host only: markFamilyOf)
  const fam = markFamilyOf(p);
  if (BRAND[fam]) return familyIcon(fam, opts);
  if (fam === 'anthropic') return familyIcon(fam, opts);
  const box = markBox('letter', opts.size || 20, opts.class || '');
  box.append((Array.from(String((p && p.name) || '').trim())[0] || '?').toUpperCase());
  return box;
}

// ---------- types offered in the provider dialog ----------

// Options a family's module adds to the provider dialog, by provider type:
// {family, order, label() → text, hint() → text, badge() → {text, tone} | null,
//  name() → a suggested provider name, or '';
//  lockedHint() → the hint while an experimental type is not confirmed;
//  and the type's own sentences where the page's (by capabilities.auth)
//  would not be true of it: afterCreate() → the dialog's note for a new
//  one ('' none), created(name) → the notice once added, deleteNote() →
//  added to the delete question ('' none)}. The settings page offers a
// registered type only when the back end lists it (GET /api/provider-types).
const typeOptions = new Map();

/** Adds a provider type to the provider dialog's options of its family. */
export function registerTypeOption(ptype, opt) {
  if (opt && typeof opt === 'object') typeOptions.set(ptype, opt);
}

/** The registered options of a family, in their order: [{type, ...opt}]. */
export function familyTypeOptions(family) {
  return [...typeOptions.entries()]
    .filter(([, o]) => o.family === family)
    .map(([type, o]) => ({ type, ...o }))
    .sort((a, b) => (a.order || 0) - (b.order || 0));
}

/** The registered option of a provider type, or null. */
export function typeOption(ptype) {
  return typeOptions.get(ptype) || null;
}

/** The name of a registered provider type ('' when none is registered). */
export function typeLabel(ptype) {
  const o = typeOptions.get(ptype);
  return o && typeof o.label === 'function' ? o.label() : '';
}

/** The badge of a registered provider type ({text, tone}), or null. */
export function typeBadge(ptype) {
  const o = typeOptions.get(ptype);
  return o && typeof o.badge === 'function' ? o.badge() : null;
}

/** A badge chip ({text, tone: 'ok' | 'warn' | 'quiet'}). */
export function badgeChip(b) {
  if (!b || !b.text) return null;
  return h('span', { class: `chip sub-badge chip-${b.tone || 'quiet'}` }, b.text);
}

// ---------- the dialog's "family → option" ----------

/**
 * The provider dialog's type choice: a row of families (each with its mark)
 * and, under the chosen family, its options as cards. A family with one
 * option shows that option's description instead of a single card.
 *   name        radio name of the families (their data-fkey is name:family)
 *   families    [{id, label, options: [{id, label, hint, badge?, locked?,
 *               action? (Node under a locked card), disabled?}], note?: Node}]
 *   family, option   the choice it starts with
 *   label       the accessible name of the family row
 *   onFamily(id, option)   the user chose another family (option: the one it
 *               now shows chosen: the same when the family has it, else its
 *               first that can be chosen)
 *   onOption(id)   the user chose another option of the family
 * → {el, update({families?, family?, option?})} (update draws the options
 *   again; the family row stays, so the focus stays on it)
 */
export function familyOptions({ name = 'sub-fam', families = [], family = '', option = '', label = '', onFamily = () => {}, onOption = () => {} } = {}) {
  const state = { families, family, option };
  const tabs = h('div', { class: 'sub-fam-tabs', role: 'radiogroup', 'aria-label': label || undefined });
  const opts = h('div', { class: 'sub-fam-opts' });
  const el = h('div', { class: 'sub-fam' }, tabs, opts);
  const optName = `${name}-opt`;

  function drawTabs() {
    tabs.replaceChildren(
      ...state.families.map((f) =>
        h(
          'label',
          { class: 'sub-fam-tab' },
          h('input', {
            type: 'radio',
            name,
            value: f.id,
            checked: f.id === state.family,
            dataset: { fkey: `${name}:${f.id}` },
            onchange: () => {
              if (state.family === f.id) return;
              state.family = f.id;
              // the family's option: the one chosen when it has it, else its first
              const list = f.options || [];
              if (!list.some((o) => o.id === state.option && !o.locked && !o.disabled)) state.option = (list.find((o) => !o.locked && !o.disabled) || list[0] || { id: '' }).id;
              onFamily(f.id, state.option);
              drawOpts();
            },
          }),
          h('span', { class: 'sub-fam-tab-face' }, f.icon || familyIcon(f.id, { size: 18 }), h('span', { class: 'sub-fam-tab-text' }, f.label)),
        ),
      ),
    );
  }

  function card(o) {
    const id = `${optName}-${o.id}`;
    const radio = h('input', {
      type: 'radio',
      name: optName,
      value: o.id,
      id,
      checked: o.id === state.option,
      disabled: !!(o.locked || o.disabled),
      dataset: { fkey: `${optName}:${o.id}` },
      'aria-describedby': o.hint ? `${id}-hint` : undefined,
      onchange: () => {
        if (state.option === o.id) return;
        state.option = o.id;
        onOption(o.id);
        syncChecked();
      },
    });
    return h(
      'div',
      { class: 'sub-opt' + (o.locked ? ' is-locked' : '') + (o.id === state.option ? ' is-checked' : ''), dataset: { opt: o.id } },
      h(
        'label',
        { class: 'sub-opt-main', for: id },
        radio,
        h(
          'span',
          { class: 'sub-opt-text' },
          h('span', { class: 'sub-opt-title', id: `${id}-title` }, o.locked ? icon('lock', { size: 13 }) : null, h('span', { class: 'sub-opt-label' }, o.label), badgeChip(o.badge)),
          o.hint ? h('span', { class: 'sub-opt-hint', id: `${id}-hint` }, o.hint) : null,
        ),
      ),
      o.action ? h('div', { class: 'sub-opt-action' }, describedBy(o.action, `${id}-title${o.hint ? ` ${id}-hint` : ''}`)) : null,
    );
  }

  // the card's button is heard with the option it is about (its title and hint)
  function describedBy(el, ids) {
    if (el && typeof el.setAttribute === 'function') el.setAttribute('aria-describedby', ids);
    return el;
  }

  function syncChecked() {
    for (const c of opts.querySelectorAll('.sub-opt')) c.classList.toggle('is-checked', c.dataset.opt === state.option);
  }

  function drawOpts() {
    const f = state.families.find((x) => x.id === state.family) || null;
    const list = f ? f.options || [] : [];
    if (f && !list.some((o) => o.id === state.option) && list[0]) state.option = list[0].id;
    preserveFocus(() => {
      if (!f) {
        opts.replaceChildren();
        return;
      }
      if (list.length === 1) {
        const o = list[0];
        opts.replaceChildren(h('p', { class: 'dlg-hint sub-fam-single' }, h('strong', null, o.label), badgeChip(o.badge), o.hint ? h('span', null, ' ', o.hint) : null), ...(f.note ? [f.note] : []));
        return;
      }
      opts.replaceChildren(h('div', { class: 'sub-opts', role: 'radiogroup', 'aria-label': f.label }, list.map(card)), ...(f.note ? [f.note] : []));
    });
  }

  drawTabs();
  drawOpts();
  return {
    el,
    get family() {
      return state.family;
    },
    get option() {
      return state.option;
    },
    update(next = {}) {
      if (next.families) state.families = next.families;
      if (next.family !== undefined) state.family = next.family;
      if (next.option !== undefined) state.option = next.option;
      if (next.families || next.family !== undefined) preserveFocus(drawTabs);
      drawOpts();
    },
  };
}

/** The Credit-first note (shown where a subscription option is chosen). */
export function creditFirst() {
  return h(
    'div',
    { class: 'sub-credit' },
    icon('coins', { size: 15 }),
    h('div', null, h('strong', { class: 'sub-credit-title' }, t('provider.sub.credit_first.title')), h('p', { class: 'sub-credit-body' }, t('provider.sub.credit_first.body'))),
  );
}

// ---------- capabilities ----------

/**
 * The name of a reasoning effort level: the interface language's word when
 * the catalog of texts has one, else the service's own word as it is.
 */
export function effortLabel(lv) {
  return has(`provider.sub.effort.level.${lv}`) ? t(`provider.sub.effort.level.${lv}`) : String(lv);
}

/** The "model's default" choice of an effort list (def: the default level the catalog names, or ''). */
export function effortDefaultLabel(def) {
  return def ? t('provider.sub.effort.default_named', { level: effortLabel(def) }) : t('provider.sub.effort.default');
}

/**
 * A control a provider's capability does not take: disabled, described by
 * a note saying why (the note is returned for the caller to place; its id
 * is opts.id). The value is not sent either: that is the caller's part.
 */
export function capHint(control, text, opts = {}) {
  const id = opts.id || `cap-${Math.random().toString(36).slice(2)}`;
  if (control) {
    control.disabled = true;
    control.classList.add('is-cap-off');
    const ids = (control.getAttribute('aria-describedby') || '').split(' ').filter((x) => x && x !== id);
    control.setAttribute('aria-describedby', [...ids, id].join(' '));
  }
  return h('span', { class: 'rl-sub sub-cap-hint', id, dataset: opts.fkey ? { fkey: opts.fkey } : undefined }, icon('info', { size: 12 }), ' ', text);
}

// ---------- sign-in ----------

const POLL_MS = 1000;
const ACTIVE = new Set(['waiting', 'exchanging']);
const RANK = { idle: 0, waiting: 1, exchanging: 2, done: 3, failed: 3, cancelled: 3 };

// One controller per provider id for the page's life: the sign-in survives
// the page drawing its rows again (a settings refresh, a snapshot).
const ctrls = new Map();

// The URL a sign-in may open: https (the service's authorization page), or
// http to this computer only (the mock's stand-in page). Never shown as
// text, never logged.
function openable(url) {
  try {
    const u = new URL(String(url || ''));
    if (u.protocol === 'https:') return true;
    return u.protocol === 'http:' && ['127.0.0.1', 'localhost', '[::1]'].includes(u.hostname);
  } catch {
    return false;
  }
}

function controller(id) {
  let c = ctrls.get(id);
  if (c) return c;
  c = {
    id,
    p: null,
    login: null, // ProviderLoginView as last seen
    busy: '', // the request in flight: 'login' | 'cancel' | 'logout' | 'reset'
    error: null, // the refused request's ApiError
    timer: 0,
    el: null, // the block drawn last
    opts: null, // the last signInBlock options
    sawActive: false, // a sign-in was seen waiting or completing on this page
    doneAt: 0, // when it was seen done (until the view says signed_in)
    live: {}, // place → {key, el}: the status lines kept while they say the same
  };
  ctrls.set(id, c);
  return c;
}

function takeLogin(c, l) {
  if (!l || typeof l !== 'object' || !l.state) return;
  const was = c.login;
  if (was && was.started_at && l.started_at && was.started_at === l.started_at && (RANK[l.state] || 0) < (RANK[was.state] || 0)) return; // an older answer of the same sign-in
  if (was && was.started_at && l.started_at && l.started_at < was.started_at) return; // an earlier sign-in
  if (!was || was.state !== l.state || was.started_at !== l.started_at) c.error = null;
  c.login = l;
  if (ACTIVE.has(l.state)) c.sawActive = true;
  else if (l.state === 'done' && c.sawActive && (!was || was.state !== 'done')) {
    c.sawActive = false;
    c.doneAt = Date.now();
    notify(c, 'signed_in');
  } else if (l.state === 'failed' || l.state === 'cancelled') c.sawActive = false;
}

function notify(c, type) {
  const fn = c.opts && c.opts.onChange;
  if (typeof fn === 'function') {
    try {
      fn({ type, provider: c.p, login: c.login });
    } catch {
      // the page's own business
    }
  }
}

function redraw(c) {
  if (!c.el || !c.el.isConnected || !c.opts) return;
  preserveFocus(() => c.el.replaceChildren(...build(c)));
}

function schedule(c, ms = POLL_MS, changed = false) {
  clearTimeout(c.timer);
  c.timer = 0;
  if (ctrls.get(c.id) !== c || (!changed && !c.deferred && !ACTIVE.has(c.login?.state))) return;
  if (!pageVisible() || c.polling) { c.deferred = true; return; }
  c.deferred = false;
  c.timer = setTimeout(() => poll(c), ms);
}

async function poll(c) {
  c.timer = 0;
  // (a controller dropped meanwhile — the page left, came back, the
  // provider was deleted — stops; the one kept now polls on its own)
  if (ctrls.get(c.id) !== c) return;
  if (!pageVisible() || c.polling) { c.deferred = true; return; }
  c.polling = true;
  const before = c.login ? `${c.login.state}|${c.login.started_at || ''}|${c.login.error ? c.login.error.code : ''}` : '';
  try {
    const login = await subApi.loginState(c.id);
    if (!pageVisible()) c.deferred = true;
    else if (ctrls.get(c.id) === c) takeLogin(c, login);
  } catch {
    // the next tick
  } finally {
    c.polling = false;
  }
  if (ctrls.get(c.id) !== c) return;
  const now = c.login ? `${c.login.state}|${c.login.started_at || ''}|${c.login.error ? c.login.error.code : ''}` : '';
  if (now !== before) {
    redraw(c);
    if (c.login && !ACTIVE.has(c.login.state)) notify(c, 'login');
  }
  schedule(c, c.deferred ? 0 : POLL_MS);
}

async function run(c, what, fn) {
  if (c.busy) return;
  c.busy = what;
  c.error = null;
  redraw(c);
  try {
    await fn();
  } catch (e) {
    c.error = e instanceof ApiError ? e : new ApiError(0, (e && e.message) || t('common.unknown_error'));
  }
  c.busy = '';
  redraw(c);
  schedule(c);
}

// Signs in: (re-registers first,) starts the sign-in and opens its page
// right away, still inside the user's click; the page offers the same link
// while it waits, for when the browser did not open.
function signIn(c, reset = false) {
  return run(c, reset ? 'reset' : 'login', async () => {
    if (reset) await subApi.resetRegistration(c.id);
    const l = await subApi.login(c.id, getLocale());
    // The page left, or the provider was dropped or locked meanwhile
    // (stopSignIns, pruneSignIns): its late answer opens nothing. The
    // sign-in goes on in the service; a page that shows it again offers its
    // link.
    if (ctrls.get(c.id) !== c) return;
    takeLogin(c, l);
    if (l && l.state === 'waiting' && openable(l.auth_url)) openExternal(l.auth_url);
  });
}

/**
 * Starts the sign-in of provider id as its sign-in button does (call it
 * from the user's click only: the authorization page opens right after,
 * as with the button, and the waiting line offers it again). For a
 * control outside the block, such as the wait line's "sign in again".
 */
export function signInProvider(id) {
  if (!id) return Promise.resolve();
  return signIn(controller(id));
}

function cancelSignIn(c) {
  return run(c, 'cancel', async () => takeLogin(c, await subApi.cancelLogin(c.id)));
}

/**
 * Tells the user about a sign-out whose revocation OpenAI did not confirm
 * (sign out, a provider deleted, an experimental type switched off): the
 * sign-in on this computer is gone, the authorization may still be listed
 * in the account's settings. results: [{name, had_credential, revoked}].
 */
export function revokeNote(results, text) {
  const names = (results || []).filter((r) => r && r.had_credential && !r.revoked).map((r) => t('settings.quote', { name: r.name || '' }));
  if (!names.length || typeof text !== 'function') return false;
  toast(text(U.listJoin(names)), 'warn', { sticky: true });
  return true;
}

async function signOut(c) {
  const p = c.p;
  const binding = p.auth?.login_binding;
  const texts = (c.opts && c.opts.texts) || {};
  const ok = await confirmDialog({
    title: t('provider.sub.sign_out_title', { name: p.name }),
    message: (p.used_by_roles || []).length ? t('provider.sub.sign_out_used') : t('provider.sub.sign_out_message'),
    okText: t('provider.sub.sign_out'),
    focusCancel: true,
  });
  if (!ok || ctrls.get(c.id) !== c || c.p.auth?.state !== 'signed_in' || c.p.auth.login_binding !== binding) return;
  let res = null;
  await run(c, 'logout', async () => {
    try {
      res = await subApi.logout(c.id, binding);
    } catch (e) {
      if (e.status !== 412 || e.code !== 'subauth.login_changed') throw e;
      if (ctrls.get(c.id) === c) {
        // Use only the localized reason, never the error detail.
        toast(U.codedText('errors', { code: e.code }, t('common.load_failed')), 'warn');
        notify(c, 'login_changed'); // the settings owner reads the current view
      }
    }
  });
  if (!res || ctrls.get(c.id) !== c) return;
  c.doneAt = 0;
  if (!revokeNote([{ name: p.name, ...res }], texts.revokeUnconfirmed)) toast(t('provider.sub.signed_out', { name: p.name }), 'success');
  notify(c, 'signed_out');
}

// A status line: the same node while it says the same (a screen reader
// reads a live region again when it is put back new), a new one otherwise.
// Two places: the account's state, and the last sign-in's outcome.
function status(c, place, key, tone, ic, text) {
  const k = c.live[place];
  if (k && k.key === key) return k.el;
  const el = h('p', { class: `sub-status tone-${tone}`, role: tone === 'err' ? 'alert' : 'status' }, ic ? icon(ic, { size: 14, class: ic === 'loader-circle' ? 'spin' : '' }) : null, h('span', null, text));
  c.live[place] = { key, el };
  return el;
}

function busyBtn(b, busy) {
  if (busy) {
    b.setAttribute('aria-disabled', 'true');
    b.setAttribute('aria-busy', 'true');
  }
  return b;
}

function build(c) {
  const p = c.p;
  const o = c.opts;
  const texts = o.texts || {};
  const fk = (x) => `${o.fkey || `sub:${p.id}`}:${x}`;
  const auth = (p && p.auth) || { state: 'none' };
  const l = c.login || { state: 'idle' };
  const busy = !!c.busy;
  const out = [];
  const actions = [];
  const places = new Set();
  const line = (place, key, tone, ic, text) => (places.add(place), status(c, place, key, tone, ic, text));
  // where the focus goes when a button is gone after a redraw (dom.js
  // preserveFocus: data-fnext): sign in → cancel → sign out, and back
  const NEXT = { sign_in: ['cancel', 'sign_out'], reset: ['cancel', 'sign_in'], cancel: ['sign_out', 'sign_in'], sign_out: ['sign_in', 'cancel'] };
  const next = (x) => NEXT[x].map(fk);
  const signInButton = (label) =>
    busyBtn(
      typeof o.renderButton === 'function'
        ? o.renderButton({ onclick: () => signIn(c), fkey: fk('sign_in'), fnext: next('sign_in'), busy, label })
        : btn(label || t('provider.sub.sign_in'), { size: 'sm', icon: 'log-in', onclick: () => signIn(c), fkey: fk('sign_in'), fnext: next('sign_in') }),
      busy,
    );
  const resetButton = () => busyBtn(btn(t('provider.sub.reset_registration'), { size: 'sm', icon: 'rotate-cw', onclick: () => signIn(c, true), fkey: fk('reset'), fnext: next('reset') }), busy);

  if (auth.state === 'signed_in') c.doneAt = 0;
  // the account as the server reports it; a sign-in just done shows as
  // completing until the view says signed_in (never "signed in" from the
  // sign-in alone: after a sign-out the done one may still be listed)
  const completing = auth.state !== 'signed_in' && c.doneAt && Date.now() - c.doneAt < 8000;
  // the last sign-in's outcome, whatever the account's state: a refusal in
  // the browser, a time-out or a cancel is said once back here (the row
  // must not look as it did before the click)
  let outcomeText = '';
  const outcome = () => {
    if (l.state === 'failed') {
      outcomeText = U.errorInfoText(l.error, t('common.unknown_error'));
      return line('outcome', `failed|${l.started_at || ''}|${outcomeText}`, 'err', 'circle-alert', outcomeText);
    }
    if (l.state === 'cancelled') return h('p', { class: 'sub-status tone-muted' }, h('span', null, t('errors.subauth.cancelled')));
    return null;
  };
  const reset = (l.state === 'failed' && l.reset_suggested) || auth.reset_suggested;

  if (ACTIVE.has(l.state) || completing) {
    if (l.state === 'waiting' && !completing) {
      const link = l.auth_url && openable(l.auth_url) ? linkFallback(l.auth_url, fk('link')) : null;
      out.push(line('state', `waiting|${l.started_at || ''}`, 'run', 'loader-circle', texts.waiting || t('provider.sub.waiting')));
      if (link) out.push(h('p', { class: 'sub-status-link' }, link));
    } else out.push(line('state', `exchanging|${l.started_at || ''}`, 'run', 'loader-circle', texts.exchanging || t('provider.sub.exchanging')));
    if (!completing) actions.push(busyBtn(btn(t('provider.sub.cancel'), { size: 'sm', kind: 'ghost', icon: 'ban', onclick: () => cancelSignIn(c), fkey: fk('cancel'), fnext: next('cancel') }), busy));
  } else if (auth.state === 'signed_in') {
    const label = auth.account_label ? t('provider.sub.connected', { account: auth.account_label }) : t('provider.sub.connected_plain');
    out.push(h('p', { class: 'sub-account', title: auth.since ? t('provider.sub.since', { when: U.fmtDateTime(auth.since) }) : undefined }, icon('circle-check', { size: 14 }), h('span', { class: 'sub-account-label' }, label), ...(typeof texts.extras === 'function' ? [texts.extras(p)].flat().filter(Boolean) : [])));
    if (auth.plan_usage === false) out.push(line('state', 'no_plan', 'warn', 'triangle-alert', U.errorInfoText({ code: 'subauth.missing_plan_scope', params: { provider: p.id } })));
    if (auth.warning) out.push(h('p', { class: 'sub-status tone-warn' }, icon('triangle-alert', { size: 14 }), h('span', null, U.codedText('warnings', auth.warning, ''))));
    out.push(outcome());
    if (reset) actions.push(resetButton());
    // the service refuses the sign-in although the account shows signed in
    // (the provider waits for provider_auth): signing in again is offered
    const authWait = !!p.wait && (p.wait.reason === 'provider_auth' || p.wait.waiting_for === 'provider_auth');
    if (auth.plan_usage === false || reset || authWait) actions.push(signInButton(texts.reauth));
    actions.push(busyBtn(btn(t('provider.sub.sign_out'), { size: 'sm', kind: 'ghost', onclick: () => signOut(c), fkey: fk('sign_out'), fnext: next('sign_out') }), busy));
  } else if (auth.state === 'none' || auth.state === 'expired') {
    if (auth.state === 'expired') out.push(line('state', `expired|${auth.error ? auth.error.code : ''}`, 'warn', 'triangle-alert', U.errorInfoText(auth.error, t('errors.subauth.reauth'))));
    const done = outcome();
    if (done) out.push(done);
    else if (auth.state === 'none' && texts.lead) out.push(h('p', { class: 'sub-lead' }, texts.lead));
    if (reset) actions.push(resetButton());
    actions.push(signInButton(auth.state === 'expired' ? texts.reauth : ''));
    if (texts.hint) out.push(h('p', { class: 'sub-hint dlg-hint' }, texts.hint));
  } else {
    // error (cannot be read now, cannot be used in this version), and the
    // command-line states: said as the server codes it; a sign-in button
    // only where signing in is what helps
    const text = (typeof texts.stateText === 'function' && texts.stateText(auth)) || U.errorInfoText(auth.error, t('common.unknown_error'));
    out.push(line('state', `${auth.state}|${auth.error ? auth.error.code : ''}`, auth.state === 'error' ? 'warn' : 'muted', 'triangle-alert', text));
    const done = outcome();
    // (the same sentence twice, as the registration's refusal can be: once)
    if (done && outcomeText !== text) out.push(done);
    if (reset) {
      actions.push(resetButton());
      actions.push(signInButton(''));
    }
  }
  // a refused request (another sign-in running, the data key, the port …)
  if (c.error) out.push(h('p', { class: 'sub-status tone-err', role: 'alert' }, icon('circle-alert', { size: 14 }), h('span', null, c.error.message || t('common.unknown_error'))));
  if (actions.length) out.push(h('div', { class: 'sub-actions' }, actions));
  // a line not shown now is new when it is shown again
  for (const place of Object.keys(c.live)) if (!places.has(place)) delete c.live[place];
  return out.filter(Boolean);
}

// The sign-in page as a fallback while the sign-in waits (the browser may
// not have opened): a button, in the desktop app and in a browser alike,
// that opens it when clicked (openExternal). The address is in no
// attribute and no text: nothing to copy, nothing shown on hover.
function linkFallback(url, fkey) {
  return h('button', { type: 'button', class: 'set-link sub-link', dataset: { fkey }, onclick: () => openExternal(url) }, t('provider.sub.open_link'), ' ', icon('external-link', { size: 12 }));
}

/**
 * The sign-in of a provider (auth != api_key), drawn from its view
 * (provider.auth, provider.login): the family's sign-in button
 * (renderButton({onclick, fkey, fnext, busy, label}) → Node; the component has no
 * company's button of its own), signing in (the browser, the fallback link,
 * cancel; completing), the connected account and sign out, the errors and
 * warnings (errors.subauth.*, warnings.subauth.*), "register again" where
 * the server suggests it. While a sign-in runs it is followed every second
 * and at once on the event stream (signInChanged).
 *   texts: {lead, hint, waiting, exchanging, reauth, extras(p) → Nodes
 *          shown with the account, stateText(auth) → text for a state the
 *          family names itself, revokeUnconfirmed(names) → text}
 *   onChange({type: 'signed_in' | 'login' | 'signed_out', provider, login})
 *   fkey: the prefix of its controls' data-fkey (default sub:{id})
 */
export function signInBlock({ provider, renderButton, texts = {}, onChange, fkey } = {}) {
  const c = controller(provider.id);
  // A redraw for another provider (or a resource sample) must not erase
  // the refusal the user has just received. A changed account, a new
  // login state (takeLogin) or an explicit refresh makes it old news.
  if (c.p && JSON.stringify(c.p.auth) !== JSON.stringify(provider.auth)) c.error = null;
  c.p = provider;
  c.opts = { renderButton, texts, onChange, fkey };
  takeLogin(c, provider.login);
  c.el = h('div', { class: 'sub-signin', dataset: { provider: provider.id } });
  c.el.append(...build(c));
  // drawn again (a refresh): the polling already running goes on as it is
  if (!c.timer) schedule(c);
  return c.el;
}

// The sign-in blocks registered by auth kind (capabilities.auth): fn(p, opts)
// → Node. A family module registers its own (provider_openai.js:
// oauth_siwc, oauth_codex); the page asks authBlock().
const authBlocks = new Map();

/** Sets the sign-in block of an auth kind: fn(provider, opts) → Node. */
export function registerAuthBlock(auth, fn) {
  if (typeof fn === 'function') authBlocks.set(auth, fn);
}

/** The sign-in block of a provider (its auth kind's, else the plain one). */
export function authBlock(p, opts = {}) {
  const auth = p && p.capabilities ? p.capabilities.auth : '';
  const fn = authBlocks.get(auth);
  return fn ? fn(p, opts) : signInBlock({ provider: p, ...opts });
}

/** An event of the stream: changed {kind: provider_auth, id} follows that sign-in at once. */
export function signInChanged(ev) {
  if (!ev || ev.kind !== 'provider_auth') return;
  const c = ev.id ? ctrls.get(ev.id) : null;
  if (!c) return;
  schedule(c, 50, true);
}

/**
 * The settings were read again: a refused request of a sign-in (another
 * sign-in running, the data key …) is old news, cleared and its block
 * drawn again in place.
 */
export function clearSignInErrors() {
  for (const c of ctrls.values()) {
    if (!c.error) continue;
    c.error = null;
    redraw(c);
  }
}

function signInVisibility() {
  for (const c of ctrls.values()) {
    if (pageVisible()) {
      if (c.deferred) schedule(c, 0, true);
    } else if (c.timer || c.polling || ACTIVE.has(c.login?.state)) {
      clearTimeout(c.timer);
      c.timer = 0;
      c.deferred = true;
    }
  }
}
document.addEventListener('visibilitychange', signInVisibility);
window.addEventListener('lectureflow:window-visibility', signInVisibility);

/** The page is gone: no more polling (the sign-ins themselves go on in the service). */
export function stopSignIns() {
  for (const c of ctrls.values()) clearTimeout(c.timer);
  ctrls.clear();
}

/** Drops what is kept of providers no longer listed (ids: those that are). */
export function pruneSignIns(ids) {
  const keep = new Set(ids || []);
  for (const [id, c] of [...ctrls]) {
    if (keep.has(id)) continue;
    clearTimeout(c.timer);
    ctrls.delete(id);
  }
}

// ---------- the risk notice of an experimental type ----------

/**
 * The risk notice an experimental type shows before it can be used
 * (shared contract §6): the notice, a box to tick, then "enable" can be
 * pressed; the main action is "use the official integration". Enabling
 * records the confirmation (POST /api/experimental/{type}/ack
 * {text_version}); its refusal is shown in the dialog.
 *   texts: {title, badge, paragraphs: [text], confirm, enable, useOfficial}
 *   onAck(), onUseOfficial(): after the dialog closed that way
 * → Promise of 'acked' | 'official' | null (closed)
 */
export function riskAckDialog({ type, textVersion, texts = {}, onAck, onUseOfficial } = {}) {
  // while the confirmation is sent, Esc and the backdrop do not close it
  // (its answer would come with the dialog gone); "cancel" is off then too
  let sending = false;
  return openDialog(
    texts.title || '',
    (close, busy) => {
      const boxId = `sub-risk-${String(type).replace(/[^\w-]/g, '')}`;
      const box = h('input', { type: 'checkbox', id: boxId, dataset: { fkey: 'sub:risk:confirm' } });
      const paragraphs = (texts.paragraphs || []).map((text, i) => h('p', { class: 'sub-risk-p', id: `${boxId}-p${i}` }, text));
      if (paragraphs.length) box.setAttribute('aria-describedby', paragraphs.map(p => p.getAttribute('id')).join(' '));
      const err = h('p', { class: 'dlg-field-error', role: 'alert' });
      const cancelBtn = h('button', { type: 'button', class: 'btn btn-ghost', onclick: () => !sending && close(null), dataset: { fkey: 'sub:risk:cancel' } }, t('common.cancel'));
      const enable = btn(texts.enable || '', {
        fkey: 'sub:risk:enable',
        disabled: true,
        onclick: async () => {
          if (!box.checked || sending) return;
          sending = true;
          enable.disabled = true;
          cancelBtn.disabled = true;
          box.disabled = true;
          official.disabled = true;
          err.textContent = '';
          try {
            await busy(subApi.ack(type, textVersion));
            close('acked');
          } catch (e) {
            err.textContent = (e && e.message) || t('common.unknown_error');
            sending = false;
            enable.disabled = !box.checked;
            cancelBtn.disabled = false;
            box.disabled = false;
            official.disabled = false;
          }
        },
      });
      box.addEventListener('change', () => {
        enable.disabled = !box.checked || sending;
      });
      const official = btn(texts.useOfficial || '', { kind: 'primary', fkey: 'sub:risk:official', onclick: () => !sending && close('official') });
      // the safe choice has the focus first
      official.setAttribute('autofocus', '');
      return h(
        'div',
        { class: 'sub-risk' },
        texts.badge ? h('p', { class: 'sub-risk-badge' }, badgeChip({ text: texts.badge, tone: 'warn' })) : null,
        paragraphs,
        h('label', { class: 'sub-risk-confirm', for: boxId }, box, h('span', null, texts.confirm || '')),
        err,
        h('div', { class: 'dlg-actions' }, cancelBtn, enable, official),
      );
    },
    { className: 'dlg-sub-risk', confirmCancel: () => !sending },
  ).then(async (v) => {
    if (v === 'acked' && typeof onAck === 'function') await onAck();
    if (v === 'official' && typeof onUseOfficial === 'function') onUseOfficial();
    return v;
  });
}

// (for tests: how many sign-ins are followed, and whether one is polled)
export function signInCount() {
  return ctrls.size;
}
export function signInPolling(id) {
  const c = ctrls.get(id);
  return !!c && !!c.timer;
}
