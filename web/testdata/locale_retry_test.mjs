// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
import assert from 'node:assert/strict';
import test from 'node:test';
import { readFile } from 'node:fs/promises';
import { setLocale, t } from '../i18n.js';
const root = new URL('../', import.meta.url);
test('reselecting a language after a transient catalog error recovers', async () => {
  globalThis.document = { documentElement: {} };
  globalThis.window = new EventTarget();
  const key = 'dashboard.import_start';
  for (const [code, failure] of [
    ['ru', () => { throw Error('fixture: service restarting'); }],
    ['hi', () => ({ ok: false })],
    ['zh-TW', () => ({ ok: true, json: async () => JSON.parse('{') })],
  ]) {
    let attempts = 0;
    globalThis.fetch = async url => {
      if (url.endsWith(code + '.json') && ++attempts === 1) return failure();
      return { ok: true, json: async () => JSON.parse(await readFile(new URL(url, root), 'utf8')) };
    };
    const catalog = JSON.parse(await readFile(new URL('i18n/' + code + '.json', root), 'utf8'));
    await setLocale(code);
    assert.equal(t(key), 'Start');
    await setLocale('en');
    await setLocale(code);
    assert.equal(t(key), catalog[key], code + ' reads=' + attempts);
    await setLocale('en');
    await setLocale(code);
    assert.equal(attempts, 2, 'a successful catalog stays cached');
  }
});
