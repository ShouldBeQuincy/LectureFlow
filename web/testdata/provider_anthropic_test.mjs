// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
import { readFile } from 'node:fs/promises';
process.argv[2] ||= new URL('../', import.meta.url).href;
const { assert, base, body, doc, dialogs, event, fk, net, sent, until, told } = await import('./r7_dom.mjs');
location.search = '?mock=oai_cli_all';
const { setLocale, t } = await import('../i18n.js');
await setLocale('zh-CN');
const { anthropicFamily, cliProviderFields, cliUsageCells, cliWaitLine, cliRoleHelp, settingsCatalog, settingsEfforts, settingsLimits } = await import('../provider_anthropic.js');
const { authBlock, typeIcon } = await import('../provider_sub.js');
const PU = await import('../provider_usage.js');
const { providers } = JSON.parse(await readFile(new URL('../testdata/api/claude_cli_examples.json', base), 'utf8'));
const a = (key, params) => t('provider.anthropic.' + key, params);
const changes = [];
const mount = (p) => {
  const el = authBlock(p, { fkey: 'cli', onChange: (ev) => changes.push(ev.type) });
  body.append(el);
  return el;
};
const ok = (body) => ({ status: 200, body });
const label = (el, name) => el.querySelectorAll('button').find((b) => b.textContent === name);
const dialog = () => dialogs.filter((d) => d.open).at(-1);
let command = '';
navigator.clipboard = { writeText: async (s) => { command = s; } };
const opened = [];
window.open = (url) => opened.push(url);

const family = anthropicFamily({ isNew: true, types: { claude_cli: {} } });
assert.deepEqual(family.options.map((o) => o.id), ['anthropic', 'claude_cli']);
assert.equal(family.options[0].badge.text, a('add.api_tag'));
assert.equal(family.options[1].label, 'Claude Code CLI');
assert.ok(family.note.textContent.includes(a('add.credit_extra')));
assert.equal(anthropicFamily({ isNew: false }).options.length, 1);
assert.equal(anthropicFamily({ isNew: true, types: {} }).options.length, 1);
for (const [type, mark] of [['anthropic', 'server'], ['claude_cli', 'terminal']]) {
  const icon = typeIcon({ type });
  assert.ok(icon.className.includes('sub-mark-' + mark));
  assert.ok(!icon.querySelector('img'));
}

// Consent follows the selected type and only persists after successful creation.
const caps = providers.signed_in.capabilities;
const submit = doc.createElement('button');
const overageField = doc.createElement('div');
const overageHint = doc.createElement('span');
overageHint.className = 'dlg-hint';
const overageBox = doc.createElement('input');
overageField.append(overageBox, overageHint);
const form = cliProviderFields({ isNew: true, submit, overageField });
form.sync({ auth: 'oauth_codex' });
overageBox.checked = true;
form.sync(caps);
assert.equal(overageBox.checked, false, 'an overage choice does not follow a change of billing path');
assert.ok(submit.disabled && form.gated && !form.el.hidden);
assert.equal(overageHint.textContent, a('overage.desc'));
const ack = form.el.querySelector('input');
ack.checked = true;
ack.dispatchEvent(event('change'));
assert.ok(!form.gated && !submit.disabled);
form.sync({ auth: 'api_key' });
assert.ok(!submit.disabled && form.el.hidden);
assert.equal(overageHint.textContent, t('provider.sub.overage.hint'));
form.sync(caps);
assert.ok(submit.disabled && !ack.checked);
form.created('claude_cli');
const unconfirmed = cliProviderFields({ isNew: true, submit: doc.createElement('button') });
unconfirmed.sync(caps);
assert.ok(unconfirmed.gated, 'a cancelled or unconfirmed submission cannot persist consent');
ack.checked = true;
ack.dispatchEvent(event('change'));
form.created('claude_cli');
const next = cliProviderFields({ isNew: true, submit: doc.createElement('button') });
next.sync(caps);
assert.ok(!next.gated && next.el.querySelector('fieldset').hidden);

