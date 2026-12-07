// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"encoding/json"
	"testing"

	"lectureflow/internal/api"
	"lectureflow/internal/colab"
	"lectureflow/internal/model"
)

// C214: the scenario colab_captcha is colab_queued with Colab asking for a
// reCAPTCHA. The session waits for its runtime (queued), Colab's device
// card lists the remote lecture at the wait step with waiting_for
// remote_captcha (the field the lead froze on 2026-11-23 for the card's
// entries), and that lecture's asr stage waits with remote_captcha — in the
// lecture view and on the workbench. colab_captcha_nofield is the same
// without the card's waiting_for (a back end before it: the front end goes
// by the lecture); colab_queued keeps remote_queue.
func TestMockColabCaptchaScenario(t *testing.T) {
	srv := testServer(t)
	u := srv.URL
	for _, c := range []struct {
		sc       string
		wait     string // the asr stage's stats.remote.waiting_for
		cardWait any    // the card entry's waiting_for (nil: no field)
	}{
		{"colab_captcha", model.WaitRemoteCaptcha, model.WaitRemoteCaptcha},
		{"colab_captcha_nofield", model.WaitRemoteCaptcha, nil},
		{"colab_queued", model.WaitRemoteQueue, model.WaitRemoteQueue},
	} {
		code, b, _ := mockDo(t, "GET", u+"/api/resources?mock="+c.sc, "")
		var res struct {
			Remote  *colab.Status `json:"remote"`
			Remotes []struct {
				Kind string           `json:"kind"`
				Jobs []map[string]any `json:"jobs"`
			} `json:"remotes"`
		}
		if code != 200 || json.Unmarshal(b, &res) != nil {
			t.Fatalf("%s: resources: %d %s", c.sc, code, b)
		}
		if res.Remote == nil || res.Remote.State != colab.StateQueued {
			t.Fatalf("%s: remote = %+v", c.sc, res.Remote)
		}
		var entry map[string]any
		for _, card := range res.Remotes {
			for _, j := range card.Jobs {
				if card.Kind == "colab" && j["stage"] == "wait" {
					entry = j
				}
			}
		}
		if entry == nil {
			t.Fatalf("%s: no lecture at the wait step on Colab's card: %s", c.sc, b)
		}
		if got, ok := entry["waiting_for"]; c.cardWait == nil && ok || c.cardWait != nil && got != c.cardWait {
			t.Errorf("%s: the card entry's waiting_for = %v (present %v), want %v", c.sc, got, ok, c.cardWait)
		}
		id, _ := entry["lecture_id"].(string)
		if st := asrStage(t, u, c.sc, id); st.Status != model.StatusRunning || st.Stats.Remote == nil ||
			st.Stats.Remote.Step != model.RemoteStepWaitAccelerator || st.Stats.Remote.WaitingFor != c.wait {
			t.Errorf("%s: remote asr stage %s / %+v", c.sc, st.Status, st.Stats.Remote)
		}
		code, b, _ = mockDo(t, "GET", u+"/api/dashboard?mock="+c.sc, "")
		var d api.Dashboard
		if code != 200 || json.Unmarshal(b, &d) != nil {
			t.Fatalf("%s: dashboard: %d %s", c.sc, code, b)
		}
		found := false
		for _, l := range d.InProgress {
			if l.ID != id {
				continue
			}
			for _, s := range l.Stages {
				if s.Stage == model.StageASR {
					found = s.Stats.Remote != nil && s.Stats.Remote.WaitingFor == c.wait
				}
			}
		}
		if !found {
			t.Errorf("%s: the workbench's in-progress lecture %s does not wait with %s", c.sc, id, c.wait)
		}
	}
	// a session that runs: no waiting_for on its entries
	_, b, _ := mockDo(t, "GET", u+"/api/resources?mock=colab_running", "")
	var run struct {
		Remotes []struct {
			Jobs []map[string]any `json:"jobs"`
		} `json:"remotes"`
	}
	if err := json.Unmarshal(b, &run); err != nil {
		t.Fatal(err)
	}
	for _, card := range run.Remotes {
		for _, j := range card.Jobs {
			if _, ok := j["waiting_for"]; ok {
				t.Errorf("colab_running: a card entry with waiting_for: %v", j)
			}
		}
	}
}
