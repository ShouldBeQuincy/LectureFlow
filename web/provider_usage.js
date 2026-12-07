// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
// Usage and waits of the subscription providers, as the resource bar, the
// dashboard, the settings page and the stage cards show them. The three
// exports usageCells, manageUsageLink and providerWaitLine are a frozen
// boundary (lead, 2026-11-24): the settings page imports them, this file's
// owner fills them in. The other exports are this file's own.
//
// What is shown is only what the server sent:
//   - the tokens LectureFlow recorded and the API-equivalent cost (public
//     API prices times those tokens; never called a charge, a cost paid or
//     spending, and always with the sentence that says so) — and
//     "unavailable" where a value that should be there is missing, never a
//     zero; "partial" where the server says the sum is one;
//   - the usage the service itself reports ("account usage") and the actual
//     charges, only for a provider whose capabilities.account_usage is
//     plan_windows (the official sign-ins show neither: user, 2026-11-23);
//     window names come from the window's length in seconds (never "每周"
//     or the like), percentages and reset times only as the service gave
//     them;
//   - why a provider waits (waiting_for plan_limit, plan_limit:<unix s>,
//     plan_limit:overage, provider_auth), with what the user can do about
//     it: manage the usage (the service's own page, opened outside the app
//     on the user's click), try again now (POST /api/providers/{id}/resume,
//     sent here; not while paid overage would be spent, except for a
//     cli_login provider), sign in again (the
//     provider's row on the settings page), retry with another model (the
//     caller's dialog, when it has one). Nothing here switches to another
//     provider or billing path, and nothing says it would.
//
// The provider views (GET /api/settings: providers with their capabilities,
// sign-in and wait; public_prices) are read here once for every view that
// needs them (providerViews), read again when the server says they may have
// changed (noteProvidersChanged: SSE "changed" settings, system — the
// scheduler's waits — and provider_auth; the resource panel passes them on)
// and never while no view asked for them: without a subscription provider
// nothing here sends a request.

import { h, btn, toast, everySecond } from './dom.js';
import { icon } from './icons.js';
import * as U from './util.js';
import { t, has } from './i18n.js';
import { api, ApiError, errorText, MOCK, MOCK_SCENARIO } from './api.js';
import { openExternal } from './onboarding_api.js';
import { formatCreditsBalance } from './provider_rules.js';

const enc = encodeURIComponent;

// ---- requests (kept out of api.js, as api_ext.js does) ----

function withMock(path) {
  if (!MOCK) return path;
  return path + (path.includes('?') ? '&' : '?') + 'mock=' + enc(MOCK_SCENARIO);
}

async function post(path) {
  let res;
  try {
    res = await fetch(withMock(path), { method: 'POST', cache: 'no-store', headers: {} });
  } catch {
    throw new ApiError(0, t('common.net.unreachable'));
  }
  const text = await res.text().catch(() => '');
  if (!res.ok) {
    let body = null;
    try {
      body = text ? JSON.parse(text) : null;
    } catch {
      body = null;
    }
    throw new ApiError(res.status, errorText(res.status, body), body);
  }
  return null;
}

/** "现在重试": the provider's wait ends now (POST /api/providers/{id}/resume → 204). */
export const resumeProvider = (id) => post(`/api/providers/${enc(id)}/resume`);

/** The provider's row on the settings page (round 8 convention F4). */
export const providerSettingsHref = (id) => `#/settings/providers/${enc(id)}`;

// ---- the provider views, shared ----

const views = { list: null, prices: null, key: '', any: false };
let reading = null; // the read in flight
let settingsRevision = 0; // an explicit settings snapshot supersedes earlier background reads
let again = false; // a change came while it was in flight: read once more
let wanted = false; // a view asked for them
let stale = true;
let failedAt = 0;
let soon = 0;
const viewListeners = new Set();
const RETRY_MS = 30000;
const SOON_MS = 250;

// What a view shows of a provider (a change of anything else is no reason
// to draw again).
function viewSig(p) {
  return [p.id, p.name, p.family || '', p.capabilities || null, p.auth || null, p.login ? p.login.state : '', p.wait || null, p.manage_usage_url || '', needsRiskAck(p)];
}

// Each local usage read captures this immutable generation map, not an account
// label or any prior account data. The first settings read may arrive after it.
let generations = new Map();
export const usageGenerations = () => generations;
export const planIdentity = (auth) => auth?.state === 'signed_in' ? auth.login_binding || JSON.stringify([auth.since, auth.account_label]) : null;

