// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// C214: while Colab asks for a reCAPTCHA (a remote asr stage waits with
// stats.remote.waiting_for remote_captcha) the reason is seen without a
// hover: the workbench's Colab warning and the resource panel's Colab card
// say why the lectures wait and what to do, with "打开 Colab" (opened only by
// the click, through the desktop shell's openExternal or a new tab), the
// collapsed panel's Colab cell is in the warning colour, and a lecture's
// status line says it as the other remote waiting reasons are said — in
// their colour too when it begins or ends while the page is shown, and the
// lecture page does not call such a lecture processed in the background.
// The warning and the card's note are heard once when they appear, not with
// every snapshot (drawn again only when their kind changes). What says it:
// the device card's entry of the lecture when it has waiting_for (lead
// freeze 2026-11-23), else the lecture (its stage as read, the job events)
// checked against the snapshot (the session still waits for its runtime).
// The modules run on the DOM stand-in of r7_dom.mjs; the texts of the part
// web/i18n/_parts/colab-captcha are laid over the catalogs (absent once
// merged). web/colab_captcha_test.go starts it with the web directory as a
// file: URL.

import { readFile } from 'node:fs/promises';
import { assert, El, body, doc, base, net, settle, until, fk } from './r7_dom.mjs';

const inner = globalThis.fetch;
globalThis.fetch = async (url, init) => {
  const u = String(url);
  if (!u.startsWith('i18n/')) return inner(url, init);
  const cat = JSON.parse(await readFile(new URL(u, base), 'utf8'));
  const loc = u.slice('i18n/'.length).replace(/\.json$/, '');
  try {
    Object.assign(cat, JSON.parse(await readFile(new URL(`i18n/_parts/colab-captcha.${loc}.json`, base), 'utf8')));
  } catch {
    // merged already
  }
  const text = JSON.stringify(cat);
  return { ok: true, status: 200, json: async () => cat, text: async () => text };
};
// window.open of a browser page (onboarding_api.js openExternal)
const opened = [];
globalThis.open = (url, target, features) => {
  opened.push(`${url} ${target} ${features}`);
  return null;
};

const I = await import(new URL('i18n.js', base).href);
const U = await import(new URL('util.js', base).href);
const C = await import(new URL('settings_colab.js', base).href);
const P = await import(new URL('pipeline.js', base).href);
const R = await import(new URL('resources.js', base).href);
const L = await import(new URL('lecture_list.js', base).href);
const Lec = await import(new URL('view_lecture.js', base).href);
const Dash = await import(new URL('view_dashboard.js', base).href);
const t = I.t;

// ---- the texts ----

await I.setLocale('en');
{
  const en = t('resources.remote.captcha');
  assert.ok(en !== 'resources.remote.captcha', 'the English text exists');
  assert.ok(en.startsWith('Colab asks for a CAPTCHA check') && t('waiting.remote_captcha').startsWith('Colab asks for a CAPTCHA check'), 'the words of waiting.remote_captcha');
  assert.ok(en.endsWith('.'), 'English: full sentences, with their full stop');
  assert.equal(t('resources.remote.open_colab'), 'Open Colab');
}
await I.setLocale('zh-CN');
const CAPTCHA = t('resources.remote.captcha');
const OPEN = t('resources.remote.open_colab');
assert.ok(CAPTCHA !== 'resources.remote.captcha' && OPEN !== 'resources.remote.open_colab', 'the texts exist (web/i18n or _parts/colab-captcha)');
assert.ok(/Colab/.test(CAPTCHA) && /GPU/.test(CAPTCHA), 'it names Colab and what it holds back');
assert.ok(!CAPTCHA.includes('一直'), 'it does not say it waits forever (it goes back to this computer after the longest wait)');
assert.ok(!CAPTCHA.endsWith('。'), 'no final full stop: joined with the other warnings as resources.remote.leftover_* are');
assert.ok(!U.sentenceJoin([CAPTCHA, t('resources.remote.manual_end')]).includes('。；'), 'joined without "。；"');
assert.equal(C.COLAB_SITE, 'https://colab.research.google.com/');

