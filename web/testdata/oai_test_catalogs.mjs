// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
import { readFile } from 'node:fs/promises';

// Account UI checks can run before or after the translation parts land.
export function useTestCatalogs(base, parts) {
  const inner = globalThis.fetch;
  globalThis.fetch = async (url, init) => {
    const u = String(url);
    if (!u.startsWith('i18n/')) return inner(url, init);
    const cat = JSON.parse(await readFile(new URL(u, base), 'utf8'));
    const loc = u.slice('i18n/'.length).replace(/\.json$/, '');
    for (const part of parts) {
      try {
        Object.assign(cat, JSON.parse(await readFile(new URL(`i18n/_parts/${part}.${loc}.json`, base), 'utf8')));
      } catch (e) {
        if (e.code !== 'ENOENT') throw e;
      }
    }
    return { ok: true, status: 200, json: async () => cat, text: async () => JSON.stringify(cat) };
  };
}
