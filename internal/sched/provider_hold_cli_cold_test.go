// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

func cliTrialProvider(t *testing.T, set *settings.Service) model.Provider {
	t.Helper()
	name, typ, rpm := "Cold CLI", model.ProviderClaudeCLI, 0
	p, err := set.CreateProvider(t.Context(), settings.ProviderInput{Name: &name, Type: &typ, RPM: &rpm})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCLIColdTrialBilling(t *testing.T) {
	for _, tc := range []struct {
		name    string
		early   RequestEvent // delivered before the wire classifies the account
		overage string       // the fake wire's final account verdict
		recheck bool         // the user allowed one probe of an existing overage hold
	}{
		{"writing", RequestEvent{Phase: RequestPhase, StreamPhase: model.LLMPhaseWriting}, model.OverageInUse, false},
		{"end_ok", RequestEvent{Phase: RequestEnd, Outcome: model.LLMOutcomeOK}, model.OverageInUse, false},
		{"end_truncated", RequestEvent{Phase: RequestEnd, Outcome: model.LLMOutcomeTruncated}, model.OverageInUse, false},
		{"end_refused", RequestEvent{Phase: RequestEnd, Outcome: model.LLMOutcomeRefused}, model.OverageInUse, false},
		{"overage", RequestEvent{}, model.OverageInUse, false},
		{"no_overage", RequestEvent{}, model.OverageOff, false},
		{"unknown", RequestEvent{}, model.OverageUnknown, false},
		{"recheck_still_paid", RequestEvent{}, model.OverageInUse, true},
		{"recheck_unknown", RequestEvent{}, model.OverageUnknown, true},
		{"recheck_clear", RequestEvent{}, model.OverageOff, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, nil)
				p := cliTrialProvider(t, e.s.set)
				pool := e.s.Pool()
				if limit, maxSlots, ok := pool.Limit(p.ID); !ok || p.AllowOverage || limit != 2 || maxSlots != 2 {
					t.Fatalf("want a protected two-slot CLI provider, got allow_overage=%v, slots=%d/%d", p.AllowOverage, limit, maxSlots)
				}

				// Drive the real scan at each event boundary. Hold the first job open
				// even past slot release so its stage ending cannot supply a verdict.
				ctx, cancel := context.WithCancel(t.Context())
				e.s.baseCtx = ctx
				defer func() {
					cancel()
					e.s.wg.Wait()
				}()
				type attempt struct {
					ctx     context.Context
					release func()
				}
				first := make(chan attempt, 1)
				finish := make(chan struct{})
				var starts atomic.Int32
				e.s.Register(&fakeStage{name: model.StageMaterialExtract, res: ResourceAPI, provider: p.ID, run: func(ctx context.Context, _ string, _ func(float64)) error {
					release, err := pool.Acquire(ctx, p.ID)
					if err != nil {
						return err
					}
					defer release()
					if starts.Add(1) == 1 {
						first <- attempt{ctx, release}
						select {
						case <-finish:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					return nil
				}})
				paid := PlanLimit(p.ID, time.Time{}, DetailOverage, planErr("llm.test.overage"))
				if tc.recheck {
					pool.NoteProviderWait(paid)
					e.s.ResumeProvider(p.ID)
				}
				for _, id := range []string{"first", "second"} {
					if err := e.st.CreateMaterial(ctx, model.Material{ID: id, CourseID: e.course.ID, Filename: id, Path: id}); err != nil {
						t.Fatal(err)
					}
				}
				scan := func() {
					e.s.scan()
					synctest.Wait()
				}
				scan()
				if n := starts.Load(); n != 1 {
					t.Fatalf("before any output: %d inference starts, want 1", n)
				}
				probe := <-first
				probeJob, _ := JobFrom(probe.ctx)
				otherID := "second"
				if probeJob.ScopeID == otherID {
					otherID = "first"
				}
				other := e.job(model.ScopeMaterial, otherID, model.StageMaterialExtract)
				if other.Status != model.StatusQueued || e.s.WaitingFor(other) != model.WaitAPISlot {
					t.Fatalf("second ready job: status %q, waiting_for %q", other.Status, e.s.WaitingFor(other))
				}
				report := func(ev RequestEvent) {
					ev.ProviderID, ev.CallID, ev.N = p.ID, "probe", 1
					ReportRequest(probe.ctx, ev)
				}
				report(RequestEvent{Phase: RequestStart})
				if tc.early.Phase != "" {
					report(tc.early)
					scan()
					if n := starts.Load(); n != 1 {
						t.Errorf("before billing verdict, first slot still held: %d inference starts, want 1", n)
					}
				}
				if tc.early.Phase != RequestEnd {
					report(RequestEvent{Phase: RequestEnd, Outcome: model.LLMOutcomeOK})
					scan()
					if n := starts.Load(); n != 1 {
						t.Errorf("after RequestEnd, before billing decision: %d inference starts, want 1", n)
					}
				}
				// Only the wire classifies its complete response. A missing account
				// field on an ordinary success has no hold to renew. The very same
				// response on a recheck retains the previous paid-overage hold.
				hold := tc.overage == model.OverageInUse || tc.recheck && tc.overage == model.OverageUnknown
				want := int32(2)
				wantWait := ""
				if hold {
					want = 1
					wantWait = model.WaitPlanLimitOverage
					if !pool.NoteProviderWait(paid) {
						t.Fatal("pool refused the overage hold")
					}
					if tc.name == "overage" {
						// A later ordinary limit from this attempt must not replace
						// the paid hold with an expiring one.
						reset := time.Now().Add(time.Hour)
						pool.NoteProviderWait(PlanLimit(p.ID, reset, "", planErr("llm.test.plan_limit")))
						if reason, free := holdGate(pool, p.ID, reset.Add(time.Hour)); reason != model.WaitPlanLimitOverage || free {
							t.Fatalf("after ordinary limit reset: waiting_for %q, trial free %v", reason, free)
						}
					}
				} else {
					report(RequestEvent{Phase: RequestBillingClear})
				}
				scan()
				if n := starts.Load(); n != want {
					t.Errorf("after billing decision, first slot still held: %d inference starts, want %d", n, want)
				}
				pool.Succeeded(p.ID)
				probe.release()
				scan()
				if n := starts.Load(); n != want {
					t.Errorf("after slot release, account overage %q: %d inference starts, want %d", tc.overage, n, want)
				}
				close(finish)
				synctest.Wait()
				if got, err := e.st.GetJob(ctx, probeJob.ID); err != nil || got.Status != model.StatusDone {
					t.Fatalf("first job after its answer: status %q, err %v", got.Status, err)
				}
				if got := pool.ProviderWaits()[p.ID].WaitingFor(); got != wantWait {
					t.Fatalf("after first job finished: waiting_for %q, want %q", got, wantWait)
				}
			})
		})
	}
}

