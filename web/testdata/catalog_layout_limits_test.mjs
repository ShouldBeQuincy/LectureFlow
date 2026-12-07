// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';

const dir = new URL('../i18n/', import.meta.url);
const load = async url => JSON.parse(await readFile(url, 'utf8'));
const context = await load(new URL('context.json', dir));
const exceptions = await load(new URL('./catalog_length_exceptions.json', import.meta.url));

function displayLength(text) {
  return Array.from(text.replace(/\{\w+(?::\w+)?\}/g, '0000').replace(/\p{Mn}/gu, '')).length;
}

assert.equal(displayLength('😀e\u0301{name:lc}{n}'), 10);
for (const locale of ['zh-CN', 'en', 'zh-TW', 'yue-Hant-HK', 'ru', 'hi']) {
  const catalog = await load(new URL(locale + '.json', dir));
  for (const [key, value] of Object.entries(catalog)) {
    const max = context[key]?.max;
    if (typeof max !== 'number') continue;
    const forms = typeof value === 'string' ? [value] : Object.values(value);
    const length = Math.max(...forms.map(displayLength));
    const limit = exceptions[locale]?.[key] ?? max;
    assert.ok(length <= limit, locale + ' ' + key + ': ' + length + ' exceeds ' + limit);
  }
}
console.log('catalog layout limits: ok');
