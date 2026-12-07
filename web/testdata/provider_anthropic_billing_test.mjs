// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
// Exercise the actual settings page. All inputs (including fetch, storage and
// time) are local fixtures; this file neither runs a CLI nor simulates its billing decision.
import { readFile } from 'node:fs/promises';
import { test } from 'node:test';

process.argv[2] ||= new URL('../', import.meta.url).href;
const { assert, base, body, clock, dialogs, doc, El, event, net, sent, told, until } = await import('./r7_dom.mjs');
const { setLocale, t } = await import('../i18n.js');
const { errorInfoText, fmtDateTime } = await import('../util.js');
const { mountSettings } = await import('../view_settings.js');
const fixture = async (name) => JSON.parse(await readFile(new URL(`../testdata/api/${name}.json`, base), 'utf8'));
const [v11, { providers }, { provider_types: types }] = await Promise.all(['v11_settings', 'claude_cli_examples', 'oai_examples'].map(fixture));
const id = 'notice-fixture';
const url = `/api/providers/${id}`;
const at = '2030-01-01T00:00:00Z';
const later = '2030-01-01T05:00:00Z';
clock.now = Date.parse(at);
const wait = { reason: 'plan_limit', waiting_for: 'plan_limit:overage', detail: 'overage', since: at };
const unknown = { passive: true, available: false };
const ok = (body) => ({ status: 200, body });
const by = (el, key) => el.querySelector(`[data-fkey="${key}"]`);
const key = (suffix) => `set:prov:${id}:${suffix}`;
const a = (suffix) => t('provider.anthropic.' + suffix);
const checked = (el) => el.checked ?? el.hasAttribute('checked');
function select(el, value = true) { el.checked = value; el.dispatchEvent(event('change')); }
// textContent also includes hidden fieldsets. Prefer the IDL property when
// production set it explicitly (the stand-in does not reflect it to attrs).
function visible(el) {
  if (!el || (el.hidden ?? el.hasAttribute?.('hidden')) || el.getAttribute?.('aria-hidden') === 'true') return '';
  return el instanceof El ? el.children.map(visible).filter(Boolean).join(' ') : el.textContent;
}
El.prototype.scrollIntoView ??= function () {};
// The dialog reads the empty value of controls before anything is typed.
const createElement = doc.createElement;
doc.createElement = (tag) => {
  const el = createElement(tag);
  if (/^(input|textarea|select)$/i.test(tag)) el.value = '';
  return el;
};

async function page(tc, { locale = 'zh-CN', hold = null, allow = false, usage = unknown, post, settingsRead } = {}) {
  await setLocale(locale);
  localStorage.clear();
  sent.length = 0;
  const p = { ...providers.signed_in, id, name: 'CLI fixture', allow_paid_overage: allow, wait: hold };
  const resource = { id, today: { requests: 1, prompt_tokens: 12, completion_tokens: 3 }, equiv_cost_today: 1.75, equiv_currency: 'USD', equiv_partial: false, plan_usage: usage };
  net.answer = (method, path, input) => {
    if (method === 'GET' && path === '/api/settings') {
      settingsRead?.();
      return ok({ ...v11, providers: [...v11.providers, p] });
    }
    if (method === 'GET' && path === '/api/provider-types') return ok(types);
    if (method === 'GET' && path === '/api/onboarding') return ok({ step: 'done', done: true, data: {} });
    if (method === 'POST' && post) return post(path, input, p);
    return { status: 404, body: { error: { code: 'api.not_found' } } };
  };
  const el = doc.createElement('main');
  body.append(el);
  const view = mountSettings(el, { resources: () => ({ providers: [resource] }), system: () => null, subscribe: () => () => {} }, null);
  tc.after(() => {
    for (const d of dialogs.filter((d) => d.open && d.isConnected)) d.dispatchEvent(event('cancel', { cancelable: false }));
    view.destroy(); el.remove(); told();
  });
  await until(() => by(el, key('edit')), 'the saved CLI provider');
  const row = () => by(el, key('edit')).closest('.pv-row');
  return { el, row, writes: () => sent.filter((s) => !s.startsWith('GET ')) };
}

