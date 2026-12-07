// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

import assert from 'node:assert/strict';
import test from 'node:test';
import { createProviderCreditAttemptStore } from '../provider_credit_attempt_store.js';

class MemoryStorage {
  entries = new Map();
  writes = 0;
  removals = 0;
  fail = '';
  replacement = undefined;

  getItem(key) {
    if (this.fail === 'read' || (this.fail === 'readback' && this.writes > 0)) throw new Error('read failed');
    return this.entries.get(key) ?? null;
  }

  setItem(key, value) {
    this.writes++;
    if (this.fail === 'write') throw new Error('write failed');
    if (this.fail === 'ignore') return;
    this.entries.set(key, this.replacement ?? value);
  }

  removeItem(key) {
    this.removals++;
    if (this.fail === 'clear') throw new Error('clear failed');
    this.entries.delete(key);
  }
}

const first = {
  redeem_request_id: '00000000-0000-4000-8000-000000000001',
  credit_id: 'credit:01',
  account_binding: 'opaque/A+b=',
};
const secondID = '00000000-0000-4000-8000-000000000002';
const record = { version: 1, ...first };
const provider = 'provider-1';

function setup() {
  const storage = new MemoryStorage();
  return { storage, store: createProviderCreditAttemptStore(storage) };
}

test('a fresh module recovers only the four persisted fields and matches without writing', async () => {
  const { storage, store } = setup();
  assert.deepEqual(store.lookup(provider), { status: 'absent' });
  const selection = { ...first, name: 'display', account: 'example', token: 'test', credits: [], body: 'sample' };
  assert.deepEqual(store.retain(provider, selection), { status: 'stored', record });
  const [[key, raw]] = storage.entries;
  assert.ok(key.endsWith(provider));
  assert.deepEqual(JSON.parse(raw), record);
  assert.equal(storage.entries.size, 1);

  const fresh = await import('../provider_credit_attempt_store.js?reload');
  const restored = fresh.createProviderCreditAttemptStore(storage);
  assert.deepEqual(restored.lookup(provider), { status: 'pending', record });
  assert.deepEqual(restored.retain(provider, first), { status: 'matched', record });
  assert.equal(storage.writes, 1);
});

test('providers keep separate attempts even when the confirmation UUID is identical', () => {
  const { store } = setup();
  const other = { ...first, credit_id: 'credit:02', account_binding: 'opaque/B' };
  store.retain(provider, first);
  assert.equal(store.lookup('provider-2').status, 'absent');
  assert.equal(store.retain('provider-2', other).status, 'stored');
  assert.deepEqual(store.clear('provider-2', first.redeem_request_id), { status: 'cleared' });
  assert.deepEqual(store.lookup(provider), { status: 'pending', record });
  assert.deepEqual(store.lookup('provider-2'), { status: 'absent' });
});

test('a changed UUID, credit or account binding cannot replace the original attempt', () => {
  const { storage, store } = setup();
  store.retain(provider, first);
  for (const change of [{ redeem_request_id: secondID }, { credit_id: 'credit:02' }, { account_binding: 'opaque/B' }]) {
    assert.deepEqual(store.retain(provider, { ...first, ...change }), { status: 'conflict', record });
  }
  assert.equal(storage.writes, 1);
  assert.deepEqual(store.lookup(provider), { status: 'pending', record });
});

test('a mismatched UUID cannot clear a record and a repeated clear reports absence', () => {
  const { storage, store } = setup();
  store.retain(provider, first);
  assert.deepEqual(store.clear(provider, secondID), { status: 'conflict', record });
  assert.equal(storage.removals, 0);
  assert.deepEqual(store.clear(provider, first.redeem_request_id), { status: 'cleared' });
  assert.deepEqual(store.clear(provider, first.redeem_request_id), { status: 'absent' });
  assert.equal(storage.removals, 1);
});

test('corrupt or unsupported data survives lookup, retain and clear byte for byte', () => {
  const { storage, store } = setup();
  store.retain(provider, first);
  const [key] = storage.entries.keys();
  for (const raw of ['', '{', 'null', '[]', JSON.stringify(first), JSON.stringify({ ...record, version: 2 }),
    JSON.stringify({ ...record, redeem_request_id: 'invalid' }), JSON.stringify({ ...record, credit_id: {} }),
    JSON.stringify({ ...record, account_binding: ' ' }), JSON.stringify({ ...record, name: 'extra' })]) {
    storage.entries.set(key, raw);
    assert.deepEqual(store.lookup(provider), { status: 'corrupt' });
    assert.deepEqual(store.retain(provider, first), { status: 'corrupt' });
    assert.deepEqual(store.clear(provider, first.redeem_request_id), { status: 'corrupt' });
    assert.equal(storage.getItem(key), raw);
  }
  assert.equal(storage.writes, 1);
  assert.equal(storage.removals, 0);
});