const cli = providers.signed_in;
assert.deepEqual(settingsCatalog({ ...cli, models: [] }).map((entry) => entry.id), ['fable', 'opus', 'sonnet', 'haiku']);
const levels = ['low', 'medium', 'high', 'xhigh', 'max'];
for (const model of ['opus', 'manually-entered-model']) assert.deepEqual(settingsEfforts(cli, model).levels, levels);
assert.deepEqual(settingsCatalog({ type: 'openai', models: [] }).map((entry) => entry.id), []);
assert.deepEqual(settingsEfforts({ type: 'chatgpt_plan' }, 'other-model').levels, []);
assert.equal(settingsLimits('claude_cli', 'anthropic').max_concurrency, 2);
assert.equal(settingsLimits('anthropic').max_concurrency, 4);
assert.ok(cliRoleHelp(caps, 'translate').textContent.includes(a('role.batch_hint')));
assert.equal(cliRoleHelp({ auth: 'api_key' }, 'translate'), null);

const expected = { signed_in: 'state.ready.chip', not_installed: 'state.not_installed.chip', too_old: 'state.too_old.chip', none: 'state.signed_out.chip',
  expired: 'state.expired.chip', wrong_billing: 'state.wrong_billing.chip', checking: 'detect.checking', error: 'state.error.chip' };
for (const [state, key] of Object.entries(expected)) {
  const p = providers[state];
  const row = mount(p);
  assert.ok(row.textContent.includes(a(key)), `missing ${state}`);
  assert.ok(!row.querySelector('img') && !label(row, t('provider.sub.sign_in')) && !label(row, t('provider.sub.sign_out')));
  if (state === 'signed_in') {
    for (const value of [p.auth.account_label, p.auth.cli_version, p.auth.cli_path]) assert.ok(row.textContent.includes(value));
  }
  if (state === 'not_installed') {
    fk('cli:install').click();
    assert.deepEqual(opened, ['https://code.claude.com/docs/en/setup']);
  }
  if (['none', 'expired', 'too_old'].includes(state)) {
    command = '';
    fk('cli:copy').click();
    await until(() => command === (state === 'too_old' ? 'claude update' : 'claude auth login'), 'copy terminal command');
  }
  if (state === 'wrong_billing') {
    assert.ok(row.textContent.includes('ANTHROPIC_API_KEY'));
    assert.ok(row.textContent.includes(a('state.wrong_billing.way_vars')));
  }
  row.remove();
}
for (const [state, code, params, chip] of [
  ['not_installed', 'llm.cli.not_installed', { extra: [{ code: 'llm.cli.npm_shim' }] }, 'npm_shim'],
  ['error', 'llm.cli.hooks_active', {}, 'hooks'], ['error', 'llm.cli.incompatible', {}, 'incompatible'],
  ['wrong_billing', 'llm.cli.wrong_billing', { vars: [], auth_method: 'api_key' }, 'wrong_billing'],
]) {
  const p = { ...providers.signed_in, auth: { state, error: { code, params } } };
  const row = mount(p);
  assert.ok(row.textContent.includes(a('state.' + chip + '.chip')));
  if (chip === 'wrong_billing') assert.ok(row.textContent.includes('claude auth login') && row.textContent.includes('api_key'));
  row.remove();
}
assert.equal(sent.length, 0, 'render, copy and help do not run a provider check');

