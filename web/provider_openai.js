// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
// The OpenAI family's own parts of the provider settings (oai-step5,
// .claude/openai-subscription-design.md §5, 5b–5d):
//   - the three options of the provider dialog: the OpenAI Platform API
//     (an API key, as before), "Use your ChatGPT plan" (official: Sign in
//     with ChatGPT, LectureFlow's own registration) and "Codex
//     Compatibility" (experimental, off until its risk notice is confirmed);
//   - the "Continue with ChatGPT" button as OpenAI shows it: a white face
//     with the black ChatGPT mark, on the light and the dark theme alike;
//   - the welcome dialog after the first sign-in (once), the "Using
//     ChatGPT plan" badge and "Manage usage";
//   - the Codex Compatibility risk notice, in the user's words (zh-CN and
//     en as given; never reworded here).
// The texts follow the interface language: OpenAI's own English sentences
// in English, translations elsewhere (the user's decision, 2026-11-23).
// Nothing here suggests that OpenAI approves of, endorses or works with
// the experimental integration.

import { h, openDialog } from './dom.js';
import { t } from './i18n.js';
import { signInBlock, registerAuthBlock, registerTypeOption, registerTypeIcon, familyTypeOptions, lineMarkIcon, riskAckDialog, creditFirst } from './provider_sub.js';
import { manageUsageLink } from './provider_usage.js';

// The ChatGPT mark of OpenAI's sign-in button (web/vendor/brand/SOURCES.md).
export const CHATGPT_MARK = 'vendor/brand/chatgpt-button/chatgpt-logo-black.svg';

// The page's preference store for the welcome dialog (once per browser:
// a cleared storage or another browser shows it once more).
const WELCOME_KEY = 'lectureflow.chatgpt_plan.welcome_seen';

/**
 * "Continue with ChatGPT": white, the black ChatGPT mark as provided, the
 * app's button shape (OpenAI gives no sizes). busy: aria-disabled, so a
 * redraw keeps the keyboard focus on it; fnext: where the focus goes once
 * it is gone (dom.js preserveFocus).
 */
export function chatgptButton({ onclick, fkey, fnext, busy = false, label = '' } = {}) {
  const data = fkey ? { fkey } : undefined;
  if (data && fnext && fnext.length) data.fnext = [].concat(fnext).join(' ');
  const b = h(
    'button',
    { type: 'button', class: 'btn btn-sm oai-continue', dataset: data, onclick },
    h('img', { class: 'oai-continue-mark', src: CHATGPT_MARK, alt: '', width: '16', height: '16', draggable: 'false' }),
    h('span', { class: 'btn-label' }, label || t('provider.openai.continue')),
  );
  if (busy) b.setAttribute('aria-disabled', 'true');
  return b;
}

/** The "Using ChatGPT plan" badge: signed in, with the plan usage allowed. */
export function planBadge(p) {
  const a = p && p.auth;
  if (!a || a.state !== 'signed_in' || a.plan_usage === false) return null;
  // (the shared text of provider_usage.js's views: provider.openai.status.*)
  return h('span', { class: 'chip chip-ok oai-plan-badge' }, t('provider.openai.status.using_plan'));
}

function seenWelcome() {
  try {
    return localStorage.getItem(WELCOME_KEY) === '1';
  } catch {
    return false;
  }
}

function rememberWelcome() {
  try {
    localStorage.setItem(WELCOME_KEY, '1');
  } catch {
    // shown again next time: acceptable
  }
}

/** The welcome dialog after the first sign-in (OpenAI's example, translated). */
export function welcomeDialog() {
  rememberWelcome();
  return openDialog(
    t('provider.openai.welcome.title'),
    (close) => {
      const ok = h('button', { type: 'button', class: 'btn btn-primary', autofocus: true, dataset: { fkey: 'oai:welcome:ok' }, onclick: () => close(true) }, t('provider.openai.welcome.ok'));
      return h('div', { class: 'oai-welcome' }, h('p', { class: 'dlg-msg' }, t('provider.openai.welcome.body')), h('div', { class: 'dlg-actions' }, ok));
    },
    { className: 'dlg-oai-welcome' },
  );
}

/** The sentence after a sign-out OpenAI did not confirm (names: the providers). */
export function revokeUnconfirmed(names) {
  return t('provider.openai.revoke_unconfirmed', { names });
}

// The official sign-in: the white button, OpenAI's wording.
function chatgptSignIn(p, opts = {}) {
  return signInBlock({
    provider: p,
    fkey: opts.fkey,
    renderButton: ({ onclick, fkey, fnext, busy, label }) => chatgptButton({ onclick, fkey, fnext, busy, label }),
    texts: {
      lead: t('provider.openai.plan.lead'),
      hint: t('provider.openai.plan.hint'),
      waiting: t('provider.openai.waiting'),
      reauth: t('provider.openai.continue'),
      extras: (pv) => [planBadge(pv), manageUsageLink(pv.manage_usage_url, { fkey: `${opts.fkey || `sub:${pv.id}`}:manage` })],
      revokeUnconfirmed,
    },
    onChange(ev) {
      if (ev.type === 'signed_in' && !seenWelcome()) welcomeDialog();
      if (typeof opts.onChange === 'function') opts.onChange(ev);
    },
  });
}

