// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

import { h, btn, openDialog } from './dom.js';
import { ApiError } from './api.js';
import { appRequest } from './settings_app.js';
import { t } from './i18n.js';
import { fmtDateTime, fmtInt } from './util.js';
import { createProviderCreditAttemptStore } from './provider_credit_attempt_store.js';

// An attempt is the user's confirmation of one credit: {identity, credit,
// index, body: {account_binding, credit_id, redeem_request_id}, unknown,
// flight, result, error}. Before it is sent, its three IDs are written to
// the tab's sessionStorage (provider_credit_attempt_store.js) and read back:
// a write that fails or does not read back sends nothing. The stored copy
// is removed only once the service gave a definite answer for that request
// (or its sign-in is gone), so a page reload, a closed dialog or a lost
// answer shows the earlier request as unknown, with a retry the user starts
// that reuses its request ID, credit and binding; never a new redemption,
// never an automatic one. `attempts` keeps what this page sent (the titles
// to show, the request in flight), and a definite result whose stored copy
// the storage refused to remove: opened again on this page, the dialog shows
// that result, not the stored request as unknown (clearStored). Never store
// account labels.
const attempts = new Map();
const dialogs = new Map();
const text = (key, params) => t('provider.codex.credits.' + key, params);
const unavailable = () => t('provider.sub.usage.unavailable');
const unknown = () => t('errors.codexusage.consume_unknown');
const validCount = value => Number.isSafeInteger(value) && value >= 0;
const count = (value, known) => known === true && validCount(value) ? fmtInt(value) : unavailable();
const actions = (...buttons) => h('div', { class: 'dlg-actions' }, buttons);
const line = (msg, role) => h('p', { class: 'dlg-msg', role }, msg);
const errorMessage = (err) => err instanceof ApiError ? err.message : t('common.net.bad_response');
const codes = new Set(['reset', 'already_redeemed', 'nothing_to_reset', 'no_credit']);
const statuses = new Set(['available', 'redeeming', 'redeemed']);

function session(view) {
  // The sign-in time identifies this login on the page. Its display label can
  // be updated independently. The service checks the list binding on use.
  const auth = view?.auth;
  if (auth?.state !== 'signed_in' || !auth.since || ['waiting', 'exchanging'].includes(view.login?.state)) return null;
  return auth.since;
}

function creditLabel(credit, index, showStatus = true) {
  return h('span', { class: 'dlg-choice-text' },
    h('strong', { class: 'dlg-choice-label' }, credit.title || text('untitled', { n: fmtInt(index + 1) })),
    credit.description && h('span', { class: 'dlg-choice-hint' }, credit.description),
    showStatus && h('span', { class: 'dlg-choice-hint' }, text('status_' + (statuses.has(credit.status) ? credit.status : 'unknown'))),
    h('span', { class: 'dlg-choice-hint' }, text('granted', { when: fmtDateTime(credit.granted_at) || unavailable() })),
    h('span', { class: 'dlg-choice-hint' }, credit.expires_at ? text('expires', { when: fmtDateTime(credit.expires_at) }) : text('no_expiry')));
}

/**
 * Opens the reset credit dialog. onChange only invalidates the caller's
 * reads. opts.store: an attempt store (provider_credit_attempt_store.js;
 * default: the tab's sessionStorage).
 */