const p = { ...providers.expired, id: 'local/cli' };
let reply;
const calls = [];
net.answer = (method, url, body) => {
  assert.ok(url.endsWith('?mock=oai_cli_all'));
  const path = url.split('?')[0];
  calls.push({ method, path, body });
  return reply(method, path, body);
};
let finish;
reply = () => new Promise((resolve) => { finish = resolve; });
let row = mount(p);
fk('cli:recheck').click();
fk('cli:recheck').click();
row.remove();
row = mount(p);
assert.ok(fk('cli:recheck').hasAttribute('aria-busy'));
fk('cli:recheck').click();
await until(() => !!finish, 'single recheck');
assert.equal(calls.length, 1);
assert.equal(calls[0].method + ' ' + calls[0].path, 'POST /api/providers/local%2Fcli/cli/recheck');
finish(ok({ auth: providers.signed_in.auth }));
await until(() => row.textContent.includes(a('state.ready.chip')) && !fk('cli:recheck').hasAttribute('aria-busy'), 'recheck result');
assert.deepEqual(changes, ['recheck']);
net.down = true;
fk('cli:recheck').click();
await until(() => row.textContent.includes(t('common.net.unreachable')), 'retryable recheck failure');
assert.ok(!fk('cli:recheck').hasAttribute('aria-busy'));
net.down = false;
reply = () => ok({ auth: providers.wrong_billing.auth });
fk('cli:recheck').click();
await until(() => row.textContent.includes(a('state.wrong_billing.chip')), 'successful retry shows server billing state');
assert.ok(!row.textContent.includes(t('common.net.unreachable')));

// Global settings open on demand. The browser may clear but cannot pick a
// nonempty path. The native picker is the sole source for a new path.
let settings = { path: 'C:/mock/claude.exe', ignore_env: false };
let refuse = '';
const puts = [];
reply = (method, path, input) => {
  assert.equal(path, '/api/settings/claude-cli');
  if (method === 'GET') return ok(settings);
  assert.equal(method, 'PUT');
  puts.push(input);
  if (refuse) return { status: 403, body: { error: { code: refuse } } };
  settings = { ...settings, ...input };
  return ok(settings);
};
fk('cli:settings').click();
await until(() => fk('set:cli:ignore'), 'browser settings');
assert.ok(!fk('set:cli:choose') && !dialog().querySelector('[type="text"]'));
assert.ok(dialog().textContent.includes(settings.path));
fk('set:cli:clear').click();
await until(() => puts.length === 1 && !fk('set:cli:clear'), 'revert path to auto');
assert.equal(JSON.stringify(puts[0]), '{"path":""}');
fk('set:cli:close').click();
let picks = [];
let pickCount = 0;
window.lectureflow = { pickFiles: async (opts) => { pickCount++; assert.ok(opts.multiple === false); return picks; } };
fk('cli:settings').click();
await until(() => fk('set:cli:choose'), 'desktop settings');
fk('set:cli:choose').click();
await until(() => pickCount === 1 && !fk('set:cli:choose').disabled, 'picker cancelled');
assert.equal(puts.length, 1, 'cancel sends nothing');
picks = ['C:/picked/claude.exe'];
refuse = 'settings.claude_cli_path_not_granted';
fk('set:cli:choose').click();
await until(() => dialog().textContent.includes(t('errors.' + refuse)), 'refused expired grant');
assert.equal(settings.path, '');
assert.ok(!dialog().textContent.includes(picks[0]));
refuse = '';
fk('set:cli:choose').click();
await until(() => !!fk('set:cli:clear') && dialog().textContent.includes(picks[0]), 'new selection immediately saved');
assert.equal(pickCount, 3);
assert.equal(JSON.stringify(puts[2]), JSON.stringify({ path: picks[0] }));
let check = fk('set:cli:ignore');
check.checked = true;
check.dispatchEvent(event('change'));
await until(() => settings.ignore_env && !fk('set:cli:ignore').disabled, 'save ignore_env');
assert.equal(JSON.stringify(puts[3]), '{"ignore_env":true}');
fk('set:cli:close').click();
row.remove();

// The shared account cell keeps missing usage separate from a reported zero.
const usage = { ...p, today: { requests: 1, prompt_tokens: 34, completion_tokens: 2 }, plan_usage: { available: true, passive: true,
  windows: [{ id: 'primary', window_seconds: 18000 }, { id: 'secondary', window_seconds: 604800, used_percent: 0 }], overage: 'off' } };
