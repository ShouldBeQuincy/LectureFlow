// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"

	"lectureflow/internal/db"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
)

// Review (2026-12-01, paid-overage capability gate): a Codex row whose
// allow_overage column is still true from an older build. The Codex wire
// does not read the bit: a full window with credits is reported as overage
// unknown, and the quota error still makes the provider wait.
func TestReviewCodexStaleOverageStillWaits(t *testing.T) {
	e := newCodexEnv(t)
	ctx := t.Context()
	st, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.SetKV(context.Background(), model.KVSettingsImported, "1")
	set, err := settings.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	set.Config().DataDir = t.TempDir()
	typ, name := model.ProviderCodexCompat, "Codex"
	if err := set.AckExperimental(ctx, typ, settings.ExperimentalTextVersion); err != nil {
		t.Fatal(err)
	}
	p, err := set.CreateProvider(ctx, settings.ProviderInput{Type: &typ, Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	row, err := st.GetProvider(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	row.AllowOverage = true
	if err := st.UpdateProvider(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := set.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if q, ok := set.Provider(p.ID); !ok || !q.AllowOverage {
		t.Fatalf("stale bit not loaded: %+v", q)
	}
	e.c.set = set
	pool := &noterPool{feedbackPool: e.pool}
	e.c.pool = pool
	sink := &planSink{}
	e.c.SetPlanUsageSink(sink.take)
	ctx = WithTarget(ctx, model.LLMSnapshot{ProviderID: p.ID, Model: subModel})
	headers := http.Header{"X-Codex-Primary-Used-Percent": {"100"}, "X-Codex-Credits-Has-Credits": {"true"}, "X-Codex-Credits-Balance": {"12.50"}}
	e.srv.Next(llmtest.ResponsesAnswer{Header: headers})
	if _, err := e.c.Complete(ctx, model.RoleTranslate, subSystem, subUser, false); err != nil {
		t.Fatal(err)
	}
	if _, reports := sink.all(); len(reports) != 1 || reports[0].Overage != model.OverageUnknown {
		t.Fatalf("reports: %+v", reports)
	}
	e.srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429, Body: llmtest.CodexUsageLimitBody(0), Header: headers})
	_, err = e.c.Complete(ctx, model.RoleTranslate, subSystem, subUser, false)
	w, ok := sched.AsProviderWait(err)
	_, notes, _ := pool.state()
	if !ok || w.ProviderID != p.ID || w.Reason != model.WaitPlanLimit || w.Detail != "" || len(notes) != 1 {
		t.Fatalf("a stale allow_overage let the quota error through: %v, notes=%v", err, notes)
	}
}
