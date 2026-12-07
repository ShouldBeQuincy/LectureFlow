// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// oai-step5 (W5c): the subscription providers outside the settings page —
// the usage cells, "管理用量" and the wait line of provider_usage.js, the
// resource bar's provider card, the workbench's usage rows and wait notice,
// a stage card and the lecture page of a stage that waits for its provider,
// the waiting texts and the diagnostics' sign-in row names (util.js). The
// rules checked: the four figures each by its own name (the API-equivalent
// cost always with the sentence that it is not what the user pays, never in
// the pay-per-use total; "不可用" where a value is missing, never 0;
// "部分"); the official sign-in shows neither the account usage nor the
// actual charges; window names from their length only; no reset time that
// the service did not give; a wait is not a failure, and nothing offers or
// says another provider; no "现在重试" while paid overage would be spent;
// the usage page opens only on a click; without a subscription provider no
// request is sent for them. The views are the examples of
// testdata/api/oai_examples.json; the texts of web/i18n/_parts/oai-ui-surfaces
// are laid over the catalogs (absent once merged). web/oai_surfaces_test.go
// starts it with the web directory as a file: URL.

import { readFile } from 'node:fs/promises';
import { assert, El, body, base, net, sent, settle, until, fk, told } from './r7_dom.mjs';

import { useTestCatalogs } from './oai_test_catalogs.mjs';
useTestCatalogs(base, ['oai-ui-surfaces', 'oai-t7b-account']);
const opened = [];
globalThis.open = (url, target, features) => {
  opened.push(`${url} ${target} ${features}`);
  return null;
};

const EX = JSON.parse(await readFile(new URL('../testdata/api/oai_examples.json', base), 'utf8'));
const I = await import(new URL('i18n.js', base).href);
const U = await import(new URL('util.js', base).href);
const PU = await import(new URL('provider_usage.js', base).href);
const P = await import(new URL('pipeline.js', base).href);
const R = await import(new URL('resources.js', base).href);
const Dash = await import(new URL('view_dashboard.js', base).href);
const Lec = await import(new URL('view_lecture.js', base).href);
const t = I.t;
await I.setLocale('zh-CN');

const clone = (x) => JSON.parse(JSON.stringify(x));
const caps = (type) => EX.provider_types[type].capabilities;
const OFFICIAL = caps('chatgpt_plan');
const WINDOWS = caps('codex_compat');
const textOf = (els) => (Array.isArray(els) ? els : [els]).filter(Boolean).map((e) => e.textContent).join(' | ');
const cellOf = (cells, kind) => cells.find((c) => c.dataset && c.dataset.cell === kind) || null;
const NOT_PAID = t('provider.sub.usage.equiv_note');
const UNAVAILABLE = t('provider.sub.usage.unavailable');

// ---- the texts ----

{
  for (const k of ['provider.sub.usage.equiv_note', 'provider.sub.usage.manage', 'provider.openai.limit.title', 'provider.openai.status.using_plan', 'common.check.auth']) assert.ok(t(k) !== k, `${k} exists`);
  assert.equal(NOT_PAID, '按公开 API 价目折算，不是你支付的费用', 'the agreed sentence (shared contract §4)');
  assert.equal(t('provider.openai.limit.body'), '请在 ChatGPT 设置里查看你的套餐，或此应用的用量上限。', 'design 5b');
  for (const k of ['provider.sub.usage.equiv', 'provider.sub.usage.tokens', 'provider.sub.usage.account', 'provider.sub.usage.charges']) {
    assert.ok(t(k) !== k, `${k} exists`);
  }
  assert.ok(!/花费|费用|已付/.test(t('provider.sub.usage.equiv')), 'the API-equivalent cost is never called a charge');
  await I.setLocale('en');
  assert.equal(t('provider.sub.usage.equiv_note'), 'Based on public API prices. Not what you pay.');
  assert.equal(t('provider.sub.usage.manage'), 'Manage usage', "OpenAI's own label in English");
  assert.equal(t('provider.openai.status.using_plan'), 'Using ChatGPT plan');
  assert.equal(t('provider.openai.limit.title'), 'Usage limit reached');
  assert.equal(t('provider.openai.limit.body'), "Review your plan or this app's limit in ChatGPT settings.");
  assert.ok(!/\b(spen[dt]|charge|fee|paid)\b/i.test(t('provider.sub.usage.equiv')), 'English: not a charge either');
  await I.setLocale('zh-CN');
}

// ---- the waiting texts (util.js) ----

{
  assert.equal(U.providerWaitKind('plan_limit'), 'plan_limit');
  assert.equal(U.providerWaitKind('plan_limit:1795000000'), 'plan_limit_until');
  assert.equal(U.providerWaitKind('plan_limit:overage'), 'plan_limit_overage');
  assert.equal(U.providerWaitKind('provider_auth'), 'provider_auth');
  assert.equal(U.providerWaitKind('api_slot'), '');
  assert.equal(U.providerWaitKind(null), '');
  assert.equal(U.planLimitUntil('plan_limit:1795000000').getTime(), 1795000000 * 1000, 'Unix seconds');
  assert.equal(U.planLimitUntil('plan_limit'), null, 'no time given: none');
  // R113 7 and its review: a number that is no plausible time, and a word this page does not know, promise nothing (no time, no trial every 15 minutes)
  const yearAhead = Math.floor((Date.now() + 400 * 86400e3) / 1000);
  for (const w of ['plan_limit:0', 'plan_limit:-5', 'plan_limit:1500000000', `plan_limit:${yearAhead}`, 'plan_limit:99999999999999']) {
    assert.equal(U.planLimitUntil(w), null, `${w}: no time`);
    assert.equal(U.providerWaitKind(w), 'plan_limit_other', `${w}: read as plan_limit_other`);
    assert.equal(U.waitingForText(w), t('waiting.plan_limit_other'));
  }
  assert.equal(U.providerWaitKind(U.PLAN_LIMIT_OTHER), 'plan_limit_other');
  assert.equal(U.providerWaitKind('plan_limit:soon'), 'plan_limit_other', 'an unknown kind of limit');
  assert.equal(U.waitingForText('plan_limit:soon'), t('waiting.plan_limit_other'));
  assert.ok(!t('waiting.plan_limit_other').includes('15'), 'it promises no trial every 15 minutes');
  assert.equal(U.waitingForText('plan_limit'), t('waiting.plan_limit'));
  assert.ok(U.waitingForText('plan_limit').includes('15'), 'every 15 minutes');
  assert.equal(U.waitingForText('plan_limit:1795000000'), t('waiting.plan_limit_until', { time: U.fmtDateTime(new Date(1795000000 * 1000)) }), 'the time the service gave, in local time');
  assert.equal(U.waitingForText('plan_limit:overage'), t('waiting.plan_limit_overage'));
  assert.equal(U.waitingForText('provider_auth'), t('waiting.provider_auth'));
  // R113 8: a provider whose service never gives a reset time shows none on its stages
  const timed = { stage: 'summary', status: 'queued', waiting_for: 'plan_limit:1795000000', model: { provider_id: 'chatgpt-plan-limit' } };
  assert.equal(U.stageWaitingText(timed), t('waiting.plan_limit_until', { time: U.fmtDateTime(new Date(1795000000 * 1000)) }), 'not known yet: as it came');
  U.setResetUnknownProviders(['chatgpt-plan-limit']);
  assert.equal(U.stageWaitingText(timed), t('waiting.plan_limit_other'), 'limit_reset_known false: no time, and no trial every 15 minutes promised (it waits for that time)');
  assert.equal(U.stageWaitingText({ ...timed, model: { provider_id: 'codex' } }), t('waiting.plan_limit_until', { time: U.fmtDateTime(new Date(1795000000 * 1000)) }), 'another provider keeps its time');
  U.setResetUnknownProviders([]);
  // the other providers' modules add their waiting codes (R113 6)
  assert.ok(U.PROVIDER_WAIT_CODES instanceof Set && U.PROVIDER_WAIT_CODES.has('llm.sub.plan_limit'));
  // a queued stage with a provider wait reads as a wait, not a failure
  const st = { stage: 'summary', status: 'queued', waiting_for: 'plan_limit', error_info: { code: 'llm.sub.plan_limit', params: { provider: 'ChatGPT' } } };
  assert.ok(U.providerWaitStage(st));
  assert.ok(U.providerWaitStage({ ...st, waiting_for: 'api_slot' }), "the provider's trial runs: still its reason");
  assert.ok(!U.providerWaitStage({ ...st, status: 'failed' }), 'a failure is a failure (the janitor, the slide terms)');
  assert.ok(!U.providerWaitStage({ stage: 'summary', status: 'queued', waiting_for: 'api_slot', error_info: { code: 'llm.rejected' } }));
  const sum = U.lectureSummary([{ stage: 'prep', status: 'done' }, st], { sys: null, res: null });
  assert.equal(sum.kind, 'queued', 'the summary: queued');
  assert.equal(sum.tone, 'muted', 'in the colour of a waiting reason');
  assert.ok(sum.text.includes(t('waiting.plan_limit')), sum.text);
  // the diagnostics' sign-in row
  assert.equal(U.checkName('auth:ChatGPT'), t('common.check.auth', { name: 'ChatGPT' }));
  assert.ok(U.providerCheck('auth:ChatGPT') && U.providerCheck('api_key:DeepSeek') && U.providerCheck('api:DeepSeek') && U.providerCheck('role_model:x/y'));
  assert.ok(!U.providerCheck('ffmpeg'));
}

