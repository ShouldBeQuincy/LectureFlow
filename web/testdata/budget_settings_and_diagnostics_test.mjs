// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
import { readFile } from 'node:fs/promises';
const base = new URL('../', import.meta.url);
const scenario = process.argv[2];
process.argv[2] = base.href;
const { assert, El, body, event, net, settle, until } = await import('./r7_dom.mjs');
const { setLocale, t } = await import('../i18n.js');
await setLocale('zh-CN');
const page = new El('main');
body.append(page);
const ctx = { resources: () => null, system: () => null, courses: () => [{id:'c1'}], coursesLoaded:()=>true, subscribe: () => () => {} };
const fixture = async name => JSON.parse(await readFile(new URL('../testdata/api/' + name + '.json', base), 'utf8'));
if (scenario === 'alias') {
  const settings = await fixture('v11_settings');
  settings.general.daily_budgets = { CNY: 1 };
  settings.general.daily_budgets_confirmed = true;
  Object.assign(settings.providers[0], { price_input: 1, currency: 'USD',
    tariff: { timezone:'UTC', peak_windows:[], models:{alternate:{input:1, input_cache_hit:0, output:0, currency:' rMb '}} } });
  let saved;
  net.answer = (method, url, payload) => {
    if(method==='PUT' && url==='/api/settings/general'){saved=payload;return {status:200,body:settings};}
    if(url==='/api/settings') return {status:200,body:settings};
    if(url==='/api/onboarding') return {status:200,body:{step:'done',done:true,data:{}}};
    if(url==='/api/components/sources') return {status:200,body:{pypi:{mode:'default'},models:{mode:'default'},options:{},suggest_mirror:false}};
    return {status:404,body:{error:{code:'api.not_found',params:{}}}};
  };
  const { mountSettings } = await import('../view_settings.js');
  const view = mountSettings(page, ctx, null);
  await until(() => page.querySelector('[data-fkey="set:gen:budget"]'), 'budget controls');
  const inputs = page.querySelectorAll('input').map(el=>el.dataset.fkey).filter(k=>k?.startsWith('set:gen:budget'));
  assert.deepEqual(inputs.sort(), ['set:gen:budget', 'set:gen:budget:USD']);
  const yuan = page.querySelector('[data-fkey="set:gen:budget"]');
  assert.equal(Number(yuan.value), 1);
  yuan.value = '3';
  yuan.dispatchEvent(event('input'));
  page.querySelector('[data-fkey="set:general:save"]').click();
  await until(() => saved, 'settings PUT');
  assert.deepEqual(Object.keys(saved.daily_budgets), ['CNY']);
  assert.equal(saved.daily_budgets.CNY, 3);
  view.destroy();
} else if (scenario === 'partial-history') {
  const U = await import('../util.js');
  const { lastRun } = await import('../update_confirm.js');
  const partial = { prompt_tokens: 100, estimated_cost: 1, currency: 'USD', cost_unpriced_requests: 1 };
  const old = { estimated_cost: 2 };
  const { usage } = lastRun([{ stats: partial }, { stats: old }]);
  assert.equal(usage.estimated_cost, null);
  assert.equal(usage.cost_by_currency.USD, 1);
  assert.deepEqual(usage.unknown_costs, [2]);
  assert.equal(usage.cost_unpriced_requests, 1);
  const display = U.usageText(usage);
  assert.ok(display.includes(U.fmtMoney(1, 'USD')) && display.includes(t('common.currency_unknown')) && display.includes(t('common.budget_partial')));
  assert.ok(U.hasUsage({ cost_unpriced_requests: 1 }));
} else if (['unreadable', 'legacy-unreadable', 'idle'].includes(scenario)) {
  const sys = await fixture('system');
  sys.config.general = { daily_budgets:{USD:1}, daily_budgets_confirmed:true };
  sys.budget_hit = false;
  sys.usage_today = { prompt_tokens:0, completion_tokens:0, cache_hit_tokens:0, estimated_cost:null };
  if (scenario !== 'legacy-unreadable') sys.usage_today_available = scenario === 'idle';
  if (scenario === 'idle') sys.usage_today.budget_requests = 0;
  const { mountSystem } = await import('../view_system.js');
  const view = mountSystem(page, {...ctx, system:()=>sys,setSystem(){},refreshSystem:async()=>sys});
  await settle(80);
  const metric = page.querySelectorAll('.sys-metric').find(el=>el.textContent.includes(t('system.usage.budget',{budget:'US$1.00'})));
  assert.ok(metric, 'budget meter exists');
  const meter = !!metric.querySelector('.meter');
  const ok = page.textContent.includes(t('system.usage.budget_ok'));
  if (scenario === 'idle') {
    assert.ok(meter && ok && metric.textContent.includes('0%'));
  } else {
    assert.ok(!meter && !ok && metric.textContent.includes(t('system.usage.no_price')));
  }
  view.destroy?.();
} else { throw new Error('unknown scenario'); }
