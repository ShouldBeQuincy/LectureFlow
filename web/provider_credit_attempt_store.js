// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

const prefix = 'lectureflow.providerCreditAttempt.';
const version = 1;
const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const creditID = /^[A-Za-z0-9._:-]{1,128}$/; // internal/codexusage.validID

function validUUID(value) {
  return typeof value === 'string' && uuid.test(value);
}

function validSelection(value) {
  return validUUID(value.redeem_request_id) &&
    typeof value.credit_id === 'string' && creditID.test(value.credit_id) &&
    typeof value.account_binding === 'string' && value.account_binding.trim() !== '';
}

/** Inject the tab's sessionStorage, or omit it to use the browser's. No I/O on import. */
export function createProviderCreditAttemptStore(storage) {
  if (storage === undefined) {
    try {
      storage = globalThis.sessionStorage;
    } catch {
      // Accessing the browser property itself can throw when storage is disabled.
      storage = null;
    }
  }

  function lookup(providerID) {
    if (typeof providerID !== 'string' || providerID.trim() === '') return { status: 'invalid' };
    let raw;
    try {
      raw = storage.getItem(prefix + providerID);
    } catch {
      return { status: 'unavailable', operation: 'read' };
    }
    if (raw === null) return { status: 'absent' };
    try {
      const record = JSON.parse(raw);
      if (record?.version === version && Object.keys(record).length === 4 && validSelection(record)) {
        return { status: 'pending', record };
      }
    } catch {
      // Leave unreadable and unknown-version records in place for the caller.
    }
    return { status: 'corrupt' };
  }

  function retain(providerID, selection) {
    if (!selection) return { status: 'invalid' };
    const { redeem_request_id, credit_id, account_binding } = selection;
    const record = { version, redeem_request_id, credit_id, account_binding };
    if (!validSelection(record)) return { status: 'invalid' };

    let current = lookup(providerID);
    let success = 'matched';
    if (current.status === 'absent') {
      try {
        storage.setItem(prefix + providerID, JSON.stringify(record));
      } catch {
        return { status: 'unavailable', operation: 'write' };
      }
      // A silent write failure must block redemption just like a thrown write.
      current = lookup(providerID);
      if (current.status === 'absent') return { status: 'unavailable', operation: 'write' };
      success = 'stored';
    }
    if (current.status !== 'pending') return current;
    const observed = current.record;
    const matches = observed.redeem_request_id === redeem_request_id &&
      observed.credit_id === credit_id && observed.account_binding === account_binding;
    return { status: matches ? success : 'conflict', record: observed };
  }

  function clear(providerID, redeemRequestID) {
    if (!validUUID(redeemRequestID)) return { status: 'invalid' };
    const current = lookup(providerID);
    if (current.status !== 'pending') return current;
    if (current.record.redeem_request_id !== redeemRequestID) return { status: 'conflict', record: current.record };
    try {
      storage.removeItem(prefix + providerID);
    } catch {
      return { status: 'unavailable', operation: 'clear' };
    }
    return { status: 'cleared' };
  }

  return { lookup, retain, clear };
}
