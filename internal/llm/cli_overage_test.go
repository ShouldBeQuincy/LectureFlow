// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/claudecli"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// The pause for paid overage and the requests that wait for an API pool
// slot meanwhile; AllowCLIOverageProbe (the settings page's "重新检测").
// From the moment one request is let through until its answer, exactly one
// attempt of the provider runs the CLI.

// Seed the billing gate in tests that arrange a pause before the request
// being exercised. No sign-in or displayed account observation is implied.
func noteCLILimits(id string, l *claudecli.Limits) (bool, time.Time) {
	if l == nil { // as the wire's: a state that says nothing changes nothing
		return false, time.Time{}
	}
	allow := cliRT.runtime().allowOverage(id)
	cliRT.mu.Lock()
	defer cliRT.mu.Unlock()
	v := cliRT.applyOverageLocked(id, l, allow, cliAdmitCurrent)
	return v.paused, v.until
}

// slotPool is an API pool of a fixed number of slots that blocks like the
// scheduler's, and a ProviderWaitNoter that records the wait signals told
// to it with the slots in use at that moment.
type slotPool struct {
	sem chan struct{}

	mu        sync.Mutex
	waiting   int // requests blocked in Acquire now
	acquired  int
	inUse     int
	notes     []error
	noteInUse []int
}

func newSlotPool(slots int) *slotPool { return &slotPool{sem: make(chan struct{}, slots)} }

func (p *slotPool) Acquire(ctx context.Context, provider string) (func(), error) {
	p.mu.Lock()
	p.waiting++
	p.mu.Unlock()
	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		p.mu.Lock()
		p.waiting--
		p.mu.Unlock()
		return nil, ctx.Err()
	}
	p.mu.Lock()
	p.waiting--
	p.acquired++
	p.inUse++
	p.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			p.inUse--
			p.mu.Unlock()
			<-p.sem
		})
	}, nil
}

func (p *slotPool) NoteProviderWait(err error) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.notes = append(p.notes, err)
	p.noteInUse = append(p.noteInUse, p.inUse)
	_, ok := sched.AsProviderWait(err)
	return ok
}

func (p *slotPool) state() (waiting, acquired int, notes []error, noteInUse []int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waiting, p.acquired, append([]error(nil), p.notes...), append([]int(nil), p.noteInUse...)
}

// waitBlocked waits until n requests are blocked in the pool's Acquire.
func (p *slotPool) waitBlocked(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if w, _, _, _ := p.state(); w >= n {
			return
		}
		if time.Now().After(deadline) {
			w, _, _, _ := p.state()
			t.Fatalf("%d requests blocked in Acquire, want %d", w, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// completeAll runs n requests at once and returns their answers' texts and
// errors, in no particular order.
func completeAll(tc *cliTestClient, n int) (texts []string, errs []error) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			texts = append(texts, res.Text)
		}()
	}
	wg.Wait()
	return texts, errs
}

// cliMustWaitOverage fails unless err is the overage wait until until.
func cliMustWaitOverage(t *testing.T, err error, providerID string, until time.Time) {
	t.Helper()
	mustCode(t, err, CodeCLIPlanLimit, true, "reason", "overage")
	mustWait(t, err, providerID, model.WaitPlanLimit, until, sched.DetailOverage)
}

