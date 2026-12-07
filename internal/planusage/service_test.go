// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package planusage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"lectureflow/internal/model"
)

// clock is a settable time source.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeSource answers with its next scripted result; gate (when set) holds
// each query until a value is sent on it.
type fakeSource struct {
	mu    sync.Mutex
	calls atomic.Int32
	next  []result
	gate  chan struct{}
	panic bool
}

type result struct {
	u   model.PlanUsage
	err error
}

func (f *fakeSource) push(r ...result) {
	f.mu.Lock()
	f.next = append(f.next, r...)
	f.mu.Unlock()
}

func (f *fakeSource) Usage(ctx context.Context) (model.PlanUsage, error) {
	f.calls.Add(1)
	if f.panic {
		panic("tok_test_secret in a panic")
	}
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return model.PlanUsage{}, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.next) == 0 {
		return model.PlanUsage{}, errors.New("no scripted answer")
	}
	r := f.next[0]
	f.next = f.next[1:]
	return r.u, r.err
}

// codedErr is an error with a code, like codexusage's.
type codedErr struct{ code string }

func (e codedErr) Error() string { return "coded: " + e.code }
func (e codedErr) Info() model.ErrorInfo {
	return model.ErrorInfo{Code: e.code, Params: map[string]any{"status": 503}}
}

const pid = "prov-codex-1"

var codexProvider = model.Provider{ID: pid, Name: "Codex", Type: model.ProviderCodexCompat}

func pct(v float64) *float64 { return &v }

func at(t time.Time) *time.Time { return &t }

// usage is a typical active answer fetched at t.
func usage(t time.Time) model.PlanUsage {
	return model.PlanUsage{Available: true, Plan: "plus", ManageURL: "https://chatgpt.example.invalid/usage", FetchedAt: t,
		Windows: []model.PlanWindow{
			{ID: "primary", UsedPercent: pct(12), WindowSeconds: 18000, ResetsAt: at(t.Add(2 * time.Hour))},
			{ID: "secondary", Label: "weekly test", UsedPercent: pct(40)},
		},
		Credits: &model.PlanCredits{HasCredits: true, Balance: "5.00"}}
}

// syncBuf is a log sink safe for the service's goroutines.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// changes records OnChange calls.
type changes struct {
	mu  sync.Mutex
	ids []string
	ch  chan string
}

func newChanges() *changes { return &changes{ch: make(chan string, 64)} }

func (c *changes) on(id string) {
	c.mu.Lock()
	c.ids = append(c.ids, id)
	c.mu.Unlock()
	c.ch <- id
}

func (c *changes) wait(t *testing.T) {
	t.Helper()
	select {
	case <-c.ch:
	case <-time.After(5 * time.Second):
		t.Fatal("no change callback")
	}
}

func (c *changes) none(t *testing.T) {
	t.Helper()
	select {
	case id := <-c.ch:
		t.Fatalf("unexpected change callback for %s", id)
	case <-time.After(30 * time.Millisecond):
	}
}

func newService(t *testing.T, src *fakeSource, clk *clock, ch *changes) *Service {
	t.Helper()
	o := Options{Now: clk.Now, Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(p model.Provider) (Source, bool) { return src, p.ID != "no-usage" },
	}}
	if ch != nil {
		o.OnChange = ch.on
	}
	s := New(o)
	t.Cleanup(s.Close)
	return s
}

// A query's answer is the snapshot; within MinInterval nothing is asked
// again (force: within ForceMinInterval); FetchedAt is the answer's.
func TestRefreshAndIntervals(t *testing.T) {
	clk, src, ch := newClock(), &fakeSource{}, newChanges()
	s := newService(t, src, clk, ch)
	if _, ok := s.Get(pid); ok {
		t.Fatal("a snapshot before any query")
	}
	t0 := clk.Now().Add(-time.Second)
	src.push(result{u: usage(t0)})
	u, err := s.Refresh(context.Background(), codexProvider, false)
	if err != nil || !u.Available || u.Passive || u.Stale || !u.FetchedAt.Equal(t0) || len(u.Windows) != 2 {
		t.Fatalf("refresh: %+v %v", u, err)
	}
	ch.wait(t)
	if g, ok := s.Get(pid); !ok || g.Plan != "plus" || *g.Windows[0].UsedPercent != 12 {
		t.Fatalf("get: %+v %v", g, ok)
	}
	// within MinInterval: cached, nothing asked
	clk.add(20 * time.Second)
	if _, err := s.Refresh(context.Background(), codexProvider, false); err != nil || src.calls.Load() != 1 {
		t.Fatalf("asked again within MinInterval: %d %v", src.calls.Load(), err)
	}
	// force: asked once more (20 s > 5 s)
	src.push(result{u: usage(clk.Now())}, result{u: usage(clk.Now())})
	if _, err := s.Refresh(context.Background(), codexProvider, true); err != nil || src.calls.Load() != 2 {
		t.Fatalf("force: %d %v", src.calls.Load(), err)
	}
	// force again at once: the 5 s floor
	clk.add(2 * time.Second)
	if _, err := s.Refresh(context.Background(), codexProvider, true); err != nil || src.calls.Load() != 2 {
		t.Fatalf("force within the floor: %d %v", src.calls.Load(), err)
	}
	clk.add(DefaultMinInterval)
	if _, err := s.Refresh(context.Background(), codexProvider, false); err != nil || src.calls.Load() != 3 {
		t.Fatalf("after MinInterval: %d %v", src.calls.Load(), err)
	}
	// a clock that went back does not block queries
	clk.add(-time.Hour)
	src.push(result{u: usage(clk.Now())})
	if _, err := s.Refresh(context.Background(), codexProvider, false); err != nil || src.calls.Load() != 4 {
		t.Fatalf("clock went back: %d %v", src.calls.Load(), err)
	}
}