export function currentUsageRow(row, view, atRead) {
  if (view?.capabilities?.auth !== 'oauth_codex' || !row.plan_usage) return row;
  const id = view.id;
  const previousLogin = generations.get(id) !== atRead.get(id);
  const predatesLogin = Date.parse(row.plan_usage.fetched_at) < Date.parse(view.auth?.since);
  return !canReadPlanAccount(view) || previousLogin || predatesLogin ? { ...row, plan_usage: null } : row;
}

function takeViews(list, prices) {
  const l = Array.isArray(list) ? list : [];
  const next = new Map(l.map(p => [p.id, p]));
  for (const p of views.list || []) {
    if (p.capabilities?.auth !== 'oauth_codex' || planIdentity(p.auth) === planIdentity(next.get(p.id)?.auth)) continue;
    generations = new Map(generations).set(p.id, (generations.get(p.id) || 0) + 1);
  }
  views.list = l;
  views.prices = prices && typeof prices === 'object' ? prices : null;
  views.any = l.some((p) => !!p && !!p.capabilities && !!p.capabilities.auth && p.capabilities.auth !== 'api_key');
  // R113 8: the stages of a provider whose service never says when a limit
  // resets show no reset time (util.js stageWaitingText)
  U.setResetUnknownProviders(l.filter((p) => !!p && resetUnknown(p)).map((p) => p.id));
  const key = JSON.stringify([l.map(viewSig), views.prices]);
  if (key === views.key) return;
  views.key = key;
  for (const fn of [...viewListeners]) fn();
}

function readViews() {
  if (reading) {
    again = true;
    return reading;
  }
  stale = false;
  const revision = settingsRevision;
  const p = api.settings().then(
    (s) => {
      if (revision !== settingsRevision) return;
      failedAt = 0;
      takeViews(s && s.providers, s && s.public_prices);
    },
    () => {
      if (revision !== settingsRevision) return;
      failedAt = Date.now();
      stale = true;
    },
  );
  reading = p.finally(() => {
    reading = null;
    if (!again) return;
    again = false;
    readViews();
  });
  return reading;
}

/**
 * The provider views as last read (null before the first read), starting a
 * read when there is none yet or the server said they changed (a read that
 * failed is tried again after RETRY_MS) — unless opts.read is false (a view
 * that reads the settings itself and hands them over, takeSettings). Views
 * that draw from them redraw on onProviderViews.
 */
export function providerViews(opts = {}) {
  if (opts.read === false) return views.list;
  wanted = true;
  if (stale && !reading && Date.now() - failedAt >= RETRY_MS) readViews();
  return views.list;
}

/** One provider's view (providerViews, with its opts), or null. */
export function providerView(id, opts = {}) {
  if (!id) return null;
  const list = providerViews(opts);
  return (list && list.find((p) => p && p.id === id)) || null;
}

/** Whether the views as last read have a provider that signs in (capabilities.auth not api_key). */
export function anySubscription() {
  return views.any;
}

/** Where the built-in public API prices of a family were read and when ({source, as_of}), or null. */
export function publicPrices(family) {
  return (family && views.prices && views.prices[family]) || null;
}

/** fn() after a read changed what the views show; returns the function that stops it. */
export function onProviderViews(fn) {
  viewListeners.add(fn);
  return () => viewListeners.delete(fn);
}

/**
 * The server said the views may have changed: SSE "changed" of kind
 * settings, system (a provider's wait began or ended) or provider_auth, or
 * "reconnected". Read again soon, when a view uses them (a "system" change
 * only while a subscription provider exists: nothing else waits).
 */
export function noteProvidersChanged(kind) {
  if (!wanted) return;
  if (kind !== 'settings' && kind !== 'system' && kind !== 'provider_auth' && kind !== 'reconnected') return;
  if (kind === 'system' && views.list && !views.any) return;
  stale = true;
  failedAt = 0;
  clearTimeout(soon);
  soon = setTimeout(() => {
    soon = 0;
    if (stale) readViews();
  }, SOON_MS);
}

/** Settings a view read itself (GET /api/settings): taken as the views, no second read. */
export function takeSettings(s) {
  if (!s || !Array.isArray(s.providers)) return;
  settingsRevision++;
  again = false;
  failedAt = 0;
  stale = false;
  takeViews(s.providers, s.public_prices);
}