// An answer that draws on paid overage pauses the provider while other
// requests wait for a slot: the pool is told at once (the slot still held),
// and each of those requests, once it has a slot, gets the overage wait and
// runs nothing.
func TestCLIOveragePauseReachesRequestsWaitingForASlot(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	sp := newSlotPool(1)
	tc.c.pool = sp
	reset := time.Now().Add(time.Hour).Truncate(time.Second)
	f.script("run-1", "sleep 1500ms\n"+cliSuccessScript("first", cliRateLimitAt(true, reset.Unix()), cliUsage))
	f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0) // must not run

	first := make(chan error, 1)
	go func() {
		res, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
		if err == nil && res.Text != "first" {
			err = errors.New("first answer " + res.Text)
		}
		first <- err
	}()
	if !f.waitRuns(1, 30*time.Second) {
		t.Fatal("the first run did not start")
	}
	const others = 4
	var texts []string
	var errs []error
	done := make(chan struct{})
	go func() {
		texts, errs = completeAll(tc, others)
		close(done)
	}()
	sp.waitBlocked(t, others) // they passed the first check: no pause yet
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	<-done
	if len(texts) != 0 || len(errs) != others {
		t.Fatalf("answers %v, errors %d", texts, len(errs))
	}
	for _, err := range errs {
		cliMustWaitOverage(t, err, tc.p.ID, reset)
	}
	if n := len(f.runs()); n != 1 {
		t.Errorf("%d runs, want 1", n)
	}
	_, acquired, notes, noteInUse := sp.state()
	if acquired != 1+others {
		t.Errorf("%d slots taken, want %d (each waiting request got one)", acquired, 1+others)
	}
	if len(notes) != 1 || noteInUse[0] != 1 {
		t.Fatalf("notes %v (slots in use %v), want one while the slot was held", notes, noteInUse)
	}
	w, ok := sched.AsProviderWait(notes[0])
	if !ok || w.Reason != model.WaitPlanLimit || w.Detail != sched.DetailOverage || !w.Until.Equal(reset) || w.ProviderID != tc.p.ID {
		t.Errorf("note %+v", w)
	}
}

// runsAfter fails unless every run but the first started at least d after
// the first one (the probe's answer came d after its start at the
// earliest: nothing else ran meanwhile).
func runsAfter(t *testing.T, runs []fakeCLICall, d time.Duration) {
	t.Helper()
	if len(runs) == 0 {
		t.Fatal("no run")
	}
	first := runs[0].At
	for i, r := range runs[1:] {
		if gap := time.Duration(r.At - first); gap < d {
			t.Errorf("run %d started %s after the probe's, while the probe was running", i+2, gap)
		}
	}
}

// AllowCLIOverageProbe while requests wait for a slot (more than the slots):
// exactly one of them runs the CLI; the others wait for its answer —
// giving their slots back — and get no wait signal before it. The answer
// still draws on overage: they get the overage wait (paused again, no check
// allowed any more); it does not: the pause is lifted and every one of them
// runs.
func TestAllowCLIOverageProbe(t *testing.T) {
	for _, still := range []bool{true, false} {
		name := "overage still used"
		if !still {
			name = "overage no longer used"
		}
		t.Run(name, func(t *testing.T) {
			f := useFakeCLI(t)
			tc := newCLITestClient(t)
			sp := newSlotPool(2)
			tc.c.pool = sp
			reset1 := time.Now().Add(time.Hour).Truncate(time.Second)
			reset2 := time.Now().Add(6 * time.Hour).Truncate(time.Second)
			f.script("run-1", "sleep 1s\n"+cliSuccessScript("probe", cliRateLimitAt(still, reset2.Unix()), cliUsage))
			f.script("run", cliSuccessScript("after", cliRateLimitAt(false, reset2.Unix()), cliUsage))

			// The test holds both slots; five requests pass the first check
			// (no pause yet) and wait for one.
			ctx := context.Background()
			rel1, _ := sp.Acquire(ctx, tc.p.ID)
			rel2, _ := sp.Acquire(ctx, tc.p.ID)
			const n = 5
			var texts []string
			var errs []error
			done := make(chan struct{})
			go func() {
				texts, errs = completeAll(tc, n)
				close(done)
			}()
			sp.waitBlocked(t, n)
			// Paused meanwhile; "重新检测" allows one check.
			if paused, _ := noteCLILimits(tc.p.ID, &claudecli.Limits{ResetsAt: &reset1, Overage: claudecli.Overage{InUse: true, Known: true}}); !paused {
				t.Fatal("not paused")
			}
			if !AllowCLIOverageProbe(tc.p.ID) || !CLIOveragePaused(tc.p.ID) {
				t.Fatal("AllowCLIOverageProbe: not paused before, or the pause was lifted")
			}
			rel1()
			rel2()
			<-done

			_, _, notes, _ := sp.state()
			if still {
				if len(texts) != 1 || texts[0] != "probe" || len(errs) != n-1 {
					t.Fatalf("answers %v, %d errors", texts, len(errs))
				}
				for _, err := range errs {
					cliMustWaitOverage(t, err, tc.p.ID, reset2) // after the answer: the new pause
				}
				if k := len(f.runs()); k != 1 {
					t.Fatalf("%d runs, want only the probe's", k)
				}
				if !CLIOveragePaused(tc.p.ID) {
					t.Fatal("not paused again")
				}
				if len(notes) != 1 {
					t.Fatalf("notes %v", notes)
				}
				if w, _ := sched.AsProviderWait(notes[0]); w == nil || !w.Until.Equal(reset2) {
					t.Errorf("note %+v", w)
				}
				// A new pause: the check was used; the next request waits.
				_, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
				cliMustWaitOverage(t, err, tc.p.ID, reset2)
				if k := len(f.runs()); k != 1 {
					t.Errorf("%d runs after the pause came back", k)
				}
				return
			}
			if len(errs) != 0 || len(texts) != n {
				t.Fatalf("answers %v, errors %v", texts, errs)
			}
			probes := 0
			for _, s := range texts {
				if s == "probe" {
					probes++
				}
			}
			if probes != 1 {
				t.Errorf("answers %v", texts)
			}
			runs := f.runs()
			if len(runs) != n {
				t.Fatalf("%d runs, want %d", len(runs), n)
			}
			runsAfter(t, runs, 900*time.Millisecond)
			if CLIOveragePaused(tc.p.ID) || len(notes) != 0 {
				t.Fatalf("paused %v, notes %v", CLIOveragePaused(tc.p.ID), notes)
			}
			res, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
			if err != nil || res.Text != "after" || len(f.runs()) != n+1 {
				t.Fatalf("after the pause: %+v, %v, %d runs", res, err, len(f.runs()))
			}
		})
	}
}