export function openCodexCredits(providerId, onChange, opts = {}) {
  if (dialogs.has(providerId)) return dialogs.get(providerId);
  const store = opts.store || createProviderCreditAttemptStore();
  const base = `/api/providers/${encodeURIComponent(providerId)}`;
  const account = () => appRequest('GET', base + '/account');
  const promise = openDialog(text('title'), (close) => {
    const root = h('div');
    const closeButton = () => btn(t('common.close'), { onclick: () => close(null) });
    const show = (...nodes) => root.replaceChildren(...nodes.filter(Boolean));
    function showWithClose(...nodes) {
      const hadFocus = root.contains(document.activeElement);
      show(...nodes);
      if (hadFocus) root.querySelector('button')?.focus();
    }
    const working = (msg) => showWithClose(line(msg, 'status'), actions(closeButton()));
    const accountLine = () => line(auth.account_label ? t('provider.sub.connected', { account: auth.account_label }) : t('provider.sub.connected_plain'));
    let auth, identity, list, saved;

    function changed() {
      // Failure to repaint the outer panel must not turn a completed consume
      // into a failed consume, nor route it back to the retry button.
      Promise.resolve().then(() => onChange?.()).catch(() => {});
    }

    // Removes the stored copy of a settled request. When the storage refuses
    // (review finding 5, 2026-11-28), an attempt with a definite result
    // stays in `attempts` with it (clearFailed): opened again on this page,
    // the dialog shows that result, a note that the record is still stored
    // and a button that only removes it again (it sends nothing); never the
    // stored request as unknown with a retry of the redemption. Each opening
    // tries the removal again.
    function clearStored(a) {
      const s = store.clear(providerId, a.body.redeem_request_id);
      a.clearFailed = s.status === 'unavailable' && !!a.result && !a.unknown;
      if (a.clearFailed) attempts.set(providerId, a);
    }

    // An ended sign-in can retire an attempt once its in-flight request settles.
    function forget(a) {
      if (a.flight) return;
      if (attempts.get(providerId) === a) attempts.delete(providerId);
      clearStored(a);
    }

    // Only the removal is tried again.
    function removeAgain(a, button) {
      if (!button.isConnected) return;
      clearStored(a);
      renderAttempt(a);
    }

    function accountMismatch(a) {
      show((a?.unknown || a?.flight) && line(unknown(), 'alert'), line(text('account_changed'), 'alert'), actions(closeButton()));
      root.querySelector('button')?.focus();
    }

    function storageBlocked(a) {
      show(a?.unknown && line(unknown(), 'alert'), line(text('storage_unavailable'), 'alert'), actions(closeButton()));
      root.querySelector('button')?.focus();
    }

    async function load() {
      working(t('common.loading'));
      let attempt = attempts.get(providerId);
      saved = store.lookup(providerId);
      // A stored request this page did not send (it was reloaded): what may
      // have reached the service is the stored one.
      const record = saved.status === 'pending' ? saved.record : null;
      if (attempt && !attempt.flight && record && attempt.body.redeem_request_id !== record.redeem_request_id) attempt = null;
      try {
        const view = await account();
        if (!root.isConnected) return;
        auth = view?.auth;
        identity = session(view);
        if (!identity || (attempt && attempt.identity !== identity)) {
          // Do not forget an uncertain attempt just because the account read
          // temporarily lacks sign-in information. Never replay it on mismatch.
          const previous = attempt || (record && { body: record, unknown: true });
          if (previous && (identity || auth?.state === 'none')) forget(previous);
          if (!identity) return accountMismatch(previous);
          if (attempt) return accountMismatch(attempt);
        }
        if (attempt) {
          if (attempt.flight) {
            working(text('sending'));
            await attempt.flight;
          }
          if (!root.isConnected) return;
          if (attempt.clearFailed) clearStored(attempt);
          renderAttempt(attempt);
          return;
        }
        list = await appRequest('GET', base + '/reset-credits');
        if (!Array.isArray(list?.credits)) throw new Error();
        if (!root.isConnected) return;
        // Only show a list under an account observed on both sides of the read.
        const afterList = await account();
        if (!root.isConnected) return;
        if (session(afterList) !== identity) return accountMismatch(record && { unknown: true });
        auth = afterList.auth;
        if (record) {
          // After a reload: shown as unknown, retried only by the user, with
          // the stored request ID, credit and binding (not this list's).
          if (list.account_binding !== record.account_binding) return accountMismatch({ unknown: true });
          const i = list.credits.findIndex(c => c.id === record.credit_id);
          const a = { identity, credit: i >= 0 ? list.credits[i] : null, index: i, unknown: true,
            body: { account_binding: record.account_binding, credit_id: record.credit_id, redeem_request_id: record.redeem_request_id } };
          attempts.set(providerId, a);
          return renderAttempt(a);
        }
        select();
      } catch (err) {
        if (!root.isConnected) return;
        // 412: the list finished after its sign-in ended (D51): no binding
        // to confirm with; opened again, the dialog lists anew.
        if (err instanceof ApiError && err.status === 412) return accountMismatch(attempt || (record && { unknown: true }));
        // An account read can fail on reopening too. Its refusal does not
        // describe the earlier write, including one that is still in flight.
        const unresolved = attempt?.unknown || attempt?.flight || record;
        showWithClose(line(unresolved ? t('common.load_failed') : errorMessage(err), 'alert'), unresolved && line(unknown(), 'alert'),
          actions(closeButton(), btn(t('common.retry'), { ariaLabel: text('retry_read'), onclick: e => { if (e.currentTarget.isConnected) load(); } })));
      }
    }

    function select() {
      // Without a place to record the request first, nothing can be used.
      const recordable = saved?.status === 'absent';
      let selected = -1;
      const review = btn(text('review'), { kind: 'primary', disabled: true, onclick: () => {
        if (!review.isConnected || selected < 0) return;
        const credit = list.credits[selected];
        const attempt = { identity, credit, index: selected, body: { account_binding: list.account_binding, credit_id: credit.id, redeem_request_id: crypto.randomUUID() }, unknown: false };
        const back = btn(t('wizard.foot.back'), { onclick: select });
        const use = btn(text('use'), { kind: 'primary', onclick: e => send(attempt, e.currentTarget) });
        const summaryID = 'credit-confirm-' + encodeURIComponent(providerId);
        back.setAttribute('aria-describedby', summaryID);
        use.setAttribute('aria-describedby', summaryID);
        show(h('div', { id: summaryID }, accountLine(), line(text('confirm')), creditLabel(credit, selected)), actions(back, use));
        back.focus();
      } });
      let firstChoice;
      const rows = list.credits.map((credit, i) => {
        const enabled = recordable && credit.status === 'available' && !!credit.id && typeof list.account_binding === 'string' && !!list.account_binding;
        const input = h('input', { type: 'radio', name: 'reset-credit', disabled: !enabled, onchange: () => {
          if (enabled) { selected = i; review.disabled = false; }
        } });
        if (enabled && !firstChoice) firstChoice = input;
        return h('label', { class: 'dlg-choice' + (enabled ? '' : ' is-disabled') }, input, creditLabel(credit, i));
      });
      const lowerBound = list.available_exact === false && validCount(list.available) && (list.available > 0 || rows.length > 0);
      const available = lowerBound ? text('at_least', { n: fmtInt(list.available) }) : count(list.available, list.available_exact);
      const anyAvailable = list.credits.some((c) => c.status === 'available');
      show(accountLine(), line(text('available', { value: available })),
        line(text('earned', { value: count(list.total_earned, list.total_earned_known) })),
        !recordable && line(text('storage_unavailable'), 'alert'),
        recordable && !list.account_binding && anyAvailable && line(text('account_changed'), 'alert'),
        rows.length ? h('div', { class: 'dlg-choices', role: 'radiogroup', 'aria-label': text('title') }, rows) : line(text('empty')),
        actions(closeButton(), firstChoice && review));
      (firstChoice || root.querySelector('button'))?.focus();
    }

    function renderAttempt(a, checkError) {
      const r = a.result;
      if (a.accountChanged) {
        if (attempts.get(providerId) === a) attempts.delete(providerId);
        accountMismatch(a);
        return;
      }
      // A definite response may be dismissed. Only an ambiguous write must
      // outlive dismissal; a known refusal can still retry here using a.body.
      // A definite result whose stored copy is still there stays as well.
      if (!a.unknown && !a.clearFailed && attempts.get(providerId) === a) attempts.delete(providerId);
      if (r && !a.unknown) {
        show(line(text(r.code), 'status'),
          (r.code === 'reset' || r.code === 'already_redeemed' || r.windows_reset_known) &&
            line(text('windows', { value: count(r.windows_reset, r.windows_reset_known) })),
          r.plan_usage_refreshed !== true && line(text('usage_pending')),
          a.clearFailed && line(text('clear_failed'), 'alert'),
          actions(closeButton(), a.clearFailed && btn(text('clear_retry'), { onclick: e => removeAgain(a, e.currentTarget) })));
      } else {
        // A later rejection, a missing credit or a window no longer needing
        // a reset cannot establish what happened to the preceding attempt.
        const error = checkError || (!a.unknown && a.error);
        show(accountLine(), a.credit && creditLabel(a.credit, a.index, false), a.unknown && line(unknown(), 'alert'),
          r && line(text(r.code)), r && r.plan_usage_refreshed !== true && line(text('usage_pending')),
          error && line(error, 'alert'), actions(closeButton(), btn(t('common.retry'), { ariaLabel: text('retry_request'), onclick: e => send(a, e.currentTarget) })));
      }
      root.querySelector('button')?.focus();
    }

    let checking = false;
    async function send(a, button) {
      if (checking || a.flight || !button.isConnected) return;
      checking = true;
      working(text('sending'));
      try {
        // Esc / navigation while checking must NOT dispatch the write. After
        // dispatch the backend may complete it even if this dialog closes.
        const fresh = await account();
        if (!root.isConnected) return;
        if (session(fresh) !== a.identity) {
          if (fresh?.auth?.state === 'none' || session(fresh)) forget(a);
          return accountMismatch(a);
        }
        auth = fresh.auth;
      } catch (err) {
        if (root.isConnected) renderAttempt(a, errorMessage(err));
        return;
      } finally {
        checking = false;
      }
      // Recorded and read back first (no await from here to the request): a
      // request that may reach the service is never only in memory.
      const kept = store.retain(providerId, a.body);
      if (kept.status !== 'stored' && kept.status !== 'matched') {
        // conflict: another stored request, which may have reached the
        // service, is the one to show
        if (kept.status === 'conflict') return load();
        return storageBlocked(a);
      }
      attempts.set(providerId, a);
      a.result = null;
      a.settled = false;
      a.flight = (async () => {
        try {
          const r = await appRequest('POST', base + '/reset-credits/consume', a.body);
          if (!codes.has(r?.code)) throw new Error(); // malformed success is ambiguous too
          a.result = r;
          if (r.code === 'reset' || r.code === 'already_redeemed') a.unknown = false;
          // reset / already_redeemed settle the request; the other codes only
          // when no earlier try of it may have reached the service
          a.settled = !a.unknown;
        } catch (err) {
          // 412: the list's sign-in is gone; its binding cannot be sent again
          if (err instanceof ApiError && err.status === 412) { a.accountChanged = true; a.settled = true; return; }
          const knownFailure = err instanceof ApiError && err.code !== 'codexusage.consume_unknown' &&
            ((err.code && err.status >= 400 && err.status < 500) ||
              ['codexusage.temporary', 'codexusage.blocked', 'server.unavailable'].includes(err.code));
          if (!knownFailure) a.unknown = true;
          a.settled = !a.unknown;
          a.error = errorMessage(err);
        } finally {
          if (a.settled) clearStored(a);
          a.flight = null;
          changed();
        }
      })();
      await a.flight;
      if (root.isConnected) renderAttempt(a);
    }

    load();
    return root;
  }).finally(() => dialogs.delete(providerId));
  dialogs.set(providerId, promise);
  return promise;
}