const cells = cliUsageCells(usage, caps, { compact: true });
assert.deepEqual(cells.map((cell) => cell.dataset.cell), ['tokens', 'account', 'equiv']);
const account = cells[1];
assert.equal(account.querySelectorAll('.meter').length, 1);
assert.ok(account.textContent.includes(a('usage.scope_note')) && account.textContent.includes(t('provider.sub.usage.unavailable')));
assert.ok(!account.querySelector('button'));
// The CLI reports no credit balance: no "credits 余额：不可用" line, neither
// here nor where the resources page and the dashboard draw the shared cells.
const creditsLine = t('provider.sub.usage.credits', { balance: '' }).trim();
assert.ok(!account.textContent.includes(creditsLine), `no credits line on a CLI row: ${account.textContent}`);
const shared = PU.usageCells(usage, caps, { compact: true, tokens: false, account: true }).find((cell) => cell.dataset.cell === 'account');
assert.ok(shared && !shared.textContent.includes(creditsLine), `no credits line in the shared cells of a CLI row: ${shared?.textContent}`);
assert.ok(cliUsageCells({ ...usage, plan_usage: { available: false } }, caps, {})[1].textContent.includes(a('usage.empty')));
const overage = { ...p, wait: { reason: 'plan_limit', waiting_for: 'plan_limit:overage', detail: 'overage' } };
row = mount(overage);
assert.ok(row.textContent.includes(a('state.overage.text')) && !row.textContent.includes(t('errors.llm.cli.overage')) && !row.textContent.includes(a('state.overage.probe')));
assert.ok(cliWaitLine(overage).textContent.includes(a('state.overage.probe')));
assert.ok(cliWaitLine(overage).textContent.includes(t('provider.sub.usage.resume')));
assert.ok(!cliWaitLine({ ...p, wait: { waiting_for: 'provider_auth' } }).querySelector('button'));
assert.ok(cliWaitLine({ ...p, wait: { waiting_for: 'plan_limit' } }).textContent.includes(a('state.plan_limit.no_time')));
row.remove();

// The replacement row already has a newer account and wait. The old page's
// successful recheck may release the shared button, but its reply must not
// overwrite the account or remove the new row's overage explanation.
const oldAuth = { ...providers.signed_in.auth, account_label: 'Fixture A' };
const newAuth = { ...providers.signed_in.auth, account_label: 'Fixture B' };
let returnOld;
const recheckCount = calls.length;
reply = () => new Promise((resolve) => { returnOld = resolve; });
row = mount({ ...p, auth: oldAuth });
fk('cli:recheck').click();
await until(() => !!returnOld, 'the first page started its recheck');
row.remove();
row = mount({ ...overage, auth: newAuth });
assert.ok(row.textContent.includes('Fixture B') && row.textContent.includes(a('state.overage.text')));
const beforeOldReply = changes.length;
returnOld(ok({ auth: oldAuth }));
await until(() => !fk('cli:recheck').hasAttribute('aria-busy'), 'the shared recheck has finished');
assert.equal(calls.length - recheckCount, 1);
const hasNewAccount = row.textContent.includes('Fixture B');
const hasNewWait = row.textContent.includes(a('state.overage.text'));
assert.ok(hasNewAccount && hasNewWait, `after the late recheck: A=${row.textContent.includes('Fixture A')}, B=${hasNewAccount}, overage explanation=${hasNewWait}`);
assert.equal(changes.length, beforeOldReply, 'a stale result does not trigger another settings update');
reply = () => ok({ auth: { ...newAuth, account_label: 'Fixture C' } });
fk('cli:recheck').click();
await until(() => row.textContent.includes('Fixture C') && !row.textContent.includes(a('state.overage.text')), 'the replacement row’s own recheck applies');
assert.equal(calls.length - recheckCount, 2);
assert.equal(changes.length, beforeOldReply + 1);
row.remove();
told();
console.log('Claude CLI provider settings checks passed');