// A failure keeps the previous answer, marked stale, with the failure's
// code; one that never answered has no snapshot; a success clears the error.
func TestRefreshFailure(t *testing.T) {
	clk, src, ch := newClock(), &fakeSource{}, newChanges()
	logs := &syncBuf{}
	s := New(Options{Now: clk.Now, OnChange: ch.on, Logger: slog.New(slog.NewTextHandler(logs, nil)),
		Sources: map[string]SourceFunc{model.AuthOAuthCodex: func(model.Provider) (Source, bool) { return src, true }}})
	t.Cleanup(s.Close)
	src.push(result{err: codedErr{"codexusage.temporary"}})
	u, err := s.Refresh(context.Background(), codexProvider, false)
	if err == nil || u.Available {
		t.Fatalf("never answered: %+v %v", u, err)
	}
	if _, ok := s.Get(pid); ok {
		t.Fatal("a snapshot without an answer")
	}
	if e := s.LastError(pid); e == nil || e.Code != "codexusage.temporary" || e.Params["status"] != 503 {
		t.Fatalf("last error: %+v", e)
	}
	ch.wait(t)
	clk.add(time.Minute)
	t1 := clk.Now()
	src.push(result{u: usage(t1)})
	if _, err := s.Refresh(context.Background(), codexProvider, false); err != nil || s.LastError(pid) != nil {
		t.Fatalf("success: %v %+v", err, s.LastError(pid))
	}
	ch.wait(t)
	clk.add(time.Minute)
	src.push(result{err: errors.New("plain failure with tok_test_secret")})
	u, err = s.Refresh(context.Background(), codexProvider, false)
	if err == nil || !u.Available || !u.Stale || !u.FetchedAt.Equal(t1) {
		t.Fatalf("stale: %+v %v", u, err)
	}
	if e := s.LastError(pid); e == nil || e.Code != CodeUnavailable || len(e.Params) != 0 {
		t.Fatalf("uncoded failure: %+v", e)
	}
	if g, _ := s.Get(pid); !g.Stale || !g.FetchedAt.Equal(t1) {
		t.Fatalf("get after failure: %+v", g)
	}
	ch.wait(t)
	if strings.Contains(logs.String(), "tok_test_secret") || !strings.Contains(logs.String(), pid) {
		t.Fatalf("log: %s", logs.String())
	}
	// the same failure again: no change to tell
	clk.add(time.Minute)
	src.push(result{err: errors.New("again")})
	_, _ = s.Refresh(context.Background(), codexProvider, false)
	ch.none(t)
	// a panicking source is a failure too
	clk.add(time.Minute)
	src.panic = true
	if _, err := s.Refresh(context.Background(), codexProvider, false); err == nil || s.LastError(pid).Code != CodeUnavailable {
		t.Fatalf("panic: %v", err)
	}
	if strings.Contains(logs.String(), "tok_test_secret") {
		t.Fatalf("panic value logged: %s", logs.String())
	}
}

// Concurrent callers share one query; a caller who gives up does not cancel
// it.
func TestRefreshSingleFlight(t *testing.T) {
	clk, src := newClock(), &fakeSource{gate: make(chan struct{})}
	s := newService(t, src, clk, nil)
	src.push(result{u: usage(clk.Now())})
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Refresh(context.Background(), codexProvider, i%2 == 0)
			results <- err
		}()
	}
	// a caller that gives up
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := s.Refresh(ctx, codexProvider, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the caller that gave up: %v", err)
	}
	src.gate <- struct{}{}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("%d queries, want 1", n)
	}
	if _, ok := s.Get(pid); !ok {
		t.Fatal("the shared answer was not kept")
	}
}

// Passive values: over nothing they are the snapshot; over an active one
// only the windows they bring change, the rest (and FetchedAt) stay; an
// older one is dropped; the same values tell nothing.
func TestNotePassive(t *testing.T) {
	clk, src, ch := newClock(), &fakeSource{}, newChanges()
	s := newService(t, src, clk, ch)
	t0 := clk.Now()
	s.Note(pid, model.PlanUsage{Available: true, FetchedAt: t0, Windows: []model.PlanWindow{{ID: "primary", UsedPercent: pct(30)}}})
	ch.wait(t)
	g, ok := s.Get(pid)
	if !ok || !g.Passive || len(g.Windows) != 1 || *g.Windows[0].UsedPercent != 30 {
		t.Fatalf("passive alone: %+v", g)
	}
	// a newer passive value replaces it
	clk.add(time.Second)
	s.Note(pid, model.PlanUsage{Available: true, Windows: []model.PlanWindow{{ID: "primary", UsedPercent: pct(31)}}})
	ch.wait(t)
	if g, _ := s.Get(pid); !g.FetchedAt.Equal(clk.Now()) || *g.Windows[0].UsedPercent != 31 {
		t.Fatalf("passive over passive: %+v", g)
	}
	// the active answer
	clk.add(time.Minute)
	ta := clk.Now()
	src.push(result{u: usage(ta)})
	if _, err := s.Refresh(context.Background(), codexProvider, true); err != nil {
		t.Fatal(err)
	}
	ch.wait(t)
	// passive over active: primary replaced, secondary, credits, plan and
	// FetchedAt kept; a new window added
	clk.add(time.Minute)
	s.Note(pid, model.PlanUsage{Available: true, Passive: true, FetchedAt: clk.Now(), Windows: []model.PlanWindow{
		{ID: "primary", UsedPercent: pct(55)}, {ID: "codex_extra", WindowSeconds: 3600}}})
	ch.wait(t)
	g, _ = s.Get(pid)
	if g.Passive || !g.FetchedAt.Equal(ta) || g.Plan != "plus" || g.Credits == nil || g.Credits.Balance != "5.00" || len(g.Windows) != 3 {
		t.Fatalf("merged: %+v", g)
	}
	if w := g.Windows[0]; w.ID != "primary" || *w.UsedPercent != 55 || w.WindowSeconds != 0 || w.ResetsAt != nil {
		t.Fatalf("primary is the passive window as reported (nothing filled in): %+v", w)
	}
	if w := g.Windows[1]; w.ID != "secondary" || w.Label != "weekly test" || *w.UsedPercent != 40 {
		t.Fatalf("secondary: %+v", w)
	}
	if w := g.Windows[2]; w.ID != "codex_extra" || w.UsedPercent != nil || w.WindowSeconds != 3600 {
		t.Fatalf("added: %+v", w)
	}
	// credits from the headers replace the active ones
	s.Note(pid, model.PlanUsage{Available: true, FetchedAt: clk.Now(), Credits: &model.PlanCredits{HasCredits: false}})
	ch.wait(t)
	if g, _ := s.Get(pid); g.Credits == nil || g.Credits.HasCredits || g.Credits.Balance != "" {
		t.Fatalf("credits: %+v", g.Credits)
	}
	// older than the active snapshot: dropped
	s.Note(pid, model.PlanUsage{Available: true, FetchedAt: ta.Add(-time.Hour), Windows: []model.PlanWindow{{ID: "primary", UsedPercent: pct(1)}}})
	ch.none(t)
	if g, _ := s.Get(pid); *g.Windows[0].UsedPercent != 55 {
		t.Fatalf("an older passive value was taken: %+v", g.Windows[0])
	}
	// the same values: no change
	s.Note(pid, model.PlanUsage{Available: true, FetchedAt: clk.Now(), Windows: []model.PlanWindow{{ID: "primary", UsedPercent: pct(55)}}})
	ch.none(t)
	// a caller's later edits do not reach the stored snapshot
	g.Windows[0].UsedPercent = pct(99)
	if g2, _ := s.Get(pid); *g2.Windows[0].UsedPercent != 55 {
		t.Fatal("Get returned shared memory")
	}
}

