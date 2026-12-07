// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// r6 path-grants: a folder the user picked in the system dialog
// (window.lectureflow.pickFolder) is granted to the page by the desktop main
// process. When that pick is not going to be used, the page gives it up at
// once (DELETE /api/app/folder-pick {path}, api.forgetFolderPick) instead of
// leaving it to expire:
//   - the settings page's "change the data folder": cancel in the move dialog;
//   - the setup guide's "data folder" step: the check refuses the folder (or
//     fails), and cancel in the move dialog;
//   - the setup guide's "import existing data": cancel in the import dialog.
// A confirmed pick is used (the move, the import) and not given up, unless
// the service refuses that request at once (409 busy, 507 no room, …): it
// returns the grant then, and all three pages ask for the folder again, so
// the page gives the pick up as well (security review SEC38 low-1). Giving
// up never waits and never shows anything: a failed request is silent, the
// pick just expires; the refusal itself is shown as before.
// The three pages run on the DOM stand-in of a11y_test.mjs (trimmed); fetch
// records every request and answers from `routes`. Nodes are compared by
// identity. web/folder_pick_test.go starts it with the web directory as a
// file: URL.

import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';

// ---- DOM stand-in ----

const MAX_DEPTH = 10000;
function up(n, fn) {
  for (let i = 0; n; n = n.parentNode) {
    if (++i > MAX_DEPTH) throw new Error('stand-in DOM: parent chain too long (a cycle?)');
    if (fn(n)) return n;
  }
  return null;
}

