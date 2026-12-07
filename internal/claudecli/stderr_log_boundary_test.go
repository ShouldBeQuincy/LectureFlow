// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

import (
	"errors"
	"strings"
	"testing"
)

func TestCLICrashStderrRedactionBoundary(t *testing.T) {
	const fieldValue = "LF_FIXTURE_FIELD_VALUE"
	const homePath = "C:/Users/lf-fixture-person/tools/claude.exe"
	const freeText = "LF_FIXTURE_STDERR_BODY"
	const installPath = "C:/lf-fixture/offline-tools/claude.exe"
	stderr := "token=" + fieldValue + " " + homePath + "\n" + freeText + " " + installPath

	// Exercise the real no-result formatter without starting a process. The
	// typed error is the input to the request and service log writers.
	err := noResult(errors.New("fixture wait failure"), stderr, 0, MinVersion, nil)
	var crash *Error
	if !errors.As(err, &crash) || crash.Kind != KindCrashed || crash.CLIVersion != MinVersion {
		t.Fatal("missing classified crash metadata")
	}
	if strings.Contains(crash.Detail, fieldValue) || strings.Contains(crash.Detail, homePath) {
		t.Error("the crash detail retained a marked value from a recognized redaction pattern")
	}
	// Private detail may be sanitized here or later at the log boundary.
	// Report only presence so that the test output itself remains content-free.
	t.Logf("classified detail contains free text=%t, complete install path=%t",
		strings.Contains(crash.Detail, freeText), strings.Contains(crash.Detail, installPath))
}