/** The providers that wait now, as [{provider (its view), wait}] in the settings' order (opts as providerViews). */
export function providerWaits(opts = {}) {
  const list = providerViews(opts) || [];
  return list.filter((p) => p && p.wait && U.isProviderWait(p.wait.waiting_for)).map((p) => ({ provider: p, wait: p.wait }));
}

// ---- the usage cells ----

/**
 * Whether a usage row (GET /api/resources providers[], the dashboard's
 * usage_today[]) is a subscription provider's: such a row always carries
 * equiv_partial and plan_usage (an API-key provider's never does).
 */
export function isSubscriptionRow(row) {
  return !!row && typeof row === 'object' && (typeof row.equiv_partial === 'boolean' || (!!row.plan_usage && typeof row.plan_usage === 'object'));
}

// On an idle or subscription-only day /api/system can confirm a zero
// without a currency. The idle metered providers can supply its units.
export function fmtSystemTodayCost(today, resources) {
  if (today?.estimated_cost !== 0 || today.currency || Object.keys(today.cost_by_currency || {}).length ||
      today.unknown_costs?.length || today.cost_unpriced_requests) return U.fmtUsageCost(today);

  const metered = (resources?.providers || []).filter(p => !isSubscriptionRow(p));
  const idle = metered.every(p => p.usage_today_available !== false && !p.today?.requests &&
    !p.today?.prompt_tokens && !p.today?.completion_tokens && !p.cost_unpriced_requests);
  if (!today.budget_requests && idle) {
    const { totals, unknownCosts } = U.sumLocalCosts(metered, 'cost_today');
    const zeros = [...totals].filter(([, amount]) => amount === 0).map(([currency]) => U.fmtMoney(0, currency));
    // An amount in the snapshot: it is not that of the day the system read.
    if (zeros.length && zeros.length === totals.size && !unknownCosts.some(Boolean)) return zeros.join(' · ');
  }
  return U.fmtMoney(0, '');
}

// The tokens of today: the resource row's today, or the dashboard row itself.
function tokensOf(row) {
  const tk = row.today && typeof row.today === 'object' ? row.today : row;
  const n = (v) => Number(v) || 0;
  return { requests: n(tk.requests), prompt_tokens: n(tk.prompt_tokens), cache_hit_tokens: n(tk.cache_hit_tokens), completion_tokens: n(tk.completion_tokens) };
}

// A request count is known even when none of the answers reported tokens.
export function allTokensMissing(row) {
  const requests = row?.today?.requests ?? row?.requests;
  return requests > 0 && row.usage_missing_requests >= requests;
}

const unavailable = (title) => h('span', { class: 'pu-na', title: title || undefined }, t('provider.sub.usage.unavailable'));

function cell(kind, k, v, opts, notes = []) {
  return h(
    'div',
    { class: 'pu-cell' + (opts.compact ? ' is-compact' : ''), dataset: { cell: kind } },
    h('span', { class: 'pu-k' }, k),
    h('span', { class: 'pu-v' }, v),
    notes.filter(Boolean).map((n) => (typeof n === 'string' ? h('span', { class: 'pu-note' }, n) : n)),
  );
}

// "本地 Token 记录": today's input (with the cache hit rate) and output, the requests.
function tokensCell(row, opts) {
  const tk = tokensOf(row);
  const text = row.usage_today_available === false || allTokensMissing(row) ? unavailable() : tk.requests || tk.prompt_tokens || tk.completion_tokens ? U.usageText(tk) : t('provider.sub.usage.no_requests');
  return cell('tokens', t('provider.sub.usage.tokens'), text, opts, [row.usage_today_available !== false && tk.requests ? t('provider.sub.usage.requests_today', { n: U.count(tk.requests) }) : '']);
}

