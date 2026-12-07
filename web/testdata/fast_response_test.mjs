// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
import assert from 'node:assert/strict';
import { fastResponseInfo } from '../provider_rules.js';

const p = { capabilities: { fast_response: true }, catalog: [
  { id: 'one', service_tiers: [{ id: 'priority', description: '1.5x speed, increased usage' }] },
  { id: 'two', service_tiers: [{ id: 'priority', description: '2x speed, increased usage' }] },
  { id: 'bad', service_tiers: [{ id: 'priority', description: 'speed varies' }] },
  { id: 'other', service_tiers: [{ id: 'ultrafast', description: '5x speed' }] },
  { id: 'empty', service_tiers: [] },
  { id: 'old' },
] };
assert.deepEqual(fastResponseInfo(p, 'one'), { available: true, reason: '', speed: '1.5' });
assert.deepEqual(fastResponseInfo(p, 'two'), { available: true, reason: '', speed: '2' });
assert.deepEqual(fastResponseInfo(p, 'bad'), { available: true, reason: '', speed: '' });
for (const name of ['other', 'empty', 'old', 'manual']) assert.equal(fastResponseInfo(p, name).available, false);
assert.equal(fastResponseInfo({ ...p, capabilities: { fast_response: false } }, 'one').available, false);
