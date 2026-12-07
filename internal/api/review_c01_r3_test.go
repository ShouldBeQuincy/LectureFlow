// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// Independent review of C01, round 3: the import hands the reviewed list to
// the staging copy (the check between POST /api/app/import and the snapshot;
// mutant N22 of round 2). A failing test here is a review finding.

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"lectureflow/internal/relocate"
)

func TestReviewC01R3ImportPassesReviewedToStaging(t *testing.T) {
	e := newDDEnv(t)
	src := devDataDir(t)
	e.pick(src)
	res, body := e.req("POST", "/api/app/import-preview", map[string]string{"path": src})
	var preview struct {
		Review       string                      `json:"review"`
		Destinations relocate.ImportDestinations `json:"destinations"`
	}
	if res.StatusCode != http.StatusOK || json.Unmarshal(body, &preview) != nil || preview.Review == "" {
		t.Fatalf("preview: %d %s", res.StatusCode, body)
	}
	var mu sync.Mutex
	var got *relocate.ImportDestinations
	run := e.srv.dataDirRun()
	run.mu.Lock()
	inner := run.stage
	run.stage = func(ctx context.Context, o relocate.ImportOptions) error {
		mu.Lock()
		got = o.Reviewed
		mu.Unlock()
		return inner(ctx, o)
	}
	run.mu.Unlock()
	res, body = e.req("POST", "/api/app/import", map[string]string{"path": src, "review": preview.Review})
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("import: %d %s", res.StatusCode, body)
	}
	e.waitRun()
	mu.Lock()
	defer mu.Unlock()
	if got == nil {
		t.Fatal("the import stages without the reviewed list: a change of the source between the POST's check and the copy is not caught")
	}
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(preview.Destinations)
	if string(a) != string(b) {
		t.Errorf("the staging copy is checked against another list than the one shown:\n%s\n%s", a, b)
	}
}