// "API 等价成本": the amount in its currency, "部分" when it is a partial sum,
// "不可用" when there were requests and none could be priced; always the
// sentence that it is not what the user pays (with where the prices come
// from on hover, when known).
function equivCell(row, opts) {
  const tk = tokensOf(row);
  const cost = row.equiv_cost_today;
  const known = typeof cost === 'number' && isFinite(cost);
  const partial = row.equiv_partial === true;
  let v;
  if (row.usage_today_available === false) v = unavailable();
  else if (known) v = [h('span', { class: 'pu-money' }, U.fmtMoney(cost, row.equiv_currency || null)), partial ? h('span', { class: 'chip chip-warn pu-partial', title: t('provider.sub.usage.partial_tip') }, t('provider.sub.usage.partial')) : null];
  else if (!tk.requests) v = h('span', { class: 'pu-quiet' }, t('provider.sub.usage.no_requests'));
  else v = unavailable(partial ? t('provider.sub.usage.partial_tip') : '');
  const prices = opts.prices !== undefined ? opts.prices : publicPrices(opts.family);
  const src = prices && prices.source ? t('provider.sub.usage.prices_source', { source: prices.source, date: priceDate(prices.as_of) }) : '';
  const note = h('span', { class: 'pu-note', title: src || undefined }, t('provider.sub.usage.equiv_note'));
  return cell('equiv', t('provider.sub.usage.equiv'), v, opts, [note]);
}

// The day the public prices were read ("2026-11-23", a calendar day).
function priceDate(asOf) {
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(String(asOf || ''));
  return m ? U.fmtDay(new Date(Number(m[1]), Number(m[2]) - 1, Number(m[3]))) : String(asOf || '');
}

// No local acknowledgement, no sign-in, probing, or remote account actions.
export function needsRiskAck(p) {
  return !!p?.capabilities?.experimental && (p.experimental_acked !== true || p.auth?.error?.code === 'subauth.experimental_not_acked');
}

// CLI sign-ins can also have plan windows, but read them passively only.
export function canReadPlanAccount(p) {
  return p?.capabilities?.account_usage === 'plan_windows' && p.capabilities.auth === 'oauth_codex' && !needsRiskAck(p) && p.auth?.state === 'signed_in';
}

/** A window's length and the service's own label distinguish windows of the same length. */
export function windowName(w, cli = false) {
  const s = Number(w && w.window_seconds) || 0;
  const label = w && typeof w.label === 'string' ? w.label.trim() : '';
  let name = '';
  if (s > 0 && s % 86400 === 0) name = t('provider.sub.usage.window_days', { n: U.count(s / 86400) });
  else if (s > 0 && s % 3600 === 0) name = t('provider.sub.usage.window_hours', { n: U.count(s / 3600) });
  else if (s > 0 && s % 60 === 0) name = t('provider.sub.usage.window_minutes', { n: U.count(s / 60) });
  else if (s > 0) name = t('provider.openai.codex.window_seconds', { n: U.count(s) });
  if (name) return label ? `${name} · ${label}` : name;
  const key = `provider.anthropic.usage.window.${w?.id}`;
  if (cli && !label && ['five_hour', 'seven_day', 'seven_day_opus', 'seven_day_sonnet'].includes(w?.id)) return t(key);
  return label || t('provider.sub.usage.window');
}

// One window: its name, the share used as the service gave it (also beyond
// 0–100: the value is never rewritten; only the bar stays within its
// track), its reset time when the service gave one.
function windowLine(w, cli) {
  const used = typeof w.used_percent === 'number' && isFinite(w.used_percent) ? w.used_percent : null;
  const frac = used == null ? 0 : Math.max(0, Math.min(100, used)) / 100;
  const status = cli && w.status && has(`provider.anthropic.usage.status.${w.status}`) ? t(`provider.anthropic.usage.status.${w.status}`) : '';
  const reset = w.resets_at ? t('provider.sub.usage.resets', { time: U.fmtDateTime(w.resets_at) }) : '';
  return h(
    'span',
    { class: 'pu-win' },
    h('span', { class: 'pu-win-top' }, h('span', { class: 'pu-win-name' }, windowName(w, cli)), used == null ? unavailable() : h('span', { class: 'pu-win-pct' }, t('provider.sub.usage.used', { pct: U.reportedPercent(used) }))),
    used == null ? null : h('span', { class: 'meter ' + (frac >= 0.9 ? 'meter-warn' : 'meter-accent'), role: 'presentation' }, h('span', { class: 'meter-fill', style: { width: `${(frac * 100).toFixed(1)}%` } })),
    status ? h('span', { class: 'pu-note' }, status) : null,
    reset ? h('span', { class: 'pu-win-reset' }, reset) : null,
  );
}

