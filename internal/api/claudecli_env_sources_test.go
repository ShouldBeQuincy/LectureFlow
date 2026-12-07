// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"slices"
	"testing"

	"lectureflow/internal/claudecli"
)

func TestCLIAppKeyVarsCoverProviderEnvVars(t *testing.T) {
	check := func(name string) {
		t.Helper()
		if !slices.Contains(claudecli.AppKeyVars, name) {
			t.Errorf("provider key source %s is missing from CLI environment rules", name)
		}
	}
	for _, name := range providerEnvVars {
		check(name)
	}
	check("OPENAI_API_KEY")
}
