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

// v3.4.1: an API-key provider whose view allows it (OpenAI's own API,
// model.Provider.FastResponseFor) offers it for every model without a
// catalog; a relay's view (the type's row) does not.
const api = { type: 'openai', base_url: 'https://api.openai.com/v1', capabilities: { auth: 'api_key', fast_response: true } };
for (const name of ['gpt-6.2-sol', 'manual']) assert.deepEqual(fastResponseInfo(api, name), { available: true, reason: '', speed: '', api: true });
assert.equal(fastResponseInfo({ type: 'openai', base_url: 'https://relay.example.com/v1' }, 'gpt-6.2-sol').available, false);
assert.equal(fastResponseInfo({ ...api, capabilities: { auth: 'api_key', fast_response: false } }, 'gpt-6.2-sol').available, false);
