// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/api"
	"lectureflow/internal/codexauth"
	"lectureflow/internal/codexusage"
	"lectureflow/internal/config"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
)

// oai-step7: the account usage wiring (planusage.go).

// countingQuerier records the providers asked for.
type countingQuerier struct {
	mu  sync.Mutex
	ids []string
	ch  chan string
}

func newCountingQuerier() *countingQuerier { return &countingQuerier{ch: make(chan string, 64)} }

func (q *countingQuerier) Refresh(_ context.Context, p model.Provider, force bool) (model.PlanUsage, error) {
	q.mu.Lock()
	q.ids = append(q.ids, p.ID)
	q.mu.Unlock()
	if force {
		panic("the wiring never forces a query")
	}
	q.ch <- p.ID
	return model.PlanUsage{}, nil
}

func (q *countingQuerier) asked(t *testing.T) string {
	t.Helper()
	select {
	case id := <-q.ch:
		return id
	case <-time.After(5 * time.Second):
		t.Fatal("no query")
		return ""
	}
}

func (q *countingQuerier) none(t *testing.T) {
	t.Helper()
	select {
	case id := <-q.ch:
		t.Fatalf("unexpected query for %s", id)
	case <-time.After(30 * time.Millisecond):
	}
}

// usageActivity: only running LLM jobs of plan_windows providers count; a
// tick asks for those providers only; the end of a provider's last running
// job asks once; ticks and ends of jobs share usageQueryFloor (R115); with
// nothing running nothing is asked.
func TestUsageActivity(t *testing.T) {
	providers := map[string]model.Provider{
		"cx":  {ID: "cx", Type: model.ProviderCodexCompat},
		"cx2": {ID: "cx2", Type: model.ProviderCodexCompat},
		"gpt": {ID: "gpt", Type: model.ProviderChatGPTPlan},
		"ds":  {ID: "ds", Type: model.ProviderOpenAI},
		"cli": {ID: "cli", Type: model.ProviderClaudeCLI},
	}
	q := newCountingQuerier()
	ctx, cancel := context.WithCancel(context.Background())
	var clkMu sync.Mutex
	clk := time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC)
	now := func() time.Time { clkMu.Lock(); defer clkMu.Unlock(); return clk }
	advance := func(d time.Duration) { clkMu.Lock(); clk = clk.Add(d); clkMu.Unlock() }
	a := &usageActivity{q: q, providers: func(id string) (model.Provider, bool) { p, ok := providers[id]; return p, ok },
		roleOf: func(role string) (model.LLMSnapshot, error) {
			if role == model.RoleGlossaryJanitor {
				return model.LLMSnapshot{ProviderID: "cx2"}, nil
			}
			return model.LLMSnapshot{}, errors.New("not configured")
		},
		ctx: ctx, cancel: cancel, now: now, byJob: map[string]string{}, running: map[string]map[string]bool{}, asked: map[string]time.Time{}}
	defer a.stop(time.Second)
	snap := func(pid string) string {
		b, _ := json.Marshal(model.LLMSnapshot{ProviderID: pid, ProviderName: pid, Model: "gpt-test"})
		return string(b)
	}
	job := func(id, stage, status, provider string) model.Job {
		j := model.Job{ID: id, Stage: stage, Status: status, Scope: model.ScopeLecture}
		if provider != "" {
			j.ConfigSnapshot = snap(provider)
		}
		return j
	}
	// nothing runs: a tick asks nothing
	a.poll()
	q.none(t)
	for _, j := range []model.Job{
		job("j1", model.StageTranslate, model.StatusRunning, "cx"),
		job("j1", model.StageTranslate, model.StatusRunning, "cx"), // progress events
		job("j2", model.StageSummary, model.StatusRunning, "cx"),
		job("j3", model.StageSummary, model.StatusRunning, "gpt"), // no plan windows
		job("j4", model.StageRepair, model.StatusRunning, "ds"),
		job("j5", model.StageASR, model.StatusRunning, "cx"),                                                // not an LLM stage
		{ID: "j6", Stage: model.StageGlossaryReview, Status: model.StatusRunning, Scope: model.ScopeCourse}, // the role's provider
	} {
		a.Job(j)
	}
	if got := len(a.busy()); got != 2 {
		t.Fatalf("busy: %v", a.busy())
	}
	a.poll()
	got := map[string]bool{q.asked(t): true, q.asked(t): true}
	if !got["cx"] || !got["cx2"] {
		t.Fatalf("a tick asked %v", got)
	}
	q.none(t)
	// one of cx's two jobs ends: nothing; the second ends a minute after the
	// tick: within the floor, nothing either
	advance(time.Minute)
	a.Job(job("j1", model.StageTranslate, model.StatusDone, "cx"))
	a.Job(job("j2", model.StageSummary, model.StatusQueued, "cx")) // requeued to wait for a limit
	q.none(t)
	// a provider running one job at a time: every stage's end within the
	// floor asks nothing; past it, the end asks once
	for i := 0; i < 3; i++ {
		advance(30 * time.Second)
		id := "s" + string(rune('a'+i))
		a.Job(job(id, model.StageSummary, model.StatusRunning, "cx"))
		a.Job(job(id, model.StageSummary, model.StatusDone, "cx"))
	}
	q.none(t)
	advance(usageQueryFloor)
	a.Job(job("s9", model.StageRepair, model.StatusRunning, "cx"))
	a.Job(job("s9", model.StageRepair, model.StatusDone, "cx"))
	if id := q.asked(t); id != "cx" {
		t.Fatalf("after the floor: %s", id)
	}
	q.none(t)
	// a job that was never seen running: nothing
	a.Job(job("j9", model.StageSummary, model.StatusFailed, "cx"))
	a.Job(job("j3", model.StageSummary, model.StatusDone, "gpt"))
	q.none(t)
	// cx2's last job ends past its floor: once
	a.Job(model.Job{ID: "j6", Stage: model.StageGlossaryReview, Status: model.StatusCancelled, Scope: model.ScopeCourse})
	if id := q.asked(t); id != "cx2" {
		t.Fatalf("after the course job: %s", id)
	}
	a.poll()
	q.none(t)
	// the loop: a tick right after a query asks nothing; one past the
	// floor asks; stop ends it
	tick := make(chan time.Time)
	stopped := make(chan struct{})
	a.Job(job("j7", model.StageTranslate, model.StatusRunning, "cx"))
	a.run(tick, func() { close(stopped) })
	tick <- time.Now()
	q.none(t)
	advance(usagePollInterval)
	tick <- time.Now()
	if id := q.asked(t); id != "cx" {
		t.Fatalf("tick: %s", id)
	}
	a.stop(time.Second)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not stop")
	}
	advance(time.Hour)
	a.Job(job("j7", model.StageTranslate, model.StatusDone, "cx")) // after stop: nothing
	q.none(t)
}