// The experimental sign-in: a plain button (it is not Sign in with
// ChatGPT, so not OpenAI's button), the same states; its consent page is
// not LectureFlow's, so its waiting line says so in its own words.
function codexSignIn(p, opts = {}) {
  return signInBlock({
    provider: p,
    fkey: opts.fkey,
    texts: {
      waiting: t('provider.openai.codex.waiting'),
      reauth: t('provider.sub.usage.sign_in_again'),
      extras: (pv) => manageUsageLink(pv.manage_usage_url, { fkey: `${opts.fkey || `sub:${pv.id}`}:manage` }),
      revokeUnconfirmed,
    },
    onChange: opts.onChange,
  });
}

registerAuthBlock('oauth_siwc', chatgptSignIn);
registerAuthBlock('oauth_codex', codexSignIn);

// The experimental integration is not OpenAI's: a generic line icon (code
// brackets), never OpenAI's mark. (Its option stays in the OpenAI family.)
registerTypeIcon('codex_compat', (p, opts) => lineMarkIcon('code', opts));

// The dialog's options of the sign-in types (provider_sub.js
// familyTypeOptions; offered when the back end lists the type).
registerTypeOption('chatgpt_plan', {
  family: 'openai',
  order: 10,
  label: () => t('provider.openai.option.plan.name'),
  hint: () => t('provider.openai.option.plan.hint'),
  badge: () => ({ text: t('provider.openai.badge.official'), tone: 'ok' }),
  name: () => t('provider.openai.option.plan.default_name'),
});
registerTypeOption('codex_compat', {
  family: 'openai',
  order: 20,
  label: () => t('provider.openai.option.codex.name'),
  hint: () => t('provider.openai.option.codex.hint'),
  badge: () => ({ text: t('provider.openai.badge.experimental'), tone: 'warn' }),
  name: () => t('provider.openai.option.codex.default_name'),
  lockedHint: () => t('provider.openai.option.codex.locked'),
});

/** The Codex Compatibility risk notice (the user's text; text_version from Settings.experimental). */
export function codexRiskDialog({ textVersion, onAck, onUseOfficial } = {}) {
  return riskAckDialog({
    type: 'codex_compat',
    textVersion,
    texts: {
      title: t('provider.openai.risk.title'),
      badge: t('provider.openai.badge.experimental'),
      paragraphs: [t('provider.openai.risk.p1'), t('provider.openai.risk.p2'), t('provider.openai.risk.p2b'), t('provider.openai.risk.p3'), t('provider.openai.risk.p4'), t('provider.openai.risk.p5')],
      confirm: t('provider.openai.risk.confirm'),
      enable: t('provider.openai.risk.enable'),
      useOfficial: t('provider.openai.risk.use_official'),
    },
    onAck,
    onUseOfficial,
  });
}

/**
 * The OpenAI family of the provider dialog: the Platform API (the existing
 * form) and, for a new provider, the sign-in options registered above
 * (registerTypeOption) that the back end lists. An experimental one
 * (capabilities.experimental) is locked until its notice is confirmed
 * (experimental[type].acked): its card then offers "learn more and
 * enable…", and once enabled "turn off…".
 *   types: GET /api/provider-types (null: not known, only the API key)
 *   experimental: Settings.experimental (by type)
 *   onEnable(type), onDisable(type): the card's buttons
 *   button(label, onclick, fkey) → Node
 */
export function openaiFamily({ isNew, types, experimental, onEnable, onDisable, button } = {}) {
  const opts = [{ id: 'openai', label: t('provider.openai.option.platform.name'), hint: t('provider.openai.option.platform.hint') }];
  for (const o of familyTypeOptions('openai')) {
    const tv = isNew && types ? types[o.type] : null;
    if (!tv) continue;
    const exp = !!(tv.capabilities && tv.capabilities.experimental);
    const acked = !exp || !!(experimental && experimental[o.type] && experimental[o.type].acked);
    const card = { id: o.type, label: o.label(), hint: acked || typeof o.lockedHint !== 'function' ? o.hint() : o.lockedHint(), badge: typeof o.badge === 'function' ? o.badge() : null, locked: !acked };
    if (exp && !acked) card.action = button(t('provider.openai.codex.enable'), () => onEnable && onEnable(o.type), `oai:${o.type}:enable`);
    else if (exp && onDisable) card.action = button(t('provider.openai.codex.turn_off'), () => onDisable(o.type), `oai:${o.type}:off`);
    opts.push(card);
  }
  return {
    id: 'openai',
    label: t('provider.sub.family.openai'),
    options: opts,
    // Credit-first where a subscription option is chosen
    note: opts.length > 1 ? creditFirst() : null,
  };
}