// ---- the usage cells ----

{
  const signed = EX.resources.find((r) => r.id === 'chatgpt-signed-in');
  const warning = EX.resources.find((r) => r.id === 'chatgpt-warning');
  assert.ok(PU.isSubscriptionRow(signed) && PU.isSubscriptionRow(EX.usage_today[0]), 'a subscription row: equiv_partial / plan_usage');
  assert.ok(!PU.isSubscriptionRow({ id: 'ds', today: {}, balance: '1.00' }), 'an API-key row is not one');
  assert.equal(PU.usageCells({ id: 'ds', today: {} }, caps('openai')).length, 0, 'nothing for an API-key provider');
  assert.equal(PU.usageCells(null, OFFICIAL).length, 0);

  // the official sign-in: the tokens and the API-equivalent cost, nothing of the account
  const cells = PU.usageCells(signed, OFFICIAL, { prices: EX.public_prices.openai });
  assert.deepEqual(cells.map((c) => c.dataset.cell), ['tokens', 'equiv'], 'official: no account usage, no actual charges (user, 2026-11-23)');
  assert.ok(cellOf(cells, 'tokens').textContent.startsWith(t('provider.sub.usage.tokens')), 'the tokens by their name');
  const eq = cellOf(cells, 'equiv');
  assert.ok(eq.textContent.includes(t('provider.sub.usage.equiv')) && eq.textContent.includes(U.fmtMoney(0.8412, 'USD')), eq.textContent);
  assert.ok(eq.textContent.includes(NOT_PAID), 'always with the sentence');
  const note = eq.querySelector('span.pu-note');
  assert.ok(note.getAttribute('title').includes('developers.openai.com') && note.getAttribute('title').includes(U.fmtDay(new Date(2026, 10, 23))), `where the prices come from (${note.getAttribute('title')})`);
  assert.equal(eq.querySelector('span.pu-partial'), null, 'a whole sum');
  assert.ok(cells.every((c) => !c.querySelector('button') && !c.querySelector('a')), 'no control in a cell');

  // a partial sum, requests without usage
  const w = PU.usageCells(warning, OFFICIAL, { compact: true, tokens: false });
  assert.deepEqual(w.map((c) => c.dataset.cell), ['equiv', 'missing']);
  assert.ok(cellOf(w, 'equiv').querySelector('span.pu-partial').textContent === t('provider.sub.usage.partial'), '"部分"');
  assert.ok(cellOf(w, 'missing').textContent.includes(t('provider.sub.usage.missing', { n: U.count(2) })), 'the requests without usage');
  assert.ok(w.every((c) => /is-compact/.test(c.className)), 'compact');

  // missing: "不可用", never 0; none today: said so
  const none = { ...clone(signed), equiv_cost_today: null };
  const nv = cellOf(PU.usageCells(none, OFFICIAL), 'equiv');
  assert.ok(nv.textContent.includes(UNAVAILABLE), 'null with requests: 不可用');
  assert.ok(!/(^|[^0-9.])0([.,]00)?\b/.test(nv.querySelector('span.pu-v').textContent), 'not 0');
  // a cost of 0 the server gave is shown as it is (R113 1)
  assert.ok(cellOf(PU.usageCells({ ...clone(signed), equiv_cost_today: 0 }, OFFICIAL), 'equiv').querySelector('span.pu-money').textContent === U.fmtMoney(0, 'USD'), 'US$0.00');
  assert.equal(U.fmtMoney(0, 'USD'), 'US$0.00');
  const idle = { ...clone(signed), equiv_cost_today: null, today: { requests: 0, prompt_tokens: 0, cache_hit_tokens: 0, completion_tokens: 0 } };
  assert.ok(cellOf(PU.usageCells(idle, OFFICIAL), 'equiv').textContent.includes(t('provider.sub.usage.no_requests')), 'no request today');
  // the dashboard's row (flat tokens)
  assert.ok(cellOf(PU.usageCells(EX.usage_today[0], OFFICIAL), 'tokens').textContent.includes(U.fmtTokens(182400)), 'a usage_today row');

  // plan windows (the experimental integration): the account usage as the service reports it, "实际费用 不可用"
  const now = Date.now();
  const iso = (ms) => new Date(ms).toISOString();
  const pu = { available: true, windows: [{ id: 'primary', used_percent: 42, window_seconds: 18000, resets_at: iso(now + 3600e3) }, { id: 'secondary', used_percent: 91.5, window_seconds: 604800 }, { id: 'x', label: 'Lite' }], credits: { has_credits: true, balance: '12.50' }, fetched_at: iso(now - 120e3), passive: true };
  const codex = { ...clone(signed), plan_usage: pu };
  const cw = PU.usageCells(codex, WINDOWS);
  assert.deepEqual(cw.map((c) => c.dataset.cell), ['tokens', 'account', 'equiv', 'charges']);
  const acc = cellOf(cw, 'account');
  const names = acc.querySelectorAll('span.pu-win-name').map((e) => e.textContent);
  assert.deepEqual(names, [t('provider.sub.usage.window_hours', { n: U.count(5) }), t('provider.sub.usage.window_days', { n: U.count(7) }), 'Lite'], 'named by their length, else the service label');
  assert.ok(!acc.textContent.includes('weekly') && !acc.textContent.includes('每周'), 'the page never names a window "weekly" itself');
  // both a length and the service's label: both, so two windows of one length stay apart (R113 4)
  const two = PU.usageCells({ ...codex, plan_usage: { available: true, windows: [{ id: 'a', window_seconds: 18000, label: 'GPT-6.2', used_percent: 10 }, { id: 'b', window_seconds: 18000, label: 'Lite', used_percent: 20 }] } }, WINDOWS);
  const twoNames = cellOf(two, 'account').querySelectorAll('span.pu-win-name').map((e) => e.textContent);
  assert.deepEqual(twoNames, [`${t('provider.sub.usage.window_hours', { n: U.count(5) })} · GPT-6.2`, `${t('provider.sub.usage.window_hours', { n: U.count(5) })} · Lite`]);
  // the share as the service gave it, also beyond 0–100; only the bar stays within its track (R113 1)
  const odd = cellOf(PU.usageCells({ ...codex, plan_usage: { available: true, windows: [{ id: 'a', window_seconds: 18000, used_percent: 130 }, { id: 'b', window_seconds: 3600, used_percent: -5 }] } }, WINDOWS), 'account');
  const pcts = odd.querySelectorAll('span.pu-win-pct').map((e) => e.textContent);
  assert.deepEqual(pcts, [t('provider.sub.usage.used', { pct: U.fmtPercent(1.3, 0) }), t('provider.sub.usage.used', { pct: U.fmtPercent(-0.05, 0) })], `not rewritten (${pcts.join(', ')})`);
  assert.ok(pcts[0].includes('130') && pcts[1].includes('5'), pcts.join(', '));
  const fills = odd.querySelectorAll('span.meter-fill').map((e) => e.style.width);
  assert.deepEqual(fills, ['100.0%', '0.0%'], 'the bars within their track');
  assert.ok(acc.textContent.includes(t('provider.sub.usage.used', { pct: U.fmtPercent(0.42, 0) })), 'the percentage the service gave');
  assert.ok(acc.textContent.includes(t('provider.sub.usage.resets', { time: U.fmtDateTime(pu.windows[0].resets_at) })), 'its reset time');
  assert.equal(acc.querySelectorAll('span.pu-win-reset').length, 1, 'no reset time where the service gave none');
  assert.ok(acc.querySelectorAll('span.pu-win')[2].textContent.includes(UNAVAILABLE), 'no percentage: 不可用');
  assert.ok(acc.querySelectorAll('.pu-note').some((n) => n.textContent === t('provider.sub.usage.credits', { balance: '12.5' })));
  assert.ok(acc.textContent.includes(t('provider.sub.usage.passive', { time: U.relTime(pu.fetched_at) })), '"来自最近一次请求"');
  assert.ok(/meter-warn/.test(acc.querySelectorAll('span.meter')[1].className), 'nearly used up: the warning colour');
  const ch = cellOf(cw, 'charges');
  assert.ok(ch.textContent.includes(t('provider.sub.usage.charges')) && ch.textContent.includes(UNAVAILABLE) && ch.textContent.includes(t('provider.sub.usage.charges_note')), '"实际费用 不可用 · 由订阅或 credits 结算"');
  const stale = cellOf(PU.usageCells({ ...codex, plan_usage: { ...pu, passive: false, stale: true } }, WINDOWS), 'account');
  assert.ok(stale.textContent.includes(t('provider.sub.usage.stale')) && stale.textContent.includes(t('provider.sub.usage.fetched', { time: U.relTime(pu.fetched_at) })), 'a stale reading says so');
  assert.ok(cellOf(PU.usageCells({ ...codex, plan_usage: { available: false } }, WINDOWS), 'account').textContent.includes(UNAVAILABLE), 'nothing reported: 不可用');
  assert.equal(PU.windowName({ window_seconds: 5400 }), t('provider.sub.usage.window_minutes', { n: U.count(90) }));
  assert.equal(PU.windowName({}), t('provider.sub.usage.window'));
  assert.equal(PU.windowName({ window_seconds: 45 }), t('provider.openai.codex.window_seconds', { n: U.count(45) }));
  assert.equal(U.reportedPercent(24.1), '24.1%', 'do not turn the reported decimals into floating-point noise');
  for (const code of ['llm.codex.usage_limit', 'llm.codex.quota_exhausted']) {
    assert.ok(U.providerWaitStage({ status: 'queued', error_info: { code } }), `${code}: a queued trial still waits`);
    assert.ok(!U.providerWaitStage({ status: 'failed', error_info: { code } }), `${code}: a failed job is not waiting`);
  }
}

