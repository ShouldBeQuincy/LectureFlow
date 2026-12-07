// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
//
// oai-step5: what "临时指定" of the retry dialog offers on a subscription
// provider (retry_model.js manualCaps, manualEffort) and the capability
// rules of provider_rules.js it rests on (capsOf, effortChoices,
// effortToSend). No DOM: retry_model.js imports provider_rules.js only.
// web/oai_settings_test.go (TestRetryEffort) starts it.

import assert from 'node:assert/strict';
import { manualCaps, manualEffort } from '../retry_model.js';
import { capsOf, signsIn, effortChoices, effortToSend, catalogLabel, limitsPrefill, sortRiskModels, DEEPSEEK_LIMITS, DEFAULT_LIMITS, ANTHROPIC_LIMITS } from '../provider_rules.js';

assert.deepEqual(
  sortRiskModels(['gpt-daybreak-blue', 'gpt-a', 'gpt-mythos', 'gpt-b'], { catalog: [] }),
  ['gpt-a', 'gpt-b', 'gpt-daybreak-blue', 'gpt-mythos'],
  'settings model dropdown keeps ordinary models before risk models',
);

const catalog = [
  { id: 'm-a', display_name: 'Model A', effort_levels: ['low', 'medium', 'high'], default_effort: 'medium' },
  { id: 'm-b', effort_levels: [] },
];
const codex = { id: 'cx', type: 'codex_compat', capabilities: { auth: 'oauth_codex', effort: 'per_model', max_output_tokens: false, temperature: false, batch: true }, catalog };
const plan = { id: 'cp', type: 'chatgpt_plan', capabilities: { auth: 'oauth_siwc', effort: 'unverified', max_output_tokens: false, temperature: false, batch: true }, catalog };
const ds = { id: 'ds', type: 'openai', base_url: 'https://api.deepseek.com' };

// an API-key view carries no capabilities: as before (no effort, an output limit)
{
  const c = capsOf(ds);
  assert.equal(c.auth, 'api_key');
  assert.equal(c.temperature, true);
  assert.equal(c.max_output_tokens, true);
  assert.equal(signsIn(c), false);
  assert.deepEqual(manualCaps(ds, 'deepseek-chat'), { effort: 'none', levels: [], def: '', maxTokens: true });
  assert.equal(manualEffort(ds, 'deepseek-chat', 'high'), '', 'no effort sent to an API-key provider');
  // the listed types decide where the view says nothing
  assert.equal(capsOf({ type: 'openai' }, { openai: { capabilities: { auth: 'api_key', temperature: false } } }).temperature, false);
  assert.equal(capsOf(null).auth, 'api_key');
}

// the effort per model: the catalog's levels, the default it names
{
  assert.deepEqual(manualCaps(codex, 'm-a'), { effort: 'per_model', levels: ['low', 'medium', 'high'], def: 'medium', maxTokens: false });
  assert.deepEqual(manualCaps(codex, ' m-a '), { effort: 'per_model', levels: ['low', 'medium', 'high'], def: 'medium', maxTokens: false }, 'the model name trimmed');
  assert.deepEqual(manualCaps(codex, 'm-b'), { effort: 'per_model', levels: [], def: '', maxTokens: false });
  assert.deepEqual(manualCaps(codex, 'unknown'), { effort: 'per_model', levels: [], def: '', maxTokens: false }, 'a model not in the catalog: the default only');
  assert.equal(manualEffort(codex, 'm-a', 'high'), 'high');
  assert.equal(manualEffort(codex, 'm-a', 'xhigh'), '', 'a level the model does not offer is not sent');
  assert.equal(manualEffort(codex, 'm-a', ''), '', "the model's default: left out");
  assert.equal(manualEffort(codex, 'm-a', '  '), '');
}

// not verified: the model's default only, nothing sent
{
  assert.deepEqual(manualCaps(plan, 'm-a'), { effort: 'unverified', levels: [], def: '', maxTokens: false });
  assert.equal(manualEffort(plan, 'm-a', 'high'), '');
  assert.equal(manualCaps(null, 'x').effort, 'none');
}

// effortChoices: the saved model's levels from the role when the catalog has none
{
  assert.deepEqual(effortChoices({ catalog: [] }, 'm', ['low', 'high'], 'm'), { levels: ['low', 'high'], def: '' });
  assert.deepEqual(effortChoices({ catalog: [] }, 'other', ['low', 'high'], 'm'), { levels: [], def: '' }, 'another model: not its levels');
  assert.deepEqual(effortChoices(codex, 'm-a', ['x'], 'm-a'), { levels: ['low', 'medium', 'high'], def: 'medium' }, 'the catalog first');
  assert.equal(effortToSend({ effort: 'per_model' }, 'max', []), 'max', 'levels not known: the saved one stays');
  assert.equal(effortToSend({ effort: 'tiers4' }, 'high', ['high']), '');
}

// the catalog's names; the DeepSeek choice's limits
{
  assert.equal(catalogLabel(catalog[0]), 'Model A · m-a');
  assert.equal(catalogLabel(catalog[1]), 'm-b');
  assert.equal(catalogLabel({ id: 'x', display_name: 'x' }), 'x');
  assert.equal(limitsPrefill('openai', 'deepseek'), DEEPSEEK_LIMITS);
  assert.equal(limitsPrefill('openai'), DEFAULT_LIMITS, 'unchanged without a family');
  assert.equal(limitsPrefill('anthropic', 'anthropic'), ANTHROPIC_LIMITS);
}

console.log('retry effort checks: ok');