const STEPS = ['wait_accelerator', 'upload_audio', 'remote_transcribe', 'download_result', 'verify'];
const stage = (name, status, o = {}) => ({ stage: name, status, display_status: status, progress: status === 'done' ? 1 : 0, attempt: 0, error: null, allowed_actions: [], started_at: null, finished_at: null, duration_ms: null, stats: {}, ...o });
const remoteStats = (o = {}) => ({ remote: { step: 'wait_accelerator', steps: STEPS, eta_sec: -1, accelerator: 'L4', waiting_for: 'remote_captcha', ...o } });
const asr = (o = {}) => stage('asr', 'running', { started_at: new Date(Date.now() - 180000).toISOString(), stats: remoteStats(o), model: { asr: { device_id: 'colab:remote' } } });
const stages = (a) => [stage('prep', 'done'), a, stage('summary', 'pending'), stage('repair', 'pending'), stage('translate', 'pending'), stage('export', 'pending')];
const lecture = (id, a) => ({
  id, course_id: 'c1', course_name: 'Course c1', course_code: 'C1', title: `Lecture ${id}`, label: 'L01', recorded_at: '', numbered: false, week: 0, kind: 'lecture', draft: false,
  created_at: '2026-11-23T10:00:00Z', duration_ms: 0, counts: { sentences: 0, patches_pending: 0 }, exports: [], materials: [], playable: false, lecture_actions: [],
  usage: { prompt_tokens: 0, cache_hit_tokens: 0, completion_tokens: 0, estimated_cost: null }, stages: stages(a),
});
const gpu = { available: false, paused: false, asr_slots_used: 0, asr_slots_max: 1, util_history: [], temp_history: [] };
const status = (o = {}) => ({ configured: true, state: 'queued', accelerator: 'L4', tier: 'paid', window_used_sec: 0, window_total_sec: 14400, lectures_left: 3, planned: 2, planned_fit: 2, auth: { present: true, lifecycle: 'days', remaining_sec: 86400 }, ...o });
const snapshot = (o = {}, jobs = [{ lecture_id: 'L1', stage: 'wait', progress: 0 }]) => {
  const remote = status(o);
  return { sampled_at: new Date().toISOString(), gpu, providers: [], remote, remotes: [{ id: 'colab:remote', kind: 'colab', label: 'Google Colab', state: remote.state, jobs, slots: 1, queued: 2, uploaded_ahead: 0, colab: remote }] };
};
const event = (id, o = {}) => ({ scope: 'lecture', scope_id: id, stage: 'asr', status: 'running', progress: 0, ...o });
const toneOf = (el) => (/\btone-(\w+)/.exec(el.className) || [])[1];

// ---- the waiting reason of a lecture (util.js) ----

