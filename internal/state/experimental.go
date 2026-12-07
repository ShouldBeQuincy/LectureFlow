// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package state

// The risk confirmation of Experimental provider types as RoleConfigured
// reads it (R104 S4): through the transaction it is given, with the rules
// of internal/settings (experimental.go; state does not import settings).
// TestExperimentalAckSameAsSettings keeps the two the same: the kv key, the
// record's validity and the current notice text version.

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"lectureflow/internal/db"
)

// experimentalTextVersion mirrors settings.ExperimentalTextVersion: a
// stored confirmation counts only for this version of the notice or a
// later one.
const experimentalTextVersion = 2

// kvExperimentalAckPrefix mirrors settings.KVExperimentalAckPrefix: the
// confirmation of type t is kv kvExperimentalAckPrefix + t + ".ack".
const kvExperimentalAckPrefix = "experimental."

// experimentalAcked reports whether st holds a confirmation of the current
// risk notice of provider type ptype: {"at": RFC3339, "text_version": n}
// with n >= 1 and n >= experimentalTextVersion. Anything else (none, an
// empty value, an invalid record, an older text) is no confirmation.
func experimentalAcked(ctx context.Context, st db.Store, ptype string) (bool, error) {
	v, ok, err := st.GetKV(ctx, kvExperimentalAckPrefix+ptype+".ack")
	if err != nil || !ok || strings.TrimSpace(v) == "" {
		return false, err
	}
	var r struct {
		At          string `json:"at"`
		TextVersion int    `json:"text_version"`
	}
	if err := json.Unmarshal([]byte(v), &r); err != nil || r.TextVersion < 1 {
		return false, nil
	}
	if _, err := time.Parse(time.RFC3339, r.At); err != nil {
		return false, nil
	}
	return r.TextVersion >= experimentalTextVersion, nil
}
