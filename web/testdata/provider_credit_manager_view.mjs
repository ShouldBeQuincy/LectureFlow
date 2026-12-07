// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// The Go integration supplies the synthetic account/list/account reads on stdin. In a standalone
// run, use the checked-in API examples. Neither path opens a socket.
import { readFile } from 'node:fs/promises';
import { readFileSync } from 'node:fs';
const suppliedWebDirectory = !!process.argv[2];
process.argv[2] ||= new URL('../', import.meta.url).href;
const { assert, dialogs, event, net, sent, until, base } = await import('./r7_dom.mjs');
const { setLocale, t } = await import('../i18n.js');
const { openCodexCredits } = await import('../provider_codex_credits.js');
await setLocale('en');
let id = 'codex', account, afterList, list;
if (suppliedWebDirectory) {
  assert.equal(process.argv[3], 'manager-views', 'the integration must supply its own GET views');
  ({ id, account, list, afterList } = JSON.parse(readFileSync(0, 'utf8')));
} else {
  const ex = JSON.parse(await readFile(new URL('../testdata/api/oai_examples.json', base), 'utf8'));
  account = afterList = ex.accounts.codex;
  list = ex.reset_credits.codex;
}
assert.ok(account.auth.since && account.auth.account_label && list.account_binding);
assert.equal(afterList.auth.since, account.auth.since);
const credit = list.credits[0];
assert.ok(credit.title && credit.status === 'available');
const prefix = '/api/providers/' + encodeURIComponent(id);
const start = sent.length;
let accountReads = 0;
net.answer = (method, path) => {
  assert.equal(method, 'GET');
  if (path === prefix + '/account') return { status: 200, body: ++accountReads === 1 ? account : afterList };
  assert.equal(path, prefix + '/reset-credits');
  return { status: 200, body: list };
};
const closed = openCodexCredits(id);
const d = dialogs.at(-1);
try {
  await until(() => d.querySelector('input'), 'read-only list');
  const radio = d.querySelector('input');
  assert.ok(!radio.disabled);
  radio.dispatchEvent(event('change'));
  const button = text => d.querySelectorAll('button').find(b => b.textContent === text);
  button(t('provider.codex.credits.review')).click();
  assert.ok(d.textContent.includes(account.auth.account_label) && d.textContent.includes(credit.title));
  assert.ok(button(t('provider.codex.credits.use')));
  button(t('wizard.foot.back')).click();
  assert.ok(d.querySelector('input'));
  const reads = sent.slice(start);
  assert.deepEqual(reads, [`GET ${prefix}/account`, `GET ${prefix}/reset-credits`, `GET ${prefix}/account`]);
  console.log(`read-only confirmation: GETs=${reads.length}, raw POSTs=${reads.filter(r => r.startsWith('POST ')).length}`);
} finally { d.dispatchEvent(event('cancel')); await closed; }