{
  const st = asr();
  assert.ok(U.colabCaptchaWait(st, null), 'stats.remote says it (no snapshot: as the lecture was read)');
  assert.ok(U.colabCaptchaWait(st, snapshot()), 'the session still waits for its runtime');
  assert.ok(!U.colabCaptchaWait(st, snapshot({ state: 'booting' })), 'a runtime came: no longer');
  assert.ok(!U.colabCaptchaWait(st, { sampled_at: '', gpu, providers: [], remote: null }), 'Colab off in the snapshot: no');
  assert.ok(!U.colabCaptchaWait(asr({ waiting_for: 'remote_queue' }), null), 'the plain queue is not');
  assert.ok(!U.colabCaptchaWait(asr({ step: 'upload_audio' }), null), 'only while it waits for its runtime');
  assert.ok(!U.colabCaptchaWait({ ...st, status: 'queued' }, null), 'a stage that does not run');
  assert.ok(!U.colabCaptchaWait({ ...st, stage: 'translate' }, null), 'asr only');
  // the views redraw their waiting texts when the session's queued state changes
  assert.ok(U.waitContextKey(snapshot()) !== U.waitContextKey(snapshot({ state: 'booting' })), 'a runtime came: the waiting texts are drawn anew');

  // a lecture's status line says why, as a queued stage's remote reason is
  // said ("转写：…"), not "正在转写"
  const sum = U.lectureSummary(stages(asr()), { sys: null, res: snapshot() });
  assert.equal(sum.text, t('common.summary.pending', { stage: U.stageName('asr'), wait: t('waiting.remote_captcha') }));
  assert.equal(sum.kind, 'remote_wait');
  assert.equal(sum.tone, 'muted', 'the tone of the other waiting reasons');
  const queued = U.lectureSummary(stages(asr()), { sys: null, res: snapshot({ state: 'running' }) });
  assert.equal(queued.kind, 'running', 'the snapshot has a runtime: running, as before');
  assert.equal(U.lectureSummary(stages(asr({ waiting_for: 'remote_queue' })), { sys: null, res: snapshot() }).text, t('common.summary.running', { stage: U.stageName('asr') }), 'the plain queue stays "正在转写"');
  assert.equal(U.lectureSummary(stages(asr()), { sys: null, res: null }).kind, 'remote_wait', 'no snapshot yet: as the lecture was read');
}

// ---- what says it (settings_colab.js) ----

{
  const changes = [];
  const off = C.onCaptchaChange(() => changes.push(1));
  assert.ok(!C.captchaWaiting(snapshot()), 'nothing noted: no');
  C.noteCaptchaStage('L1', asr());
  assert.equal(changes.length, 1, 'a change is told');
  C.noteCaptchaStage('L1', asr());
  assert.equal(changes.length, 1, 'the same again is no change');
  assert.ok(C.captchaWaiting(snapshot()), 'noted, and the session waits: yes');
  assert.ok(!C.captchaWaiting(snapshot({ state: 'running' })), 'the session runs: no');
  assert.ok(!C.captchaWaiting(snapshot({}, [{ lecture_id: 'L1', stage: 'upload', progress: 0.01 }])), 'the card has the lecture uploading: no');
  assert.ok(C.captchaWaiting(snapshot({}, [])), 'the card does not list it: by the session alone');
  assert.ok(!C.captchaWaiting(null), 'no snapshot: no');
  // the card's own waiting_for (lead freeze): an entry that has it decides
  assert.ok(!C.captchaWaiting(snapshot({}, [{ lecture_id: 'L1', stage: 'wait', progress: 0, waiting_for: 'remote_queue' }])), 'the entry says the plain queue: no, whatever was noted');
  C.forgetCaptcha();
  assert.ok(C.captchaWaiting(snapshot({}, [{ lecture_id: 'L9', stage: 'wait', progress: 0, waiting_for: 'remote_captcha' }])), 'the entry says it: yes, with nothing noted');
  assert.ok(C.captchaWaiting(snapshot({ state: 'booting' }, [{ lecture_id: 'L9', stage: 'wait', progress: 0, waiting_for: 'remote_captcha' }])), 'the entry is believed as it is');
  const noCard = snapshot();
  delete noCard.remotes;
  noCard.remote.jobs = [{ id: 'j', job_id: 'J1', step: 'wait_accelerator', waiting_for: 'remote_captcha' }];
  assert.ok(C.captchaWaiting(noCard), "without a card: the Colab status's entry");
  assert.ok(!C.captchaWaiting(snapshot()), 'no entry says it and nothing noted (the way back without the field): no');
  // job events: progress alone changes nothing, statistics say it, a status end clears it
  C.noteCaptchaStage('L1', asr());
  P.mergeJobEvent(event('L1'));
  assert.ok(C.captchaWaiting(snapshot()), 'an event without statistics changes nothing');
  P.mergeJobEvent(event('L1', { stats: remoteStats({ waiting_for: 'remote_queue' }) }));
  assert.ok(!C.captchaWaiting(snapshot()), 'the next refusal is a plain one: no longer');
  P.mergeJobEvent(event('L1', { stats: remoteStats() }));
  assert.ok(C.captchaWaiting(snapshot()), 'a job event says it');
  P.mergeJobEvent(event('L1', { status: 'queued' }));
  assert.ok(!C.captchaWaiting(snapshot()), 'handed back to the queue: no');
  C.noteCaptchaEvent(event('L1', { stats: remoteStats() }));
  C.noteCaptchaEvent(event('L1', { stage: 'translate', status: 'done', progress: 1 }));
  assert.ok(C.captchaWaiting(snapshot()), 'another stage changes nothing');
  C.forgetCaptcha();
  assert.ok(!C.captchaWaiting(snapshot()), 'forgotten until read again');
  // a bar drawn for the lecture notes its asr stage
  P.pipelineBar(stages(asr()), { key: 'x:L1', lecture: 'L1', sys: () => null, res: () => snapshot() });
  assert.ok(C.captchaWaiting(snapshot()), 'a bar drawn notes it');
  P.pipelineBar(stages(asr({ waiting_for: 'remote_queue' })), { key: 'x:L1', lecture: 'L1', sys: () => null, res: () => snapshot() });
  assert.ok(!C.captchaWaiting(snapshot()), 'and clears it');
  off();
}