// ---- "管理用量" and the wait line ----

{
  assert.equal(PU.manageUsageLink(''), null, 'no url: none');
  assert.equal(PU.manageUsageLink('javascript:alert(1)'), null, 'only a web address');
  const m = PU.manageUsageLink('https://chatgpt.com/settings/usage', { fkey: 'x:manage' });
  body.append(m);
  assert.ok(m.tagName === 'BUTTON' && m.textContent.trim() === t('provider.sub.usage.manage'));
  assert.equal(opened.length, 0, 'nothing opened before the click');
  m.click();
  assert.deepEqual(opened, ['https://chatgpt.com/settings/usage _blank noopener'], 'opened by the click only');
  globalThis.lectureflow = { openExternal: async () => {} };
  const ext = [];
  globalThis.lectureflow.openExternal = async (u) => ext.push(u);
  m.click();
  delete globalThis.lectureflow;
  assert.deepEqual(ext, ['https://chatgpt.com/settings/usage'], "the desktop shell's openExternal");
  m.remove();

  const view = EX.providers.plan_limit;
  assert.equal(PU.providerWaitLine(null), null);
  assert.equal(PU.providerWaitLine({ waiting_for: 'api_slot' }), null, 'not a provider wait');
  const line = PU.providerWaitLine(view.wait, { provider: view, fkey: 'w' });
  body.append(line);
  assert.equal(line.getAttribute('role'), 'status', 'a status');
  assert.ok(line.textContent.includes(t('waiting.plan_limit')), line.textContent);
  const ctl = line.querySelectorAll('button').concat(line.querySelectorAll('a'));
  assert.deepEqual(ctl.map((b) => b.dataset.fkey).sort(), ['w:manage', 'w:resume'], 'manage usage and retry now');
  assert.ok(/btn-primary/.test(fk('w:manage').className) && !/btn-primary/.test(fk('w:resume').className), 'manage usage first (the official example)');
  assert.ok(!/改用|其它服务商|其他服务商|another provider/i.test(line.textContent), 'nothing about another provider');
  // retry now
  let resumed = 0;
  let answer;
  net.answer = (method, url) => {
    if (method === 'POST' && url.startsWith('/api/providers/chatgpt-plan-limit/resume')) return new Promise((r) => (answer = () => r({ status: 204, body: null })));
    return { status: 200, body: {} };
  };
  const line2 = PU.providerWaitLine(view.wait, { provider: view, fkey: 'w2', onResume: () => resumed++ });
  body.append(line2);
  fk('w2:resume').click();
  await until(() => answer, 'the request');
  assert.ok(sent.includes('POST /api/providers/chatgpt-plan-limit/resume'), 'POST …/resume');
  assert.equal(fk('w2:resume').getAttribute('aria-disabled'), 'true', 'busy: aria-disabled');
  fk('w2:resume').click();
  assert.equal(sent.filter((s) => s === 'POST /api/providers/chatgpt-plan-limit/resume').length, 1, 'once at a time');
  answer();
  await until(() => resumed === 1, 'onResume after it was accepted');
  assert.equal(fk('w2:resume').getAttribute('aria-disabled'), null);
  assert.ok(told().some((x) => x.startsWith('success:')), 'said');
  line.remove();
  line2.remove();

  // a line drawn anew while the request runs: its button busy too, and free
  // again with the others when the request ends (R113 13)
  let answer2;
  net.answer = (method, url) => {
    if (method === 'POST' && url.startsWith('/api/providers/chatgpt-plan-limit/resume')) return new Promise((r) => (answer2 = () => r({ status: 204, body: null })));
    return { status: 200, body: {} };
  };
  const first = PU.providerWaitLine(view.wait, { provider: view, fkey: 'r1' });
  body.append(first);
  fk('r1:resume').click();
  await until(() => answer2, 'the request');
  first.remove(); // drawn anew (a snapshot, a view's render)
  const again = PU.providerWaitLine(view.wait, { provider: view, fkey: 'r2' });
  body.append(again);
  assert.equal(fk('r2:resume').getAttribute('aria-disabled'), 'true', 'the new button is busy while the request runs');
  answer2();
  await until(() => fk('r2:resume').getAttribute('aria-disabled') === null, 'the new button free once it ended');
  assert.ok(!/is-busy/.test(fk('r2:resume').className));
  told();
  again.remove();

  // refused (409) or not served (503): said, the button free, onResume not called (R113 13)
  for (const [status, code] of [
    [409, 'provider.capability_unavailable'],
    [503, 'server.unavailable'],
  ]) {
    net.answer = (method, url) => (method === 'POST' && url.includes('/resume') ? { status, body: { error: { code, params: { provider: view.name, capability: 'resume', service: 'scheduler' } } } } : { status: 200, body: {} });
    let ok = 0;
    const l = PU.providerWaitLine(view.wait, { provider: view, fkey: `f${status}`, onResume: () => ok++ });
    body.append(l);
    fk(`f${status}:resume`).click();
    let said = [];
    await until(() => (said = said.concat(told())).some((x) => x.startsWith('error:')), `the ${status} said`);
    assert.equal(ok, 0, `${status}: onResume not called`);
    assert.equal(fk(`f${status}:resume`).getAttribute('aria-disabled'), null, `${status}: the button free again`);
    if (status === 409) assert.ok(said.some((x) => x.includes(U.errorInfoText({ code, params: { provider: view.name, capability: 'resume' } }))), `the coded text (${said.join(' | ')})`);
    l.remove();
  }

  // overage: no "现在重试" (a request could be billed), the provider's settings
  const over = PU.providerWaitLine({ waiting_for: 'plan_limit:overage', reason: 'plan_limit', detail: 'overage' }, { provider: view, fkey: 'o' });
  body.append(over);
  assert.equal(fk('o:resume'), null, 'no retry now while paid overage would be spent');
  assert.ok(fk('o:manage'), 'manage usage');
  assert.equal(fk('o:settings').getAttribute('href'), '#/settings/providers/chatgpt-plan-limit', "the provider's settings");
  assert.ok(over.textContent.includes(t('waiting.plan_limit_overage')));
  over.remove();
  // …except for a cli_login provider: its wire lets one request through and pauses again
  const cli = { ...clone(EX.providers.claude_cli) };
  const overCli = PU.providerWaitLine({ waiting_for: 'plan_limit:overage', reason: 'plan_limit', detail: 'overage' }, { provider: cli, fkey: 'oc' });
  body.append(overCli);
  assert.ok(fk('oc:resume'), 'cli_login keeps retry now');
  assert.equal(fk('oc:settings').getAttribute('href'), '#/settings/providers/claude-cli', 'and the settings');
  overCli.remove();
  assert.equal(PU.providerWaitActions({ waiting_for: 'plan_limit:overage' }, { provider: clone(EX.providers.codex), fkey: 'ox' }).filter((b) => b.dataset.fkey === 'ox:resume').length, 0, 'codex_compat: none');

  // a reset time the service gave
  const until1 = PU.providerWaitLine({ waiting_for: 'plan_limit:1795000000', reason: 'plan_limit', until: '2026-11-17T10:13:20Z' }, { provider: { id: 'codex', name: 'Codex' }, fkey: 'u' });
  assert.ok(until1.textContent.includes(U.fmtDateTime(new Date(1795000000 * 1000))), 'the time, local');
  assert.equal(until1.querySelector('button.btn-primary').dataset.fkey, 'u:resume', 'no usage page: retry now is the action');
  // …but not for a provider whose service never gives one (limit_reset_known false, R113 8)
  // (nor the trial every 15 minutes: the scheduler waits for that time — "正在等待", nothing promised)
  const official = PU.providerWaitLine({ waiting_for: 'plan_limit:1795000000', reason: 'plan_limit' }, { provider: view, fkey: 'uo' });
  assert.ok(!official.textContent.includes(U.fmtDateTime(new Date(1795000000 * 1000))) && official.textContent.includes(t('waiting.plan_limit_other')), official.textContent);
  assert.ok(!official.textContent.includes(t('waiting.plan_limit')), 'not "every 15 minutes"');
  assert.equal(official.dataset.wait, 'plan_limit_other');
  assert.equal(PU.shownWaitingFor('plan_limit:1795000000', view), U.PLAN_LIMIT_OTHER);
  // a kind of limit this version does not know: no retry now (R113 review 3); the usage page stays
  const other = PU.providerWaitActions({ waiting_for: 'plan_limit:soon' }, { provider: view, fkey: 'ot' }).map((b) => b.dataset.fkey);
  assert.deepEqual(other, ['ot:manage'], `manage usage only (${other.join(', ')})`);
  assert.deepEqual(official.querySelectorAll('button').map((b) => b.dataset.fkey), ['uo:manage'], 'the official one with a time not shown: likewise');

  // sign-in: the provider's row, or the caller's sign-in
  const auth = EX.providers.auth_wait;
  const a1 = PU.providerWaitLine(auth.wait, { provider: auth, fkey: 'a' });
  body.append(a1);
  assert.equal(fk('a:signin').getAttribute('href'), '#/settings/providers/chatgpt-auth-wait', '重新登录: the settings page');
  assert.ok(fk('a:resume'), 'retry now too');
  assert.equal(fk('a:manage'), null, 'no usage page for a sign-in');
  a1.remove();
  let signIn = 0;
  let elsewhere = 0;
  const a2 = PU.providerWaitLine(auth.wait, { provider: auth, fkey: 'b', onSignIn: () => signIn++, onRetryElsewhere: () => elsewhere++ });
  body.append(a2);
  fk('b:signin').click();
  fk('b:elsewhere').click();
  assert.equal(signIn, 1, "the caller's sign-in");
  assert.equal(elsewhere, 1, 'retry with another model: only when the caller has it');
  assert.equal(fk('b:elsewhere').textContent.trim(), t('common.action.retry_model'));
  a2.remove();
}