// Note never blocks, also while a query runs and while OnChange is slow.
func TestNoteDoesNotBlock(t *testing.T) {
	clk, src := newClock(), &fakeSource{gate: make(chan struct{})}
	release := make(chan struct{})
	var calls atomic.Int32
	s := New(Options{Now: clk.Now, OnChange: func(string) { calls.Add(1); <-release },
		Sources: map[string]SourceFunc{model.AuthOAuthCodex: func(model.Provider) (Source, bool) { return src, true }}})
	defer func() {
		close(release)
		src.gate <- struct{}{}
		s.Close()
	}()
	src.push(result{u: usage(clk.Now())})
	go func() { _, _ = s.Refresh(context.Background(), codexProvider, true) }()
	done := make(chan struct{})
	go func() {
		for i := 0; i < 200; i++ {
			clk.add(time.Millisecond)
			s.Note(pid, model.PlanUsage{Available: true, Windows: []model.PlanWindow{{ID: "primary", UsedPercent: pct(float64(i))}}})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Note blocked")
	}
	if calls.Load() > 1 {
		t.Fatalf("%d callbacks at once", calls.Load())
	}
}

// Forget drops the snapshot and the error, and the answer of a query that
// was running (it may be another account's).
func TestForget(t *testing.T) {
	clk, src, ch := newClock(), &fakeSource{gate: make(chan struct{})}, newChanges()
	s := newService(t, src, clk, ch)
	s.Note(pid, usage(clk.Now()))
	ch.wait(t)
	src.push(result{u: usage(clk.Now().Add(time.Second))})
	got := make(chan model.PlanUsage, 1)
	go func() {
		u, _ := s.Refresh(context.Background(), codexProvider, true)
		got <- u
	}()
	for src.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	s.Forget(pid)
	ch.wait(t)
	src.gate <- struct{}{}
	if u := <-got; u.Available {
		t.Fatalf("the forgotten query's answer was returned: %+v", u)
	}
	if _, ok := s.Get(pid); ok || s.LastError(pid) != nil {
		t.Fatal("the answer of a query from before Forget was kept")
	}
	// nothing to forget: no callback
	s.Forget(pid)
	s.Forget("other")
	ch.none(t)
	// a new query asks at once (the old attempt is gone)
	src.push(result{u: usage(clk.Now())})
	go func() { src.gate <- struct{}{} }()
	if _, err := s.Refresh(context.Background(), codexProvider, false); err != nil || src.calls.Load() != 2 {
		t.Fatalf("after Forget: %d %v", src.calls.Load(), err)
	}
}

// No source: ErrNoSource, nothing kept; Close refuses queries and cancels
// the one running without recording a failure.
func TestNoSourceAndClose(t *testing.T) {
	clk, src := newClock(), &fakeSource{gate: make(chan struct{})}
	s := New(Options{Now: clk.Now, Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(p model.Provider) (Source, bool) { return src, p.ID != "no-usage" }}})
	for _, p := range []model.Provider{
		{ID: "gpt", Type: model.ProviderChatGPTPlan},
		{ID: "no-usage", Type: model.ProviderCodexCompat},
		{ID: "key", Type: model.ProviderOpenAI},
	} {
		if _, err := s.Refresh(context.Background(), p, true); !errors.Is(err, ErrNoSource) {
			t.Errorf("%s: %v", p.ID, err)
		}
	}
	errc := make(chan error, 1)
	go func() {
		_, err := s.Refresh(context.Background(), codexProvider, true)
		errc <- err
	}()
	for src.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	s.Close()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("the query at Close: %v", err)
	}
	if s.LastError(pid) != nil {
		t.Fatalf("Close recorded a failure: %+v", s.LastError(pid))
	}
	if _, err := s.Refresh(context.Background(), codexProvider, true); !errors.Is(err, ErrClosed) {
		t.Fatalf("after Close: %v", err)
	}
	s.Note(pid, usage(clk.Now()))
	if _, ok := s.Get(pid); ok {
		t.Fatal("Note after Close")
	}
	s.Close() // twice is fine
}

// R115: after Forget (a sign-out, a deletion), passive values (a late
// answer of the signed-out account) are dropped until the next successful
// active query; a failed query does not let them in. A new sign-in uses
// Reset instead (TestResetTakesPassiveValues).
func TestNoteAfterForget(t *testing.T) {
	clk, src, ch := newClock(), &fakeSource{}, newChanges()
	s := newService(t, src, clk, ch)
	s.Note(pid, usage(clk.Now()))
	ch.wait(t)
	s.Forget(pid)
	ch.wait(t)
	s.Forget("never-known") // a tombstone without a snapshot: no callback
	ch.none(t)
	late := model.PlanUsage{Available: true, Windows: []model.PlanWindow{{ID: "primary", UsedPercent: pct(90)}}}
	s.Note(pid, late)
	s.Note("never-known", late)
	ch.none(t)
	if _, ok := s.Get(pid); ok {
		t.Fatal("a passive value after Forget was taken")
	}
	src.push(result{err: codedErr{"codexusage.temporary"}})
	_, _ = s.Refresh(context.Background(), codexProvider, true)
	ch.wait(t)
	s.Note(pid, late)
	if _, ok := s.Get(pid); ok {
		t.Fatal("a failed query let passive values in")
	}
	clk.add(time.Minute)
	src.push(result{u: usage(clk.Now())})
	if _, err := s.Refresh(context.Background(), codexProvider, true); err != nil {
		t.Fatal(err)
	}
	ch.wait(t)
	clk.add(time.Second)
	s.Note(pid, late)
	ch.wait(t)
	if g, _ := s.Get(pid); *g.Windows[0].UsedPercent != 90 {
		t.Fatalf("passive values after an active answer: %+v", g.Windows[0])
	}
}

// R115: Reset (a new sign-in) drops the snapshot and the error like
// Forget, but takes passive values at once: the new account's answers show
// while every active query fails; it also lifts a Forget's seal.
func TestResetTakesPassiveValues(t *testing.T) {
	clk, src, ch := newClock(), &fakeSource{}, newChanges()
	s := newService(t, src, clk, ch)
	src.push(result{u: usage(clk.Now())})
	if _, err := s.Refresh(context.Background(), codexProvider, true); err != nil {
		t.Fatal(err)
	}
	ch.wait(t)
	s.Forget(pid) // signed out
	ch.wait(t)
	s.Reset(pid) // signed in again (nothing to drop: no callback)
	ch.none(t)
	// every active query of the new account fails (e.g. the service's protection)
	clk.add(time.Minute)
	src.push(result{err: codedErr{"codexusage.blocked"}})
	if _, err := s.Refresh(context.Background(), codexProvider, true); err == nil {
		t.Fatal("the query did not fail")
	}
	ch.wait(t)
	if _, ok := s.Get(pid); ok {
		t.Fatal("the old account's snapshot came back")
	}
	s.Note(pid, model.PlanUsage{Available: true, Windows: []model.PlanWindow{{ID: "primary", UsedPercent: pct(5)}}})
	ch.wait(t)
	if g, ok := s.Get(pid); !ok || !g.Passive || *g.Windows[0].UsedPercent != 5 {
		t.Fatalf("passive values after Reset: %+v %v", g, ok)
	}
	if e := s.LastError(pid); e == nil || e.Code != "codexusage.blocked" {
		t.Fatalf("the failure is kept: %+v", e)
	}
	// Reset drops what there is, and its error
	s.Reset(pid)
	ch.wait(t)
	if _, ok := s.Get(pid); ok || s.LastError(pid) != nil {
		t.Fatal("Reset kept the snapshot or the error")
	}
}