// "账户用量（服务端报告）": the windows, the credits, and how fresh it is
// ("来自最近一次请求" for a usage read from the answers only: there is
// nothing to ask again); "不可用" when the service gave none.
export function accountCell(pu, opts = {}) {
  const k = t('provider.sub.usage.account');
  const wins = pu?.available && Array.isArray(pu.windows) ? pu.windows.filter((w) => w && typeof w === 'object') : [];
  const notes = [];
  if (!pu) return cell('account', k, unavailable(), opts);
  const credits = pu.credits;
  // opts.credits false: a source that reports no credit balance (the Claude
  // Code CLI) has no credits row, not even an unavailable placeholder.
  if (pu.available && opts.credits !== false) {
    if (credits?.unlimited) notes.push(t('provider.sub.usage.credits_unlimited'));
    else if (credits?.has_credits === false) notes.push(t('provider.openai.codex.no_balance'));
    else notes.push(t('provider.sub.usage.credits', { balance: formatCreditsBalance(credits?.balance) || t('provider.sub.usage.unavailable') }));
  }
  if (pu.error?.code) notes.push(h('span', { class: 'pu-note tone-warn', role: opts.announce ? 'status' : undefined }, U.errorInfoText(pu.error)));
  if (pu.overage === 'in_use') notes.push(h('span', { class: 'pu-note tone-warn' }, t('provider.sub.usage.overage_in_use')));
  if (pu.available || pu.passive || pu.fetched_at) {
    const time = pu.fetched_at ? U.relTime(pu.fetched_at) : t('provider.sub.usage.unavailable');
    const exact = pu.fetched_at ? U.fmtDateTime(pu.fetched_at) : '';
    const note = h('span', { class: 'pu-note', title: exact || undefined });
    if (pu.passive && exact) {
      let minute = -1;
      const update = () => {
        const now = Math.floor(Date.now() / 60000);
        if (now === minute) return;
        minute = now;
        note.textContent = `${t('provider.sub.usage.passive', { time: U.relTime(pu.fetched_at) })} · ${exact}`;
      };
      update();
      everySecond(note, update);
    } else note.textContent = t(pu.passive ? 'provider.sub.usage.passive' : 'provider.sub.usage.fetched', { time });
    notes.push(note);
  }
  if (pu.stale) notes.push(h('span', { class: 'pu-note tone-warn', role: opts.announce && !pu.error?.code ? 'status' : undefined }, t('provider.sub.usage.stale')));
  return cell('account', k, wins.length ? h('span', { class: 'pu-wins' }, wins.map(w => windowLine(w, opts.cli))) : unavailable(), opts, notes);
}

// "实际费用": LectureFlow cannot know it (the subscription or credits settle it).
function chargesCell(opts) {
  return cell('charges', t('provider.sub.usage.charges'), unavailable(), opts, [t('provider.sub.usage.charges_note')]);
}

// Requests whose answer carried no usage (not in the figures).
function missingCell(row, opts) {
  const n = Number(row.usage_missing_requests) || 0;
  if (n <= 0) return null;
  return h('div', { class: 'pu-cell pu-missing' + (opts.compact ? ' is-compact' : ''), dataset: { cell: 'missing' } }, icon('info', { size: 12 }), h('span', null, t('provider.sub.usage.missing', { n: U.count(n) })));
}

/**
 * The usage cells of one provider.
 * row: a provider row of GET /api/resources or of the dashboard's
 *   usage_today (today, equiv_cost_today, equiv_currency, equiv_partial,
 *   usage_missing_requests, plan_usage, …); caps: its capabilities.
 * opts: { compact, fkey } — and tokens (false: leave the "本地 Token 记录"
 *   cell out, where the caller shows the tokens itself), family and prices
 *   (Settings.public_prices[family], for where the prices come from;
 *   default: the views read here).
 * Returns the cells to place in the caller's grid ([] when there is nothing
 * to show): "本地 Token 记录", "账户用量（服务端报告）" (plan_windows only),
 * "API 等价成本", "实际费用" (plan_windows only), and the note of the
 * requests without usage. No cell holds a control.
 */
export function usageCells(row, caps, opts = {}) {
  if (!row || typeof row !== 'object') return [];
  const c = caps || {};
  if (!isSubscriptionRow(row) && !c.equiv_cost) return [];
  const windows = c.account_usage === 'plan_windows';
  const out = [];
  if (opts.tokens !== false) out.push(tokensCell(row, opts));
  if (windows && opts.account !== false) out.push(accountCell(row.plan_usage, c.auth === 'cli_login' ? { ...opts, cli: true, credits: false } : opts));
  out.push(equivCell(row, opts));
  if (windows && c.auth !== 'cli_login') out.push(chargesCell(opts));
  const miss = missingCell(row, opts);
  if (miss) out.push(miss);
  return out;
}

