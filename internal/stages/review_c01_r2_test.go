// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package stages

// Independent review of C01, round 2: the real lecture stages on the snapshot
// an imported job keeps after the import deleted its subscription provider.
// A failing test here is a review finding, not a flaky test.

import (
	"context"
	"errors"
	"testing"
	"time"

	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
)

// R2-S1b (P1-2 at the stage layer): summary, repair and translate of a
// lecture whose snapshot names the deleted claude_cli provider fail
// permanently with llm.snapshot_provider_deleted and send nothing, although
// the Claude Code CLI of this computer is signed in; a provider that exists
// (control) is reached by the same run.
func TestReviewC01R2StagesOnDeletedSubscriptionProviderSendNothing(t *testing.T) {
	for _, stage := range []string{model.StageSummary, model.StageRepair, model.StageTranslate} {
		for _, control := range []bool{false, true} {
			name := stage
			if control {
				name += "/control"
			}
			t.Run(name, func(t *testing.T) {
				e := newEnv(t)
				srv := newMaxTokensServer(t) // records every request and refuses it
				e.must(e.st.SetKV(e.ctx, model.KVSettingsImported, "1"))
				set, err := settings.Open(e.ctx, e.st, e.cfg)
				e.must(err)
				set.SetCredentialChecker(model.AuthCLILogin, func(context.Context, model.Provider) bool { return true })
				l := e.lecture("L1", "m.mp4")
				e.insertSample(l.ID)
				e.setSummary(l.ID, "A lecture about caches.")
				snap := `{"provider_id":"cli","provider_name":"CLI","model":"sonnet","params":{"temperature":0.3,"window":3},"prompt_version":2}`
				if control {
					pname, typ, url, key := "Local", model.ProviderOpenAI, srv.srv.URL, ""
					p, err := set.CreateProvider(e.ctx, settings.ProviderInput{Name: &pname, Type: &typ, BaseURL: &url, APIKey: &key})
					e.must(err)
					snap = `{"provider_id":"` + p.ID + `","provider_name":"Local","model":"local-model","params":{"temperature":0.3,"window":3},"prompt_version":2}`
				}
				e.setSnapshot(l.ID, stage, snap)
				c := llm.NewWithSettings(set, nil, nil, "", nil)
				c.Backoff = []time.Duration{time.Millisecond, time.Millisecond}
				r := e.run(e.stage(e.deps(c), stage), l.ID)
				srv.mu.Lock()
				n := len(srv.bodies)
				srv.mu.Unlock()
				if control {
					if n == 0 {
						t.Fatalf("control: the existing provider was not reached (%v)", r.err)
					}
					return
				}
				var ce *model.CodedError
				if r.err == nil || !sched.IsPermanent(r.err) || !errors.As(r.err, &ce) || ce.Info.Code != llm.CodeSnapshotProviderDeleted {
					t.Errorf("%s on the deleted provider: %v, want a permanent %s", stage, r.err, llm.CodeSnapshotProviderDeleted)
				}
				if n != 0 {
					t.Errorf("%s sent %d requests for a deleted subscription provider", stage, n)
				}
			})
		}
	}
}