// ClearPassive (the CLI checked its sign-in again) also invalidates a
// receiver bound before any answer arrived: there is no snapshot yet, but
// the request it belongs to may be the old account's.
func TestClearPassiveInvalidatesReceiverBeforeFirstSample(t *testing.T) {
	clk, ch := newClock(), newChanges()
	s := newService(t, &fakeSource{}, clk, ch)
	early := s.BindNote(pid)
	if early == nil {
		t.Fatal("no receiver")
	}
	s.ClearPassive(pid)
	ch.none(t) // nothing was known: nothing to tell
	early(model.PlanUsage{Available: true, Plan: "old account", Windows: []model.PlanWindow{{ID: "primary", UsedPercent: pct(70)}}})
	if g, ok := s.Get(pid); ok {
		t.Fatalf("a receiver bound before the clearing brought its answer back: %+v", g)
	}
	ch.none(t)
	// not sealed: the next answer is taken at once
	s.Note(pid, model.PlanUsage{Available: true, Plan: "new account"})
	ch.wait(t)
	if g, ok := s.Get(pid); !ok || g.Plan != "new account" || !g.Passive {
		t.Fatalf("the answer after the clearing: %+v %v", g, ok)
	}
}

// ClearPassive drops a passive snapshot and its receivers in one step and
// keeps whatever seal Forget left: a deleted or switched-off provider stays
// sealed, one that was not is not sealed by it.
func TestClearPassiveKeepsSeal(t *testing.T) {
	clk, ch := newClock(), newChanges()
	s := newService(t, &fakeSource{}, clk, ch)
	bound := s.BindNote(pid)
	s.Note(pid, model.PlanUsage{Available: true, Plan: "team"})
	ch.wait(t)
	s.ClearPassive(pid)
	ch.wait(t)
	bound(model.PlanUsage{Available: true, Plan: "team"})
	if g, ok := s.Get(pid); ok {
		t.Fatalf("cleared, then an old receiver brought the account back: %+v", g)
	}
	s.Note(pid, model.PlanUsage{Available: true, Plan: "pro"})
	ch.wait(t)
	if g, ok := s.Get(pid); !ok || g.Plan != "pro" {
		t.Fatalf("not sealed: the next answer is taken: %+v %v", g, ok)
	}
	s.Forget(pid) // deleted or turned off
	ch.wait(t)
	s.ClearPassive(pid)
	s.ClearPassive("never-known")
	ch.none(t)
	s.Note(pid, model.PlanUsage{Available: true, Plan: "team"})
	if b := s.BindNote(pid); b != nil {
		t.Fatal("a sealed provider got a receiver after ClearPassive")
	}
	if g, ok := s.Get(pid); ok {
		t.Fatalf("ClearPassive lifted Forget's seal: %+v", g)
	}
}

// ClearPassive is for a passive-only source: an active snapshot, or a query
// running for the provider, is left alone (Reset and Forget are theirs).
func TestClearPassiveLeavesActiveSource(t *testing.T) {
	clk, src, ch := newClock(), &fakeSource{gate: make(chan struct{})}, newChanges()
	s := newService(t, src, clk, ch)
	src.push(result{u: usage(clk.Now())})
	got := make(chan error, 1)
	go func() {
		_, err := s.Refresh(context.Background(), codexProvider, true)
		got <- err
	}()
	for src.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	s.ClearPassive(pid) // a query is running
	src.gate <- struct{}{}
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	ch.wait(t)
	if g, ok := s.Get(pid); !ok || g.Passive || g.Plan != "plus" {
		t.Fatalf("the running query's answer: %+v %v", g, ok)
	}
	s.ClearPassive(pid) // an active snapshot
	ch.none(t)
	if g, ok := s.Get(pid); !ok || g.Passive {
		t.Fatalf("ClearPassive dropped an active snapshot: %+v %v", g, ok)
	}
}

// Expire: the next Refresh asks at once, even within ForceMinInterval, and
// does not take the answer of a query that started before.
func TestExpire(t *testing.T) {
	clk, src := newClock(), &fakeSource{gate: make(chan struct{})}
	s := newService(t, src, clk, nil)
	s.Expire(pid) // nothing known: nothing to do
	old := usage(clk.Now())
	old.Plan = "before"
	src.push(result{u: old})
	first := make(chan model.PlanUsage, 1)
	go func() {
		u, _ := s.Refresh(context.Background(), codexProvider, true)
		first <- u
	}()
	for src.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	s.Expire(pid) // a reset credit was used while that query ran
	after := usage(clk.Now())
	after.Plan = "after"
	src.push(result{u: after})
	second := make(chan model.PlanUsage, 1)
	go func() {
		u, _ := s.Refresh(context.Background(), codexProvider, true)
		second <- u
	}()
	src.gate <- struct{}{}
	if u := <-first; u.Plan != "before" {
		t.Fatalf("first: %+v", u)
	}
	src.gate <- struct{}{}
	if u := <-second; u.Plan != "after" || src.calls.Load() != 2 {
		t.Fatalf("second: %+v (%d queries)", u, src.calls.Load())
	}
	// within the floor, but expired: asked again
	clk.add(time.Second)
	s.Expire(pid)
	src.push(result{u: usage(clk.Now())})
	go func() { src.gate <- struct{}{} }()
	if _, err := s.Refresh(context.Background(), codexProvider, true); err != nil || src.calls.Load() != 3 {
		t.Fatalf("expired within the floor: %d %v", src.calls.Load(), err)
	}
}

// Each provider is kept apart.
func TestProvidersApart(t *testing.T) {
	clk := newClock()
	srcs := map[string]*fakeSource{"a": {}, "b": {}}
	s := New(Options{Now: clk.Now, Sources: map[string]SourceFunc{
		model.AuthOAuthCodex: func(p model.Provider) (Source, bool) { return srcs[p.ID], true }}})
	defer s.Close()
	srcs["a"].push(result{u: usage(clk.Now())})
	srcs["b"].push(result{err: codedErr{"codexusage.blocked"}})
	for _, id := range []string{"a", "b"} {
		_, _ = s.Refresh(context.Background(), model.Provider{ID: id, Type: model.ProviderCodexCompat}, false)
	}
	if _, ok := s.Get("a"); !ok || s.LastError("a") != nil {
		t.Fatal("a")
	}
	if _, ok := s.Get("b"); ok || s.LastError("b") == nil {
		t.Fatal("b")
	}
	s.Forget("a")
	if s.LastError("b") == nil {
		t.Fatal("Forget of a dropped b's error")
	}
	if got := fmt.Sprint(len(ErrorCodes)); got != "1" {
		t.Fatal(got)
	}
}