test('unavailable storage and failed reads block both mutations', () => {
  const { storage, store } = setup();
  store.retain(provider, first);
  storage.fail = 'read';
  for (const blocked of [store, createProviderCreditAttemptStore(null)]) {
    const failure = { status: 'unavailable', operation: 'read' };
    assert.deepEqual(blocked.lookup(provider), failure);
    assert.deepEqual(blocked.retain(provider, { ...first, redeem_request_id: secondID }), failure);
    assert.deepEqual(blocked.clear(provider, first.redeem_request_id), failure);
  }
  assert.equal(storage.writes, 1);
  assert.equal(storage.removals, 0);
  storage.fail = '';
  assert.deepEqual(store.lookup(provider), { status: 'pending', record });
});

test('write and clear failures name the failed operation and do not retry', () => {
  const { storage, store } = setup();
  storage.fail = 'write';
  assert.deepEqual(store.retain(provider, first), { status: 'unavailable', operation: 'write' });
  assert.equal(storage.writes, 1);
  assert.deepEqual(store.lookup(provider), { status: 'absent' });
  storage.fail = '';
  assert.equal(store.retain(provider, first).status, 'stored');
  storage.fail = 'clear';
  assert.deepEqual(store.clear(provider, first.redeem_request_id), { status: 'unavailable', operation: 'clear' });
  assert.equal(storage.removals, 1);
  assert.equal(store.retain(provider, { ...first, redeem_request_id: secondID }).status, 'conflict');
  assert.deepEqual(store.lookup(provider), { status: 'pending', record });
});

test('a silently ignored write cannot authorize redemption', () => {
  const { storage, store } = setup();
  storage.fail = 'ignore';
  assert.deepEqual(store.retain(provider, first), { status: 'unavailable', operation: 'write' });
  assert.equal(storage.entries.size, 0);
  assert.equal(storage.writes, 1);
  assert.equal(storage.removals, 0);
});

test('a read error after writing keeps the pending attempt for a later explicit lookup', () => {
  const { storage, store } = setup();
  storage.fail = 'readback';
  assert.deepEqual(store.retain(provider, first), { status: 'unavailable', operation: 'read' });
  storage.fail = '';
  assert.deepEqual(store.lookup(provider), { status: 'pending', record });
  assert.equal(storage.writes, 1);
  assert.equal(storage.removals, 0);
});

test('corrupt data read back after writing is preserved', () => {
  const { storage, store } = setup();
  storage.replacement = '{';
  assert.deepEqual(store.retain(provider, first), { status: 'corrupt' });
  assert.deepEqual([...storage.entries.values()], ['{']);
  assert.equal(storage.writes, 1);
  assert.equal(storage.removals, 0);
});

test('readback must match each of the UUID, credit and original account binding', () => {
  for (const change of [{ redeem_request_id: secondID }, { credit_id: 'credit:02' }, { account_binding: 'opaque/B' }]) {
    const { storage, store } = setup();
    const other = { ...record, ...change };
    storage.replacement = JSON.stringify(other);
    assert.deepEqual(store.retain(provider, first), { status: 'conflict', record: other });
    assert.deepEqual([...storage.entries.values()], [JSON.stringify(other)]);
    assert.equal(storage.writes, 1);
    assert.equal(storage.removals, 0);
  }
});

test('invalid arguments leave the stored selection intact', () => {
  const { storage, store } = setup();
  store.retain(provider, first);
  for (const selection of [null, {}, { ...first, redeem_request_id: 'invalid' }, { ...first, credit_id: '' },
    { ...first, credit_id: {} }, { ...first, account_binding: null }]) {
    assert.deepEqual(store.retain(provider, selection), { status: 'invalid' });
  }
  assert.deepEqual(store.retain('', first), { status: 'invalid' });
  assert.deepEqual(store.clear(provider, null), { status: 'invalid' });
  assert.equal(storage.writes, 1);
  assert.equal(storage.removals, 0);
  assert.deepEqual(store.lookup(provider), { status: 'pending', record });
});
