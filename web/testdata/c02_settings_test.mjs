// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
import test from 'node:test';
import { strict as assert } from 'node:assert';
import { readFile } from 'node:fs/promises';
import { body, El, net, until } from './r7_dom.mjs';
import { useTestCatalogs } from './oai_test_catalogs.mjs';

const base = new URL('../', import.meta.url);
useTestCatalogs(base, []);
const { setLocale, t } = await import('../i18n.js');
await setLocale('zh-CN');
const S = await import('../view_settings.js');
const settings = JSON.parse(await readFile(new URL('../testdata/api/v11_settings.json', base), 'utf8'));
settings.general.daily_budgets_confirmed = false;
settings.providers[0].currency = null; // a priced provider imported from an early installation
settings.providers[0].tariff = null;
net.answer = (method, url) => {
  if (method === 'GET' && url === '/api/settings') return { status: 200, body: settings };
  if (method === 'GET' && url === '/api/onboarding') return { status: 200, body: { step: 'done', done: true, data: {} } };
  if (method === 'GET' && url === '/api/components/sources') return { status: 200, body: { pypi: { mode: 'default' }, models: { mode: 'default' }, options: {}, suggest_mirror: false } };
  return { status: 404, body: { error: { code: 'api.not_found', params: {} } } };
};
const ctx = { resources: () => null, system: () => null, subscribe: () => () => {} };

function mount() {
  const page = new El('main');
  body.append(page);
  const view = S.mountSettings(page, ctx, null);
  return { page, view, end() { view.destroy(); page.remove(); } };
}

test('unconfirmed budget explanation survives redraw and a new page', async () => {
  const notice = t('settings.general.budget_migration_notice');
  const legacy = t('settings.provider.currency_legacy_note');
  let page = mount();
  try {
    await until(() => page.page.textContent.includes(notice), 'budget explanation');
    assert.ok(page.page.textContent.includes(legacy), 'legacy priced provider says CNY is assumed');
    settings.general.notifications = !settings.general.notifications;
    await page.view.refresh();
    assert.ok(page.page.textContent.includes(notice), 'a redraw must retain an unconfirmed explanation');

    const line = page.page.querySelectorAll('.set-note').find((el) => el.textContent.includes(notice));
    const close = line?.querySelectorAll('button').find((el) => el.textContent === t('common.close'));
    assert.ok(close, 'the explanation has a temporary close button');
    close.click();
    assert.ok(!page.page.textContent.includes(notice), 'close hides the current page explanation');
  } finally {
    page.end();
  }

  page = mount();
  try {
    await until(() => page.page.textContent.includes(notice), 'explanation after reopening');
    settings.general.daily_budgets_confirmed = true;
    await page.view.refresh();
    assert.ok(!page.page.textContent.includes(notice), 'confirmation removes the explanation');
  } finally {
    page.end();
  }
});