// ---- the account state ----

{
  assert.equal(PU.accountState(null), null);
  assert.equal(PU.accountState({ capabilities: caps('openai') }), null, 'an API-key provider has none');
  assert.equal(PU.accountState(EX.providers.signed_in).text, t('provider.openai.status.using_plan'), 'the official sign-in: its words');
  assert.equal(PU.accountState({ ...EX.providers.codex, auth: EX.providers.signed_in.auth }).text, t('errors.check.auth_signed_in'), 'not for the experimental one, even with plan_usage: true');
  assert.equal(PU.accountState({ ...EX.providers.codex, experimental_acked: undefined }).text, t('provider.sub.status.unusable'), 'the experiment needs explicit local confirmation');
  // the plan's usage only when the account said so (R113 11); no warning when it said nothing
  const silent = PU.accountState({ ...EX.providers.signed_in, auth: { ...EX.providers.signed_in.auth, plan_usage: undefined } });
  assert.ok(silent.text === t('errors.check.auth_signed_in') && !silent.note && silent.tone === 'ok', 'plan_usage absent: signed in, nothing more');
  const np = PU.accountState(EX.providers.no_plan);
  assert.ok(np.tone === 'warn' && np.note === t('errors.subauth.missing_plan_scope'), 'no plan usage allowed');
  assert.ok(PU.accountState(EX.providers.warning).note === U.codedText('warnings', EX.providers.warning.auth.warning), 'the warning');
  const ex = PU.accountState(EX.providers.expired);
  assert.ok(ex.tone === 'err' && ex.signIn && ex.note === t('errors.subauth.reauth'), 'expired: sign in again');
  assert.ok(PU.accountState(EX.providers.undecryptable).note === t('errors.subauth.undecryptable'), 'undecryptable says so');
  const un = PU.accountState(EX.providers.unreadable);
  assert.ok(!un.signIn && un.note.includes(t('errors.subauth.data_key_unavailable').slice(0, 8)), 'not readable now: not signed out');
  assert.equal(PU.accountState(EX.providers.waiting).text, t('provider.sub.status.signing_in'));
  assert.ok(PU.accountState(EX.providers.none).signIn);
}

// ---- the resource panel ----

