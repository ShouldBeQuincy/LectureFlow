// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

import { api } from './api.js';
import { h, btn, preserveFocus, toast } from './dom.js';
import { t } from './i18n.js';

// The persistent import flag is separate from the stage waiting_for state.
// Show it beside jobs on course and lecture pages, as on the workbench.
export function mountImportPause(slot, alive) {
  let paused = false;
  let generation = 0;
  let starting = false;
  slot.hidden = true;
  const focusKey = 'import-pause:start';
  const render = () => {
    if (!paused && slot.contains(document.activeElement)) {
      // The main landmark stays mounted across page redraws and is focusable.
      const page = slot.closest('main');
      if (page) page.focus({ preventScroll: true });
      else document.activeElement.blur();
    }
    preserveFocus(() => {
      slot.hidden = !paused;
      if (!paused) {
        slot.replaceChildren();
        return;
      }
      // A disabled button cannot hold keyboard focus. The status takes its
      // place during the request, then gives focus back if the request fails.
      const label = h('strong', starting ? { tabindex: '-1', dataset: { fkey: focusKey } } : null, t('dashboard.import_paused'));
      const button = btn(t('dashboard.import_start'), {
        kind: 'primary', icon: 'play', disabled: starting, fkey: starting ? undefined : focusKey, onclick: start,
      });
      slot.replaceChildren(h('section', { class: 'card', role: 'status' }, h('div', { class: 'card-bd' }, label, button)));
    });
  };
  async function start() {
    if (starting) return;
    starting = true;
    if (alive()) render();
    try { await api.startImported(); paused = false; }
    catch (e) { if (e.code === 'data_import.not_paused') paused = false; else toast(e.message); }
    finally { generation++; starting = false; if (alive()) render(); }
  }
  const refresh = async () => {
    const request = ++generation;
    try {
      const v = await api.importPause();
      if (alive() && request === generation && !starting && typeof v?.paused === 'boolean' && paused !== v.paused) {
        paused = v.paused;
        render();
      }
    } catch {
      // Keep the last known status. The next refresh reads it again.
    }
  };
  refresh();
  return refresh;
}