// buildApp wires the snapshot service: the account usage and reset credit
// routes are served (no 503), a provider that is not signed in is never
// queried, a new sign-in drops the provider's snapshot, and the app's stop
// closes the service. Nothing leaves this computer.
func TestBuildAppWiresPlanUsage(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cfg := config.Default()
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	llmtest.New(t).Configure(cfg)
	codex := llmtest.NewCodex(t)
	var signedIn func(string)
	var installed *subauth.Options
	app, err := buildApp(ctx, cfg, AppOptions{
		SubAuth: func(o *subauth.Options) {
			installed = o
			signedIn = o.OnSignedIn
			o.ChatGPT = nil
			o.Codex = func(_ string, c *codexauth.Config) { c.Transport = noNetwork{} }
		},
		CodexUsage: func(o *codexusage.Options) { o.Transport = codex.Transport() },
	})
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			app.Close()
		}
	}()
	if app.PlanUsage == nil || app.usageAct == nil || signedIn == nil {
		t.Fatal("the snapshot service is not wired")
	}
	if err := app.Settings.AckExperimental(ctx, model.ProviderCodexCompat, settings.ExperimentalTextVersion); err != nil {
		t.Fatal(err)
	}
	p := model.Provider{ID: "cx", Name: "Codex", Type: model.ProviderCodexCompat, MaxConcurrency: 2, RPM: 60, BalanceAPI: model.BalanceNone}
	if err := app.Store.InsertProvider(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := app.Settings.Load(ctx); err != nil {
		t.Fatal(err)
	}
	h := app.Server.Handler()
	call := func(method, path string) (int, api.ErrorBody) {
		req := httptest.NewRequest(method, path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var e api.ErrorBody
		_ = json.Unmarshal(rec.Body.Bytes(), &e)
		return rec.Code, e
	}
	for _, r := range []struct{ method, path string }{
		{"POST", "/api/providers/cx/account/refresh"},
		{"GET", "/api/providers/cx/reset-credits"},
	} {
		if code, e := call(r.method, r.path); code != http.StatusConflict || e.Error.Code != "provider.sign_in_required" {
			t.Errorf("%s %s: %d %+v", r.method, r.path, code, e)
		}
	}
	if code, _ := call("GET", "/api/providers/cx/account"); code != http.StatusOK {
		t.Fatalf("account: %d", code)
	}
	// not signed in: the source has nothing to read
	if _, err := app.PlanUsage.Refresh(ctx, p, true); !errors.Is(err, planusage.ErrNoSource) {
		t.Fatalf("refresh without a sign-in: %v", err)
	}
	if n := len(codex.Hits()); n != 0 {
		t.Fatalf("%d requests to the Codex endpoints", n)
	}
	// a passive value, then a new sign-in: the snapshot goes
	if installed == nil || installed.OnCodexLogin == nil {
		t.Fatal("the native sign-in notification is not wired")
	}
	first, second := make(chan struct{}), make(chan struct{})
	notifyUsage := installed.OnCodexLogin
	notifyUsage("cx", first)
	app.PlanUsage.Note("cx", model.PlanUsage{Available: true, Windows: []model.PlanWindow{{ID: "primary"}}})
	if _, ok := app.PlanUsage.Get("cx"); !ok {
		t.Fatal("no snapshot")
	}
	close(first)
	notifyUsage("cx", second)
	signedIn("cx")
	if _, ok := app.PlanUsage.Get("cx"); ok {
		t.Fatal("the snapshot survived a new sign-in")
	}
	// R115: the new account's passive values show at once (Reset, not Forget)
	app.PlanUsage.Note("cx", model.PlanUsage{Available: true, Windows: []model.PlanWindow{{ID: "primary"}}})
	if _, ok := app.PlanUsage.Get("cx"); !ok {
		t.Fatal("passive values after a new sign-in were dropped")
	}
	app.Close()
	closed = true
	if _, err := app.PlanUsage.Refresh(ctx, p, true); !errors.Is(err, planusage.ErrClosed) {
		t.Fatalf("after the app's stop: %v", err)
	}
}
