// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

import (
	"os/exec"
	"testing"
)

func TestClaudeCLIBillingDisclosure(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for the CLI billing disclosure checks")
	}
	if out, err := runNode(t, node, "provider_anthropic_billing_test.mjs"); err != nil {
		t.Fatalf("CLI billing disclosure: %v\n%s", err, out)
	}
}
