// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

import { h, btn, copyText, openDialog, preserveFocus, toast } from './dom.js';
import { t } from './i18n.js';
import { fmtDateTime, listJoin } from './util.js';
import { openExternal } from './onboarding_api.js';
import { appRequest } from './settings_app.js';
import { creditFirst, lineMarkIcon, registerAuthBlock, registerTypeIcon, registerTypeOption, typeOption } from './provider_sub.js';
import { manageUsageLink, providerWaitActions, usageCells } from './provider_usage.js';
import { catalogOf, effortChoices, limitsPrefill } from './provider_rules.js';

const text = (key, params) => t(`provider.anthropic.${key}`, params);
const settingsPath = '/api/settings/claude-cli';
const setupURL = 'https://code.claude.com/docs/en/setup';
const noticeKey = 'lectureflow.claude_cli.notice.v1';
let noticeSerial = 0;
const hint = (message, id) => h('p', { class: 'dlg-hint sub-hint', id }, message);
const small = (label, onclick, fkey, icon, fnext) => btn(label, { size: 'sm', onclick, fkey, icon, fnext });

registerTypeIcon('anthropic', (_, opts) => lineMarkIcon('server', opts));
registerTypeIcon('claude_cli', (_, opts) => lineMarkIcon('terminal', opts));
registerTypeOption('anthropic', {
  family: 'anthropic', label: () => text('name.api'), hint: () => text('add.api_desc'),
  badge: () => ({ text: text('add.api_tag'), tone: 'quiet' }),
});
registerTypeOption('claude_cli', {
  family: 'anthropic', order: 10, label: () => text('name.cli'), hint: () => text('add.cli_desc'), name: () => text('name.cli'),
});

export function anthropicFamily({ isNew, types }) {
  const ids = isNew && types?.claude_cli ? ['anthropic', 'claude_cli'] : ['anthropic'];
  const options = ids.map((id) => {
    const o = typeOption(id);
    return { id, label: o.label(), hint: o.hint(), badge: o.badge?.(), icon: lineMarkIcon(id === 'anthropic' ? 'server' : 'terminal', { size: 16 }) };
  });
  return {
    id: 'anthropic', label: t('provider.sub.family.anthropic'), options,
    note: ids.length > 1 ? h('div', null, creditFirst(), hint(text('add.credit_extra'))) : null,
  };
}

// The CLI is a normal provider type. The notice is local to this browser, and
// only a successful create remembers it. The shared provider form owns the
// request and the paid-overage switch. Its submit state also covers saving.
export function cliProviderFields({ isNew, submit, overageField }) {
  const overageHint = overageField?.querySelector('.dlg-hint');
  const overageBox = overageField?.querySelector('input');
  let lastAuth;
  let seen = false;
  try { seen = localStorage.getItem(noticeKey) === '1'; } catch { /* show it again */ }
  let ask = false;
  const prefix = `ccli-notice-${++noticeSerial}`;
  const terms = ['subscription', 'credits', 'no_switch'].map((key) => hint(text(`notice.${key}`), `${prefix}-${key}`));
  const box = h('input', { type: 'checkbox', 'aria-describedby': terms.map((p) => p.getAttribute('id')).join(' '), dataset: { fkey: 'set:cli:ack' }, onchange: updateGate });
  const notice = h('fieldset', { class: 'ccli-notice' }, h('legend', null, text('notice.title')), terms,
    h('label', { class: 'sub-risk-confirm' }, box, text('notice.ack')));
  const el = h('div', { class: 'dlg-field span-2 ccli-form', hidden: true }, notice,
    h('div', { class: 'dlg-hint' }, text('overage.claude_ai'), ' ', manageUsageLink('https://claude.ai/settings/usage', { fkey: 'set:cli:manage' })));
  let saving = false;
  const gated = () => ask && !box.checked;
  function updateGate() {
    const needsAck = gated();
    submit.disabled = saving || needsAck;
    if (needsAck) submit.title = text('notice.ack_required');
    else submit.removeAttribute('title');
    return !submit.disabled;
  }
  return {
    el,
    get saving() { return saving; },
    get gated() { return gated(); },
    canSubmit: updateGate,
    setSaving(pending) { saving = pending; updateGate(); },
    sync(caps) {
      const auth = caps?.auth;
      const cli = auth === 'cli_login';
      // A paid-overage choice for one subscription never enables another.
      if (isNew && overageBox && lastAuth !== auth && (cli || lastAuth === 'cli_login')) overageBox.checked = false;
      lastAuth = auth;
      el.hidden = !cli;
      if (overageHint) overageHint.textContent = cli ? text('overage.desc') : t('provider.sub.overage.hint');
      ask = cli && isNew && !seen;
      notice.hidden = !ask;
      if (!ask) box.checked = false;
      updateGate();
    },
    created(type) {
      if (type !== 'claude_cli' || !ask || !box.checked) return;
      try { localStorage.setItem(noticeKey, '1'); } catch { /* storage disabled */ }
    },
  };
}

