// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
// Settings owns these account reads. A resource tick or a row redraw must
// never trigger a remote query. Dropping an entry also retires its replies.
import { h, btn, preserveFocus } from './dom.js';
import { t } from './i18n.js';
import { pageVisible } from './api.js';
import { subApi } from './provider_sub.js';
import { accountCell, canReadPlanAccount, planIdentity } from './provider_usage.js';
import { openCodexCredits } from './provider_codex_credits.js';

export function settingsPlanAccounts(reloadLocal, reloadSettings) {
  const entries = new Map();
  // This page's requests carry its signal: once the page is gone (clear)
  // none is sent and none in flight is answered here.
  const page = new AbortController();
  const signal = page.signal;

  function draw(entry) {
    if (!entry.el) return;
    const { id, usage, busy, error, reset } = entry;
    const key = `set:prov:${id}:account`;
    const actions = [];
    if (!entry.withhold) {
      const b = btn(t('provider.openai.codex.refresh_usage'), { size: 'sm', icon: 'refresh-cw', fkey: `${key}:refresh`, onclick: () => read(entry, true) });
      if (busy) b.setAttribute('aria-disabled', 'true');
      actions.push(b);
    }
    if (!entry.withhold && reset) {
      const b = btn(t('provider.openai.codex.reset_credits'), { size: 'sm', fkey: `${key}:credits`, onclick: () => openCodexCredits(id, () => localChange(entry)) });
      b.setAttribute('aria-label', t('provider.openai.codex.reset_credits_named', { name: entry.name }));
      actions.push(b);
    }
    preserveFocus(() => entry.el.replaceChildren(
      ...(entry.withhold ? [] : [h('span', { class: 'chip chip-quiet' }, t('provider.openai.codex.plan', { plan: usage?.plan || entry.plan || t('provider.sub.usage.unavailable') }))]),
      accountCell(usage, { compact: true, announce: entry.announce }),
      ...(error ? [h('p', { class: 'sub-status tone-warn', role: 'status' }, error)] : []),
      h('div', { class: 'sub-actions' }, actions),
    ));
  }

  // The credit action already refreshed (or tried to refresh) the account.
  // Re-read the two local views only, including the scheduler's wait.
  async function localChange(entry) {
    if (entries.get(entry.id) !== entry || signal.aborted) return;
    const revision = ++entry.revision;
    try {
      const snapshot = await reloadLocal(entry.id);
      if (entries.get(entry.id) !== entry || revision !== entry.revision) return;
      entry.usage = snapshot;
      entry.error = '';
    } catch (err) {
      if (entries.get(entry.id) !== entry || revision !== entry.revision) return;
      entry.error = err.message || t('common.load_failed');
      if (entry.usage) entry.usage = { ...entry.usage, stale: true };
    }
    draw(entry);
  }

  async function read(entry, force = false) {
    if (entries.get(entry.id) !== entry || signal.aborted) return;
    if (!pageVisible()) {
      entry.deferred = true;
      return;
    }
    entry.deferred = false;
    if (entry.busy) {
      // A local change during the request may concern a newer snapshot.
      if (!force) entry.again = true;
      return;
    }
    entry.busy = true;
    entry.announce = false;
    const revision = ++entry.revision;
    draw(entry);
    try {
      const account = await (force ? subApi.refreshAccount(entry.id, { signal }) : subApi.account(entry.id, { signal }));
      if (entries.get(entry.id) !== entry || revision !== entry.revision) return;
      entry.withhold = account?.auth?.state !== 'signed_in' || planIdentity(account.auth) !== entry.identity;
      entry.usage = entry.withhold ? null : account.plan_usage;
      entry.announce = force;
      entry.error = '';
      if (entry.withhold) reloadSettings();
    } catch (err) {
      if (entries.get(entry.id) !== entry || revision !== entry.revision) return;
      entry.error = err.message || t('common.load_failed');
      // Never retain data after auth/ack was refused. For transport errors
      // a previous snapshot remains useful, but it is no longer a fresh one.
      if ([401, 403, 404, 409].includes(err.status)) {
        entry.withhold = true;
        reloadSettings();
      }
      entry.usage = entry.withhold || !entry.usage ? null : { ...entry.usage, stale: true };
    } finally {
      if (entries.get(entry.id) === entry) {
        entry.busy = false;
        draw(entry);
        if (entry.again) {
          entry.again = false;
          read(entry);
        }
      }
    }
  }

  function onVisibility() {
    if (pageVisible()) for (const e of entries.values()) if (e.deferred) read(e);
  }
  document.addEventListener('visibilitychange', onVisibility);
  window.addEventListener('lectureflow:window-visibility', onVisibility);

  return {
    sync(providers) {
      const keep = new Set();
      for (const p of providers) {
        if (!canReadPlanAccount(p)) continue;
        keep.add(p.id);
        const identity = planIdentity(p.auth);
        const existing = entries.get(p.id);
        if (existing?.identity === identity) {
          existing.plan = p.auth.plan;
          existing.name = p.name || p.auth.account_label || p.id;
          continue;
        }
        const e = { id: p.id, name: p.name || p.auth.account_label || p.id, identity, plan: p.auth.plan, revision: 0, reset: p.capabilities.reset_credits === true, usage: null };
        entries.set(p.id, e);
        read(e);
      }
      for (const id of entries.keys()) if (!keep.has(id)) entries.delete(id);
    },
    block(id) {
      const e = entries.get(id);
      if (!e) return null;
      e.el = h('div', { class: 'pv-plan-account' });
      draw(e);
      return e.el;
    },
    changed(id) {
      const e = entries.get(id);
      if (e) read(e);
    },
    refresh() {
      // read coalesces reconnects behind an earlier request.
      for (const e of entries.values()) read(e);
    },
    clear() {
      document.removeEventListener('visibilitychange', onVisibility);
      window.removeEventListener('lectureflow:window-visibility', onVisibility);
      entries.clear();
      page.abort();
    },
  };
}
