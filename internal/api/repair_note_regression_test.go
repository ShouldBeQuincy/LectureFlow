// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// Independent review evidence for A19 round 2 (2026-12-01): how the repair
// stage's rejection trace (exactly as repairStage.Run writes it when only
// rejections happened) reaches the UI. A failing case is a finding.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"lectureflow/internal/model"
)

func TestReviewR2RepairRejectionNoteView(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	c := e.course("Notes")
	l := e.lecture(c.ID, "L1")
	for _, st := range []string{model.StagePrep, model.StageASR, model.StageSummary} {
		e.moveJob(model.ScopeLecture, l.ID, st, model.StatusQueued, model.StatusRunning, model.StatusDone)
	}
	j := e.moveJob(model.ScopeLecture, l.ID, model.StageRepair, model.StatusQueued, model.StatusRunning, model.StatusDone)
	if err := e.st.SetJobStats(ctx, j.ID, model.JobStats{RepairRejected: map[string]int{"identifier": 1}}); err != nil {
		t.Fatal(err)
	}
	var lv Lecture
	e.call("GET", "/api/lectures/"+l.ID, nil, http.StatusOK, &lv)
	rp := stageOf(lv.Stages, model.StageRepair)
	if rp.NoteInfo != nil || rp.Note != nil {
		t.Errorf("rejection counts leaked into the displayed note: %+v", rp)
	}
	raw, err := json.Marshal(rp)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "repair_rejected") {
		t.Errorf("internal rejection counts leaked into stage UI: %s", raw)
	}
}
