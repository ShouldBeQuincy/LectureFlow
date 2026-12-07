// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/devices"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
	"lectureflow/internal/state"
)

// Each course contributes one ready job and each job makes one ordinary CLI
// request. The scheduler installs the real job context and request-event sink.
// The optional observer and finish gate let a test inspect a request between
// the wire's verdict and the stage returning it to the scheduler.
type billingGuardStage struct {
	client  *HTTPClient
	stream  chan struct{}
	returns chan error
	observe func(context.Context, sched.RequestEvent)
	finish  <-chan struct{}
}

func (*billingGuardStage) Name() string                 { return model.StageGlossarySeed }
func (*billingGuardStage) Resource() sched.ResourceKind { return sched.ResourceAPI }
func (*billingGuardStage) InputHash(context.Context, string) (string, error) {
	return "", nil
}
func (s *billingGuardStage) Run(ctx context.Context, id string, progress func(float64)) error {
	ctx = WithFirstEventHook(ctx, func() {
		select {
		case s.stream <- struct{}{}:
		default:
		}
	})
	if s.observe != nil {
		ctx = sched.WithStatsSink(ctx, billingGuardObserver{ctx, s.observe})
	}
	_, err := s.client.Complete(ctx, model.RoleGlossary, "extract terms", id, false)
	select {
	case s.returns <- err:
	case <-ctx.Done():
	}
	if s.finish != nil {
		select {
		case <-s.finish:
		case <-ctx.Done():
		}
	}
	return err
}

// Forward every event and statistic to the original scheduler context.
// The observer runs after the scheduler has processed the actual wire event.
type billingGuardObserver struct {
	parent  context.Context
	observe func(context.Context, sched.RequestEvent)
}

func (s billingGuardObserver) ReportRequest(ev sched.RequestEvent) {
	sched.ReportRequest(s.parent, ev)
	s.observe(s.parent, ev)
}

func (s billingGuardObserver) AddUsage(prompt, completion, hit int64) {
	sched.ReportUsage(s.parent, prompt, completion, hit)
}

func (s billingGuardObserver) Update(fn func(*model.JobStats)) {
	sched.UpdateStats(s.parent, fn)
}

type billingGuardFixture struct {
	fake      *fakeCLI
	st        db.Store // to add ready jobs before start (cli_billing_clear_test.go)
	scheduler *sched.Scheduler
	stage     *billingGuardStage
	provider  string
	clock     atomic.Int64 // both the CLI and scheduler/pool read this Unix second
	scans     atomic.Int64
}

func newBillingGuardFixture(t *testing.T) *billingGuardFixture {
	t.Helper()
	e := &billingGuardFixture{}
	e.clock.Store(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC).Unix())
	now := func() time.Time { return time.Unix(e.clock.Load(), 0).UTC() }
	oldNow := cliNow
	cliNow = now
	t.Cleanup(func() { cliNow = oldNow }) // after the scheduler and fake CLI checks stop
	e.fake = useFakeCLI(t)
	st, set := w6bSettings(t)
	e.st = st
	ctx := context.Background()
	name, typ, rpm := "Billing guard fixture", model.ProviderClaudeCLI, 0
	p, err := set.CreateProvider(ctx, settings.ProviderInput{Name: &name, Type: &typ, RPM: &rpm})
	if err != nil {
		t.Fatal(err)
	}
	if p.AllowOverage {
		t.Fatal("new provider allows paid overage")
	}
	e.provider = p.ID
	e.fake.configure(nil, func(id string) bool {
		provider, ok := set.Provider(id)
		return ok && provider.AllowOverage
	})
	set.SetCredentialChecker(model.AuthCLILogin, func(_ context.Context, p model.Provider) bool { return CLIReady(p.ID) })
	setRole(t, set, model.RoleGlossary, p.ID, "sonnet", model.RoleParams{})
	WarmCLI(p.ID)
	if !WaitCLIBackground(8*time.Second) || !CLIReady(p.ID) {
		t.Fatal("fake CLI preflight did not finish signed in")
	}
	for _, id := range []string{"course-a", "course-b"} {
		if err := st.CreateCourse(ctx, model.Course{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
		if err := state.ResetGlossarySeed(ctx, st, id); err != nil {
			t.Fatal(err)
		}
	}
	cfg := set.Config()
	e.scheduler, err = sched.New(sched.Options{Store: st, Config: cfg, Settings: set, DataDir: cfg.DataDir,
		Now: now, ScanInterval: 20 * time.Millisecond, Power: func() devices.Power {
			e.scans.Add(1) // one power reading at the start of each serial scan
			return devices.Power{}
		}})
	if err != nil {
		t.Fatal(err)
	}
	pool := e.scheduler.Pool()
	if limit, max, ok := pool.Limit(p.ID); !ok || limit != 2 || max != 2 {
		t.Fatalf("fake CLI provider slots = %d/%d, known=%v, want 2/2", limit, max, ok)
	}
	httpClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("unexpected HTTP request from a CLI job")
		return nil, errors.New("HTTP disabled in CLI billing guard test")
	})}
	client := NewWithSettings(set, pool, nil, t.TempDir(), httpClient)
	t.Cleanup(func() { client.CloseLogs() })
	e.stage = &billingGuardStage{client: client, stream: make(chan struct{}, 1), returns: make(chan error, 2)}
	e.scheduler.Register(e.stage)
	t.Cleanup(e.scheduler.Stop)
	// If another inference starts, keep it in the fake until it is counted.
	e.fake.script("run", "sleep 20s\n"+cliSuccessScript("extra", "", cliUsage))
	return e
}

