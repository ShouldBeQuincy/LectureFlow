// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package resources

import (
	"encoding/json"
	"strings"
	"testing"

	"lectureflow/internal/colab"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// v3.3.x (C-web review): the Colab card's job says why it waits for an
// accelerator (colab.JobInfo.WaitingFor → remote.CardJob.WaitingFor,
// "waiting_for"); a job at another step has none.
func TestColabCardJobWaitingFor(t *testing.T) {
	st := colab.Status{Service: "colab", Configured: true, Accelerator: "A100", State: colab.StateQueued, Slots: 2,
		Jobs: []colab.JobInfo{
			{ID: "job-1", JobID: "job-1", Step: colab.StepWaitAccelerator, Fraction: -1, ETASec: -1, WaitingFor: model.WaitRemoteCaptcha},
			{ID: "job-2", JobID: "job-2", Step: colab.StepUploadAudio, Overall: 0.01, ETASec: -1},
		}}
	running := []sched.RunningASR{{JobID: "job-1", LectureID: "lec-1"}, {JobID: "job-2", LectureID: "lec-2"}}
	c := ColabCard(st, running, nil)
	if len(c.Jobs) != 2 || c.Jobs[0].WaitingFor != model.WaitRemoteCaptcha || c.Jobs[0].Stage != "wait" || c.Jobs[1].WaitingFor != "" {
		t.Fatalf("jobs %+v", c.Jobs)
	}
	b, _ := json.Marshal(c.Jobs)
	if n := strings.Count(string(b), `"waiting_for"`); n != 1 || !strings.Contains(string(b), `"waiting_for":"remote_captcha"`) {
		t.Errorf("JSON %s", b)
	}
}