// ---- the workbench ----

{
  const page = new El('main');
  body.append(page);
  // a runtime of an earlier run not released (a warning already), and the
  // lecture waits for its runtime in the plain queue
  const leftover = { code: 'colab.release_failed', accelerator: 'T4', since: '2026-11-23T08:00:00Z' };
  let res = snapshot({ leftover });
  const lec = lecture('L1', asr({ waiting_for: 'remote_queue' }));
  const dashboard = () => ({ courses: [{ id: 'c1', code: 'C1', name: 'Course c1', lecture_count: 1, term_count: 0, draft_count: 0, stale_count: 0, running_count: 1, patches_pending: 0, last_activity_at: null, course_actions: [] }], in_progress: [lec], draft_total: 0, drafts: [], review_total: 0, reviews: [], stale_total: 0, stale: [], failures: [], recent_done: [], usage_today: [], device_prompts: [] });
  net.answer = (m, u) => {
    if (u.startsWith('/api/dashboard')) return { status: 200, body: dashboard() };
    if (u.startsWith('/api/settings')) return { status: 200, body: { general: {}, providers: [], roles: [] } };
    return { status: 200, body: {} };
  };
  const view = Dash.mountDashboard(page, { system: () => null, resources: () => res, courses: () => [], newCourse() {}, subscribe: () => () => {} });
  const slot = () => page.querySelector('div.dash-colab-slot');
  const row = () => page.querySelector('div.ip-status');
  await until(() => slot() && slot().isConnected && slot().querySelector('section.asr-notice'), "the warning of the runtime not released");
  const before = slot().querySelector('section.asr-notice');
  assert.ok(before.textContent.includes(C.leftoverText(leftover)), 'the runtime not released');
  assert.ok(!before.textContent.includes(CAPTCHA), 'no reCAPTCHA yet');
  assert.equal(fk('dash:colab:open'), null, 'no "打开 Colab" yet');
  assert.equal(toneOf(row()), 'run', '"正在转写" in the running colour');
  assert.equal(row().textContent.includes(t('waiting.remote_captcha')), false);

  // Colab asks for a reCAPTCHA (a job event): with the warning shown, the
  // reCAPTCHA wait alone draws it anew, now with its button
  P.mergeJobEvent(event('L1', { stats: remoteStats() }));
  view.onJob(event('L1'));
  await until(() => fk('dash:colab:open'), 'the warning drawn anew with "打开 Colab"');
  const warn = slot().querySelector('section.asr-notice');
  assert.ok(warn !== before, 'drawn anew (the live region reads it out once)');
  assert.equal(slot().getAttribute('role'), 'status', 'in the live region of the Colab line');
  const text = warn.querySelector('p.asr-notice-text').textContent;
  assert.equal(text, U.sentenceJoin([CAPTCHA, C.leftoverText(leftover), t('resources.remote.manual_end')]), 'why the lectures wait and what to do first, then the runtime not released');
  assert.ok(!text.includes('。；'), 'one sentence join');
  const open = fk('dash:colab:open');
  assert.ok(open.tagName === 'BUTTON' && open.textContent.trim() === OPEN, '"打开 Colab"');
  assert.ok(/btn-primary/.test(open.className), 'the action of the warning');
  assert.ok(warn.contains(open), 'in the warning');
  // the lecture's line says it too (no hover), in the colour of a waiting reason
  assert.ok(row().textContent.includes(t('waiting.remote_captcha')), `the lecture's status line (${row().textContent})`);
  assert.equal(toneOf(row()), 'muted', 'and its colour followed');
  assert.equal(opened.length, 0, 'nothing opened before the click');
  open.click();
  assert.equal(opened.length, 1, 'the click opens it');
  assert.ok(opened[0].startsWith(`${C.COLAB_SITE} _blank`), `a new tab of Colab's site (${opened[0]})`);
  // the desktop app: through the shell's openExternal
  const ext = [];
  globalThis.lectureflow = { openExternal: async (u) => ext.push(u) };
  open.click();
  delete globalThis.lectureflow;
  assert.equal(ext.length, 1, "the desktop shell's openExternal");
  assert.equal(ext[0], C.COLAB_SITE);
  assert.equal(opened.length, 1, 'not a tab as well');
  // new snapshots with other numbers (the earlier runtime released
  // meanwhile): the warning is not drawn again (not read out again)
  for (const used of [60, 120, 180]) {
    res = snapshot({ window_used_sec: used });
    view.onResources(res);
  }
  assert.ok(slot().querySelector('section.asr-notice') === warn, 'the same warning: not drawn again with each snapshot');
  assert.ok(fk('dash:colab:open') === open, 'its button stays (a click must not get lost)');
  assert.equal(warn.querySelector('p.asr-notice-text').textContent, CAPTCHA, 'its text followed in place');
  // the next refusal is a plain one (a job event): the calm line again
  P.mergeJobEvent(event('L1', { stats: remoteStats({ waiting_for: 'remote_queue' }) }));
  view.onJob(event('L1'));
  await until(() => !slot().querySelector('section.asr-notice'), 'the warning goes when Colab no longer asks');
  assert.ok(slot().querySelector('p.dash-colab'), 'the Colab line of before');
  assert.equal(fk('dash:colab:open'), null, 'no button');
  assert.ok(!row().textContent.includes(t('waiting.remote_captcha')), "the lecture's line no longer says it");
  assert.equal(toneOf(row()), 'run', 'and is in the running colour again');
  // it asks again: the warning comes back
  P.mergeJobEvent(event('L1', { stats: remoteStats() }));
  view.onJob(event('L1'));
  await until(() => slot().querySelector('section.asr-notice'), 'the warning again');
  assert.equal(toneOf(row()), 'muted');
  // a runtime came (the snapshot): gone, though the lecture was not read
  // again; the line is drawn anew in its running colour
  res = snapshot({ state: 'booting' });
  view.onResources(res);
  assert.ok(!slot().querySelector('section.asr-notice'), 'a runtime came: no warning');
  await until(() => row() && toneOf(row()) === 'run', "the lecture's line follows the snapshot");
  assert.ok(!row().textContent.includes(t('waiting.remote_captcha')));
  res = snapshot({ state: 'running', retiring: true });
  view.onResources(res);
  assert.ok(slot().textContent.includes(t('resources.remote.retiring')), 'the dashboard explains why new lectures wait');
  view.destroy();
  page.remove();
}

