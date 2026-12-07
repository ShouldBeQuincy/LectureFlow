// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// Review: the reads of the import flag answered out of order (a page
// refreshed twice while the service restarts, a read still on its way when
// "开始" succeeds). Each read is answered by hand here.
import { assert, El, body, base, net, settle, until } from './r7_dom.mjs';

const I = await import(new URL('i18n.js', base).href);
const { mountImportPause } = await import(new URL('import_pause.js', base).href);
await I.setLocale('zh-CN');

function mount() {
  const reads = [];
  net.answer = (method, url) => {
    if (url.startsWith('/api/app/import-pause')) return new Promise((resolve) => reads.push((paused, status = 200) => resolve({ status, body: { paused } })));
    if (method === 'POST' && url.startsWith('/api/app/import-start')) return { status: 200, body: { paused: false } };
    return { status: 200, body: {} };
  };
  const page = new El('main');
  const slot = new El('div');
  page.append(slot);
  body.append(page);
  const refresh = mountImportPause(slot, () => true);
  return { reads, refresh, slot, page, shown: () => !slot.hidden && slot.textContent.includes(I.t('dashboard.import_paused')) };
}
const sentReads = (m, n) => until(() => m.reads.length === n, `${n} reads of the flag`);

{
  // the older read answers last: it does not replace the newer answer
  const m = mount();
  await sentReads(m, 1);
  m.refresh();
  await sentReads(m, 2);
  m.reads[1](false);
  await settle();
  m.reads[0](true);
  await settle();
  assert.equal(m.shown(), false, 'a read sent earlier brought the notice back');
  // the newer read fails: the older answer is not taken for the current state either
  m.refresh();
  m.refresh();
  await sentReads(m, 4);
  m.reads[3](false, 503);
  m.reads[2](true);
  await settle();
  assert.equal(m.shown(), false, 'the last known state is kept until a read succeeds');
  m.refresh();
  await sentReads(m, 5);
  m.reads[4](true);
  await settle();
  assert.equal(m.shown(), true, 'the next refresh reads again');
  m.page.remove();
}
{
  // a read from before "开始" answers after it succeeded
  const m = mount();
  await sentReads(m, 1);
  m.reads[0](true);
  await settle();
  m.refresh();
  await sentReads(m, 2);
  m.slot.querySelectorAll('button')[0].click();
  await until(() => !m.shown(), 'started');
  m.reads[1](true);
  await settle();
  assert.equal(m.shown(), false, 'a read from before the start brought the notice back');
  m.page.remove();
}
console.log('import pause order: ok');