func billingGuardWait(t *testing.T, what string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (e *billingGuardFixture) start(t *testing.T) {
	t.Helper()
	if err := e.scheduler.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Two subsequent scan starts prove that at least one whole dispatch pass
// followed the checkpoint. Give an admitted OS process time to log its start.
// Only the fake's inference entries count (never version/auth or job events).
func (e *billingGuardFixture) runsAfterScan(t *testing.T) int {
	t.Helper()
	start := e.scans.Load()
	e.scheduler.Kick()
	billingGuardWait(t, "a complete scheduler pass", func() bool { return e.scans.Load() >= start+2 })
	e.fake.waitRuns(2, time.Second)
	return len(e.fake.runs())
}

func TestCLIBillingGuardSchedulerBeforeFinalCost(t *testing.T) {
	e := newBillingGuardFixture(t)
	rate := cliRateLimitAt(true, e.clock.Load()+3600)
	script := cliSuccessScript("first", rate, cliUsage)
	// Flush the normal message and hold the cost information in the fake.
	e.fake.script("run-1", strings.Replace(script, "stdout "+rate, "sleep 20s\nstdout "+rate, 1))
	e.start(t)
	select {
	case <-e.stage.stream:
	case <-time.After(8 * time.Second):
		t.Fatal("first fake inference did not deliver ordinary stream output")
	}
	runs := e.runsAfterScan(t)
	select {
	case err := <-e.stage.returns:
		t.Fatalf("inference returned before the checkpoint: %v", err)
	default:
	}
	if runs != 1 {
		t.Fatalf("before the first final cost verdict: fake inference starts = %d, want 1", runs)
	}
}

func TestCLIBillingGuardSchedulerRejectedWithOverageAfterReset(t *testing.T) {
	e := newBillingGuardFixture(t)
	reset := e.clock.Load() + 3600
	rate := fmt.Sprintf(`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","rateLimitType":"five_hour","resetsAt":%d,"overageStatus":"allowed","isUsingOverage":true}}`, reset)
	e.fake.script("run-1", cliWithRateLimit(t, "plan-session-limit.txt", rate))
	e.start(t)
	select {
	case err := <-e.stage.returns:
		if !isCode(err, CodeCLIPlanLimit) {
			t.Fatalf("combined rejection did not produce a plan wait: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("combined rejection did not return from the CLI wire")
	}
	billingGuardWait(t, "scheduler to finish the rejected job", func() bool { return len(e.scheduler.RunningJobs()) == 0 })
	limits, _, ok := CLILimits(e.provider)
	if !ok || limits.Status != "rejected" || !limits.Overage.InUse || limits.ResetsAt == nil || limits.ResetsAt.Unix() != reset {
		t.Fatalf("combined response was not observed: %+v", limits)
	}
	if runs := len(e.fake.runs()); runs != 1 {
		t.Fatalf("before advancing past reset: fake inference starts = %d, want 1", runs)
	}
	e.clock.Store(reset + 1)
	if runs := e.runsAfterScan(t); runs != 1 {
		t.Fatalf("past reset, without user action: fake inference starts = %d, want 1", runs)
	}
}

func TestCLIBillingGuardWindowUpdateKeepsPaidOverage(t *testing.T) {
	e := newBillingGuardFixture(t)
	paid := cliRateLimitAt(true, e.clock.Load()+3600)
	window := `{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"seven_day":{"utilization":0.25,"status":"allowed"}}}}`
	e.fake.script("run-1", cliSuccessScript("completed", paid+"\nstdout "+window, cliUsage))
	e.start(t)
	select {
	case err := <-e.stage.returns:
		if err != nil {
			t.Fatalf("first request did not return its complete result: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("first fake inference did not return")
	}

	limits, _, ok := CLILimits(e.provider)
	if !ok {
		t.Fatal("the first result had no rate limit snapshot")
	}
	if !limits.Overage.Known || !limits.Overage.InUse {
		t.Errorf("after the window notification: overage known=%v in_use=%v, want true/true", limits.Overage.Known, limits.Overage.InUse)
	}
	paused := CLIOveragePaused(e.provider)
	wait := e.scheduler.ProviderWaits()[e.provider].WaitingFor()
	if !paused || wait != model.WaitPlanLimitOverage {
		t.Errorf("after the complete result: paused=%v waiting_for=%q, want true/%q", paused, wait, model.WaitPlanLimitOverage)
	}
	if runs := e.runsAfterScanUpTo(t, 2); runs != 1 {
		t.Errorf("without user action: fake inference starts=%d, want 1", runs)
	}
}

func TestCLIBillingGuardWrongBillingKeepsPeerWaiting(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
	}{
		{"zero_tokens", `{"input_tokens":0,"output_tokens":0}`},
		{"reported_tokens", `{"input_tokens":3,"output_tokens":2}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newBillingGuardFixture(t)
			script := cliSuccessScript("completed", "", tc.usage)
			e.fake.script("run-1", strings.Replace(script, `"claude-sonnet-5-5":{}`, `"claude-sonnet-5-5":{"provider":"bedrock"}`, 1))

			// Inspect the queue after RequestEnd, then again after Complete but
			// before Run returns the provider_auth error to scheduler.finish.
			verdict, classify := context.WithCancel(t.Context())
			defer classify()
			stage, finish := context.WithCancel(t.Context())
			defer finish()
			e.stage.finish = stage.Done()
			var ended atomic.Bool
			var clears atomic.Int32
			e.stage.observe = func(ctx context.Context, ev sched.RequestEvent) {
				switch ev.Phase {
				case sched.RequestEnd:
					ended.Store(true)
					select {
					case <-verdict.Done():
					case <-ctx.Done():
					}
				case sched.RequestBillingClear:
					clears.Add(1)
				}
			}
			e.start(t)
			billingGuardWait(t, "first fake result's RequestEnd", ended.Load)
			if runs := e.runsAfterScan(t); runs != 1 || clears.Load() != 0 {
				t.Fatalf("before classification: fake inference starts=%d billing clears=%d, want 1/0", runs, clears.Load())
			}
			classify()
			select {
			case err := <-e.stage.returns:
				mustCode(t, err, CodeCLIWrongBilling, true)
				mustWait(t, err, e.provider, model.WaitProviderAuth, time.Time{}, "")
			case <-time.After(8 * time.Second):
				t.Fatal("first fake inference did not return wrong_billing")
			}
			runs := e.runsAfterScanUpTo(t, 2)
			if n := clears.Load(); n != 0 || runs != 1 {
				var courses []string
				for _, call := range e.fake.runs() {
					courses = append(courses, call.Stdin)
				}
				t.Errorf("wrong_billing before stage return: RequestBillingClear=%d fake inference starts=%d courses=%v, want zero clears and only the trial", n, runs, courses)
			}
			finish()
			billingGuardWait(t, "provider_auth after stage return", func() bool {
				return e.scheduler.ProviderWaits()[e.provider].WaitingFor() == model.WaitProviderAuth
			})
		})
	}
}
