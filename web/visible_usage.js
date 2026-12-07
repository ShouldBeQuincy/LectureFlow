// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
import { pageVisible } from './api.js';

// Keep just the provider IDs whose local views changed. A timer set in the
// foreground must not sample after hiding; two show signals flush only once.
export function visibleUsageBatch(delay, deliver) {
  const pending = new Set();
  let timer = 0;
  function flush() {
    timer = 0;
    if (!pending.size || !pageVisible()) return;
    const ids = [...pending];
    pending.clear();
    deliver(ids);
  }
  function visibility() {
    if (!pageVisible()) {
      clearTimeout(timer);
      timer = 0;
    } else if (pending.size && !timer) {
      if (delay) timer = setTimeout(flush, delay);
      else flush();
    }
  }
  document.addEventListener('visibilitychange', visibility);
  window.addEventListener('lectureflow:window-visibility', visibility);
  return {
    add(id) { pending.add(id); visibility(); },
    stop() {
      document.removeEventListener('visibilitychange', visibility);
      window.removeEventListener('lectureflow:window-visibility', visibility);
      clearTimeout(timer);
      pending.clear();
    },
  };
}