func TestCLIColdTrialBillingIdentity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, set := poolSettings(t)
		p := cliTrialProvider(t, set)
		pool := NewPoolWithSettings(st, set, PoolOptions{})
		first := acquired(t, "first attempt", pool, jobCtx("owner"), p.ID)
		defer first()
		peer, cancel := context.WithCancel(jobCtx("peer"))
		defer cancel()
		granted, failed := acquireAsync(pool, peer, p.ID)
		stillWaiting := func() {
			t.Helper()
			synctest.Wait()
			if reason, ok := pool.ProviderBlocked("peer"); !ok || reason != model.WaitAPISlot {
				t.Fatalf("peer no longer waiting for the trial: %q", reason)
			}
		}
		start := RequestEvent{Phase: RequestStart, ProviderID: p.ID, CallID: "call", N: 1}
		clear := start
		clear.Phase = RequestBillingClear
		pool.trialEvent("owner", clear) // the slot is granted but no attempt has started
		stillWaiting()
		pool.trialEvent("owner", start)
		end := start
		end.Phase, end.Outcome = RequestEnd, model.LLMOutcomeNetwork
		pool.trialEvent("owner", end)
		backoff := start
		backoff.Phase = RequestBackoff
		pool.trialEvent("owner", backoff)
		first()
		pool.trialEvent("owner", clear) // the grant was released
		stillWaiting()

		retry := acquired(t, "owner's announced retry", pool, jobCtx("owner"), p.ID)
		defer retry()
		start.N = 2
		pool.trialEvent("owner", start)
		pool.trialEvent("owner", clear) // same call, previous attempt
		clear.N = 2
		pool.trialEvent("peer", clear)
		wrong := clear
		wrong.ProviderID = "another-provider"
		pool.trialEvent("owner", wrong)
		wrong = clear
		wrong.CallID = "another-call"
		pool.trialEvent("owner", wrong)
		stillWaiting()
		end.N, end.Outcome = 2, model.LLMOutcomeOK
		pool.trialEvent("owner", end)
		pool.trialEvent("owner", clear)
		second := expectGranted(t, "matching billing disposition", granted, failed)
		if in, _, _ := pool.ProviderStatus(p.ID); in != 2 {
			t.Fatalf("after clearance: %d slots in use, want 2", in)
		}
		second()
		retry()

		pool.NoteProviderWait(PlanLimit(p.ID, time.Time{}, DetailOverage, planErr("llm.test.overage")))
		pool.resumeProvider(p.ID)
		recheck := acquired(t, "manual recheck", pool, jobCtx("owner"), p.ID)
		defer recheck()
		start.CallID, start.N = "recheck", 1
		pool.trialEvent("owner", start)
		pool.trialEvent("owner", clear) // duplicate of the earlier successful verdict
		if reason, trial := holdGate(pool, p.ID, time.Now()); reason != model.WaitAPISlot || trial {
			t.Fatalf("old clearance released a new trial: %q, trial=%v", reason, trial)
		}
	})
}