// A newly created provider need not have any probed models. These are CLI
// aliases, including for accounts that may not have access to all of them.
// Keep the values in step with llm.cliModels and model.claudeCLIEffortLevels.
const cliAliases = ['fable', 'opus', 'sonnet', 'haiku'];
const cliEfforts = ['low', 'medium', 'high', 'xhigh', 'max'];

export function settingsCatalog(p) {
  const catalog = catalogOf(p);
  if (catalog.length || p?.capabilities?.auth !== 'cli_login') return catalog;
  const models = p.models?.length ? p.models : cliAliases;
  return models.map((id) => ({ id }));
}

export function settingsEfforts(p, model, known, knownModel) {
  if (p?.capabilities?.auth === 'cli_login') return { levels: [...cliEfforts], def: '' };
  return effortChoices(p, model, known, knownModel);
}

export function settingsLimits(type, family) {
  const defaults = limitsPrefill(type, family);
  return type === 'claude_cli' ? { ...defaults, max_concurrency: 2 } : defaults;
}

// Additional help for the shared role editor. The editor owns model, effort,
// temperature, output limit and batch controls and the values sent on save.
export function cliRoleHelp(caps, role, expanded) {
  if (caps?.auth !== 'cli_login') return null;
  return h('details', { class: 'ccli-role-help', open: expanded?.has(role), ontoggle: ({ target }) => {
    if (expanded && target.isConnected) target.open ? expanded.add(role) : expanded.delete(role);
  } }, h('summary', { dataset: { fkey: `set:role:${role}:cli-help` } }, text('row.models')),
    hint(text('role.model_hint')), hint(text('role.effort_hint')), hint(text(role === 'translate' ? 'role.batch_hint' : 'usage.perf_note')));
}

function stateOf(a) {
  const code = a.error?.code;
  if (code === 'provider.cli_checking') return 'checking';
  if (code === 'llm.cli.too_old') return 'too_old';
  if (code === 'llm.cli.hooks_active') return 'hooks';
  if (code === 'llm.cli.incompatible') return 'incompatible';
  if (a.state === 'not_installed' && a.error?.params?.extra?.some((e) => e.code === 'llm.cli.npm_shim')) return 'npm_shim';
  return ({ signed_in: 'ready', none: 'signed_out', expired: 'expired', wrong_billing: 'wrong_billing', not_installed: 'not_installed' })[a.state] || 'error';
}

function commandLine(command, fkey) {
  return h('div', { class: 'ccli-command' }, h('code', { translate: 'no', dir: 'ltr' }, command),
    btn(text('action.copy'), { icon: 'copy', size: 'sm', kind: 'ghost', ariaLabel: text('action.copy_aria', { command }), fkey,
      onclick: async () => {
        const ok = await copyText(command);
        toast(ok ? text('action.copied') : t('common.copy_failed'), ok ? 'success' : 'warn');
      } }));
}

function authGuidance(state, a, key) {
  const params = a.error?.params || {};
  if (state === 'ready' || state === 'checking') return [];
  if (state === 'wrong_billing') {
    const vars = Array.isArray(params.vars) ? params.vars : [];
    const method = params.auth_method || t('provider.sub.usage.unavailable');
    return [hint(vars.length ? text('state.wrong_billing.vars', { vars: listJoin(vars) }) : text('state.wrong_billing.method', { auth_method: method })),
      hint(text('state.wrong_billing.way_api')), hint(text(vars.length ? 'state.wrong_billing.way_vars' : 'state.wrong_billing.way_login')),
      vars.length ? null : commandLine('claude auth login', `${key}:copy`)];
  }
  const out = [hint(text(`state.${state}.text`, { ...params, version: params.version || a.cli_version }))];
  if (state === 'signed_out' || state === 'expired') out.push(commandLine('claude auth login', `${key}:copy`));
  if (state === 'too_old') out.push(commandLine('claude update', `${key}:copy`));
  return out;
}

const picker = () => typeof window.lectureflow?.pickFiles === 'function' ? window.lectureflow : null;