// ---- a course's lecture list ----

{
  let res = snapshot({}, [{ lecture_id: 'L5', stage: 'wait', progress: 0 }]);
  const list = L.createLectureList({ ctx: { system: () => null, resources: () => res }, onLectures() {}, onDeleted() {}, course: () => null, filtered: () => false });
  body.append(list.table, list.bar);
  list.render([lecture('L5', asr())]);
  const st = () => list.table.querySelector('span.lrow-status');
  assert.ok(st().textContent.includes(t('waiting.remote_captcha')), `the row says it (${st().textContent})`);
  assert.equal(toneOf(st()), 'muted');
  P.mergeJobEvent(event('L5', { stats: remoteStats({ waiting_for: 'remote_queue' }) }));
  assert.ok(list.setProgress(event('L5')), 'updated in place');
  assert.ok(!st().textContent.includes(t('waiting.remote_captcha')), 'no longer');
  assert.equal(toneOf(st()), 'run', 'in the running colour');
  P.mergeJobEvent(event('L5', { stats: remoteStats() }));
  list.setProgress(event('L5'));
  assert.equal(toneOf(st()), 'muted', 'and back');
  res = snapshot({ state: 'booting' });
  list.refreshTimes();
  assert.equal(toneOf(st()), 'run', 'the minute tick too');
  list.table.remove();
  list.bar.remove();
}

