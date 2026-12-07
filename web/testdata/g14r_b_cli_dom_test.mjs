// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
// Synthetic settings and DOM only. No CLI, account, browser, native focus or AT.
import test from 'node:test';
import { readFile } from 'node:fs/promises';
process.argv[2] ||= new URL('../', import.meta.url).href;
const { assert, El, body, doc, dialogs, event, fk, net, sent, settle, until, told, base } = await import('./r7_dom.mjs');
const { setLocale, t } = await import('../i18n.js');
const { mountSettings } = await import('../view_settings.js');
await setLocale('en');
const fixture = (name) => readFile(new URL(`../testdata/api/${name}.json`, base), 'utf8').then(JSON.parse);
const [seed, cli, examples] = await Promise.all(['v11_settings', 'claude_cli_examples', 'oai_examples'].map(fixture));
El.prototype.scrollIntoView ??= function () {};
const make = doc.createElement;
doc.createElement = (tag) => { const e = make(tag); if (/^(input|textarea|select)$/i.test(tag)) e.value = ''; return e; };
const a = (key) => t(`provider.anthropic.${key}`);
const ok = (body) => ({ status: 200, body });
const dialog = () => dialogs.filter(d => d.open && d.isConnected).at(-1);
const byText = (parent, text) => parent.querySelectorAll('button').find(b => b.textContent === text);
const active = () => doc.activeElement.isConnected ? (doc.activeElement.dataset.fkey || doc.activeElement.tagName) : `detached:${doc.activeElement.tagName}`;
async function page() {
  const s = structuredClone(seed);
  const p = { ...structuredClone(cli.providers.signed_in), id: 'fixture-cli', name: 'Fixture local provider' };
  s.providers.push(p);
  const role = s.roles.find(r => r.role === 'translate');
  Object.assign(role, { provider_id: p.id, model: 'sonnet' });
  const start = sent.length;
  net.answer = (method, path) => {
    if (method !== 'GET') throw Error(`unexpected write: ${method} ${path}`);
    if (path === '/api/settings') return ok(s);
    if (path === '/api/provider-types') return ok(examples.provider_types);
    if (path === '/api/onboarding') return ok({ step: 'done', done: true, data: {} });
    return { status: 404, body: {} };
  };
  const root = new El('main'); body.append(root);
  const view = mountSettings(root, { resources: () => null, system: () => null, subscribe: () => () => {} }, null);
  await until(() => root.querySelector('.ccli-role-help'), 'CLI role in the actual settings page');
  await settle(40);
  return { root, async redraw() { p.rpm += 1; await view.refresh(); }, end() {
    for (const d of dialogs.filter(d => d.open).reverse()) d.dispatchEvent(event('cancel', { bubbles: false, cancelable: false }));
    view.destroy(); root.remove(); body.focus(); told();
    assert.ok(sent.slice(start).every(s => s.startsWith('GET ')), 'no creation, recheck or save');
  } };
}
async function openDraft() {
  fk('set:prov:add').click();
  await until(() => fk('dlg-ptype:anthropic'), 'the family choice');
  for (const key of ['dlg-ptype:anthropic', 'dlg-ptype-opt:claude_cli']) {
    const radio = fk(key); radio.checked = true; radio.dispatchEvent(event('change'));
  }
  const d = dialog(), field = d.querySelector('input');
  field.value = 'A draft not to lose'; field.dispatchEvent(event('input'));
  return { d, field, ack: fk('set:cli:ack') };
}
const options = { timeout: 8000 };

for (const checked of [true, false]) {
  await test(`G14-2 ${checked ? 'control: checked' : 'unchecked'} edited draft, Escape and Cancel`, options, async (tc) => {
    const observations = [];
    for (const action of ['Escape', 'Cancel']) {
      const m = await page();
      try {
        const { d, field, ack } = await openDraft();
        ack.checked = checked; ack.dispatchEvent(event('change'));
        assert.equal(d.querySelector('button[type="submit"]').disabled, !checked, 'same edit, known gate state');
        field.focus();
        if (action === 'Escape') d.dispatchEvent(event('cancel', { cancelable: true }));
        else byText(d, t('common.cancel')).click();
        await settle();
        const q = dialog(), asked = !!(q && q !== d && q.getAttribute('aria-label') === t('settings.provider.discard_title'));
        const stillOpen = d.open && d.isConnected;
        if (asked) byText(q, t('wizard.close.keep')).click();
        await settle();
        const retained = field.isConnected && field.value === 'A draft not to lose' && d.open;
        tc.diagnostic(`${action}: formOpen=${stillOpen}, discardQuestion=${asked}, keptDraft=${retained}`);
        observations.push(stillOpen && asked && retained);
      } finally { m.end(); }
    }
    assert.ok(observations.every(Boolean), 'both dismissals should ask and Keep should preserve the edited draft');
  });
}

