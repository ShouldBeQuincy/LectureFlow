// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"net/http"
	"testing"

	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

// Review of batch a1 (A05): the mock refuses allow_paid_overage for a type
// that cannot detect paid overage with the real server's code and field.
func TestMockOverageRefusalNamesTheField(t *testing.T) {
	noLatency(t)
	srv := testServer(t)
	u := func(path, q string) string { return srv.URL + path + "?mock=" + q }
	info := wantCode(t, "PATCH", u("/api/providers/"+oaiChatGPT, "oai_none"), map[string]any{"allow_paid_overage": true},
		http.StatusBadRequest, settings.CodeProviderFieldUnsupported)
	if info.Params["field"] != "allow_paid_overage" {
		t.Fatalf("params: %+v", info.Params)
	}
	info = wantCode(t, "POST", u("/api/providers", "oai_none"), map[string]any{"name": "X", "type": model.ProviderChatGPTPlan, "allow_paid_overage": true},
		http.StatusBadRequest, settings.CodeProviderFieldUnsupported)
	if info.Params["field"] != "allow_paid_overage" {
		t.Fatalf("create params: %+v", info.Params)
	}
}
