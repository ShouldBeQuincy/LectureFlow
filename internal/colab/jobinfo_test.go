// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package colab

// v3.3.x (C-web review): Status.Jobs says why a lecture waits for an
// accelerator (JobInfo.WaitingFor: remote_queue, remote_captcha), only
// during that step; the resource card's job carries it on (resources).

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/model"
)

func TestStatusJobSaysWhyItWaitsForAnAccelerator(t *testing.T) {
	e := newFakeEnv(t, t4())
	ctx := context.Background()
	e.f.mu.Lock()
	// a long-polled refusal, a refusal while Colab wants a reCAPTCHA, then a runtime
	e.f.assignScript = []assignTry{{took: 31 * time.Second, status: 503}, {p: true, status: 503}, {}}
	e.f.mu.Unlock()
	var mu sync.Mutex
	var seen []JobInfo // Status.Jobs[0] at every event of the lecture
	_, err := e.b.Transcribe(ctx, e.lecture(t, "l1"), func(Event) {
		if st := e.b.Status(ctx); len(st.Jobs) == 1 {
			mu.Lock()
			seen = append(seen, st.Jobs[0])
			mu.Unlock()
		}
	})
	if err != nil {
		t.Fatalf("l1: %v (code %s)", err, Code(err))
	}
	e.b.removalsSettled()
	mu.Lock()
	defer mu.Unlock()
	var waits []string
	for _, j := range seen {
		switch {
		case j.WaitingFor != "" && j.Step != StepWaitAccelerator:
			t.Errorf("waiting_for %q at step %q", j.WaitingFor, j.Step)
		case j.WaitingFor != "" && (len(waits) == 0 || waits[len(waits)-1] != j.WaitingFor):
			waits = append(waits, j.WaitingFor)
		}
	}
	if want := []string{model.WaitRemoteQueue, model.WaitRemoteCaptcha}; !slices.Equal(waits, want) {
		t.Errorf("waiting_for seen %v, want %v", waits, want)
	}
	if last := seen[len(seen)-1]; last.WaitingFor != "" {
		t.Errorf("the last state %+v still says why it waits", last)
	}
	b, _ := json.Marshal(JobInfo{Step: StepUploadAudio})
	if strings.Contains(string(b), "waiting_for") {
		t.Errorf("JSON without a wait: %s", b)
	}
	b, _ = json.Marshal(JobInfo{Step: StepWaitAccelerator, WaitingFor: model.WaitRemoteQueue})
	if !strings.Contains(string(b), `"waiting_for":"remote_queue"`) {
		t.Errorf("JSON with a wait: %s", b)
	}
}