// Each query hands the test its own response channel, in actual start order.
type channelSource chan chan result

func (s channelSource) Usage(ctx context.Context) (model.PlanUsage, error) {
	reply := make(chan result, 1)
	select {
	case s <- reply:
	case <-ctx.Done():
		return model.PlanUsage{}, ctx.Err()
	}
	select {
	case r := <-reply:
		return r.u, r.err
	case <-ctx.Done():
		return model.PlanUsage{}, ctx.Err()
	}
}

func asyncRefresh(s *Service, ctx context.Context) <-chan result {
	done := make(chan result, 1)
	go func() {
		u, err := s.Refresh(ctx, codexProvider, true)
		done <- result{u: u, err: err}
	}()
	return done
}

func TestRefreshPinsSignInBeforeSelectingSource(t *testing.T) {
	for name, invalidate := range map[string]func(*Service, string){"forget": (*Service).Forget, "reset": (*Service).Reset, "expire": (*Service).Expire} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				entered, release := make(chan struct{}), make(chan struct{})
				var selections atomic.Int32
				old, fresh := &fakeSource{}, &fakeSource{}
				s := New(Options{Sources: map[string]SourceFunc{model.AuthOAuthCodex: func(model.Provider) (Source, bool) {
					if selections.Add(1) == 1 {
						close(entered)
						<-release
						return old, true
					}
					return fresh, true
				}}})
				defer s.Close()
				first := asyncRefresh(s, context.Background())
				<-entered
				invalidate(s, pid) // no snapshot yet; the factory is holding the old source
				fresh.push(result{u: model.PlanUsage{Available: true, Plan: "current"}})
				u, err := s.Refresh(context.Background(), codexProvider, false)
				close(release)
				if err != nil || u.Plan != "current" {
					t.Fatalf("current sign-in: %+v, %v", u, err)
				}
				if r := <-first; !errors.Is(r.err, context.Canceled) || r.u.Available || old.calls.Load() != 0 {
					t.Fatalf("superseded selection: %+v, old calls %d", r, old.calls.Load())
				}
				if g, _ := s.Get(pid); g.Plan != "current" || s.LastError(pid) != nil {
					t.Fatalf("after old selection returned: %+v, %v", g, s.LastError(pid))
				}
			})
		})
	}
}

func TestExpireQueuesOneRefreshAfterAllWaitersTimeOut(t *testing.T) {
	for name, old := range map[string]result{
		"old-success": {u: model.PlanUsage{Available: true, Plan: "obsolete"}},
		"old-failure": {err: codedErr{"obsolete-failure"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				src := make(channelSource, 4)
				var changes atomic.Int32
				s := New(Options{OnChange: func(string) { changes.Add(1) }, Sources: map[string]SourceFunc{
					model.AuthOAuthCodex: func(model.Provider) (Source, bool) { return src, true },
				}})
				defer s.Close()
				s.Note(pid, model.PlanUsage{Available: true, Plan: "published"})
				synctest.Wait()
				first := asyncRefresh(s, context.Background())
				oldReply := <-src
				s.Expire(pid)
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				a, b := asyncRefresh(s, ctx), asyncRefresh(s, ctx)
				for _, waiter := range []<-chan result{a, b} {
					if r := <-waiter; !errors.Is(r.err, context.DeadlineExceeded) || r.u.Plan != "published" {
						t.Fatalf("expired wait: %+v", r)
					}
				}
				if len(src) != 0 {
					t.Fatal("post-reset source ran concurrently with its predecessor")
				}
				oldReply <- old
				if r := <-first; !errors.Is(r.err, context.Canceled) {
					t.Fatalf("obsolete refresh reported success or published its source error: %+v", r)
				}
				synctest.Wait()
				if g, _ := s.Get(pid); g.Plan != "published" || g.Stale || s.LastError(pid) != nil || changes.Load() != 1 {
					t.Fatalf("old batch published: %+v, %v, changes %d", g, s.LastError(pid), changes.Load())
				}
				if len(src) != 1 {
					t.Fatalf("post-reset queries without another caller: %d, want one", len(src))
				}
				(<-src) <- result{u: model.PlanUsage{Available: true, Plan: "after"}}
				synctest.Wait()
				if g, _ := s.Get(pid); g.Plan != "after" || g.Passive || g.Stale || changes.Load() != 2 || len(src) != 0 {
					t.Fatalf("service-owned refresh: %+v, changes %d, extra queries %d", g, changes.Load(), len(src))
				}
			})
		})
	}
}

func TestInvalidationDropsQueuedBatchAndBoundReceiver(t *testing.T) {
	for name, invalidate := range map[string]func(*Service, string){"forget": (*Service).Forget, "reset": (*Service).Reset, "expire": (*Service).Expire} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				src := make(channelSource, 4)
				s := New(Options{Sources: map[string]SourceFunc{model.AuthOAuthCodex: func(model.Provider) (Source, bool) { return src, true }}})
				defer s.Close()
				initialNote := s.BindNote(pid)
				first := asyncRefresh(s, context.Background())
				oldReply := <-src
				s.Expire(pid)
				queuedNote := s.BindNote(pid)
				queued := asyncRefresh(s, context.Background())
				synctest.Wait()
				invalidate(s, pid)
				synctest.Wait()
				select {
				case r := <-queued:
					if !errors.Is(r.err, context.Canceled) || r.u.Available {
						t.Fatalf("invalidated batch: %+v", r)
					}
				default:
					t.Fatal("invalidated queue still waiting for the old source")
				}
				oldReply <- result{err: codedErr{"obsolete"}}
				if r := <-first; !errors.Is(r.err, context.Canceled) {
					t.Fatalf("obsolete error returned: %+v", r)
				}
				synctest.Wait()
				if len(src) != 0 || s.LastError(pid) != nil {
					t.Fatalf("obsolete queue ran or error survived: %d, %v", len(src), s.LastError(pid))
				}
				if name == "forget" {
					if s.BindNote(pid) != nil {
						t.Fatal("signed-out provider issued a receiver")
					}
					s.Reset(pid)
				}
				current := s.BindNote(pid)
				if current == nil {
					t.Fatal("no receiver for new requests")
				}
				current(model.PlanUsage{Available: true, Plan: "current"})
				for _, late := range []func(model.PlanUsage){initialNote, queuedNote} {
					late(model.PlanUsage{Available: true, Plan: "obsolete"})
				}
				if g, _ := s.Get(pid); g.Plan != "current" {
					t.Fatalf("late receiver changed the snapshot: %+v", g)
				}
			})
		})
	}
}