// IDREFs from the box or its enclosing described group; a fieldset/legend gives
// a group NAME, but does not make three sibling paragraphs the box's DESCRIPTION.
function description(node) {
  const parts = [];
  for (let p = node, depth = 0; p && depth < 30; p = p.parentNode, depth++) {
    if (p !== node && !['FIELDSET', 'DIALOG'].includes(p.tagName) && !['group', 'dialog'].includes(p.getAttribute?.('role'))) continue;
    for (const key of ['aria-describedby', 'aria-details']) for (const id of (p.getAttribute(key) || '').split(/\s+/).filter(Boolean)) {
      const target = doc.getElementById(id); if (target) parts.push(target.textContent);
    }
    parts.push(p.getAttribute('aria-description') || '');
  }
  return parts.join(' ');
}
await test('G14-5 CLI consent box refers to the subscription, credits and no-switch guidance', options, async (tc) => {
  const m = await page();
  try {
    const { d, ack } = await openDraft();
    const group = ack.closest('fieldset');
    const expected = ['notice.subscription', 'notice.credits', 'notice.no_switch'].map(a);
    const visible = expected.filter(s => group.textContent.includes(s)).length;
    const label = ack.closest('label')?.textContent || '';
    const linked = description(ack);
    const count = expected.filter(s => linked.includes(s) || label.includes(s)).length;
    const radio = d.querySelector('[data-fkey="dlg-ptype-opt:claude_cli"]');
    assert.ok(description(radio).includes(a('add.cli_desc')), 'positive IDREF to the actual CLI option hint');
    assert.ok(label.includes(a('notice.ack')) && group.querySelector('legend').textContent === a('notice.title'));
    assert.equal(visible, 3, 'the written paragraphs exist');
    tc.diagnostic(`visible=${visible}/3, linked=${count}/3, native checkbox label=true, fieldset legend=true, option hint linked=true`);
    assert.equal(count, 3, 'critical guidance is reachable from the consent control or its described group');
  } finally { m.end(); }
});

// r7 DOM has no native summary activation; start from the state a keyboard
// toggle produces. The production refresh/rebuild and focus calls are real JS.
function openDetails(d) { d.setAttribute('open', ''); d.open = true; d.dispatchEvent(event('toggle', { bubbles: false })); }
const isOpen = (d) => !!(d.open || d.hasAttribute('open'));
await test('G14-10 redraw preserves open CLI role details and the focused summary', options, async (tc) => {
  const m = await page();
  const row = () => m.root.querySelector('.rl-row[data-role="translate"]');
  try {
    const batch = row().querySelector('.rl-batch');
    openDetails(batch); fk('set:role:translate:batch').focus(); await m.redraw();
    assert.ok(!batch.isConnected && isOpen(row().querySelector('.rl-batch')), 'native batch details restored after a real row rebuild');
    assert.ok(doc.activeElement === fk('set:role:translate:batch'), 'the keyed batch input regains focus');
    const help = row().querySelector('.ccli-role-help'), summary = help.querySelector('summary');
    assert.ok(summary.textContent === a('row.models') && !isOpen(help));
    openDetails(help); summary.focus();
    assert.ok(isOpen(help) && doc.activeElement === summary, 'open and focused before the settings update');
    await m.redraw();
    const replacement = row().querySelector('.ccli-role-help');
    assert.ok(!help.isConnected && replacement.isConnected, 'the settings refresh actually replaced the role help');
    const open = isOpen(replacement), focused = doc.activeElement === replacement.querySelector('summary');
    tc.diagnostic(`batch control open/focus=true/true; help open/focus=${open}/${focused}; active=${active()}`);
    assert.ok(open && focused, 'an unrelated settings update must preserve both disclosure state and keyboard reading position');
  } finally { m.end(); }
});