async function form(el, isNew) {
  by(el, isNew ? 'set:prov:add' : key('edit')).click();
  const d = dialogs.filter((x) => x.open && x.isConnected).at(-1);
  assert.ok(!!d, 'provider dialog opened');
  if (isNew) {
    select(by(d, 'dlg-ptype:anthropic'));
    await until(() => by(d, 'dlg-ptype-opt:claude_cli'), 'the CLI choice');
    select(by(d, 'dlg-ptype-opt:claude_cli'));
  }
  return d;
}

const disclosure = {
  'zh-CN': {
    first: ['本机', '订阅', '政策', 'usage credits', '默认会暂停', '没法替你关闭', '请求完成', '按量扣费', '设上限', '不会自动换', '我已了解'], risk: /可能.{0,25}(?:扣费|收费)/,
    saved: ['允许付费超额', 'usage credits', 'Anthropic', '无法得知金额', 'claude.ai'],
  },
  en: {
    first: ['subscription sign-in', 'this computer', 'policy changes', 'usage credits', 'pauses by default', 'cannot turn usage credits off', 'after a request has finished', 'set a cap', 'never switches', 'I understand'], risk: /may (?:be charged|cost|incur)/i,
    saved: ['Allow paid overage', 'usage credits', 'Anthropic', 'cannot know the amount', 'claude.ai'],
  },
};
for (const [locale, copy] of Object.entries(disclosure)) {
  test(`${locale}: first use explains possible charges; acknowledgment is not opt-in to paid overage`, async (tc) => {
    const { el, writes } = await page(tc, { locale });
    const d = await form(el, true);
    const notice = visible(d.querySelector('.ccli-notice'));
    for (const fragment of copy.first) assert.ok(notice.includes(fragment), `first-use notice: ${fragment}`);
    assert.ok(copy.risk.test(notice), 'even default protection is not a guarantee of no charge');
    const ack = by(d, 'set:cli:ack'), paid = by(d, 'set:prov:overage'), submit = d.querySelector('button[type="submit"]');
    assert.ok(!checked(ack) && !checked(paid) && submit.disabled, 'neither box is preselected');
    select(ack);
    assert.ok(!submit.disabled && !checked(paid), 'acknowledging is not authorization to spend');
    select(ack, false);
    assert.ok(submit.disabled, 'withdrawing the acknowledgment holds the form');
    assert.deepEqual(writes(), []);
  });
  test(`${locale}: saved form hides the first-use notice but keeps the per-provider charge disclaimer`, async (tc) => {
    const { el } = await page(tc, { locale, allow: true });
    const d = await form(el, false);
    assert.equal(visible(d.querySelector('.ccli-notice')), '');
    assert.ok(checked(by(d, 'set:prov:overage')) && !d.querySelector('button[type="submit"]').disabled);
    const shown = visible(d);
    for (const fragment of copy.saved) assert.ok(shown.includes(fragment), `saved form: ${fragment}`);
  });
}

test('first use: a failed creation respects the current acknowledgment', async (tc) => {
  let finish;
  const { el, writes } = await page(tc, { post: (path) => {
    assert.equal(path, '/api/providers');
    return new Promise((r) => { finish = r; });
  } });
  const d = await form(el, true);
  const ack = by(d, 'set:cli:ack'), submit = d.querySelector('button[type="submit"]');
  select(ack);
  d.querySelector('form').dispatchEvent(event('submit'));
  await until(() => finish, 'the acknowledged save');
  // A user may change their mind if the control is still editable. A fixed
  // page may instead lock that control until the first save settles.
  if (!ack.disabled && !ack.closest('fieldset[disabled]') && !ack.closest('[inert]')) select(ack, false);
  finish({ status: 400, body: { error: 'fixture refused the save' } });
  await until(() => d.querySelector('.dlg-field-error').textContent.includes('fixture refused the save'), 'the failed save');
  if (checked(ack)) select(ack, false);
  assert.deepEqual(writes(), ['POST /api/providers']);
  assert.ok(submit.disabled, 'failed save with an unchecked notice must not enable Add');
});