func TestThrottledRefreshReturnsLastFailure(t *testing.T) {
	for _, withSnapshot := range []bool{false, true} {
		t.Run(fmt.Sprintf("snapshot=%t", withSnapshot), func(t *testing.T) {
			clk, src := newClock(), &fakeSource{}
			s := newService(t, src, clk, nil)
			if withSnapshot {
				src.push(result{u: usage(clk.Now())})
				if _, err := s.Refresh(context.Background(), codexProvider, false); err != nil {
					t.Fatal(err)
				}
				s.Expire(pid) // a different reader makes the first post-reset query
			}
			src.push(result{err: codedErr{"codexusage.temporary"}})
			if _, err := s.Refresh(context.Background(), codexProvider, false); err == nil {
				t.Fatal("source failure missing")
			}
			calls := src.calls.Load()
			for _, force := range []bool{false, true} {
				u, err := s.Refresh(context.Background(), codexProvider, force)
				var ce *model.CodedError
				if !errors.As(err, &ce) || ce.Info.Code != "codexusage.temporary" || ce.Info.Params["status"] != 503 || u.Available != withSnapshot || u.Stale != withSnapshot {
					t.Fatalf("throttled (force %t): %+v, %v", force, u, err)
				}
				if withSnapshot && (len(u.Windows) == 0 || u.Windows[0].UsedPercent == nil || *u.Windows[0].UsedPercent != 12) {
					t.Fatalf("failure lost the previously reported 12%%: %+v", u)
				}
				ce.Info.Params["status"] = 0
			}
			if src.calls.Load() != calls || s.LastError(pid).Params["status"] != 503 {
				t.Fatal("throttle re-queried or leaked the cache's error map")
			}
			clk.add(ForceMinInterval)
			current := usage(clk.Now())
			current.Windows[0].UsedPercent = pct(3)
			src.push(result{u: current})
			for range 2 { // the fresh query and its throttled reuse
				u, err := s.Refresh(context.Background(), codexProvider, true)
				if err != nil || !u.Available || u.Stale || s.LastError(pid) != nil || len(u.Windows) == 0 || u.Windows[0].UsedPercent == nil || *u.Windows[0].UsedPercent != 3 || src.calls.Load() != calls+1 {
					t.Fatalf("recovery: %+v, %v, calls %d", u, err, src.calls.Load())
				}
			}
		})
	}
}

// A reset-only report carries no percentage of its own. Exercise the actual
// public cache and JSON shape for cold, same-period and rollover snapshots.
func TestPassiveResetOnlyWindowJSON(t *testing.T) {
	for _, tt := range []struct {
		name, seed string
		rollover   bool
		wantPct    bool
	}{
		{"empty", "", false, false},
		{"same-active", "active", false, true},
		{"same-passive", "passive", false, true},
		{"rollover-active", "active", true, false},
		{"rollover-passive", "passive", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clk, src := newClock(), &fakeSource{}
			s := newService(t, src, clk, nil)
			reset := clk.Now().Add(5 * time.Hour) // 14:00
			seed := model.PlanUsage{Available: true, FetchedAt: clk.Now(), Windows: []model.PlanWindow{
				{ID: "primary", ResetsAt: &reset, UsedPercent: pct(37.5), WindowSeconds: 18000},
			}}
			switch tt.seed {
			case "active":
				src.push(result{u: seed})
				if _, err := s.Refresh(context.Background(), codexProvider, false); err != nil {
					t.Fatal(err)
				}
			case "passive":
				s.Note(pid, seed)
			}
			end := reset
			if tt.rollover {
				end = end.Add(5 * time.Hour) // 19:00
			}
			clk.add(time.Minute)
			s.Note(pid, model.PlanUsage{Available: true, FetchedAt: clk.Now(), Windows: []model.PlanWindow{{ID: "primary", ResetsAt: &end}}})
			u, ok := s.Get(pid)
			if !ok || !u.Available || u.Passive != (tt.seed != "active") || len(u.Windows) != 1 {
				t.Fatalf("snapshot: %+v", u)
			}
			w := u.Windows[0]
			if w.ResetsAt == nil || !w.ResetsAt.Equal(end) || (w.UsedPercent != nil) != tt.wantPct || (tt.wantPct && *w.UsedPercent != 37.5) {
				t.Fatalf("reset-only update: %+v", w)
			}
			raw, err := json.Marshal(u)
			if err != nil {
				t.Fatal(err)
			}
			var wire struct{ Windows []map[string]json.RawMessage }
			if err := json.Unmarshal(raw, &wire); err != nil || len(wire.Windows) != 1 {
				t.Fatalf("JSON: %s, %v", raw, err)
			}
			percent, present := wire.Windows[0]["used_percent"]
			if present != tt.wantPct || present && string(percent) != "37.5" || string(wire.Windows[0]["resets_at"]) != `"`+end.Format(time.RFC3339)+`"` {
				t.Fatalf("serialized window: %s", raw)
			}
		})
	}
}

func TestPassiveReportsMergeByObservationTime(t *testing.T) {
	for _, base := range []string{"passive", "active"} {
		t.Run(base, func(t *testing.T) {
			clk, src := newClock(), &fakeSource{}
			s := newService(t, src, clk, nil)
			t0 := clk.Now()
			reset, later := t0.Add(5*time.Hour), t0.Add(10*time.Hour)
			if base == "active" {
				src.push(result{u: usage(t0)})
				if _, err := s.Refresh(context.Background(), codexProvider, true); err != nil {
					t.Fatal(err)
				}
			}
			note := func(minute int, credits *model.PlanCredits, windows ...model.PlanWindow) {
				s.Note(pid, model.PlanUsage{Available: true, FetchedAt: t0.Add(time.Duration(minute) * time.Minute), Credits: credits, Windows: windows})
			}
			note(4, &model.PlanCredits{HasCredits: true, Balance: "8"}, model.PlanWindow{ID: "primary", ResetsAt: &reset, UsedPercent: pct(37.5)})
			note(8, &model.PlanCredits{HasCredits: true}, model.PlanWindow{ID: "primary", ResetsAt: &reset, WindowSeconds: 18000})
			note(6, &model.PlanCredits{HasCredits: true, Balance: "7"}, model.PlanWindow{ID: "primary", ResetsAt: &reset, UsedPercent: pct(55)})
			note(5, &model.PlanCredits{HasCredits: true, Balance: "99"}, model.PlanWindow{ID: "primary", ResetsAt: &reset, UsedPercent: pct(10)})
			note(3, nil, model.PlanWindow{ID: "weekly", ResetsAt: &later, UsedPercent: pct(0)})
			u, _ := s.Get(pid)
			wantAt := t0.Add(8 * time.Minute)
			if base == "active" {
				wantAt = t0
			}
			if !u.FetchedAt.Equal(wantAt) || u.Passive != (base == "passive") || u.Credits == nil || u.Credits.Balance != "7" {
				t.Fatalf("snapshot or credits regressed: %+v", u)
			}
			if w := u.Windows[0]; w.UsedPercent == nil || *w.UsedPercent != 55 || w.WindowSeconds != 18000 || w.ResetsAt == nil || !w.ResetsAt.Equal(reset) {
				t.Fatalf("same-period fields: %+v", w)
			}
			if w := u.Windows[len(u.Windows)-1]; w.ID != "weekly" || w.UsedPercent == nil || *w.UsedPercent != 0 {
				t.Fatalf("older disjoint window with a reported zero: %+v", w)
			}
			note(9, nil, model.PlanWindow{ID: "primary", ResetsAt: &later})
			note(7, nil, model.PlanWindow{ID: "primary", ResetsAt: &reset, UsedPercent: pct(80)})
			u, _ = s.Get(pid)
			if w := u.Windows[0]; w.ResetsAt == nil || !w.ResetsAt.Equal(later) || w.UsedPercent != nil || w.WindowSeconds != 0 {
				t.Fatalf("old period carried into new one: %+v", w)
			}
			if u.Credits == nil || u.Credits.Balance != "7" || u.Windows[len(u.Windows)-1].ID != "weekly" {
				t.Fatalf("rollover erased unrelated data: %+v", u)
			}
			note(10, &model.PlanCredits{HasCredits: false})
			note(12, &model.PlanCredits{HasCredits: true})
			note(7, &model.PlanCredits{HasCredits: true, Balance: "obsolete"})
			u, _ = s.Get(pid)
			if c := u.Credits; c == nil || !c.HasCredits || c.Balance != "" {
				t.Fatalf("credit status change resurrected an old balance: %+v", c)
			}
		})
	}
}