// ---- manage usage ----

const webURL = (url) => typeof url === 'string' && /^https?:\/\/[^\s]+$/i.test(url) && url.length <= 2048;

/**
 * A "manage usage" control that opens the service's own usage page (url)
 * outside the app when the user selects it; null without a url.
 * opts: { fkey, fnext, primary, size ('sm' by default; '' for the normal size) }.
 */
export function manageUsageLink(url, opts = {}) {
  if (!webURL(url)) return null;
  return btn(t('provider.sub.usage.manage'), {
    size: opts.size === undefined ? 'sm' : opts.size,
    kind: opts.primary ? 'primary' : opts.kind,
    icon: 'external-link',
    fkey: opts.fkey,
    fnext: opts.fnext,
    onclick: () => openExternal(url),
  });
}

// ---- a provider's wait ----

// Whether a provider's service never says when a limit resets
// (capabilities.limit_reset_known false: the official sign-in).
const resetUnknown = (p) => !!p && !!p.capabilities && p.capabilities.limit_reset_known === false;

/**
 * The waiting_for a provider's wait is shown by: its own, except that a
 * reset time is dropped for a provider whose service never gives one
 * (R113 8: plan_limit:<unix s> → plan_limit_other — not plan_limit: the
 * scheduler waits for that time and tries nothing every 15 minutes, so
 * nothing is promised).
 */
export function shownWaitingFor(waitingFor, provider) {
  if (U.providerWaitKind(waitingFor) === 'plan_limit_until' && resetUnknown(provider)) return U.PLAN_LIMIT_OTHER;
  return waitingFor || '';
}

/** The kind of a provider's wait as it is shown (U.providerWaitKind of shownWaitingFor). */
export function waitKindFor(waitingFor, provider) {
  return U.providerWaitKind(shownWaitingFor(waitingFor, provider));
}

/** The waiting reason of a provider's wait (its view's wait), in the interface language; '' when it does not wait. provider: its view (a reset time its service cannot give is not shown). */
export function providerWaitText(wait, provider = null) {
  const w = shownWaitingFor(wait && wait.waiting_for, provider);
  if (w === 'provider_auth' && needsRiskAck(provider)) return U.errorInfoText(provider.auth?.error, t('provider.sub.locked'));
  return U.isProviderWait(w) ? U.waitingForText(w) : '';
}

// Providers whose "现在重试" is in flight, with the buttons drawn for it
// meanwhile (shared: the resource bar, the workbench and a stage card may
// show the same provider's, and a line drawn anew during the request gets a
// busy button too): when it ends, every one of them is free again.
const resuming = new Map(); // provider id → Set<button>

function setBusy(b, on) {
  if (on) b.setAttribute('aria-disabled', 'true');
  else b.removeAttribute('aria-disabled');
  b.classList.toggle('is-busy', on);
}

async function resume(p, opts, b) {
  if (!p.id || resuming.has(p.id)) return;
  const buttons = new Set([b]);
  resuming.set(p.id, buttons);
  setBusy(b, true);
  try {
    await resumeProvider(p.id);
    // CLI resume only permits a task if one is eligible; the reread shows the actual wait.
    if (p.capabilities?.auth !== 'cli_login') toast(t('provider.sub.usage.resumed', { provider: p.name || p.id }), 'success');
    if (typeof opts.onResume === 'function') opts.onResume(p);
    noteProvidersChanged('system');
  } catch (e) {
    toast((e && e.message) || t('common.unknown_error'), 'error');
  } finally {
    resuming.delete(p.id);
    for (const x of buttons) setBusy(x, false);
  }
}

// Whether "现在重试" is offered while paid overage would be spent: only for
// a provider whose wire lets one request through and pauses again while the
// overage is still spent (capabilities.auth cli_login, the Claude Code CLI;
// the other session's requirement, lead 2026-11-24). For the others a
// request could be billed as overage: the provider's settings instead.
const resumeOnOverage = (p) => !!p && !!p.capabilities && p.capabilities.auth === 'cli_login';

function linkBtn(href, label, ic, fkey, primary) {
  return h('a', { class: 'btn btn-sm' + (primary ? ' btn-primary' : ''), href, dataset: { fkey } }, icon(ic, { size: 14 }), h('span', { class: 'btn-label' }, label));
}