// Independent semantic checks, not assertions that a translated key equals
// itself. Check the warning visible to the user, not hidden dialog contents.
for (const [locale, copy] of Object.entries({
  'zh-CN': {
    reset: /尚未报告重置时间|未给出重置时间/, early: /还没到|尚未到|未到.{0,12}重置时间/, noReq: /不(?:会)?发.{0,4}请求/, waiting: /仍会等待|继续等待/,
    cost: /仍(?:有可能|可能).{0,6}(?:收费|扣费)/, local: /只检查本机|只在本机|本地检测/, noModel: /不(?:会)?向模型发送|不发模型请求/,
    one: /(?:一项|一个|单个).{0,10}任务.{0,16}(?:一次|一个|单个)请求/, again: /仍.{0,30}付费超额.{0,50}(?:再次|重新)暂停/,
    restart: /重启|重新启动|重开/,
    conditional: /(?:若有|如果有|只有|没有|无).{0,14}(?:工作|任务)|有(?:待运行|可运行|任务在等|任务排队)|等待中的任务.{0,10}(?:可能|才会)/,
    active: /报告正在使用付费超额|付费超额：使用中/, historical: /此前|先前|上一次|上次|曾经|曾报告|不能确认|无法确认|未报告是否/,
  },
  en: {
    reset: /not reported a reset time|reset time is unknown/i,
    early: /the reset time is still in the future/i,
    noReq: /“Retry now” sends no model request if Claude Code has not reported a reset time or the reset time is still in the future\./i,
    waiting: /keep waiting|remain (?:paused|on hold)/i,
    cost: /you may still be charged for that request\./i,
    local: /“Check again” checks Claude Code on this computer and whether you are signed in\./i,
    noModel: /whether you are signed in\. It sends no model request\./i,
    one: /only one may send a single request at first\./i,
    again: /if Claude Code still reports paid overage, tasks pause again\./i,
    restart: /restart|reopen|relaunch/i,
    conditional: /if any tasks are ready to run, only one may send a single request at first\. This can happen after a successful check, after LectureFlow restarts, or after a retry at or after the reset time\./i,
    checkCondition: /if the check succeeds and a task is ready to run, that task may send a model request\./i,
    checkUsage: /it sends no model request and does not count toward your plan limit\./i,
    wire: {
      noReq: /(?:sends? no|won’t send a|will not send a) request/i,
      local: /only checks.{0,40}(?:this computer|local)|local (?:CLI )?check/i,
    },
    active: /reports (?:that )?it is using paid overage/i, historical: /previous|last report|last time|earlier|cannot confirm|has not reported whether/i,
  },
})) {
  test(`${locale}: saved paid hold distinguishes retry from local recheck`, async (tc) => {
    const { row, writes } = await page(tc, { locale, hold: { ...wait, until: later } });
    const shown = visible(row());
    for (const rule of [copy.reset, copy.early, copy.noReq, copy.waiting, copy.cost, copy.local, copy.noModel, copy.one, copy.again]) assert.ok(rule.test(shown), `${locale}: ${rule}`);
    assert.ok(shown.includes(fmtDateTime(later)) && shown.includes(a('state.plan_limit.no_switch')));
    // This wire error is also rendered on tasks. A catalog-only comparison
    // would miss whether Settings showed the old, unconditional probe text.
    const extra = errorInfoText({ code: 'llm.cli.plan_limit', params: { provider: 'CLI fixture', extra: [{ code: 'llm.cli.overage' }] } });
    const wire = copy.wire ?? copy;
    assert.ok(wire.noReq.test(extra) && wire.local.test(extra));
    assert.ok(!shown.includes(a('state.overage.probe')) || (copy.noReq.test(a('state.overage.probe')) && copy.local.test(a('state.overage.probe'))), 'do not show the unqualified legacy probe sentence');
    assert.deepEqual(writes(), []);
  });
  test(`${locale}: paid hold discloses the conditional restart trial on the saved row`, async (tc) => {
    const { row } = await page(tc, { locale, hold: wait });
    assert.ok(copy.restart.test(visible(row())), 'the restart caveat must be visible, not just present in a catalog');
    assert.ok(copy.conditional.test(visible(row())), 'a probe requires work; restarting alone is not a billed request');
  });
  test(`${locale}: successful local recheck only permits work; it does not create work`, async (tc) => {
    let resolve;
    const { row, writes } = await page(tc, { locale, hold: wait, post: (path) => {
      assert.equal(path, `${url}/cli/recheck`);
      return new Promise((r) => { resolve = r; });
    } });
    const before = visible(row());
    by(row(), key('auth:recheck')).click();
    await until(() => resolve, 'one manual recheck');
    resolve(ok({ auth: providers.signed_in.auth, plan_usage: unknown }));
    await until(() => !by(row(), key('auth:recheck')).hasAttribute('aria-busy'), 'local check returned');
    assert.deepEqual(writes(), [`POST ${url}/cli/recheck`], 'no account refresh, paid probe or other POST from the page');
    assert.ok(copy.conditional.test(before), 'word the one-task trial conditionally when no runnable work is known');
    const note = row().querySelector('.ccli-auth').querySelectorAll('.sub-hint').find((el) => el.textContent === a('check_note'));
    assert.ok(note && (copy.checkCondition ?? copy.conditional).test(visible(note)), 'the local-check guidance itself stays conditional after success');
    if (copy.checkUsage) assert.ok(copy.checkUsage.test(visible(note)), 'the local check sends no model request and uses no plan allowance');
  });
  test(`${locale}: retaining an earlier paid hold does not attest the latest probe was paid`, async (tc) => {
    // A signed-in recheck clears passive usage; even a subsequent answer can
    // lack an overage event (TestCLIOverageProbeAnswerWithoutLimits).
    const { row } = await page(tc, { locale, hold: wait });
    const el = row(), shown = visible(el.querySelector('.ccli-auth'));
    assert.ok(visible(el).includes(a('state.overage.chip')), 'the protective hold itself is known');
    assert.ok(visible(el.querySelector('[data-cell="account"]')).includes(t('provider.sub.usage.unavailable')));
    assert.ok(!copy.active.test(shown) || copy.historical.test(shown), 'do not turn a past overage report into a current billing assertion');
    assert.ok(shown.includes(t('provider.sub.usage.unavailable')) || /unavailable|不可用/i.test(shown), 'the saved hold is not a measurement of current billing');
  });
}

