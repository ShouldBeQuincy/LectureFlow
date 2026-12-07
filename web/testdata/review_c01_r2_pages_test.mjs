// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// Independent review of C01, round 2 (2026-12-01): while an imported library
// is paused (GET /api/app/import-pause {paused: true}), the workbench, a
// course page and a lecture page each show why nothing runs and offer
// "开始"; not paused, none does. "开始" sends POST /api/app/import-start once
// per click; a second click while the first is on its way must not end in an
// error message. Runs on the DOM stand-in of r7_dom.mjs; web/review_c01_r2_test.go
// starts it with the web directory as a file: URL. A failing check is a
// review finding.

import { assert, El, body, doc, base, sent, net, settle, until, told } from './r7_dom.mjs';

const D = await import(new URL('dom.js', base).href);
const I = await import(new URL('i18n.js', base).href);
const A = await import(new URL('api.js', base).href);
await I.setLocale('zh-CN');
const t = I.t;
A.setHandlers({ onError: (e) => D.toast(e.message, 'error') });

const PAUSED = t('dashboard.import_paused');
const START = t('dashboard.import_start');
const findings = [];
const names = ['prep', 'asr', 'summary', 'repair', 'translate', 'export'];
const stage = (name, status) => ({ stage: name, status, display_status: status, progress: 0, attempt: 0, error: null, allowed_actions: [], started_at: null, finished_at: null, duration_ms: null, stats: {} });
const lecture = (id) => ({
  id, course_id: 'C1', title: `Lecture ${id}`, label: 'L01', recorded_at: '', numbered: false, week: 0, kind: 'lecture', draft: false, created_at: '2026-10-27T10:00:00Z',
  duration_ms: 0, counts: { sentences: 0, patches_pending: 0 }, exports: [], materials: [], playable: false, lecture_actions: [],
  usage: { prompt_tokens: 0, cache_hit_tokens: 0, completion_tokens: 0, estimated_cost: null },
  stages: names.map((n) => stage(n, 'pending')),
});
const course = { id: 'C1', code: 'CSC1', name: 'Course', term_start: '', skip_weeks: [], numbering: 'auto', materials: [], course_actions: [], draft_count: 0, stale_lecture_count: 0, lecture_count: 1, glossary_pending: false };
const ctx = { system: () => null, resources: () => null, courses: () => [course], setCurrentCourse() {}, newCourse() {}, subscribe: () => () => {} };

let paused = true;
let pauseReadFails = false;
let startAnswer = () => ({ status: 200, body: { paused: false } });
const common = (m, u) => {
  if (u.startsWith('/api/app/import-pause')) return { status: pauseReadFails ? 503 : 200, body: { paused } };
  if (m === 'POST' && u.startsWith('/api/app/import-start')) return startAnswer();
  if (u.startsWith('/api/settings')) return { status: 200, body: { general: {}, providers: [], roles: [] } };
  return null;
};
const notice = (page) => page.querySelectorAll('section').find((s) => s.textContent.includes(PAUSED)) || null;
const startOf = (sec) => (sec ? sec.querySelectorAll('button').find((b) => b.textContent.includes(START)) : null);
const starts = () => sent.filter((s) => s.startsWith('POST /api/app/import-start')).length;

async function check(where, mount) {
  for (const initial of [true, false, 'failed']) {
    pauseReadFails = initial === 'failed';
    paused = initial !== false;
    const p = initial === true;
    const page = new El('main');
    body.append(page);
    const view = await mount(page);
    await settle(120);
    assert.equal(!!notice(page), p, where + ': initial read');
    const n = () => sent.filter(x => x.includes('/api/app/import-pause')).length;
    const beforeRefresh = n();
    pauseReadFails = false;
    paused = !p;
    await view.refresh();
    await settle(80);
    assert.ok(n() > beforeRefresh);
    assert.equal(!!notice(page), paused, where + ': reconnected');
    pauseReadFails = true;
    await view.refresh();
    await settle(80);
    assert.equal(!!notice(page), paused, where + ': preserve known state on read failure');
    pauseReadFails = false;
    paused = p;
    await view.refresh();
    await settle(80);
    const sec = notice(page);
    if (p && !(sec && startOf(sec))) findings.push(`${where}: paused, but no notice with "开始" (${page.textContent.slice(0, 120)})`);
    if (!p && sec) findings.push(`${where}: not paused, yet the notice is shown`);
    if (p && sec && startOf(sec)) {
      const before = starts();
      let release;
      startAnswer = () => new Promise(resolve => { release = resolve; });
      startOf(sec).focus();
      startOf(sec).click();
      await until(() => !!release, 'pending start request');
      assert.ok(doc.activeElement.isConnected && notice(page).contains(doc.activeElement), where + ': focus stays in the busy banner');
      // The stand-in lets anything take the focus; a browser does not. What
      // holds it during the request has a tabindex or is an enabled control.
      const holder = doc.activeElement;
      const control = /^(BUTTON|A|INPUT|SELECT|TEXTAREA)$/.test(holder.tagName) && holder.disabled !== true && holder.getAttribute('disabled') == null;
      assert.ok(holder.getAttribute('tabindex') != null || control, where + ': what holds the focus meanwhile can hold it in a browser');
      release({ status: 200, body: { paused: false } });
      await settle(80);
      assert.ok(doc.activeElement === page && doc.activeElement.isConnected, where + ': page landmark receives focus');
      startAnswer = () => ({ status: 200, body: { paused: false } });
      if (starts() !== before + 1) findings.push(`${where}: "开始" did not send POST /api/app/import-start`);
      if (notice(page)) findings.push(`${where}: the notice stays after "开始"`);
    }
    told();
    view.destroy();
    page.remove();
  }
  paused = true;
}