// A stage may finish after handling a request error itself. Its success alone
// cannot clear billing protection. The unused trial and its slot remain free
// for the next job to get a verdict.
func TestCLIColdTrialWithoutDisposition(t *testing.T) {
	st, set := poolSettings(t)
	p := cliTrialProvider(t, set)
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	release := acquired(t, "trial", pool, jobCtx("owner"), p.ID)
	ev := RequestEvent{Phase: RequestStart, ProviderID: p.ID, CallID: "call", N: 1}
	pool.trialEvent("owner", ev)
	ev.Phase, ev.Outcome = RequestEnd, model.LLMOutcomeCanceled
	pool.trialEvent("owner", ev)
	release()
	pool.trialEnded("owner", true)
	if reason, free := holdGate(pool, p.ID, time.Now()); reason != model.WaitAPISlot || !free {
		t.Fatalf("after stage completion without billing disposition: reason %q, trial free %v", reason, free)
	}
	acquired(t, "next trial", pool, jobCtx("peer"), p.ID)()
}

func TestCLITrialOrdinaryAdmission(t *testing.T) {
	for _, mode := range []string{"overage_allowed", "ordinary_plan_limit"} {
		t.Run(mode, func(t *testing.T) {
			st, set := poolSettings(t)
			p := cliTrialProvider(t, set)
			clock := newFakeNow(time.Now())
			pool := NewPoolWithSettings(st, set, PoolOptions{Now: clock.Now})
			if mode == "overage_allowed" {
				on := true
				if _, err := set.UpdateProvider(t.Context(), p.ID, settings.ProviderInput{AllowPaidOverage: &on}); err != nil {
					t.Fatal(err)
				}
			} else {
				pool.NoteProviderWait(PlanLimit(p.ID, time.Time{}, "", planErr("llm.test.plan_limit")))
				clock.Set(clock.Now().Add(PlanLimitProbeInterval))
			}
			first := acquired(t, "trial", pool, jobCtx("owner"), p.ID)
			defer first()
			pool.trialEvent("owner", RequestEvent{Phase: RequestPhase, ProviderID: p.ID, StreamPhase: model.LLMPhaseWriting})
			acquired(t, "peer after writing", pool, jobCtx("peer"), p.ID)()
		})
	}
}