for (const stillPaused of [true, false]) {
  test(`a local Retry now acknowledgment reads the actual state: ${stillPaused ? 'still paused' : 'no longer paused'}`, async (tc) => {
    let accepted = false, reportRead = false;
    const { row, writes } = await page(tc, { hold: wait, settingsRead: () => { if (accepted) reportRead = true; }, post: (path, _, p) => {
      assert.equal(path, `${url}/resume`);
      accepted = true;
      if (!stillPaused) p.wait = null;
      return { status: 204 };
    } });
    const before = visible(row());
    assert.ok(before.includes(a('state.overage.chip')) && !before.includes(a('state.plan_limit.no_time')));
    const start = sent.length;
    by(row(), key('wait:resume')).click();
    await until(() => reportRead, 'settings answered again after the 204');
    const after = sent.slice(start);
    assert.ok(after.indexOf(`POST ${url}/resume`) >= 0 && after.indexOf('GET /api/settings') > after.indexOf(`POST ${url}/resume`));
    await until(() => visible(row()).includes(a('state.overage.chip')) === stillPaused, 'the reported wait is shown');
    assert.deepEqual(writes(), [`POST ${url}/resume`]);
    assert.equal(!!by(row(), key('wait:resume')), stillPaused, 'actions follow the refreshed state');
    tc.diagnostic(`post-204 settings read=${reportRead}; POST writes=${writes().length}; still paused=${!!by(row(), key('wait:resume'))}`);
    const messages = told().join(' ');
    assert.ok(!messages.includes('正在重新尝试'), `a 204 does not mean a task is trying: ${messages}`);
  });
}
