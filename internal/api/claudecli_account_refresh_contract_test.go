// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"lectureflow/internal/llm"
	"lectureflow/internal/planusage"
)

// An active usage query is unavailable on a passive-only provider before
// its first sign-in check too; the later signed-in case is a control.
func TestClaudeCLIFirstAccountRefreshCode(t *testing.T) {
	u := planusage.New(planusage.Options{}) // no upstream, no active source
	t.Cleanup(u.Close)
	e, wire := newCLIEnv(t, func(s *Server) { s.usage = u })
	p := e.cliProvider("refresh-marker")
	routes := e.srv.routes()
	for _, phase := range []string{"first", "signed-in"} {
		t.Run(phase, func(t *testing.T) {
			if phase == "signed-in" {
				wire.set(p.ID, llm.CLIAuthInfo{State: llm.CLIAuthSignedIn, Path: testCLIPath, Version: testCLIVersion})
			}
			_, before, _, _ := wire.counts()
			response := httptest.NewRecorder()
			routes.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/providers/"+p.ID+"/account/refresh", nil))
			var result ErrorBody
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			_, after, _, _ := wire.counts()
			t.Logf("HTTP %d code=%q; fake CLI checks %d -> %d", response.Code, result.Error.Code, before, after)
			if response.Code != http.StatusConflict || result.Error.Code != "provider.capability_unavailable" || after != before {
				t.Error("want HTTP 409 provider.capability_unavailable and no new CLI check")
			}
		})
	}
}