// ---- the lecture page ----

{
  let resNow = snapshot({}, [{ lecture_id: 'L7', stage: 'wait', progress: 0 }]);
  const lec = lecture('L7', asr());
  net.answer = (m, u) => {
    if (u.startsWith('/api/settings')) return { status: 200, body: { providers: [], roles: [] } };
    if (u.startsWith('/api/lectures/L7/sentences')) return { status: 200, body: { total: 0, sentences: [] } };
    if (m === 'GET' && u.startsWith('/api/lectures/L7') && !u.includes('/patches')) return { status: 200, body: lec };
    return { status: 200, body: {} };
  };
  const page = new El('main');
  body.append(page);
  const view = Lec.mountLecture(page, { id: 'L7', tab: 'review' }, { system: () => null, resources: () => resNow, courses: () => [{ id: 'c1', code: 'C1', name: 'Course c1' }], setCurrentCourse() {}, subscribe: () => () => {} });
  const status = () => page.querySelector('span.lec-status');
  const background = () => page.querySelector('div.lec-notice.is-background');
  await until(() => status(), 'the lecture page');
  assert.ok(status().textContent.includes(t('waiting.remote_captcha')), `beside the bar (${status().textContent})`);
  assert.equal(toneOf(status()), 'muted');
  assert.equal(background(), null, 'it waits for the user: not "processed in the background"');
  // the next refusal is a plain one: running in the background again
  const evq = event('L7', { stats: remoteStats({ waiting_for: 'remote_queue' }) });
  P.mergeJobEvent(evq);
  view.onJob(evq);
  assert.equal(toneOf(status()), 'run', 'the running colour');
  assert.ok(!status().textContent.includes(t('waiting.remote_captcha')));
  assert.ok(background(), 'the background note');
  const evc = event('L7', { stats: remoteStats() });
  P.mergeJobEvent(evc);
  view.onJob(evc);
  assert.equal(toneOf(status()), 'muted', 'it asks again');
  assert.equal(background(), null, 'no background note');
  // a runtime came (the snapshot)
  resNow = snapshot({ state: 'booting' });
  view.onResources(resNow);
  assert.equal(toneOf(status()), 'run', 'a runtime came: running');
  assert.ok(background(), 'and in the background');
  view.destroy();
  page.remove();
}

// ---- the resource panel ----