class Node {
  constructor() {
    this.parentNode = null;
    this.listeners = {};
  }
  get isConnected() {
    return !!up(this, (n) => n === root);
  }
  remove() {
    if (!this.parentNode) return;
    const c = this.parentNode.children;
    c.splice(c.indexOf(this), 1);
    this.parentNode = null;
  }
  addEventListener(type, fn) {
    (this.listeners[type] ||= []).push(fn);
  }
  removeEventListener(type, fn) {
    const l = this.listeners[type] || [];
    if (l.includes(fn)) l.splice(l.indexOf(fn), 1);
  }
  dispatchEvent(ev) {
    ev.target ??= this;
    let hops = 0;
    for (let n = this; n && !ev.stopped; n = n === root ? doc : n.parentNode) {
      if (++hops > MAX_DEPTH) throw new Error('stand-in DOM: event path too long (a cycle?)');
      ev.currentTarget = n;
      for (const fn of [...(n.listeners[ev.type] || [])]) fn(ev);
      if (!ev.bubbles) break;
    }
    return !ev.defaultPrevented;
  }
}
class Text extends Node {
  constructor(s) {
    super();
    this.data = String(s);
    this.children = [];
  }
  get textContent() {
    return this.data;
  }
}
class El extends Node {
  constructor(tag) {
    super();
    this.tagName = String(tag).toUpperCase();
    this.children = [];
    this.attrs = {};
    this.dataset = {};
    this.style = {};
    this.className = '';
    const self = this;
    this.classList = {
      toggle(c, on) {
        const set = new Set(self.className.split(/\s+/).filter(Boolean));
        if (on === undefined ? !set.has(c) : on) set.add(c);
        else set.delete(c);
        self.className = [...set].join(' ');
      },
      add(c) {
        this.toggle(c, true);
      },
      remove(c) {
        this.toggle(c, false);
      },
      contains(c) {
        return self.className.split(/\s+/).includes(c);
      },
    };
  }
  set textContent(v) {
    this.replaceChildren(new Text(v));
  }
  get textContent() {
    return this.children.map((c) => c.textContent).join('');
  }
  get firstChild() {
    return this.children[0] || null;
  }
  // the guide's redraw keeps a focused step title in place (onboarding.js rerender)
  get childNodes() {
    return this.children;
  }
  insertBefore(n, ref) {
    if (!ref) return this.append(n);
    n.remove();
    n.parentNode = this;
    this.children.splice(this.children.indexOf(ref), 0, n);
    return n;
  }
  before(...ns) {
    for (const n of ns) this.parentNode.insertBefore(n, this);
  }
  after(...ns) {
    let ref = this;
    for (const n of ns) {
      const p = ref.parentNode;
      p.insertBefore(n, p.children[p.children.indexOf(ref) + 1] || null);
      ref = n;
    }
  }
  get disabled() {
    return 'disabled' in this.attrs;
  }
  set disabled(v) {
    if (v) this.attrs.disabled = '';
    else delete this.attrs.disabled;
  }
  setAttribute(k, v) {
    if (k === 'class') this.className = String(v);
    else this.attrs[k] = String(v);
  }
  getAttribute(k) {
    return k in this.attrs ? this.attrs[k] : null;
  }
  removeAttribute(k) {
    delete this.attrs[k];
  }
  append(...cs) {
    for (const c0 of cs) {
      const c = c0 instanceof Node ? c0 : new Text(c0);
      c.remove();
      c.parentNode = this;
      this.children.push(c);
    }
  }
  removeChild(c) {
    c.remove();
    return c;
  }
  replaceChildren(...cs) {
    for (const c of [...this.children]) c.remove();
    this.append(...cs);
  }
  replaceWith(n) {
    const p = this.parentNode;
    if (!p) return;
    const i = p.children.indexOf(this);
    n.remove();
    this.parentNode = null;
    n.parentNode = p;
    p.children.splice(i, 1, n);
  }
  contains(n) {
    return !!up(n, (x) => x === this);
  }
  focus() {
    const prev = doc.activeElement;
    if (prev === this) return;
    doc.activeElement = this;
    if (prev) prev.dispatchEvent(event('focusout', { relatedTarget: this }));
    this.dispatchEvent(event('focusin', { relatedTarget: prev }));
  }
  // a disabled button takes no click, as in a browser
  click() {
    if (this.disabled) return;
    this.dispatchEvent(event('click'));
  }
  blur() {}
  showModal() {
    this.open = true;
    dialogs.push(this);
  }
  close() {
    this.open = false;
  }
  getBoundingClientRect() {
    return { top: 0, bottom: 0, left: 0, right: 0 };
  }
  matches(sel) {
    if (sel === ':focus-visible') return false;
    const m = /^([a-z]*)((?:\.[\w-]+)*)(?:\[([\w-]+)(?:="([^"]*)")?\])?$/.exec(sel);
    if (!m) throw new Error('selector not supported here: ' + sel);
    const [, tag, classes, attr, val] = m;
    if (tag && this.tagName !== tag.toUpperCase()) return false;
    const own = this.className.split(/\s+/);
    for (const c of classes.split('.').filter(Boolean)) if (!own.includes(c)) return false;
    if (attr) {
      const v = attr.startsWith('data-') ? this.dataset[attr.slice(5).replace(/-(\w)/g, (_, c) => c.toUpperCase())] : this.getAttribute(attr);
      if (v == null || (val !== undefined && v !== val)) return false;
    }
    return true;
  }
  querySelectorAll(sel) {
    const out = [];
    const walk = (n) => {
      for (const c of n.children) {
        if (c instanceof El) {
          if (c.matches(sel)) out.push(c);
          walk(c);
        }
      }
    };
    walk(this);
    return out;
  }
  querySelector(sel) {
    return this.querySelectorAll(sel)[0] || null;
  }
}

function event(type, o = {}) {
  return {
    type,
    bubbles: true,
    defaultPrevented: false,
    stopped: false,
    preventDefault() {
      this.defaultPrevented = true;
    },
    stopPropagation() {
      this.stopped = true;
    },
    ...o,
  };
}

const dialogs = [];
const store = { getItem: () => null, setItem() {}, removeItem() {} };
const root = new El('html');
const body = new El('body');
const toasts = new El('div'); // where dom.js toast() shows a message
root.append(body);
body.append(toasts);
const doc = {
  documentElement: root,
  body,
  activeElement: body,
  listeners: {},
  addEventListener(type, fn) {
    (this.listeners[type] ||= []).push(fn);
  },
  removeEventListener(type, fn) {
    const l = this.listeners[type] || [];
    if (l.includes(fn)) l.splice(l.indexOf(fn), 1);
  },
  querySelector: (sel) => root.querySelector(sel),
  querySelectorAll: (sel) => root.querySelectorAll(sel),
  getElementById: (id) => (id === 'toasts' ? toasts : null),
  createElement: (t) => new El(t),
  createElementNS: (_, t) => new El(t),
  createTextNode: (s) => new Text(s),
  visibilityState: 'visible',
};

Object.assign(globalThis, {
  Node,
  location: { search: '', hash: '#/onboarding', pathname: '/', origin: 'http://127.0.0.1', reload() {} },
  history: { replaceState() {} },
  localStorage: store,
  sessionStorage: store,
  document: doc,
  addEventListener() {},
  removeEventListener() {},
  dispatchEvent: () => true,
  scrollTo() {},
  matchMedia: () => ({ matches: false, addEventListener() {} }),
  innerHeight: 900,
  CSS: { escape: (s) => String(s) },
});
globalThis.window = globalThis;
globalThis.requestAnimationFrame = (fn) => setTimeout(fn, 0);

// A rejected promise nobody handles (a request that fails in the
// background) is a failure of this test.
process.on('unhandledRejection', (e) => {
  console.error('unhandled rejection:', e && e.message ? e.message : String(e));
  process.exit(1);
});

const base = process.argv[2];

// ---- fetch: the catalogs from the web directory; every other request is
// recorded in `calls` and answered by routes['METHOD /path'] (a body, or a
// function of the request's body giving {status, body} or a thrown error) ----

const calls = []; // {method, path, body}
let routes = {};
const GIVE_UP = 'DELETE /api/app/folder-pick';
let giveUp = () => ({ status: 204, body: null }); // how the server answers the give-up
let refuse = null; // {status, body}: how the service refuses the move or the import; null = it starts
const coded = (status, code, params = {}) => ({ status, body: { error: { code, params } } });
globalThis.fetch = async (url, init = {}) => {
  const u = String(url);
  if (u.startsWith('i18n/')) {
    const text = await readFile(new URL(u, base), 'utf8');
    return { ok: true, status: 200, json: async () => JSON.parse(text), text: async () => text };
  }
  const method = init.method || 'GET';
  const path = u.split('?')[0];
  const reqBody = init.body ? JSON.parse(init.body) : undefined;
  calls.push({ method, path, body: reqBody });
  await new Promise((r) => setTimeout(r, 2));
  const key = `${method} ${path}`;
  let a = key === GIVE_UP ? giveUp : routes[key];
  if (typeof a === 'function') a = a(reqBody);
  else if (a !== undefined) a = { status: 200, body: a };
  else a = { status: 404, body: { error: { code: 'api.not_found', params: { method, path } } } };
  const text = a.body == null ? '' : JSON.stringify(a.body);
  return { ok: a.status < 300, status: a.status, headers: { get: () => null }, text: async () => text, json: async () => JSON.parse(text) };
};
const settle = (ms = 60) => new Promise((r) => setTimeout(r, ms));
const sent = (method, path) => calls.filter((c) => c.method === method && c.path === path);
const givenUp = () => sent('DELETE', '/api/app/folder-pick').map((c) => c.body);

const D = await import(new URL('dom.js', base).href);
const I = await import(new URL('i18n.js', base).href);
const A = await import(new URL('api.js', base).href);
await I.setLocale('en');
const t = I.t;

// the page's handler of failed requests (app.js): a toast
A.setHandlers({ onError: (e) => D.toast(e.message, 'error') });

// ---- the system folder dialog and the page's confirmation ----

const PICK = 'D:\\Lectures Data\\LectureFlow';
let picks = 0;
globalThis.lectureflow = {
  pickFolder: async () => {
    picks++;
    return PICK;
  },
};

const fk = (k) => doc.querySelector(`[data-fkey="${k}"]`);
function openDialog() {
  const open = dialogs.filter((d) => d.open && d.isConnected);
  assert.equal(open.length, 1, `one confirmation open (${open.length})`);
  return open[0];
}
// answers the open confirmation: its "Cancel" button, or the one labelled okText
async function answer(okText) {
  await settle();
  const want = okText || t('common.cancel');
  const b = openDialog()
    .querySelectorAll('button')
    .find((x) => x.textContent.trim() === want);
  assert.ok(b, `the confirmation has a "${want}" button`);
  b.click();
  await settle();
}
function noDialog() {
  assert.equal(dialogs.filter((d) => d.open && d.isConnected).length, 0, 'no confirmation is open');
}
const quiet = (what) => assert.equal(toasts.children.length, 0, `${what}: nothing is shown to the user (${toasts.textContent})`);

// ---- review C01, round 3 (2026-12-01): the import confirmation's groups
// and credential lines, fed what the service sends. A failing check is a
// review finding. ----
{
  const DD = { state: 'idle', data_dir: 'C:\\Users\\Student\\AppData\\Roaming\\LectureFlow', can_move: true, free_bytes: 500e9, copied_bytes: 0, total_bytes: 0 };
  const O = await import(new URL('onboarding.js', base).href);
  const findings = [];
  async function confirmation(pv) {
    routes = {
      'GET /api/onboarding': { step: 'welcome', done: false, data: {} },
      'PUT /api/onboarding': (b) => ({ status: 200, body: b }),
      'GET /api/app': { mode: 'desktop', version: '3.2.0', platform: 'windows', data_dir: DD.data_dir },
      'GET /api/app/data-dir': DD,
      'POST /api/app/import-preview': pv,
    };
    const main = new El('main');
    body.append(main);
    const view = O.mountOnboarding(main, {});
    await settle(150);
    fk('ob:import').click();
    await settle();
    const dlg = openDialog();
    const sections = dlg.querySelectorAll('.import-review-section').map((s) => ({
      head: (s.querySelector('strong') || { textContent: '' }).textContent,
      items: s.querySelectorAll('li').map((x) => x.textContent),
    }));
    await answer();
    view.destroy();
    main.remove();
    return sections;
  }
  const kept = t('onboarding.import.credential_retained');
  const lost = t('onboarding.import.credential_discarded');
  // (1) the subscription group: all three types, readable labels, nothing else
  const s1 = await confirmation({ review: 'r3', destinations: {
    providers: [
      { name: 'DeepSeek', type: 'openai', url: 'https://api.deepseek.com/v1', host: 'api.deepseek.com', credential: 'retained' },
      { name: 'Plan', type: 'chatgpt_plan', url: '', not_imported: true, credential: 'none' },
      { name: 'Compat', type: 'codex_compat', url: '', not_imported: true, credential: 'none' },
      { name: 'CLI', type: 'claude_cli', url: '', not_imported: true, credential: 'none' },
    ], colab: '', remote_hosts: [] } });
  const group = s1.find((s) => s.head === t('onboarding.import.not_imported'));
  if (!group) findings.push(`no group headed "${t('onboarding.import.not_imported')}": ${JSON.stringify(s1)}`);
  else {
    for (const [name, type] of [['Plan', 'chatgpt_plan'], ['Compat', 'codex_compat'], ['CLI', 'claude_cli']]) {
      const it = group.items.find((x) => x.startsWith(name));
      if (!it) findings.push(`${name} is not in the not-imported group`);
      else if (!it.includes(t(`onboarding.import.type.${type}`)) || it.includes(type)) findings.push(`${name}: type not shown readably (${it})`);
      else if (/ · $/.test(it)) findings.push(`${name}: trailing separator (${it})`);
    }
    if (group.items.some((x) => x.startsWith('DeepSeek'))) findings.push('an API provider is in the not-imported group');
  }
  const provs = s1.find((s) => s.head === t('onboarding.import.providers'));
  if (!provs || provs.items.length !== 1 || !provs.items[0].includes('DeepSeek') || !provs.items[0].includes(kept)) findings.push(`providers group: ${JSON.stringify(provs)}`);
  // (2) two servers on the same host and port whose keys go different ways:
  // each line says its own server's disposition
  const s2 = await confirmation({ review: 'r3', destinations: {
    providers: [], colab: '',
    remote_hosts: ['gpu.example.invalid:22', 'gpu.example.invalid:22'],
    remote_credentials: [{ host: 'gpu.example.invalid:22', credential: 'retained' }, { host: 'gpu.example.invalid:22', credential: 'discarded' }],
  } });
  const remote = s2.find((s) => s.head === t('onboarding.import.remote'));
  if (!remote || !(remote.items.some((x) => x.includes(kept)) && remote.items.some((x) => x.includes(lost)))) {
    findings.push(`two servers on one host:port show the same disposition: ${JSON.stringify(remote && remote.items)}`);
  }
  // (3) a jump host shares its server's key: no disposition of its own
  const s3 = await confirmation({ review: 'r3', destinations: {
    providers: [], colab: 'configured', colab_credential: 'discarded',
    remote_hosts: ['gpu.example.invalid:22', 'jump.example.invalid:2222'],
    remote_credentials: [{ host: 'gpu.example.invalid:22', credential: 'discarded' }],
  } });
  const r3 = s3.find((s) => s.head === t('onboarding.import.remote'));
  if (!r3 || !r3.items[0].includes(lost) || r3.items[1].includes(kept) || r3.items[1].includes(lost)) findings.push(`server and jump lines: ${JSON.stringify(r3 && r3.items)}`);
  const colabSec = s3.find((s) => s.head === t('onboarding.import.colab'));
  if (!colabSec || colabSec.items.length !== 1 || colabSec.items[0] !== t('onboarding.import.colab_discarded')) findings.push(`Colab: ${JSON.stringify(colabSec)}`);
  if (findings.length) {
    console.log('review C01 r3 dialog findings:\n- ' + findings.join('\n- '));
    process.exit(3);
  }
}
console.log('review C01 r3 dialog checks: ok');
process.exit(0);