const gpu = { available: false, paused: false, asr_slots_used: 0, asr_slots_max: 1, util_history: [], temp_history: [] };
const dsRow = { id: 'ds', name: 'DeepSeek', balance: '110.00', balance_currency: 'CNY', today: { requests: 3, prompt_tokens: 1000, cache_hit_tokens: 0, completion_tokens: 100 }, total: { requests: 3, prompt_tokens: 1000, cache_hit_tokens: 0, completion_tokens: 100 }, cache_hit_rate_today: 0, cache_hit_rate_total: 0, cost_today: 0.12, currency: 'CNY', inflight: 0, max: 4 };
const snap = (providers) => ({ sampled_at: new Date().toISOString(), gpu, providers });
const settingsWith = (providers) => ({ general: {}, roles: [], providers, public_prices: EX.public_prices });

{
  // no subscription provider: no request for them, the rows as before
  sent.length = 0;
  net.answer = () => ({ status: 200, body: {} });
  const el = new El('aside');
  body.append(el);
  const insp = R.mountInspector(el, { system: () => null, subscribe: () => () => {} });
  insp.setResources(snap([dsRow]));
  await settle(50);
  assert.ok(!sent.some((s) => s.includes('/api/settings')), `no read without a subscription provider (${sent.join(', ')})`);
  assert.ok(el.querySelector('span.prov-bal'), 'the balance as before');
  assert.equal(el.querySelector('div.pu-cells'), null);
  el.remove();
}

{
  const views = [clone(EX.providers.signed_in), clone(EX.providers.plan_limit)];
  views[1].manage_usage_url = 'https://chatgpt.com/settings/usage';
  let settings = settingsWith(views);
  sent.length = 0;
  net.answer = (m, u) => {
    if (u.startsWith('/api/settings')) return { status: 200, body: settings };
    if (m === 'POST' && u.includes('/resume')) return { status: 204, body: null };
    return { status: 200, body: {} };
  };
  const el = new El('aside');
  body.append(el);
  const subs = [];
  const insp = R.mountInspector(el, { system: () => null, subscribe: (fn) => (subs.push(fn), () => {}) });
  const rows = () => [dsRow, ...EX.resources.filter((r) => r.id === 'chatgpt-signed-in' || r.id === 'chatgpt-plan-limit')];
  insp.setResources(snap(rows()));
  await until(() => el.querySelector('div.pu-wait'), 'the views read, the wait line drawn');
  assert.equal(sent.filter((s) => s.startsWith('GET /api/settings')).length, 1, 'one read for every row');
  const cards = el.querySelectorAll('div.prov');
  assert.equal(cards.length, 3);
  const [ds, signed, limit] = cards;
  assert.ok(ds.querySelector('span.prov-bal') && !/is-sub/.test(ds.className), 'the API-key provider as before');
  assert.ok(/is-sub/.test(signed.className) && !signed.querySelector('span.prov-bal'), 'no balance for a subscription');
  assert.equal(signed.querySelector('span.prov-state').textContent, t('provider.openai.status.using_plan'));
  assert.ok(/chip-ok/.test(signed.querySelector('span.prov-state').className));
  assert.ok(signed.querySelector('div.pu-cap').textContent === t('provider.sub.usage.tokens'), 'the token table by its name');
  assert.ok(signed.textContent.includes(NOT_PAID) && signed.textContent.includes(U.fmtMoney(0.8412, 'USD')), 'the API-equivalent cost and its sentence');
  assert.equal(signed.querySelector('div.pu-cell[data-cell="account"]'), null, 'official: no account usage');
  assert.equal(signed.querySelector('div.pu-cell[data-cell="charges"]'), null, 'nor actual charges');
  assert.ok(fk('insp:prov:chatgpt-signed-in:manage'), 'manage usage');
  assert.equal(el.querySelector('div.insp-alert'), null);
  const wait = limit.querySelector('div.pu-wait');
  assert.ok(wait.textContent.includes(t('waiting.plan_limit')) && fk('insp:prov:chatgpt-plan-limit:resume') && fk('insp:prov:chatgpt-plan-limit:manage'), 'why it waits, and what to do');
  assert.equal(limit.querySelectorAll('button').filter((b) => b.textContent.trim() === t('provider.sub.usage.manage')).length, 1, 'manage usage once (in the wait line)');
  // new snapshots (other numbers): the wait line is not drawn again (heard once, a click not lost)
  const next = rows().map((r) => (r.id === 'chatgpt-plan-limit' ? { ...r, inflight: 1, today: { ...r.today, requests: 49 } } : r));
  insp.setResources(snap(next));
  insp.setResources(snap(next));
  assert.ok(limit.querySelector('div.pu-wait') === wait, 'the same wait line');
  // a provider added (the section drawn anew): the focus stays on the button it was on (R113 10)
  const before = fk('insp:prov:chatgpt-plan-limit:resume');
  before.focus();
  insp.setResources(snap([...next, { ...dsRow, id: 'ds2', name: 'DeepSeek 2' }]));
  assert.ok(fk('insp:prov:chatgpt-plan-limit:resume') !== before, 'drawn anew');
  assert.ok(document.activeElement === fk('insp:prov:chatgpt-plan-limit:resume'), 'the focus kept on its button');
  // the wait ends (SSE changed system): read again, the line goes
  settings = settingsWith([views[0], { ...views[1], wait: undefined }]);
  for (const fn of subs) fn('changed', { kind: 'system' });
  await until(() => !el.querySelector('div.pu-wait'), 'the wait line goes with the wait');
  assert.ok(fk('insp:prov:chatgpt-plan-limit:manage'), 'manage usage stays');
  // signed in, yet waiting for a sign-in (the service still refuses): both, with "重新登录"
  settings = settingsWith([views[0], { ...views[1], wait: { waiting_for: 'provider_auth', reason: 'provider_auth', since: '2026-10-23T13:53:00Z' } }]);
  for (const fn of subs) fn('changed', { kind: 'provider_auth' });
  await until(() => el.querySelector('div.pu-wait'), 'the sign-in wait');
  const both = el.querySelectorAll('div.prov')[2];
  assert.equal(both.querySelector('span.prov-state').textContent, t('provider.openai.status.using_plan'), 'signed in, as the account says');
  assert.ok(both.querySelector('div.pu-wait').textContent.includes(t('waiting.provider_auth')), 'and waiting for a sign-in');
  assert.equal(fk('insp:prov:chatgpt-plan-limit:signin').getAttribute('href'), '#/settings/providers/chatgpt-plan-limit', '重新登录');
  // collapsed: the rail's API cell as before
  el.remove();
}

{
  // an expired sign-in without a wait: the reason, and the way to sign in
  const v = clone(EX.providers.expired);
  net.answer = (m, u) => (u.startsWith('/api/settings') ? { status: 200, body: settingsWith([v]) } : { status: 200, body: {} });
  PU.noteProvidersChanged('settings');
  const el = new El('aside');
  body.append(el);
  const insp = R.mountInspector(el, { system: () => null, subscribe: () => () => {} });
  const row = { ...clone(EX.resources[0]), id: v.id, name: v.name };
  insp.setResources(snap([row]));
  await until(() => el.querySelector('span.prov-state') && !el.querySelector('span.prov-state').hidden && el.querySelector('span.prov-state').textContent === t('provider.sub.status.expired'), 'the expired state');
  assert.ok(el.textContent.includes(t('errors.subauth.reauth')), 'why');
  assert.equal(fk(`insp:prov:${v.id}:signin`).textContent.trim(), t('provider.sub.usage.sign_in_again'));
  el.remove();
}

