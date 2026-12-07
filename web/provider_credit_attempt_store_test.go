// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

import (
	"os/exec"
	"testing"
)

func TestProviderCreditAttemptStore(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for the credit attempt store checks")
	}
	out, err := runNode(t, node, "provider_credit_attempt_store_test.mjs")
	if err != nil {
		t.Fatalf("provider_credit_attempt_store_test.mjs: %v\n%s", err, out)
	}
	t.Logf("%s", out)
}