/**
 * The actions of a provider's wait (see providerWaitLine), as controls in
 * order, the first one primary:
 *   plan_limit, plan_limit:<unix s> — 管理用量 (with a url), 现在重试;
 *   plan_limit:<other> (a kind this version does not know, or a reset time
 *     not to be shown) — 管理用量 only;
 *   plan_limit:overage — 管理用量 and the provider's settings, where paid
 *     overage can be allowed; 现在重试 only for a cli_login provider
 *     (resumeOnOverage): for the others a request could be billed as overage;
 *   provider_auth — 重新登录 (opts.onSignIn, else the provider's row on the
 *     settings page), 现在重试.
 * Then opts.onRetryElsewhere's "换模型重试…" when given. [] when it does not
 * wait. "现在重试" sends the request itself (see providerWaitLine).
 */
export function providerWaitActions(wait, opts = {}) {
  const p = opts.provider || {};
  const kind = waitKindFor(wait && wait.waiting_for, p);
  if (!kind) return [];
  const key = opts.fkey || `pw:${p.id || ''}`;
  const out = [];
  if (needsRiskAck(p)) {
    const label = t('provider.openai.codex.reack');
    out.push(opts.onReack ? btn(label, { size: 'sm', fkey: `${key}:reack`, fnext: opts.fnext, onclick: opts.onReack }) : linkBtn(providerSettingsHref(p.id), label, 'lock', `${key}:reack`, true));
    if (typeof opts.onRetryElsewhere === 'function') out.push(btn(t('common.action.retry_model'), { size: 'sm', icon: 'rotate-cw', fkey: `${key}:elsewhere`, onclick: () => opts.onRetryElsewhere(p) }));
    return out;
  }
  if (kind !== 'provider_auth') {
    const m = manageUsageLink(p.manage_usage_url, { fkey: `${key}:manage`, primary: true });
    if (m) out.push(m);
  }
  if (kind === 'provider_auth') {
    if (typeof opts.onSignIn === 'function') out.push(btn(t('provider.sub.usage.sign_in_again'), { size: 'sm', kind: 'primary', icon: 'log-in', fkey: `${key}:signin`, onclick: () => opts.onSignIn(p) }));
    else if (p.id) out.push(linkBtn(providerSettingsHref(p.id), t('provider.sub.usage.sign_in_again'), 'log-in', `${key}:signin`, true));
  }
  if (kind === 'plan_limit_overage' && p.id) out.push(linkBtn(providerSettingsHref(p.id), t('provider.sub.usage.open_provider'), 'settings', `${key}:settings`, !out.length));
  // (a kind of limit this version does not know: no promise, no request either)
  if (p.id && kind !== 'plan_limit_other' && (kind !== 'plan_limit_overage' || resumeOnOverage(p))) {
    // gone with the wait once it ends: the focus goes on to what the caller names
    const b = btn(t('provider.sub.usage.resume'), { size: 'sm', kind: out.length ? '' : 'primary', icon: 'rotate-cw', fkey: `${key}:resume`, fnext: opts.fnext, onclick: () => resume(p, opts, b) });
    const busy = resuming.get(p.id);
    if (busy) {
      busy.add(b);
      setBusy(b, true);
    }
    out.push(b);
  }
  if (typeof opts.onRetryElsewhere === 'function') out.push(btn(t('common.action.retry_model'), { size: 'sm', icon: 'rotate-cw', fkey: `${key}:elsewhere`, onclick: () => opts.onRetryElsewhere(p) }));
  return out;
}

/**
 * One line that says why a provider waits (wait: the provider view's wait:
 * waiting_for, reason, detail, until, since) with its actions.
 * opts: { provider, onResume, onSignIn, onRetryElsewhere, fkey }.
 *   provider: the provider's view (id, name, capabilities, manage_usage_url);
 *   onResume(provider): called only after "现在重试" was accepted. The
 *     contract (lead, R113 2): this line sends POST
 *     /api/providers/{id}/resume itself — one at a time per provider, every
 *     button drawn for it meanwhile busy (aria-disabled), a refusal said in
 *     a toast — and the caller's onResume only refreshes what it shows; it
 *     never sends the request again;
 *   onSignIn(provider): "重新登录" (without it, a link to the provider's
 *     row on the settings page);
 *   onRetryElsewhere(provider): "换模型重试…", shown only when given;
 *   fkey: the prefix of the controls' focus keys (also fnext: where the
 *     focus goes when "现在重试" is gone with the wait).
 * No "现在重试" while paid overage would be spent (plan_limit:overage),
 * except for a cli_login provider (providerWaitActions); no reset time for
 * a provider whose service never gives one (shownWaitingFor).
 * Returns null when the provider does not wait. A status: the caller draws
 * it anew only when the wait changes, so it is heard once.
 */