// Codex account reads are tied to opening the panel, not its two-second
// resource stream. Dashboard and inspector sums are local, never estimates
// of account windows. Keep the passive-only CLI out of active queries.
{
  const cx = clone(EX.providers.codex);
  const cli = clone(EX.providers.claude_cli);
  cli.auth = { state: 'signed_in' };
  PU.takeSettings(settingsWith([cx, cli]));
  const row = clone(EX.codex_resources.find((r) => r.id === cx.id));
  const rows = [row, { ...row, id: cli.id, name: cli.name, plan_usage: EX.codex_accounts['codex-passive'].plan_usage }];
  net.answer = (m, u) => ({ status: 200, body: u.startsWith('/api/settings') ? settingsWith([cx, cli]) : EX.codex_accounts.codex });
  sent.length = 0;
  const el = new El('aside');
  body.append(el);
  const root = document.documentElement;
  root.dataset.insp = 'collapsed';
  const insp = R.mountInspector(el, { system: () => null, subscribe: () => () => {} });
  insp.setResources(snap(rows));
  const reads = () => sent.filter((s) => s.endsWith('/account'));
  assert.equal(reads().length, 0, 'collapsed: no account query');
  root.dataset.insp = 'open';
  insp.render();
  await until(() => reads().length === 1, 'opened: query the capable signed-in account');
  insp.setResources(snap(rows));
  insp.setResources(snap(rows));
  assert.deepEqual(reads(), ['GET /api/providers/codex/account']);
  assert.ok(el.textContent.includes('37.5%') && el.querySelectorAll('.pu-note').some((n) => n.textContent === t('provider.sub.usage.credits', { balance: '12.5' })) && el.textContent.includes(NOT_PAID));
  root.dataset.insp = 'collapsed';
  insp.render();
  root.dataset.insp = 'open';
  insp.render();
  assert.deepEqual(reads(), ['GET /api/providers/codex/account', 'GET /api/providers/codex/account'], 'one new query per expansion');
  el.remove();
}

// ---- the workbench ----

const stage = (name, status, o = {}) => ({ stage: name, status, display_status: status, progress: status === 'done' ? 1 : 0, attempt: 0, error: null, allowed_actions: [], started_at: null, finished_at: null, duration_ms: null, stats: {}, ...o });
const waiting = (o = {}) =>
  stage('summary', 'queued', {
    waiting_for: 'plan_limit',
    allowed_actions: ['cancel'],
    error: '已达到 ChatGPT 套餐或此应用的用量上限（提供商「ChatGPT · 用量上限」）',
    error_info: { code: 'llm.sub.plan_limit', params: { provider: 'ChatGPT · 用量上限', role: 'summary', retries: 0 } },
    model: { label: 'ChatGPT · 用量上限 / gpt-6.2-sol', provider_id: 'chatgpt-plan-limit', provider_name: 'ChatGPT · 用量上限', model: 'gpt-6.2-sol', params: {} },
    ...o,
  });
const stages = (s) => [stage('prep', 'done'), stage('asr', 'done'), s, stage('repair', 'pending'), stage('translate', 'pending'), stage('export', 'pending')];
const lecture = (id, s) => ({
  id, course_id: 'c1', course_name: 'Course c1', course_code: 'C1', title: `Lecture ${id}`, label: 'L01', recorded_at: '', numbered: false, week: 0, kind: 'lecture', draft: false,
  created_at: '2026-11-23T10:00:00Z', duration_ms: 0, counts: { sentences: 0, patches_pending: 0 }, exports: [], materials: [], playable: false, lecture_actions: [],
  usage: { prompt_tokens: 0, cache_hit_tokens: 0, completion_tokens: 0, estimated_cost: null }, stages: stages(s),
});