// The Claude Code CLI reports a status per window (allowed, allowed_warning,
// rejected). It merges like the other fields: by its own observation time,
// kept when a later report of the same period omits it, dropped on rollover.
func TestPassiveWindowStatus(t *testing.T) {
	clk := newClock()
	s := newService(t, &fakeSource{}, clk, nil)
	t0 := clk.Now()
	reset, later := t0.Add(5*time.Hour), t0.Add(10*time.Hour)
	note := func(minute int, w model.PlanWindow) {
		s.Note(pid, model.PlanUsage{Available: true, FetchedAt: t0.Add(time.Duration(minute) * time.Minute), Windows: []model.PlanWindow{w}})
	}
	status := func() string {
		u, ok := s.Get(pid)
		if !ok || len(u.Windows) != 1 {
			t.Fatalf("snapshot: %+v", u)
		}
		return u.Windows[0].Status
	}
	note(2, model.PlanWindow{ID: "seven_day", ResetsAt: &reset, Status: "allowed_warning", UsedPercent: pct(80)})
	if got := status(); got != "allowed_warning" {
		t.Fatalf("reported status lost: %q", got)
	}
	note(3, model.PlanWindow{ID: "seven_day", ResetsAt: &reset, UsedPercent: pct(85)})
	if got := status(); got != "allowed_warning" {
		t.Fatalf("a later report without a status erased it: %q", got)
	}
	note(5, model.PlanWindow{ID: "seven_day", ResetsAt: &reset, Status: "rejected"})
	note(4, model.PlanWindow{ID: "seven_day", ResetsAt: &reset, Status: "allowed"})
	if got := status(); got != "rejected" {
		t.Fatalf("an older report rewound the status: %q", got)
	}
	note(6, model.PlanWindow{ID: "seven_day", ResetsAt: &later, UsedPercent: pct(1)})
	if got := status(); got != "" {
		t.Fatalf("the old period's status carried into the new one: %q", got)
	}
}

func TestBoundReportsFinishingInReverseOrder(t *testing.T) {
	clk := newClock()
	s := newService(t, &fakeSource{}, clk, nil)
	first, second := s.BindNote(pid), s.BindNote(pid) // identical start timestamps
	reset := clk.Now().Add(5 * time.Hour)
	clk.add(time.Minute)
	received := clk.Now()
	second(model.PlanUsage{Available: true, FetchedAt: received,
		Windows: []model.PlanWindow{{ID: "primary", ResetsAt: &reset, UsedPercent: pct(64)}},
		Credits: &model.PlanCredits{HasCredits: true, Balance: "4"}})
	clk.add(time.Minute)
	late := model.PlanUsage{Available: true, FetchedAt: clk.Now(),
		Windows: []model.PlanWindow{{ID: "primary", ResetsAt: &reset, UsedPercent: pct(22)}},
		Credits: &model.PlanCredits{HasCredits: true, Balance: "8"}}
	first(late)
	u, _ := s.Get(pid)
	if !u.FetchedAt.Equal(received) || len(u.Windows) != 1 || u.Windows[0].UsedPercent == nil || *u.Windows[0].UsedPercent != 64 || u.Credits == nil || u.Credits.Balance != "4" {
		t.Fatalf("late request rewound a field or made old data look new: %+v", u)
	}
	late.Windows[0].WindowSeconds = 18000
	late.Windows = append(late.Windows, model.PlanWindow{ID: "secondary", UsedPercent: pct(0)})
	first(late)
	u, _ = s.Get(pid)
	if !u.FetchedAt.Equal(late.FetchedAt) || len(u.Windows) != 2 || u.Windows[0].UsedPercent == nil || *u.Windows[0].UsedPercent != 64 || u.Windows[0].WindowSeconds != 18000 || u.Windows[1].ID != "secondary" || u.Windows[1].UsedPercent == nil || *u.Windows[1].UsedPercent != 0 || u.Credits == nil || u.Credits.Balance != "4" {
		t.Fatalf("late request's disjoint or same-period fields: %+v", u)
	}
}

func TestActiveAnswerKeepsOnlyLaterPassiveFields(t *testing.T) {
	clk, src := newClock(), &fakeSource{}
	s := newService(t, src, clk, nil)
	t0 := clk.Now()
	reset := t0.Add(5 * time.Hour)
	s.Note(pid, model.PlanUsage{Available: true, FetchedAt: t0, Windows: []model.PlanWindow{
		{ID: "primary", ResetsAt: &reset, UsedPercent: pct(2)}, {ID: "older-only"},
	}, Credits: &model.PlanCredits{HasCredits: true, Balance: "old"}})
	s.Note(pid, model.PlanUsage{Available: true, FetchedAt: t0.Add(2 * time.Minute), Windows: []model.PlanWindow{
		{ID: "primary", ResetsAt: &reset, WindowSeconds: 18000}, {ID: "later-only"},
	}, Credits: &model.PlanCredits{HasCredits: true}})
	active := model.PlanUsage{Available: true, FetchedAt: t0.Add(time.Minute), Windows: []model.PlanWindow{
		{ID: "primary", ResetsAt: &reset, UsedPercent: pct(10)},
	}, Credits: &model.PlanCredits{HasCredits: true, Balance: "current"}}
	src.push(result{u: active})
	u, err := s.Refresh(context.Background(), codexProvider, true)
	if err != nil || u.Passive || !u.FetchedAt.Equal(active.FetchedAt) || len(u.Windows) != 2 || u.Windows[1].ID != "later-only" || u.Credits == nil || u.Credits.Balance != "current" {
		t.Fatalf("active answer and newer observations: %+v, %v", u, err)
	}
	if w := u.Windows[0]; w.UsedPercent == nil || *w.UsedPercent != 10 || w.WindowSeconds != 18000 {
		t.Fatalf("field timestamps lost: %+v", w)
	}
}

