// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
// The settings page supplies both focus destinations. The shared reack button
// consuming waitOpts is covered separately with the shared wait actions.
import { readFile } from 'node:fs/promises';
import test from 'node:test';
process.argv[2] ||= new URL('../', import.meta.url).href;
const { assert, base, body, doc, dialogs, El, event, fk, net, sent, told, until } = await import('./r7_dom.mjs');
const { setLocale } = await import('../i18n.js');
const { mountSettings } = await import('../view_settings.js');
await setLocale('en');
const fixture = (name) => readFile(new URL(`../testdata/api/${name}.json`, base), 'utf8').then(JSON.parse);
const [seed, ex] = await Promise.all(['v11_settings', 'oai_examples'].map(fixture));
El.prototype.scrollIntoView ??= function () {};
const id = 'fixture-focus', editKey = `set:prov:${id}:edit`;
const wait = { waiting_for: 'plan_limit', reason: 'plan_limit' };
const ok = (body) => ({ status: 200, body });

for (const mode of ['row-keyboard', 'waitOpts-keyboard', 'row-moved', 'row-pointer']) {
  test(`G14-7 settings focus target: ${mode}`, async (tc) => {
    const waitOpts = mode.startsWith('waitOpts');
    const signed = { ...structuredClone(ex.providers.codex), id, name: 'Fixture ready', used_by_roles: [] };
    const locked = { ...structuredClone(ex.codex_providers.reack), id, name: 'Fixture locked' };
    const live = structuredClone(seed);
    live.providers = [waitOpts ? { ...signed, wait } : locked];
    live.experimental = { codex_compat: { ...ex.experimental.codex_compat, acked: waitOpts } };
    const start = sent.length;
    net.answer = (method, path) => {
      assert.equal(method, 'GET', 'a settings redraw or a cancellation does not write');
      if (path === '/api/settings') return ok(live);
      if (path === '/api/provider-types') return ok(ex.provider_types);
      if (path === '/api/onboarding') return ok({ done: true, step: 'done', data: {} });
      if (path === `/api/providers/${id}/account`) return ok({ auth: signed.auth, plan_usage: { available: false } });
      return { status: 404, body: {} };
    };
    const root = new El('main'); body.append(root);
    const view = mountSettings(root, { resources: () => null, system: () => null, subscribe: () => () => {} }, null);
    tc.after(() => {
      for (const d of dialogs.filter(d => d.open).reverse()) d.dispatchEvent(event('cancel', { cancelable: false }));
      view.destroy(); root.remove(); body.focus(); told();
    });
    // The existing resume control already consumes waitOpts.fnext. It observes
    // the CU boundary without requiring the shared reack change to be installed.
    const key = `set:prov:${id}:${waitOpts ? 'wait:resume' : 'enable'}`;
    await until(() => fk(key), 'the initial action');
    const opener = fk(key);
    if (mode === 'row-pointer') {
      const matches = opener.matches.bind(opener);
      opener.matches = (q) => q === ':focus-visible' ? false : matches(q);
    }
    opener.focus();
    if (!waitOpts) {
      opener.click();
      fk('sub:risk:cancel').click();
      await until(() => doc.activeElement === opener && !fk('sub:risk:cancel'), 'cancel returns to the original control');
    }
    if (mode === 'row-moved') fk('set:prov:add').focus();
    live.providers = [signed]; live.experimental.codex_compat.acked = true;
    await view.refresh();
    await until(() => !fk(key) && !!fk(editKey), 'the updated provider row');
    assert.ok(!opener.isConnected && sent.slice(start).every((r) => r.startsWith('GET ')));
    if (mode === 'row-moved') assert.ok(doc.activeElement === fk('set:prov:add'), 'do not override a deliberate move');
    else if (mode === 'row-pointer') assert.ok(doc.activeElement !== fk(editKey), 'the fallback is for keyboard use');
    else {
      assert.equal(opener.dataset.fnext, editKey, 'the form supplies this row’s surviving edit action');
      assert.ok(doc.activeElement === fk(editKey) && fk(editKey).isConnected, 'restore keyboard focus in the same row');
    }
  });
}