{
  const limitView = { ...clone(EX.providers.plan_limit) };
  const settings = settingsWith([clone(EX.providers.signed_in), limitView]);
  const dsIdle = { provider_id: 'ds', name: 'DeepSeek', requests: 0, prompt_tokens: 0, cache_hit_tokens: 0, completion_tokens: 0, cache_hit_rate: null, cost: null, currency: 'CNY' };
  let usage = [clone(EX.usage_today[0]), clone(EX.usage_today[1]), dsIdle];
  let inProgress = [lecture('L1', waiting())];
  const dashboard = () => ({ courses: [{ id: 'c1', code: 'C1', name: 'Course c1', lecture_count: 1, term_count: 0, draft_count: 0, stale_count: 0, running_count: 1, patches_pending: 0, last_activity_at: null, course_actions: [] }], in_progress: inProgress, draft_total: 0, drafts: [], review_total: 0, reviews: [], stale_total: 0, stale: [], failures: [], recent_done: [], usage_today: usage, device_prompts: [] });
  const start = sent.length; // exclude the inspector's explicit account reads above
  const dashboardLoads = () => sent.slice(start).filter((s) => s.startsWith('GET /api/dashboard')).length;
  const accountCounts = (from) => {
    const paths = sent.slice(from).map((entry) => entry.split(' ')[1].split('?')[0]);
    return [paths.filter((p) => /^\/api\/providers\/[^/]+\/account$/.test(p)).length,
      paths.filter((p) => /^\/api\/providers\/[^/]+\/account\/refresh$/.test(p)).length];
  };
  net.answer = (m, u) => {
    if (u.startsWith('/api/dashboard')) return { status: 200, body: dashboard() };
    if (u.startsWith('/api/settings')) return { status: 200, body: settings };
    return { status: 200, body: {} };
  };
  const page = new El('main');
  body.append(page);
  const view = Dash.mountDashboard(page, { system: () => null, resources: () => null, courses: () => [], newCourse() {}, subscribe: () => () => {} });
  const slot = () => page.querySelector('div.dash-sub-slot');
  await until(() => slot() && slot().isConnected && slot().querySelector('section.dash-sub-warn'), 'the usage limit notice');
  const n = slot().querySelector('section.dash-sub-warn');
  assert.equal(slot().getAttribute('role'), 'status', 'a live region');
  assert.ok(n.querySelector('p.asr-notice-title').textContent.startsWith(t('provider.openai.limit.title')), "OpenAI's own words for its family");
  assert.ok(n.textContent.includes('ChatGPT · 用量上限'), 'which provider');
  const text = n.querySelector('p.asr-notice-text').textContent;
  assert.ok(text.includes(t('provider.openai.limit.body')), text);
  assert.ok(text.includes(t('dashboard.sub.paused', { n: U.count(1) })), 'one task paused, no other provider used');
  assert.ok(text.includes(t('dashboard.sub.retry_every')), 'every 15 minutes');
  assert.ok(!/起自动继续|恢复于/.test(text), 'no reset time (the official sign-in never gives one)');
  assert.ok(/btn-primary/.test(fk('dash:sub:chatgpt-plan-limit:manage').className), 'manage usage: the main action');
  assert.ok(fk('dash:sub:chatgpt-plan-limit:resume'), 'retry now: the second');
  // the usage card: the subscription rows apart from the estimated amount
  const usageCard = page.querySelector('section.card-usage');
  assert.equal(usageCard.querySelector('div.usage-total'), null, 'only subscriptions used today: no estimated amount (no "0" beside the API-equivalent cost, R113 3)');
  const subRows = usageCard.querySelectorAll('div.urow.is-sub');
  assert.equal(subRows.length, 2);
  assert.ok(subRows[0].textContent.includes(NOT_PAID) && subRows[0].textContent.includes(U.fmtMoney(0.8412, 'USD')), 'the API-equivalent cost with its sentence');
  assert.ok(!subRows[0].textContent.includes(t('dashboard.usage.no_price')), 'no "无价格"');
  assert.ok(subRows[0].querySelector('div.urow-k').textContent === t('provider.sub.usage.tokens'), 'the tokens by their name');
  assert.ok(subRows[1].querySelector('span.pu-partial') && subRows[1].textContent.includes(t('provider.sub.usage.missing', { n: U.count(2) })), 'partial, requests without usage');
  // the lecture's status: a wait, not a failure
  const st = page.querySelector('div.ip-status');
  assert.ok(st.textContent.includes(t('waiting.plan_limit')) && /tone-muted/.test(st.className), st.textContent);
  // drawn again with the page (a refresh): the notice is not drawn again
  view.refresh();
  await settle(50);
  assert.ok(slot().querySelector('section.dash-sub-warn') === n, 'not drawn again (heard once)');
  // a second task pauses: only its sentence changes, in place (R113 9)
  const pausedEl = n.querySelector('span.dash-sub-paused');
  inProgress = [lecture('L1', waiting()), lecture('L2', waiting())];
  view.refresh();
  await until(() => pausedEl.textContent === t('dashboard.sub.paused', { n: U.count(2) }), 'the paused tasks counted again');
  assert.ok(slot().querySelector('section.dash-sub-warn') === n && n.querySelector('span.dash-sub-paused') === pausedEl, 'the same notice, the same sentence node');
  // the pay-per-use amount comes back with pay-per-use usage: unpriced, and priced
  const uc = () => page.querySelector('section.card-usage');
  const total = () => (uc() ? uc().querySelector('div.usage-total') : null);
  usage = [clone(EX.usage_today[0]), { ...dsIdle, requests: 3, prompt_tokens: 1000, completion_tokens: 100 }];
  view.refresh();
  await until(() => total(), 'the estimated amount again');
  assert.equal(total().querySelector('span.usage-money').textContent, t('dashboard.usage.no_prices'), 'DeepSeek unpriced: "未配置价格", as before');
  usage = [clone(EX.usage_today[0]), { ...dsIdle, requests: 3, prompt_tokens: 1000, completion_tokens: 100, cost: 0.12 }];
  view.refresh();
  await until(() => total() && total().querySelector('span.usage-money').textContent === U.fmtMoney(0.12, 'CNY'), 'the pay-per-use amount alone');
  assert.ok(!total().textContent.includes(U.fmtMoney(0.8412, 'USD')), 'the API-equivalent cost never in it');
  // the experimental integration with a reset time: not OpenAI's official
  // example, the time the service gave. The current example has a usage page.
  const codex = { ...clone(EX.providers.codex), wait: { waiting_for: 'plan_limit:1795000000', reason: 'plan_limit', until: '2026-11-17T10:13:20Z', since: '2026-11-17T07:00:00Z' } };
  PU.takeSettings(settingsWith([codex]));
  await until(() => slot().querySelector('section.dash-sub-warn[data-provider="codex"]'), "the Codex provider's notice");
  const cn = slot().querySelector('section.dash-sub-warn');
  assert.equal(slot().querySelectorAll('section.dash-sub-warn').length, 1, 'the other provider no longer waits');
  assert.ok(cn.querySelector('p.asr-notice-title').textContent.startsWith(t('dashboard.sub.limit_title')), 'not the official example');
  assert.ok(!cn.textContent.includes(t('provider.openai.limit.body')), "nor its sentence about this app's limit");
  assert.ok(cn.textContent.includes(t('dashboard.sub.resume_at', { time: U.fmtDateTime(new Date(1795000000 * 1000)) })), 'the time the service gave');
  assert.ok(/btn-primary/.test(fk('dash:sub:codex:manage').className) && !/btn-primary/.test(fk('dash:sub:codex:resume').className), 'manage usage leads when the service gives its URL');
  PU.takeSettings(settingsWith([{ ...codex, manage_usage_url: undefined }]));
  await until(() => !fk('dash:sub:codex:manage'), 'the view without a usage URL');
  assert.ok(/btn-primary/.test(fk('dash:sub:codex:resume').className), 'retry now leads without a usage page');
  // The example has no local requests today. Its account windows are not
  // local tokens; the dashboard must not replace them with an idle row.
  usage = [clone(EX.codex_usage_today.find((u) => u.provider_id === codex.id))];
  const beforeEvent = dashboardLoads();
  view.onChanged({ kind: 'provider_usage', id: codex.id });
  await until(() => uc().textContent.includes('37.5%') && uc().querySelectorAll('.pu-note').some((n) => n.textContent === t('provider.sub.usage.credits', { balance: '12.5' })), 'a usage change reloads the dashboard snapshot without querying an account');
  assert.ok(dashboardLoads() > beforeEvent, 'the single event really fetched a dashboard snapshot');
  assert.deepEqual(accountCounts(start), [0, 0], 'mount and one usage event send no account or account/refresh request');
  assert.equal(total(), null, 'no paid total next to an idle subscription account');
  assert.ok(uc().textContent.includes(NOT_PAID));
  assert.ok(uc().querySelector('div.pu-cell[data-cell="charges"]').textContent.includes(UNAVAILABLE));
  // A steady stream of usage events (one per Codex answer) does not put the
  // reload off until it stops: at least one reload during 1.2 s of events
  // every 100 ms (each would restart a plain 400 ms debounce).
  {
    const before = dashboardLoads();
    for (let i = 0; i < 12; i++) {
      view.onChanged({ kind: 'provider_usage', id: codex.id });
      await settle(100);
    }
    const duringBurst = dashboardLoads() - before;
    assert.ok(duringBurst > 0, 'the dashboard reloaded while the usage events went on');
    console.log(`12 usage events: ${duringBurst} dashboard snapshot requests before the burst ended`);
    await settle(450);
    assert.deepEqual(accountCounts(start), [0, 0], 'the event burst and trailing reload do not query or refresh an account');
  }
  // signed in, yet waiting for a sign-in: "重新登录" first
  PU.takeSettings(settingsWith([{ ...codex, wait: { waiting_for: 'provider_auth', reason: 'provider_auth', since: '2026-11-17T07:00:00Z' } }]));
  await until(() => fk('dash:sub:codex:signin'), 'the sign-in notice');
  assert.ok(slot().querySelector('p.asr-notice-title').textContent.startsWith(t('dashboard.sub.auth_title')));
  assert.equal(fk('dash:sub:codex:signin').getAttribute('href'), '#/settings/providers/codex');
  // paid overage: no retry now
  PU.takeSettings(settingsWith([{ ...codex, wait: { waiting_for: 'plan_limit:overage', reason: 'plan_limit', detail: 'overage', since: '2026-11-17T07:00:00Z' } }]));
  await until(() => fk('dash:sub:codex:settings'), 'the overage notice');
  assert.equal(fk('dash:sub:codex:resume'), null, 'no retry now while paid overage would be spent');
  assert.ok(slot().textContent.includes(t('dashboard.sub.overage_body')));
  // a kind of limit this page does not know: it waits, and promises nothing (R113 7)
  PU.takeSettings(settingsWith([{ ...codex, wait: { waiting_for: 'plan_limit:soon', reason: 'plan_limit', since: '2026-11-17T07:00:00Z' } }]));
  await until(() => !fk('dash:sub:codex:settings') && slot().querySelector('section.dash-sub-warn'), 'the unknown limit notice');
  assert.ok(!slot().textContent.includes(t('dashboard.sub.retry_every')) && !slot().textContent.includes(t('dashboard.sub.resume_at', { time: '' }).trim()), 'no trial every 15 minutes, no time');
  assert.equal(fk('dash:sub:codex:resume'), null, 'and no retry now (R113 review 3)');
  // the official sign-in with a time it never gives: no time, and no "every 15 minutes" either (R113 review 1)
  PU.takeSettings(settingsWith([{ ...clone(EX.providers.plan_limit), wait: { waiting_for: 'plan_limit:1795000000', reason: 'plan_limit', since: '2026-11-17T07:00:00Z' } }]));
  await until(() => slot().querySelector('section.dash-sub-warn[data-provider="chatgpt-plan-limit"]'), "the official provider's notice");
  const timedText = slot().querySelector('section.dash-sub-warn').textContent;
  assert.ok(!timedText.includes(t('dashboard.sub.retry_every')) && !timedText.includes(U.fmtDateTime(new Date(1795000000 * 1000))), timedText);
  assert.ok(timedText.includes(t('provider.openai.limit.body')), 'still its usage limit, in its words');
  // no provider waits: no notice
  PU.takeSettings(settingsWith([{ ...codex, wait: undefined }]));
  await until(() => !slot().querySelector('section.dash-sub-warn'), 'the notice goes');
  assert.ok(slot().hidden, 'the slot hides');
  view.destroy();
  page.remove();
  const backgroundCounts = accountCounts(start);
  assert.deepEqual(backgroundCounts, [0, 0], 'dashboard lifetime: zero account reads and zero refreshes');
  // Positive controls for both counters, outside the dashboard's lifetime.
  // Both go only to this file's fake fetch receiver.
  const controlStart = sent.length;
  await fetch('/api/providers/test-marker/account');
  await fetch('/api/providers/test-marker/account/refresh', { method: 'POST' });
  assert.deepEqual(accountCounts(controlStart), [1, 1], 'the receiver sees both control requests');
  console.log(`dashboard background account/refresh=${backgroundCounts.join('/')}; fake controls=${accountCounts(controlStart).join('/')}`);
}

