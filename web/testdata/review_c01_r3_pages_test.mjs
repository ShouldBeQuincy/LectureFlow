// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// Independent review of C01, round 3 (2026-12-01): "开始" of the import
// pause when the service goes away during the request (a restart), and on
// two pages shown at once (the workbench and a lecture page), both clicked.
// Runs on the DOM stand-in of r7_dom.mjs; web/review_c01_r3_test.go starts
// it with the web directory as a file: URL. A failing check is a review
// finding.

import { body, base, sent, net, settle, until, told, El } from './r7_dom.mjs';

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
const course = { id: 'C1', code: 'CSC1', name: 'Course' };
const ctx = { system: () => null, resources: () => null, courses: () => [course], setCurrentCourse() {}, newCourse() {}, subscribe: () => () => {} };
const emptyDashboard = { courses: [], in_progress: [], draft_total: 0, drafts: [], review_total: 0, reviews: [], stale_total: 0, stale: [], failures: [], recent_done: [], usage_today: [], device_prompts: [] };

let paused = true;
let startAnswer = () => ({ status: 200, body: { paused: false } });
net.answer = (m, u) => {
  if (u.startsWith('/api/app/import-pause')) return { status: 200, body: { paused } };
  if (m === 'POST' && u.startsWith('/api/app/import-start')) return startAnswer();
  if (u.startsWith('/api/settings')) return { status: 200, body: { general: {}, providers: [], roles: [] } };
  if (u.startsWith('/api/dashboard')) return { status: 200, body: emptyDashboard };
  if (u.startsWith('/api/lectures/L1/sentences')) return { status: 200, body: { total: 0, sentences: [] } };
  if (m === 'GET' && u.startsWith('/api/lectures/L1') && !u.includes('/patches')) return { status: 200, body: lecture('L1') };
  return { status: 200, body: {} };
};
const notice = (page) => page.querySelectorAll('section').find((s) => s.textContent.includes(PAUSED)) || null;
const startOf = (page) => {
  const sec = notice(page);
  return sec ? sec.querySelectorAll('button').find((b) => b.textContent.includes(START)) || null : null;
};
const starts = () => sent.filter((s) => s.startsWith('POST /api/app/import-start')).length;

const Dash = await import(new URL('view_dashboard.js', base).href);
const Lec = await import(new URL('view_lecture.js', base).href);

// (1) the service goes away while "开始" is on its way (a restart): the
// notice stays, the button is usable again, and a later click starts
{
  const page = new El('main');
  body.append(page);
  const view = Dash.mountDashboard(page, ctx);
  await until(() => startOf(page), 'the workbench notice');
  told();
  net.down = true;
  startOf(page).click();
  await settle(120);
  net.down = false;
  if (!notice(page)) findings.push('the request failed (service gone), yet the notice disappeared');
  else if (startOf(page).disabled) findings.push('after the failed request "开始" stays disabled');
  else {
    const before = starts();
    startOf(page).click();
    await settle(120);
    if (starts() !== before + 1 || notice(page)) findings.push('after the service is back, "开始" does not start');
  }
  told();
  view.destroy();
  page.remove();
}

// (2) two pages at once (workbench and lecture page), both clicked: one
// request starts, the other finds the library started (409); neither page
// shows a refusal, both notices go
{
  paused = true;
  let first = true;
  startAnswer = () => {
    if (first) {
      first = false;
      return new Promise((r) => setTimeout(() => r({ status: 200, body: { paused: false } }), 40));
    }
    return { status: 409, body: { error: { code: 'data_import.not_paused', params: {} } } };
  };
  const dash = new El('main');
  const lec = new El('main');
  body.append(dash, lec);
  const v1 = Dash.mountDashboard(dash, ctx);
  const v2 = Lec.mountLecture(lec, { id: 'L1', tab: 'review' }, ctx);
  await until(() => startOf(dash) && startOf(lec), 'both notices');
  told();
  startOf(dash).click();
  startOf(lec).click();
  await settle(200);
  const shown = told();
  if (shown.some((s) => s.includes(t('errors.data_import.not_paused')))) findings.push(`a refusal is shown: ${shown.join(' | ')}`);
  if (notice(dash) || notice(lec)) findings.push('a notice stays after both pages started the library');
  v1.destroy();
  v2.destroy();
  dash.remove();
  lec.remove();
}

if (findings.length) {
  console.log('review C01 r3 page findings:\n- ' + findings.join('\n- '));
  process.exit(3);
}
console.log('review C01 r3 page checks: ok');
process.exit(0);
