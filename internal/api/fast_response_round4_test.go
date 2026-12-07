// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"lectureflow/internal/model"
)

func TestFastResponseRound4RoleViewAndManualRetry(t *testing.T) {
	e := newEnv(t)
	pid, name := "deepseek", "deepseek-chat"
	// A stored value must be returned even when today's catalog cannot offer it.
	if err := e.st.UpsertRoleSetting(context.Background(), model.RoleSetting{
		Role: model.RoleChapters, ProviderID: &pid, Model: &name,
		Params: `{"fast_response":true}`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.set.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	var sv Settings
	e.call("GET", "/api/settings", nil, http.StatusOK, &sv)
	if got := roleOf(sv, model.RoleChapters); !got.FastResponse {
		t.Fatalf("role view dropped the stored fast_response: %+v", got)
	}
	manual, err := manualTarget(model.StageRepair, model.ActionRetry, ModelChoiceRequest{
		ModelChoice: model.ModelChoiceManual,
		Manual:      &ManualModel{ProviderID: pid, Model: name, FastResponse: true},
	})
	if err != nil || manual == nil || !manual.FastResponse {
		t.Fatalf("retry manual lost fast_response: %+v, %v", manual, err)
	}
	if got := llmLabel("DeepSeek", name, model.RoleParams{FastResponse: true}); !strings.Contains(got, "快速回应") {
		t.Fatalf("snapshot label omitted fast response: %q", got)
	}
}