// pickFiles grants the path in the main process before returning. Submit that
// exact path right away, once. A rejected grant needs a new user selection.
function cliSettingsDialog(onChange) {
  let writing = false;
  return openDialog(text('global.title'), (close, busy) => {
    let settings = null;
    const fields = h('div', { class: 'ccli-settings' });
    const err = h('p', { class: 'dlg-field-error', role: 'alert' });
    const done = btn(t('common.close'), { fkey: 'set:cli:close', onclick: () => { if (!writing) close(); } });
    const redraw = () => preserveFocus(() => {
      if (!settings) return;
      const bridge = picker();
      const path = settings.path || settings.path_auto;
      const choose = bridge && small(text('action.set_path'), () => save(async () => {
        const paths = await bridge.pickFiles({ title: text('path.dialog_title'), multiple: false, purpose: 'executable' });
        if (!fields.isConnected || !Array.isArray(paths) || !paths[0]) return null;
        return { path: paths[0] };
      }), 'set:cli:choose', 'folder-open');
      const clear = settings.path && small(text('path.clear'), () => save(() => ({ path: '' })), 'set:cli:clear', 'x', ['set:cli:choose', 'set:cli:ignore', 'set:cli:close']);
      const ignore = h('input', { type: 'checkbox', checked: settings.ignore_env, id: 'ccli-ignore-env', 'aria-describedby': 'ccli-ignore-help', dataset: { fkey: 'set:cli:ignore' },
        onchange: () => {
          const checked = ignore.checked;
          ignore.checked = settings.ignore_env;
          save(() => ({ ignore_env: checked }));
        } });
      for (const b of [choose, clear, ignore, done]) if (b) b.disabled = writing;
      fields.replaceChildren(h('div', { class: 'dlg-field' }, h('strong', { class: 'dlg-label' }, text('path.label')),
        h('span', { class: 'ccli-path' }, settings.path ? text('path.manual', { path }) : [text('path.auto'), path ? h('code', { dir: 'auto' }, path) : null]),
        h('div', { class: 'sub-actions' }, choose, clear), !bridge ? hint(t('errors.settings.claude_cli_path_desktop_only')) : null),
        h('label', { class: 'sub-overage', for: 'ccli-ignore-env' }, ignore, text('ignore_env.label')),
        h('p', { class: 'dlg-hint sub-hint', id: 'ccli-ignore-help' }, text('ignore_env.desc')));
    });
    async function save(input) {
      if (writing) return;
      writing = true;
      err.textContent = '';
      let updated = false;
      try {
        // Start the native picker within the click's activation.
        const value = input();
        redraw();
        const body = await value;
        if (body) {
          settings = await busy(appRequest('PUT', settingsPath, body));
          updated = true;
        }
      } catch (e) { err.textContent = e.message || t('common.unknown_error'); }
      finally { writing = false; redraw(); }
      if (updated) onChange?.();
    }
    async function load() {
      err.textContent = '';
      preserveFocus(() => fields.replaceChildren(h('p', { role: 'status' }, t('common.loading'))));
      try { settings = await appRequest('GET', settingsPath); redraw(); }
      catch (e) {
        err.textContent = e.message || t('common.unknown_error');
        preserveFocus(() => fields.replaceChildren(small(t('common.retry'), load, 'set:cli:retry-load', 'refresh-cw', 'set:cli:close')));
      }
    }
    load();
    return h('div', null, hint(text('global.note')), fields, err, h('div', { class: 'dlg-actions' }, done));
  }, { confirmCancel: () => !writing });
}