// A check allowed before any request: the first request is let through, the
// requests at the same time wait for it; one that got no answer (a crash)
// leaves the check to one of them, and once that one's answer lifts the
// pause the rest run.
func TestAllowCLIOverageProbeBeforeTheRequests(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	tc.c.Backoff = nil
	sp := newSlotPool(4)
	tc.c.pool = sp
	reset := time.Now().Add(time.Hour).Truncate(time.Second)
	noteCLILimits(tc.p.ID, &claudecli.Limits{ResetsAt: &reset, Overage: claudecli.Overage{InUse: true, Known: true}})
	if !AllowCLIOverageProbe(tc.p.ID) {
		t.Fatal("not paused")
	}
	f.script("run-1", "sleep 1s\nstdout "+cliInitLine+"\nexit 3\n") // no answer
	f.script("run-2", "sleep 1s\n"+cliSuccessScript("second", cliRateLimitAt(false, reset.Unix()), cliUsage))
	f.script("run", cliSuccessScript("rest", cliRateLimitAt(false, reset.Unix()), cliUsage))
	const n = 6
	texts, errs := completeAll(tc, n)
	if len(errs) != 1 || !isCode(errs[0], CodeCLICrashed) || len(texts) != n-1 {
		t.Fatalf("answers %v, errors %v", texts, errs)
	}
	seconds := 0
	for _, s := range texts {
		if s == "second" {
			seconds++
		}
	}
	runs := f.runs()
	if seconds != 1 || len(runs) != n {
		t.Fatalf("answers %v, %d runs", texts, len(runs))
	}
	// one at a time while the checks ran: the second after the first, the
	// rest after the second
	runsAfter(t, runs, 900*time.Millisecond)
	runsAfter(t, runs[1:], 900*time.Millisecond)
	if CLIOveragePaused(tc.p.ID) {
		t.Fatal("still paused")
	}
}