// Pause a failed query after it published to its original entry but before
// its waiting caller receives the answer.
type gatedLog struct{ entered, release chan struct{} }

func (l gatedLog) Write(b []byte) (int, error) {
	close(l.entered)
	<-l.release
	return len(b), nil
}

func TestResetBeforeRefreshResultDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := gatedLog{make(chan struct{}), make(chan struct{})}
		src := &fakeSource{}
		s := New(Options{Logger: slog.New(slog.NewTextHandler(log, nil)), Sources: map[string]SourceFunc{
			model.AuthOAuthCodex: func(model.Provider) (Source, bool) { return src, true },
		}})
		defer s.Close()
		s.Note(pid, model.PlanUsage{Available: true, Plan: "former"})
		src.push(result{err: codedErr{"former-error"}})
		first := asyncRefresh(s, context.Background())
		<-log.entered
		s.Reset(pid)
		s.Note(pid, model.PlanUsage{Available: true, Plan: "current"})
		close(log.release)
		if r := <-first; r.u.Available || !errors.Is(r.err, context.Canceled) {
			t.Fatalf("old result delivered after sign-in: %+v", r)
		}
		if u, _ := s.Get(pid); u.Plan != "current" || s.LastError(pid) != nil {
			t.Fatalf("new sign-in: %+v, %v", u, s.LastError(pid))
		}
	})
}

func TestThrottledFailureWithFreshPassiveSnapshot(t *testing.T) {
	clk, src := newClock(), &fakeSource{}
	s := newService(t, src, clk, nil)
	src.push(result{err: codedErr{"codexusage.temporary"}})
	if _, err := s.Refresh(context.Background(), codexProvider, false); err == nil {
		t.Fatal("source failure missing")
	}
	clk.add(time.Second)
	s.Note(pid, model.PlanUsage{Available: true, Plan: "reported"})
	u, err := s.Refresh(context.Background(), codexProvider, true)
	if err == nil || errorInfo(err).Code != "codexusage.temporary" || !u.Passive || u.Stale || u.Plan != "reported" || src.calls.Load() != 1 {
		t.Fatalf("new passive data hid the active failure: %+v, %v, calls %d", u, err, src.calls.Load())
	}
}

func TestOnChangeCanClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := make(channelSource, 1)
		var calls atomic.Int32
		var s *Service
		returned := make(chan struct{})
		s = New(Options{Sources: map[string]SourceFunc{model.AuthOAuthCodex: func(model.Provider) (Source, bool) { return src, true }}, OnChange: func(string) {
			if calls.Add(1) == 1 {
				s.Note("another", model.PlanUsage{Available: true})
				s.Close()
				close(returned)
			}
		}})
		first := asyncRefresh(s, context.Background())
		<-src
		s.Note(pid, model.PlanUsage{Available: true, Plan: "known"})
		synctest.Wait()
		select {
		case <-returned:
		default:
			t.Fatal("Close waited for the OnChange that called it")
		}
		if r := <-first; !errors.Is(r.err, context.Canceled) {
			t.Fatalf("running query at callback shutdown: %+v", r)
		}
		<-s.done
		if g, _ := s.Get(pid); g.Plan != "known" || s.LastError(pid) != nil || calls.Load() != 1 {
			t.Fatalf("shutdown: %+v, error %v, callbacks %d", g, s.LastError(pid), calls.Load())
		}
		if _, err := s.Refresh(context.Background(), codexProvider, true); !errors.Is(err, ErrClosed) {
			t.Fatalf("refresh after callback closed service: %v", err)
		}
	})
}

// Bind's check (review finding 3, 2026-11-28): a request binds, reads its
// credentials, then asks whether the binding went stale meanwhile. It is
// stale exactly when BindNote would now give another receiver: after Reset,
// Expire, ClearPassive and Forget, and, for a forgotten provider (no
// receiver), once its seal is lifted. Passive values do not make it stale,
// and Close makes nothing stale.
func TestBindTellsStale(t *testing.T) {
	clk := newClock()
	s := newService(t, &fakeSource{}, clk, nil)
	window := func(v float64) model.PlanUsage {
		return model.PlanUsage{Available: true, Windows: []model.PlanWindow{{ID: "primary", UsedPercent: pct(v)}}}
	}
	used := func() float64 {
		t.Helper()
		if g, ok := s.Get(pid); ok && len(g.Windows) == 1 && g.Windows[0].UsedPercent != nil {
			return *g.Windows[0].UsedPercent
		}
		return -1
	}
	for _, tc := range []struct {
		name string
		drop func()
	}{
		{"reset", func() { s.Reset(pid) }},
		{"expire", func() { s.Expire(pid) }},
		{"clear passive", func() { s.ClearPassive(pid) }},
	} {
		note, stale := s.Bind(pid)
		if note == nil || stale == nil || stale() {
			t.Fatalf("%s: a fresh binding: receiver %v, check %v", tc.name, note != nil, stale != nil)
		}
		s.Note(pid, window(10))
		if stale() {
			t.Fatalf("%s: a passive value made the binding stale", tc.name)
		}
		tc.drop()
		if !stale() {
			t.Fatalf("%s: the binding is not stale", tc.name)
		}
		clk.add(time.Second)
		note(window(20))
		if got := used(); got == 20 {
			t.Fatalf("%s: a stale receiver was taken", tc.name)
		}
		again, check := s.Bind(pid)
		if again == nil || check == nil || check() {
			t.Fatalf("%s: the binding made again", tc.name)
		}
		clk.add(time.Second)
		again(window(30))
		if got := used(); got != 30 {
			t.Fatalf("%s: the receiver bound again: %v%%, want 30%%", tc.name, got)
		}
		s.Reset(pid)
	}

	// Forget: the binding is stale; a forgotten provider has no receiver,
	// and that stays so (not stale) until its seal is lifted.
	_, stale := s.Bind(pid)
	s.Forget(pid)
	if !stale() {
		t.Fatal("forget: the binding is not stale")
	}
	none, sealed := s.Bind(pid)
	if none != nil || sealed == nil || sealed() {
		t.Fatalf("forgotten: receiver %v, check %v", none != nil, sealed != nil)
	}
	s.Forget(pid)
	if sealed() {
		t.Fatal("forgotten again: stale")
	}
	s.Reset(pid) // a new sign-in lifts the seal
	if !sealed() {
		t.Fatal("the seal was lifted, but the binding without a receiver is not stale")
	}
	if note, _ := s.Bind(pid); note == nil {
		t.Fatal("no receiver after the seal was lifted")
	}

	// Close: nothing is stale, and nothing can be bound.
	_, live := s.Bind(pid)
	s.Close()
	if live() {
		t.Fatal("closed: stale")
	}
	if note, check := s.Bind(pid); note != nil || check != nil {
		t.Fatal("closed: a binding")
	}
	if note, check := s.Bind(""); note != nil || check != nil {
		t.Fatal("no provider id: a binding")
	}
}
