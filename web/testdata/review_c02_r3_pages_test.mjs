// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
// Reviewer (C02 round 3): the workbench's "今日用量" with a priced provider
// that has no currency (counted as CNY and marked), a deleted provider of
// unknown currency, and the per-currency meter. Run with the web directory
// as a file: URL (like r7_dashboard_test.mjs).

import { assert, El, body, net, settle } from './r7_dom.mjs';

const base = process.argv[2];
const U = await import(new URL('util.js', base).href);
const I = await import(new URL('i18n.js', base).href);
await I.setLocale('zh-CN');
const t = I.t;
const Dash = await import(new URL('view_dashboard.js', base).href);

const course = (id) => ({ id, code: id.toUpperCase(), name: `Course ${id}`, lecture_count: 1, term_count: 0, draft_count: 0, stale_count: 0, running_count: 0, patches_pending: 0, last_activity_at: null, course_actions: [] });
const row = (o) => ({ requests: 1, prompt_tokens: 1000, cache_hit_tokens: 0, completion_tokens: 10, cache_hit_rate: 0, ...o });
const dash = {
  courses: [course('c1')], in_progress: [], draft_total: 0, drafts: [], review_total: 0, reviews: [], stale_total: 0, stale: [], failures: [], recent_done: [], device_prompts: [],
  usage_today: [
    row({ provider_id: 'legacy', name: 'Old DeepSeek', cost: 2, currency: 'CNY', currency_assumed: true }),
    row({ provider_id: 'yuan', name: 'Yuan', cost: 1, currency: 'CNY' }),
    row({ provider_id: 'gone', name: 'gone', cost: 0.7, currency: null }),
    row({ provider_id: 'dollar', name: 'Dollar', cost: 0.5, currency: 'USD' }),
  ],
};
const settingsBody = { general: { daily_budgets: { CNY: 2.5, USD: 1 }, daily_budgets_confirmed: true, daily_budget: 1 }, providers: [], roles: [] };
net.answer = (m, u) => {
  if (u.startsWith('/api/dashboard')) return { status: 200, body: dash };
  if (u.startsWith('/api/settings')) return { status: 200, body: settingsBody };
  return { status: 200, body: {} };
};
const page = new El('main');
body.append(page);
const view = Dash.mountDashboard(page, { system: () => null, resources: () => null, courses: () => [course('c1')], newCourse() {}, subscribe: () => () => {} });
await settle();
view.refresh();
await settle(60);

const text = page.textContent;
const urows = page.querySelectorAll('.urow');
const rowText = (name) => (urows.find((r) => r.textContent.includes(name)) || { textContent: '' }).textContent;
const legacyNote = t('settings.provider.currency_legacy_note');
console.log('legacy row:', rowText('Old DeepSeek'));
console.log('yuan row:', rowText('Yuan'));
console.log('gone row:', rowText('gone'));
const totals = page.querySelectorAll('.usage-money').map((e) => e.textContent);
console.log('totals:', totals);
const meters = page.querySelectorAll('.usage-budget').map((e) => e.textContent);
console.log('meters:', meters);

assert.ok(rowText('Old DeepSeek').includes(U.fmtMoney(2, 'CNY')) && rowText('Old DeepSeek').includes(legacyNote), 'the legacy row shows ¥2 and says CNY is assumed');
assert.ok(!rowText('Yuan').includes(legacyNote), 'a provider with a currency is not marked');
assert.ok(rowText('gone').includes(t('common.currency_unknown')), 'a deleted provider of unknown currency says so');
assert.ok(totals.includes(U.fmtMoney(3, 'CNY')), `the CNY total holds the legacy row: ${totals}`);
assert.ok(totals.some((s) => s.includes(t('common.currency_unknown'))), 'the unknown amount is a total of its own');
assert.equal(meters.length, 2, 'one meter per budgeted currency');
const cnyMeter = meters.find((m) => m.includes(U.fmtMoney(2.5, 'CNY')));
const usdMeter = meters.find((m) => m.includes(U.fmtMoney(1, 'USD')));
assert.ok(cnyMeter && cnyMeter.includes(t('dashboard.usage.used', { pct: 120 })), `the CNY meter counts 3 of 2.5 (120%), not the dollars: ${cnyMeter}`);
assert.ok(usdMeter && usdMeter.includes(t('dashboard.usage.used', { pct: 50 })), `the USD meter counts 0.5 of 1 (50%): ${usdMeter}`);
assert.ok(totals.includes(U.fmtMoney(0.5, 'USD')), `the USD total stands apart: ${totals}`);
assert.ok(!text.includes('??'), 'no damaged text');
// The same two amounts may also come from one provider edited mid-day.
dash.usage_today = [row({ provider_id: 'edited', name: 'Edited', cost: null, currency: null, cost_by_currency: { CNY: 3, USD: 0.5 } })];
await view.refresh();
await settle();
const edited = page.querySelector('.urow-cost').textContent;
assert.ok(edited.includes(U.fmtMoney(3, 'CNY')) && edited.includes(U.fmtMoney(0.5, 'USD')), edited);
const editedMeters = page.querySelectorAll('.usage-budget').map((e) => e.textContent);
assert.ok(editedMeters.some((s) => s.includes(t('dashboard.usage.used', { pct: 120 }))), editedMeters);
assert.ok(editedMeters.some((s) => s.includes(t('dashboard.usage.used', { pct: 50 }))), editedMeters);
view.destroy && view.destroy();
console.log('ok');