// A request waiting for another's probe returns at once when its context
// ends: ctx's error, nothing run, no request event (no RequestStart, no
// backoff) — at the start and once it had a slot.
func TestCLIOverageWaiterCancel(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0) // must not run
	reset := time.Now().Add(time.Hour)
	noteCLILimits(tc.p.ID, &claudecli.Limits{ResetsAt: &reset, Overage: claudecli.Overage{InUse: true, Known: true}})
	AllowCLIOverageProbe(tc.p.ID)
	p, _, probe, _ := cliRT.overageGate(tc.p.ID, 0)
	if p || probe == 0 { // the test is the probe
		t.Fatalf("paused %v, probe %v", p, probe)
	}
	stats := &sched.StatsRecorder{}
	ctx, cancel := context.WithCancel(sched.WithStatsSink(tc.ctx("sonnet", "high"), stats))
	done := make(chan error, 1)
	go func() {
		_, err := tc.c.Complete(ctx, model.RoleTranslate, "s", "u", false)
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("returned while the probe runs: %v", err)
	default:
	}
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not return after the cancel")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %s", d)
	}
	if len(f.runs()) != 0 || len(stats.Events) != 0 {
		t.Errorf("%d runs, events %+v", len(f.runs()), stats.Events)
	}

	// Once it had a slot: a request that passed the first check before the
	// probe began waits in cliAttempt, without the slot.
	cliRT.endOverageProbe(tc.p.ID, probe)
	InvalidateCLIStatus()
	sp := newSlotPool(1)
	tc.c.pool = sp
	rel, _ := sp.Acquire(context.Background(), tc.p.ID)
	ctx2, cancel2 := context.WithCancel(sched.WithStatsSink(tc.ctx("sonnet", "high"), stats))
	defer cancel2()
	done2 := make(chan error, 1)
	go func() {
		_, err := tc.c.Complete(ctx2, model.RoleTranslate, "s", "u", false)
		done2 <- err
	}()
	sp.waitBlocked(t, 1)
	noteCLILimits(tc.p.ID, &claudecli.Limits{ResetsAt: &reset, Overage: claudecli.Overage{InUse: true, Known: true}})
	AllowCLIOverageProbe(tc.p.ID)
	_, _, probe, _ = cliRT.overageGate(tc.p.ID, 0)
	if probe == 0 {
		t.Fatal("not the probe")
	}
	rel()
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, acquired, _, _ := sp.state()
		waiting, _, _, _ := sp.state()
		sp.mu.Lock()
		inUse := sp.inUse
		sp.mu.Unlock()
		if acquired == 2 && inUse == 0 && waiting == 0 {
			break // it took the slot, saw the probe and gave the slot back
		}
		if time.Now().After(deadline) {
			t.Fatalf("acquired %d, in use %d, waiting %d", acquired, inUse, waiting)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel2()
	select {
	case err := <-done2:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not return after the cancel")
	}
	if len(f.runs()) != 0 || len(stats.Events) != 0 {
		t.Errorf("%d runs, events %+v", len(f.runs()), stats.Events)
	}
	cliRT.endOverageProbe(tc.p.ID, probe)
}