{
  C.forgetCaptcha();
  C.noteCaptchaStage('L1', asr());
  const insp = new El('aside');
  body.append(insp);
  const subs = [];
  const panel = R.mountInspector(insp, {
    onCollapse() {}, onExpand() {}, onToggleGPU() {}, onToggleDevice() {}, onRetry() {}, system: () => null,
    subscribe: (fn) => {
      subs.push(fn);
      return () => {};
    },
  });
  let res = snapshot();
  panel.setResources(res);
  const note = insp.querySelector('div.rc-captcha');
  assert.ok(note, 'the Colab card says it');
  assert.ok(note.textContent.includes(CAPTCHA), 'at once, without a hover');
  assert.equal(note.getAttribute('role'), 'status', 'a status');
  const open = fk('insp:remote:colab');
  assert.ok(open && note.contains(open) && open.textContent.trim() === OPEN, '"打开 Colab" with it');
  assert.equal(open.dataset.fnext, 'insp:remote:settings', 'gone with the note, the focus goes to the area settings link');
  assert.ok(fk('insp:remote:settings'), 'which is there');
  open.click();
  assert.ok(opened[opened.length - 1].startsWith(`${C.COLAB_SITE} _blank`), 'it opens Colab');
  // the next snapshots (other numbers): neither the note nor its button is replaced
  for (const used of [60, 120]) panel.setResources(snapshot({ window_used_sec: used }));
  assert.ok(insp.querySelector('div.rc-captcha') === note, 'the same note: not read out again with each snapshot');
  assert.ok(fk('insp:remote:colab') === open, 'the same button');
  // the event stream came back: what was noted is forgotten (the views
  // read again), and the card follows
  assert.equal(subs.length, 1, 'the panel follows the app events');
  subs[0]('reconnected', null);
  assert.ok(!C.captchaWaiting(snapshot()), 'forgotten');
  assert.equal(insp.querySelector('div.rc-captcha'), null, 'the note is gone');
  // the card's own waiting_for, with nothing noted
  panel.setResources(snapshot({}, [{ lecture_id: 'L1', stage: 'wait', progress: 0, waiting_for: 'remote_captcha' }]));
  assert.ok(insp.querySelector('div.rc-captcha'), "the card's entry says it");
  panel.setResources(snapshot({}, [{ lecture_id: 'L1', stage: 'wait', progress: 0, waiting_for: 'remote_queue' }]));
  assert.equal(insp.querySelector('div.rc-captcha'), null, "the card's entry says the plain queue");
  // a job event says it, then that it is over: the card follows at once
  P.mergeJobEvent(event('L1', { stats: remoteStats() }));
  panel.setResources(snapshot());
  assert.ok(insp.querySelector('div.rc-captcha'), 'noted from a job event');
  P.mergeJobEvent(event('L1', { progress: 0.02, stats: remoteStats({ step: 'upload_audio', waiting_for: undefined }) }));
  assert.equal(insp.querySelector('div.rc-captcha'), null, 'gone');
  // collapsed: the rail's Colab cell in the warning colour, the reason in its tooltip
  C.noteCaptchaStage('L1', asr());
  doc.documentElement.dataset.insp = 'collapsed';
  panel.render();
  const cell = insp.querySelector('div.rail-colab');
  assert.ok(cell && cell.classList.contains('is-warn'), 'the rail cell warns');
  assert.ok((cell.title || '').includes(CAPTCHA), 'with the reason in its tooltip');
  panel.setResources(snapshot({ state: 'running' }));
  assert.ok(!insp.querySelector('div.rail-colab').classList.contains('is-warn'), 'a runtime came: no warning');
  const retiring = snapshot({ state: 'running', retiring: true });
  panel.setResources(retiring);
  assert.ok(insp.querySelector('div.rail-colab').title.includes(t('resources.remote.retiring')));
  delete doc.documentElement.dataset.insp;
  panel.render();
  const retiringNote = () => insp.querySelector('p.rc-retiring');
  assert.equal(retiringNote()?.textContent, t('resources.remote.retiring'));
  assert.equal(retiringNote().getAttribute('role'), 'status');
  const firstNote = retiringNote();
  panel.setResources(retiring);
  assert.equal(retiringNote(), firstNote, 'do not announce the same snapshot twice');
  panel.setResources(snapshot({ state: 'running' }));
  assert.equal(retiringNote(), null);
  insp.remove();
}

await settle();
console.log('colab captcha checks: ok');
process.exit(0);
