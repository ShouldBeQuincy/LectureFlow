// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package remote

import (
	"encoding/json"
	"strings"
	"testing"
)

// CardJob.WaitingFor (v3.3.x): "waiting_for" while the lecture waits for
// the device to be assigned, absent otherwise (the card's bytes stay as
// they were).
func TestCardJobWaitingFor(t *testing.T) {
	b, _ := json.Marshal(CardJob{LectureID: "lec", JobID: "job", Stage: "wait", WaitingFor: "remote_captcha"})
	if !strings.Contains(string(b), `"waiting_for":"remote_captcha"`) {
		t.Errorf("JSON %s", b)
	}
	b, _ = json.Marshal(CardJob{LectureID: "lec", JobID: "job", Stage: "upload"})
	if strings.Contains(string(b), "waiting_for") {
		t.Errorf("JSON without a wait %s", b)
	}
}
