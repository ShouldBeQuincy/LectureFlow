// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
import { h, confirmDialog } from './dom.js';
import { t } from './i18n.js';
import { riskOf } from './provider_rules.js';

export async function confirmRiskModel(p, model) {
  const kind = riskOf(p, model);
  if (!kind) return true;
  const prefix = `model_risk.${kind}.`;
  const paragraphs = kind === 'mythos' ? ['p1', 'p2', 'p3'] : ['p1', 'p2'];
  return confirmDialog({
    title: t(prefix + 'title'),
    body: h('div', { class: 'model-risk-body' }, paragraphs.map((key) => h('p', { class: 'dlg-msg' }, t(prefix + key)))),
    cancelText: t(prefix + 'cancel'), okText: t(prefix + 'ok'), focusCancel: true,
  });
}