const Dash = await import(new URL('view_dashboard.js', base).href);
const Course = await import(new URL('view_course.js', base).href);
const Lec = await import(new URL('view_lecture.js', base).href);

await check('workbench', async (page) => {
  net.answer = (m, u) => common(m, u) || (u.startsWith('/api/dashboard')
    ? { status: 200, body: { courses: [], in_progress: [], draft_total: 0, drafts: [], review_total: 0, reviews: [], stale_total: 0, stale: [], failures: [], recent_done: [], usage_today: [], device_prompts: [] } }
    : { status: 200, body: {} });
  return Dash.mountDashboard(page, ctx);
});
await check('course page', async (page) => {
  net.answer = (m, u) => {
    const c = common(m, u);
    if (c) return c;
    const path = u.replace(/\?.*$/, '');
    if (m === 'GET' && path === '/api/courses/C1') return { status: 200, body: course };
    if (m === 'GET' && path === '/api/courses/C1/lectures') return { status: 200, body: [lecture('L1')] };
    if (m === 'GET') return { status: 404, body: { error: 'not in this stand-in' } };
    return { status: 200, body: {} };
  };
  const view = Course.mountCourse(page, { id: 'C1' }, ctx);
  await until(() => page.querySelector('.lrow'), 'the course page shows its lectures');
  return view;
});
await check('lecture page', async (page) => {
  const lec = lecture('L1');
  net.answer = (m, u) => {
    const c = common(m, u);
    if (c) return c;
    if (u.startsWith('/api/lectures/L1/sentences')) return { status: 200, body: { total: 0, sentences: [] } };
    if (m === 'GET' && u.startsWith('/api/lectures/L1') && !u.includes('/patches')) return { status: 200, body: lec };
    return { status: 200, body: {} };
  };
  const view = Lec.mountLecture(page, { id: 'L1', tab: 'review' }, ctx);
  await until(() => page.querySelector('.lec-stats'), 'the lecture page is drawn');
  return view;
});

// "开始" clicked twice before the first answer: the second request finds the
// library started (409 data_import.not_paused); the user must not be shown an
// error for a start that worked.
{
  paused = true;
  let first = true;
  startAnswer = () => {
    if (first) {
      first = false;
      return new Promise((r) => setTimeout(() => r({ status: 200, body: { paused: false } }), 60));
    }
    return { status: 409, body: { error: { code: 'data_import.not_paused', params: {} } } };
  };
  const page = new El('main');
  body.append(page);
  net.answer = (m, u) => common(m, u) || (u.startsWith('/api/dashboard')
    ? { status: 200, body: { courses: [], in_progress: [], draft_total: 0, drafts: [], review_total: 0, reviews: [], stale_total: 0, stale: [], failures: [], recent_done: [], usage_today: [], device_prompts: [] } }
    : { status: 200, body: {} });
  told();
  const view = Dash.mountDashboard(page, ctx);
  await settle(120);
  const delayedStart = startAnswer;
  startAnswer = () => ({ status: 503, body: { error: { code: 'api.unavailable' } } });
  const initial = startOf(notice(page));
  initial.focus();
  initial.click();
  await until(() => startOf(notice(page)) && !startOf(notice(page)).disabled, 'Start can be retried');
  assert.ok(doc.activeElement === startOf(notice(page)), 'a failed Start restores keyboard focus');
  startAnswer = delayedStart;
  told();
  const b = startOf(notice(page));
  if (b) {
    const before = starts();
    b.click();
    if (!startOf(notice(page))?.disabled) findings.push('workbench: Start is enabled while the request is pending');
    b.click();
    const other = new El('button');
    page.append(other);
    other.focus();
    await settle(200);
    assert.ok(doc.activeElement === other, 'the response respects focus moved out of the banner');
    if (starts() !== before + 1) findings.push(`workbench: a double click sent ${starts() - before} Start requests`);
    const shown = told();
    if (shown.some((s) => s.includes(t('errors.data_import.not_paused')))) findings.push(`workbench: "开始" clicked twice shows the refusal although the start worked (${shown.join(' | ')})`);
  } else findings.push('workbench: no "开始" for the double-click check');
  view.destroy();
  page.remove();
}

// A prior successful Start may race this page; 409 means it is already active.
{
  paused = true;
  startAnswer = () => ({ status: 409, body: { error: { code: 'data_import.not_paused', params: {} } } });
  const page = new El('main');
  body.append(page);
  net.answer = (m, u) => common(m, u) || (u.startsWith('/api/dashboard')
    ? { status: 200, body: { courses: [], in_progress: [], draft_total: 0, drafts: [], review_total: 0, reviews: [], stale_total: 0, stale: [], failures: [], recent_done: [], usage_today: [], device_prompts: [] } }
    : { status: 200, body: {} });
  told();
  const view = Dash.mountDashboard(page, ctx);
  await settle(120);
  startOf(notice(page))?.click();
  await settle(100);
  if (notice(page) || told().some(s => s.includes(t('errors.data_import.not_paused')))) findings.push('workbench: already started was shown as a refusal');
  view.destroy();
  page.remove();
}

if (findings.length) {
  console.log('review C01 r2 page findings:\n- ' + findings.join('\n- '));
  process.exit(3);
}
console.log('review C01 r2 page checks: ok');
process.exit(0);