export function providerWaitLine(wait, opts = {}) {
  const kind = waitKindFor(wait && wait.waiting_for, opts.provider);
  if (!kind) return null;
  const actions = providerWaitActions(wait, opts);
  return h(
    'div',
    { class: 'pu-wait', role: 'status', dataset: { wait: kind } },
    h('p', { class: 'pu-wait-text tone-warn' }, icon(kind === 'provider_auth' ? 'key-round' : 'circle-pause', { size: 14 }), h('span', null, providerWaitText(wait, opts.provider))),
    actions.length ? h('div', { class: 'pu-wait-actions' }, actions) : null,
  );
}

// ---- the account, as the resource bar shows it ----

/**
 * A subscription provider's sign-in as one short state and, when there is
 * something to say, a sentence: {text, tone (ok | run | warn | err |
 * muted), note, noteTone, signIn (the user may sign in: a link to the
 * provider's settings)}; null for an API-key provider or a view without its
 * sign-in. The official sign-in that may use the plan says "正在使用
 * ChatGPT 套餐" (the family's words, by capabilities.auth); the others
 * "已登录".
 */
export function accountState(view) {
  const caps = view && view.capabilities;
  const a = view && view.auth;
  if (!caps || !caps.auth || caps.auth === 'api_key' || !a || !a.state) return null;
  const login = view.login && (view.login.state === 'waiting' || view.login.state === 'exchanging');
  const info = (x) => (x && x.code ? U.codedText('errors', x, '') : '');
  if (needsRiskAck(view)) return { text: t('provider.sub.status.unusable'), tone: 'warn', note: info(a.error) || t('provider.sub.locked'), noteTone: 'warn', signIn: false };
  switch (a.state) {
    case 'signed_in': {
      // "正在使用 ChatGPT 套餐" only when the account said it allows the
      // plan's usage (plan_usage true); the warning only when it said not
      const text = a.plan_usage === true && caps.auth === 'oauth_siwc' ? t('provider.openai.status.using_plan') : t('errors.check.auth_signed_in');
      if (a.plan_usage === false) return { text, tone: 'warn', note: t('errors.subauth.missing_plan_scope'), noteTone: 'warn', signIn: false };
      if (a.warning) return { text, tone: 'ok', note: U.codedText('warnings', a.warning, ''), noteTone: 'warn', signIn: false };
      return { text, tone: 'ok', note: '', noteTone: '', signIn: false };
    }
    case 'none':
      if (login) return { text: t('provider.sub.status.signing_in'), tone: 'run', note: '', noteTone: '', signIn: false };
      return { text: t('errors.check.auth_not_signed_in'), tone: 'warn', note: '', noteTone: '', signIn: true };
    case 'expired':
      if (login) return { text: t('provider.sub.status.signing_in'), tone: 'run', note: '', noteTone: '', signIn: false };
      return { text: t('provider.sub.status.expired'), tone: 'err', note: info(a.error), noteTone: 'err', signIn: true };
    case 'not_installed':
      return { text: t('provider.sub.status.unusable'), tone: 'warn', note: info(a.error) || t('errors.check.auth_not_installed'), noteTone: 'warn', signIn: false };
    case 'wrong_billing':
      return { text: t('provider.sub.status.unusable'), tone: 'warn', note: info(a.error) || t('errors.check.auth_wrong_billing'), noteTone: 'warn', signIn: false };
    default:
      return { text: t('provider.sub.status.unusable'), tone: 'warn', note: info(a.error) || t('errors.check.auth_unknown'), noteTone: 'warn', signIn: false };
  }
}

/** What decides a subscription provider's controls (wait line, sign-in, manage usage): drawn anew only when this changes. */
export function controlsKey(view) {
  if (!view) return '';
  return JSON.stringify([view.id, view.name, needsRiskAck(view), view.wait ? view.wait.waiting_for : '', view.manage_usage_url || '', view.auth ? view.auth.state : '', view.login ? view.login.state : '', view.capabilities ? view.capabilities.auth : '']);
}
