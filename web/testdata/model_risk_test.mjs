// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
import assert from 'node:assert/strict';
import { modelRisk, riskOf, sortRiskModels, firstOrdinaryModel, formatCreditsBalance } from '../provider_rules.js';
import { safePresetModel } from '../safe_preset_model.js';

for (const [id, specialty, want] of [
  ['gpt-DAYBREAK-blue', '', 'daybreak'], ['ordinary-id', 'CYBER', 'daybreak'],
  ['claude-MYTHOS-5-2', '', 'mythos'], ['mythos', '', 'mythos'],
  ['gpt-6-luna', '', ''], ['claude-opus-5-5', '', ''],
  ['someday', '', ''], ['mythology', '', ''],
]) assert.equal(modelRisk(id, { model_specialty: specialty }), want);
const p = { catalog: [{ id: 'special', model_specialty: 'cyber' }] };
assert.equal(riskOf(p, 'special'), 'daybreak');
assert.deepEqual(sortRiskModels(['special', 'MYTHOS', 'gpt-6-luna', 'DAYBREAK', 'claude-opus-5-5'], p), ['gpt-6-luna', 'claude-opus-5-5', 'special', 'MYTHOS', 'DAYBREAK']);
assert.equal(firstOrdinaryModel(['special', 'mythos'], p), '');
assert.equal(safePresetModel({ ...p, models: ['special', 'mythos', 'gpt-6-luna'] }, 'special'), 'gpt-6-luna');
assert.equal(safePresetModel({ ...p, models: ['special', 'mythos'] }, 'special'), '');
assert.equal(safePresetModel({ ...p, models: ['special', 'mythos', 'gpt-6-luna'] }, 'gpt-6-luna'), 'gpt-6-luna');
for (const [input, want] of [['1650.0000000000', '1650'], ['12.5000000000', '12.5'], ['0.0000010000', '0.000001'], ['unknown', 'unknown'], ['1e3', '1e3']]) {
  assert.equal(formatCreditsBalance(input), want);
}