// A settings/SSE redraw during a recheck shares the outstanding request and
// its busy state; it cannot authorize a second trial for the same provider.
const rechecks = new Map();
function cliAuthBlock(p, { fkey = `sub:${p.id}`, onChange } = {}) {
  const el = h('div', { class: 'sub-signin ccli-auth', dataset: { provider: p.id } });
  let a = p.auth || {};
  let wait = p.wait;
  let failure = '';
  function draw() {
    const state = stateOf(a);
    const checking = rechecks.has(p.id);
    const missing = state === 'not_installed' || state === 'npm_shim';
    const chip = state === 'checking' ? text('detect.checking') : text(`state.${state}.chip`);
    const tone = state === 'ready' ? 'ok' : state === 'checking' ? 'quiet' : 'warn';
    const button = small(text(checking ? 'action.rechecking' : 'action.recheck'), recheck, `${fkey}:recheck`, 'refresh-cw');
    if (checking) { button.setAttribute('aria-disabled', 'true'); button.setAttribute('aria-busy', 'true'); }
    const overage = wait?.waiting_for === 'plan_limit:overage';
    preserveFocus(() => el.replaceChildren(...[
      h('div', { class: 'sub-actions', role: 'status' }, h('strong', { class: `chip chip-${tone}` }, chip),
        a.cli_version && h('span', null, text('state.ready.version', { version: a.cli_version })),
        state === 'ready' && a.account_label && h('span', null, text('state.ready.plan', { plan: a.account_label }))),
      a.cli_path && h('div', { class: 'ccli-path dlg-hint' }, text('detect.path'), h('code', { dir: 'auto' }, a.cli_path)),
      ...authGuidance(state, a, fkey),
      overage ? hint(text('state.overage.text')) : null,
      h('div', { class: 'sub-actions' }, missing ? small(text('action.install_guide'), () => openExternal(setupURL), `${fkey}:install`, 'external-link') : null,
        button, small(text(missing && picker() ? 'action.set_path' : 'global.title'), () => cliSettingsDialog(() => onChange?.({ type: 'settings', provider: p })), `${fkey}:settings`, 'settings'),
        !wait || wait.reason === 'provider_auth' ? manageUsageLink(p.manage_usage_url, { fkey: `${fkey}:manage` }) : null),
      hint(text('check_note')), failure && h('p', { role: 'alert', class: 'dlg-field-error' }, failure),
    ].filter(Boolean)));
  }
  // A rebuild of the same settings snapshot can still show its own result.
  // A later snapshot of the provider shares only the busy state, not its data.
  function finish(check, account, error) {
    if (!el.isConnected) return false;
    if (check.provider === p) {
      if (account) { a = account.auth; wait = account.wait; }
      failure = error;
    }
    draw();
    if (account && check.provider === p && !check.notified) {
      check.notified = true;
      onChange?.({ type: 'recheck', provider: p });
    }
    return true;
  }
  async function recheck() {
    if (rechecks.has(p.id)) return;
    const check = { provider: p, rows: new Set([finish]) };
    rechecks.set(p.id, check);
    failure = '';
    draw();
    let account, error = '';
    try { account = await appRequest('POST', `/api/providers/${encodeURIComponent(p.id)}/cli/recheck`); }
    catch (e) { error = e.message || t('common.unknown_error'); }
    finally {
      rechecks.delete(p.id);
      let visible = false;
      for (const update of check.rows) if (update(check, account, error)) visible = true;
      if (!visible && error) toast(error, 'error');
    }
  }
  draw();
  rechecks.get(p.id)?.rows.add(finish);
  return el;
}
registerAuthBlock('cli_login', cliAuthBlock);

// A CLI sign-in is always performed in the user's own terminal. Plan waits
// use the same resume and manage-usage controls as the resource bar.
export function cliWaitLine(p, opts = {}) {
  const w = p.wait;
  if (!w?.waiting_for) return null;
  if (w.waiting_for === 'provider_auth') return hint(t('waiting.provider_auth'));
  const overage = w.waiting_for === 'plan_limit:overage';
  const kind = overage ? 'overage' : 'plan_limit';
  const message = overage ? (w.until ? text('state.overage.resets', { resets_at: fmtDateTime(w.until) }) : '')
    : w.until ? text('state.plan_limit.until', { resets_at: fmtDateTime(w.until) })
    : w.waiting_for === 'plan_limit' ? text('state.plan_limit.no_time') : '';
  return h('div', { class: 'pu-wait', role: 'status' }, h('strong', { class: 'chip chip-warn' }, text(`state.${kind}.chip`)),
    message && hint(message), overage && hint(text('state.overage.probe')), hint(text('state.plan_limit.no_switch')),
    h('div', { class: 'pu-wait-actions' }, providerWaitActions(w, { ...opts, provider: p })));
}

// Append to the shared account cell. The shared component renders only the
// reported measurements; these notes explain their scope and the empty state.
export function cliUsageCells(row, caps, opts) {
  const cells = usageCells(row, caps, opts);
  if (caps?.auth !== 'cli_login') return cells;
  const account = cells.find((cell) => cell.dataset.cell === 'account');
  if (account) {
    const pu = row.plan_usage;
    if (!pu?.available && !pu?.error && !pu?.fetched_at) account.append(hint(text('usage.empty')));
    if (pu?.plan) account.append(hint(text('usage.plan', { plan: pu.plan })));
    if (pu?.overage === 'off' || pu?.overage === 'available') account.append(hint(text(`usage.overage.${pu.overage}`)));
    account.append(hint(text('usage.scope_note')));
  }
  return cells.filter((cell) => cell.dataset.cell !== 'charges');
}