// A probe whose answer says nothing of overage (no rate limit event) is a
// word on the pause all the same: it stays, the check is used, and the
// requests behind it get the overage wait — not one probe after the other.
// So too when the reset time had let it through (the passed time no longer
// lets requests through).
func TestCLIOverageProbeAnswerWithoutLimits(t *testing.T) {
	t.Run("after a check", func(t *testing.T) {
		f := useFakeCLI(t)
		tc := newCLITestClient(t)
		sp := newSlotPool(4)
		tc.c.pool = sp
		reset := time.Now().Add(time.Hour).Truncate(time.Second)
		noteCLILimits(tc.p.ID, &claudecli.Limits{ResetsAt: &reset, Overage: claudecli.Overage{InUse: true, Known: true}})
		AllowCLIOverageProbe(tc.p.ID)
		f.script("run-1", "sleep 1s\n"+cliSuccessScript("probe", "", cliUsage))
		f.script("run", cliSuccessScript("must not run", "", cliUsage))
		texts, errs := completeAll(tc, 4)
		if len(texts) != 1 || texts[0] != "probe" || len(errs) != 3 || len(f.runs()) != 1 {
			t.Fatalf("answers %v, %d errors, %d runs", texts, len(errs), len(f.runs()))
		}
		for _, err := range errs {
			cliMustWaitOverage(t, err, tc.p.ID, reset)
		}
		_, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
		cliMustWaitOverage(t, err, tc.p.ID, reset)
		if !CLIOveragePaused(tc.p.ID) || len(f.runs()) != 1 {
			t.Fatalf("paused %v, %d runs", CLIOveragePaused(tc.p.ID), len(f.runs()))
		}
		_, _, notes, _ := sp.state()
		if len(notes) != 1 {
			t.Fatalf("notes %v", notes)
		}
		if w, _ := sched.AsProviderWait(notes[0]); w == nil || !w.Until.Equal(reset) || w.Detail != sched.DetailOverage {
			t.Errorf("note %+v", w)
		}
	})
	t.Run("after the reset time", func(t *testing.T) {
		f := useFakeCLI(t)
		tc := newCLITestClient(t)
		var offset time.Duration
		old := cliNow
		cliNow = func() time.Time { return time.Now().Add(offset) }
		t.Cleanup(func() { cliNow = old })
		reset := time.Now().Add(time.Hour)
		noteCLILimits(tc.p.ID, &claudecli.Limits{ResetsAt: &reset, Overage: claudecli.Overage{InUse: true, Known: true}})
		offset = 2 * time.Hour
		f.script("run-1", cliSuccessScript("probe", "", cliUsage))
		f.script("run", cliSuccessScript("must not run", "", cliUsage))
		if res, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false); err != nil || res.Text != "probe" {
			t.Fatalf("the probe: %+v, %v", res, err)
		}
		for i := 0; i < 2; i++ {
			_, err := tc.c.Complete(tc.ctx("sonnet", "high"), model.RoleTranslate, "s", "u", false)
			cliMustWaitOverage(t, err, tc.p.ID, time.Time{})
		}
		if n := len(f.runs()); n != 1 {
			t.Fatalf("%d runs: one probe after the other", n)
		}
	})
}

// Without a pause AllowCLIOverageProbe reports false and changes nothing;
// with overage allowed for the provider neither (its pause has no effect).
// InvalidateCLIStatus still lifts every pause.
func TestAllowCLIOverageProbeWithoutPause(t *testing.T) {
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.replay("run", "a1-min-haiku-2.1.330.jsonl", 0)
	if AllowCLIOverageProbe(tc.p.ID) {
		t.Fatal("reported a pause that is not there")
	}
	cliRT.mu.Lock()
	_, made := cliRT.overage[tc.p.ID]
	cliRT.mu.Unlock()
	if made || CLIOveragePaused(tc.p.ID) {
		t.Fatal("AllowCLIOverageProbe made a pause")
	}
	if _, err := tc.c.Complete(tc.ctx("haiku", "high"), model.RoleSummary, "s", "u", false); err != nil {
		t.Fatal(err)
	}

	reset := time.Now().Add(time.Hour)
	noteCLILimits(tc.p.ID, &claudecli.Limits{ResetsAt: &reset, Overage: claudecli.Overage{InUse: true, Known: true}})
	f.configure(nil, func(string) bool { return true })
	if AllowCLIOverageProbe(tc.p.ID) {
		t.Error("reported a pause while overage is allowed")
	}
	cliRT.mu.Lock()
	o := cliRT.overage[tc.p.ID]
	cliRT.mu.Unlock()
	if o.allowProbe {
		t.Error("a check was allowed while overage is allowed")
	}
	f.configure(nil, nil)
	if !CLIOveragePaused(tc.p.ID) {
		t.Fatal("not paused")
	}
	InvalidateCLIStatus()
	if CLIOveragePaused(tc.p.ID) {
		t.Error("InvalidateCLIStatus kept the pause")
	}
}