// ---- the diagnostics page: the sign-in rows ----

{
  const V = await import(new URL('view_system.js', base).href);
  const sysJSON = JSON.parse(await readFile(new URL('../testdata/api/system.json', base), 'utf8'));
  const authRows = [
    { name: 'auth:ChatGPT', status: 'error', detail: '登录已失效，需要重新登录', detail_info: { code: 'check.auth_expired', params: {} }, hint: '', hint_info: { code: 'check.hint_auth_settings', params: { provider: 'ChatGPT' } } },
    { name: 'auth:Codex', status: 'ok', detail: '已登录', detail_info: { code: 'check.auth_signed_in', params: {} } },
  ];
  const sys = { ...sysJSON, checks: [...sysJSON.checks, ...authRows] };
  net.answer = (m, u) => (u.startsWith('/api/app') ? { status: 200, body: { mode: 'web', version: '3.3.0' } } : { status: 200, body: {} });
  const page = new El('main');
  body.append(page);
  const view = V.mountSystem(page, { system: () => sys, setSystem() {}, refreshSystem: async () => sys, resources: () => null, courses: () => [{ id: 'c1' }], coursesLoaded: () => true, newCourse() {} });
  await settle(80);
  const group = page.querySelectorAll('div.sys-group').find((g) => g.textContent.includes(t('common.check.auth', { name: 'ChatGPT' })));
  assert.ok(group, 'the sign-in row is shown by its name');
  assert.ok(group.querySelector('h3.sys-group-title').textContent.startsWith(t('system.group.api')), 'with the providers');
  assert.ok(group.textContent.includes(t('common.check.auth', { name: 'Codex' })));
  assert.ok(group.textContent.includes(t('errors.check.auth_expired')) && group.textContent.includes(t('errors.check.hint_auth_settings', { provider: 'ChatGPT' })), 'its state and hint by their codes');
  assert.equal(fk('sys:goset:auth:ChatGPT').getAttribute('href'), '#/settings/providers', "to the settings' providers");
  assert.equal(fk('sys:goset:auth:Codex'), null, 'none for a row that is ok');
  if (view && view.destroy) view.destroy();
  page.remove();
}

// ---- a stage card ----

{
  PU.takeSettings(settingsWith([clone(EX.providers.plan_limit), clone(EX.providers.auth_wait)]));
  const host = new El('div');
  body.append(host);
  const bar = P.pipelineBar(stages(waiting()), { key: 'c:L2', lecture: 'L2', sys: () => null, res: () => null, onAction: async () => null });
  host.append(bar);
  const wrap = bar.querySelector('div.seg-wrap[data-stage="summary"]');
  const card = wrap.querySelector('div.seg-card');
  assert.ok(card.querySelector('p.card-waitwhy').textContent === U.errorInfoText(waiting().error_info), "the provider's words, as the reason");
  assert.equal(card.querySelector('div.card-error'), null, 'no error block');
  assert.ok(!card.textContent.includes(t('common.pipe.k_last_error')), 'not "上次错误"');
  assert.ok(card.querySelector('div.card-wait').textContent.includes(t('waiting.plan_limit')), 'the waiting reason');
  const acts = card.querySelector('div.card-actions');
  const keys = acts.children.map((b) => b.dataset.fkey);
  assert.deepEqual(keys, ['c:L2:pw:summary:manage', 'c:L2:pw:summary:resume', 'c:L2:act:summary:cancel'], `the wait's actions first, then the stage's (${keys.join(', ')})`);
  const seg = wrap.querySelector('button.seg');
  assert.ok((seg.getAttribute('aria-describedby') || '').split(' ').length === 2, 'described by the waiting reason and the provider\'s words');
  // a sign-in wait: 重新登录 on the settings page
  const auth = waiting({ waiting_for: 'provider_auth', error_info: { code: 'llm.sub.sign_in_needed', params: { provider: 'ChatGPT · 等待登录' } }, model: { label: 'x', provider_id: 'chatgpt-auth-wait', provider_name: 'ChatGPT · 等待登录', model: 'gpt-6.2-sol', params: {} } });
  const bar2 = P.pipelineBar(stages(auth), { key: 'c:L3', lecture: 'L3', sys: () => null, res: () => null, onAction: async () => null });
  host.append(bar2);
  assert.equal(fk('c:L3:pw:summary:signin').getAttribute('href'), '#/settings/providers/chatgpt-auth-wait');
  // a failure of its provider (the janitor fails on a wait): shown as a failure, as before
  const failed = stage('summary', 'failed', { error: 'x', error_info: { code: 'llm.sub.plan_limit', params: { provider: 'ChatGPT' } }, allowed_actions: ['retry'], model: waiting().model });
  const bar3 = P.pipelineBar(stages(failed), { key: 'c:L4', lecture: 'L4', sys: () => null, res: () => null, onAction: async () => null });
  host.append(bar3);
  const c3 = bar3.querySelector('div.seg-wrap[data-stage="summary"]').querySelector('div.seg-card');
  assert.ok(c3.querySelector('div.card-error') && !c3.querySelector('p.card-waitwhy'), 'a failure keeps its error block');
  assert.equal(fk('c:L4:pw:summary:resume'), null, 'and no wait actions');
  host.remove();
}

// ---- the lecture page ----

{
  const lec = lecture('L7', waiting());
  net.answer = (m, u) => {
    if (u.startsWith('/api/settings')) return { status: 200, body: settingsWith([clone(EX.providers.plan_limit)]) };
    if (u.startsWith('/api/lectures/L7/sentences')) return { status: 200, body: { total: 0, sentences: [] } };
    if (m === 'GET' && u.startsWith('/api/lectures/L7') && !u.includes('/patches')) return { status: 200, body: lec };
    return { status: 200, body: {} };
  };
  const page = new El('main');
  body.append(page);
  const view = Lec.mountLecture(page, { id: 'L7', tab: 'review' }, { system: () => null, resources: () => null, courses: () => [{ id: 'c1', code: 'C1', name: 'Course c1' }], setCurrentCourse() {}, subscribe: () => () => {} });
  await until(() => page.querySelector('span.lec-status'), 'the lecture page');
  await until(() => fk('lecd:L7:pw:chatgpt-plan-limit:manage'), "the wait notice with the provider's usage page");
  const notice = page.querySelectorAll('div.lec-notice').find((n) => n.querySelector('[data-fkey="lecd:L7:pw:chatgpt-plan-limit:resume"]'));
  assert.ok(notice && /is-wait/.test(notice.className) && !/is-failed/.test(notice.className), 'a wait notice, not a failure');
  assert.ok(notice.textContent.includes(U.errorInfoText(waiting().error_info)), "the provider's words");
  assert.equal(page.querySelector('div.lec-notice.is-failed'), null, 'no failure notice');
  assert.equal(page.querySelector('div.lec-notice.is-background'), null, 'not "processed in the background"');
  assert.ok(page.querySelector('span.lec-status').textContent.includes(t('waiting.plan_limit')));
  view.destroy();
  page.remove();
}

console.log('oai surfaces checks: ok');
