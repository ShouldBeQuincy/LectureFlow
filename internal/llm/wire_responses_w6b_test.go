// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/config"
	"lectureflow/internal/db"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
)

// Task W6b (oai-step3): the wait signals reach the API pool before the slot
// is released (ProviderWaitNoter), the truncation step reads the provider's
// cached catalog, parseRetryAfter takes a Retry-After that is no delay as
// none, and the subscription wire's time limit has its own code.

const planLimitBody = `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"limit"}}`

// noterPool is the subscription tests' feedbackPool that also implements
// ProviderWaitNoter. seq records, in order, every slot taken ("acquire") and
// given back ("release"), every note ("note") and every renewal of the
// sign-in ("rejected", seqAuth).
type noterPool struct {
	*feedbackPool
	smu   sync.Mutex
	seq   []string
	notes []error
	// inUse: the slots in use when each note came.
	inUse []int
}

func (p *noterPool) log(s string) {
	p.smu.Lock()
	p.seq = append(p.seq, s)
	p.smu.Unlock()
}

func (p *noterPool) Acquire(ctx context.Context, provider string) (func(), error) {
	release, err := p.feedbackPool.Acquire(ctx, provider)
	if err != nil {
		return nil, err
	}
	p.log("acquire")
	var once sync.Once
	return func() {
		once.Do(func() {
			p.log("release")
			release()
		})
	}, nil
}

func (p *noterPool) NoteProviderWait(err error) bool {
	fp := &p.feedbackPool.fakePool
	fp.mu.Lock()
	inUse := fp.inUse
	fp.mu.Unlock()
	p.smu.Lock()
	p.seq = append(p.seq, "note")
	p.notes = append(p.notes, err)
	p.inUse = append(p.inUse, inUse)
	p.smu.Unlock()
	_, ok := sched.AsProviderWait(err)
	return ok
}

func (p *noterPool) state() (seq string, notes []error, inUse []int) {
	p.smu.Lock()
	defer p.smu.Unlock()
	return strings.Join(p.seq, " "), append([]error(nil), p.notes...), append([]int(nil), p.inUse...)
}

// seqAuth is the fake sign-in that logs its renewals into the pool's seq.
type seqAuth struct {
	*fakeSubAuth
	log func(string)
}

func (a *seqAuth) Rejected(ctx context.Context, providerID, token string) (string, error) {
	a.log("rejected")
	return a.fakeSubAuth.Rejected(ctx, providerID, token)
}

// newNoteEnv is newSubEnv with a noterPool and a seqAuth.
func newNoteEnv(t *testing.T) (*subEnv, *noterPool) {
	t.Helper()
	e := newSubEnv(t)
	np := &noterPool{feedbackPool: e.pool}
	e.c.pool = np
	e.c.SetSubscriptionAuth(&seqAuth{fakeSubAuth: e.auth, log: np.log})
	return e, np
}

// A wait signal is told to the pool once, the moment the wire classified it,
// while the attempt still holds its slot — the same error the call returns.
func TestResponsesNoteProviderWaitBeforeRelease(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(e *subEnv)
		seq    string
		reason string
		posts  int
	}{
		{"plan limit", func(e *subEnv) {
			e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429, Body: planLimitBody})
		}, "acquire note release", model.WaitPlanLimit, 1},
		{"plan limit in the stream", func(e *subEnv) {
			e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesFailed, Code: "subscription_sharing_usage_limit_exceeded"})
		}, "acquire note release", model.WaitPlanLimit, 1},
		{"still refused after one renewal", func(e *subEnv) {
			e.srv.RequireAuth("Bearer never")
		}, "acquire rejected release acquire note release", model.WaitProviderAuth, 2},
		{"the sign-in needs the user", func(e *subEnv) {
			e.auth.tokenErr = &subAuthErr{msg: "not signed in", user: true}
		}, "acquire note release", model.WaitProviderAuth, 0},
		{"the renewal needs the user", func(e *subEnv) {
			e.srv.RequireAuth("Bearer never")
			e.auth.rejectErr = &subAuthErr{msg: "refresh refused", user: true}
		}, "acquire rejected note release", model.WaitProviderAuth, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, np := newNoteEnv(t)
			tc.setup(e)
			_, err := e.complete(context.Background(), false)
			w, ok := sched.AsProviderWait(err)
			if !ok || w.Reason != tc.reason || w.ProviderID != subProvider {
				t.Fatalf("err %v", err)
			}
			seq, notes, inUse := np.state()
			if seq != tc.seq {
				t.Errorf("sequence %q, want %q", seq, tc.seq)
			}
			if len(notes) != 1 || notes[0] != err {
				t.Errorf("notes %v, returned %v", notes, err)
			}
			if !slices.Equal(inUse, []int{1}) {
				t.Errorf("slots in use at the note: %v", inUse)
			}
			if n := len(e.posts()); n != tc.posts {
				t.Errorf("%d requests", n)
			}
			if e.throttles() != 0 || len(e.rec.waits) != 0 {
				t.Errorf("%d throttled, waits %v", e.throttles(), e.rec.waits)
			}
			e.check()
		})
	}
}

// Nothing else is told to the pool: answers, other failures, temporary
// sign-in failures, a renewal that worked — and never the pool's own hold
// handed back by Acquire.
func TestResponsesNoNoteWithoutWaitSignal(t *testing.T) {
	ok := llmtest.ResponsesAnswer{}
	for _, tc := range []struct {
		name  string
		setup func(e *subEnv)
		fails bool
		seq   string // "" = not checked
	}{
		{"answer", func(e *subEnv) {}, false, "acquire release"},
		{"model not found", func(e *subEnv) {
			e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 404, Body: `{"error":{"code":"model_not_found"}}`})
		}, true, "acquire release"},
		{"temporary, then answered", func(e *subEnv) {
			e.srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 503,
				Body: `{"error":{"code":"subscription_sharing_usage_unavailable"}}`}, ok)
		}, false, "acquire release acquire release"},
		{"rate limited, then answered", func(e *subEnv) {
			e.srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429,
				Body: `{"error":{"code":"rate_limit_exceeded"}}`, Header: http.Header{"Retry-After": {"1"}}}, ok)
		}, false, "acquire release acquire release"},
		{"truncated", func(e *subEnv) {
			e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete})
		}, true, "acquire release"},
		{"refusal", func(e *subEnv) {
			e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete, Reason: "content_filter"})
		}, true, "acquire release"},
		{"renewed once", func(e *subEnv) {
			e.srv.RequireAuth("Bearer " + subTokB)
		}, false, "acquire rejected release acquire release"},
		{"sign-in temporarily unavailable", func(e *subEnv) {
			e.auth.tokenErr = &subAuthErr{msg: "auth server unreachable"}
		}, true, ""},
		{"renewal temporarily unavailable", func(e *subEnv) {
			e.srv.RequireAuth("Bearer never")
			e.auth.rejectErr = &subAuthErr{msg: "refresh timed out"}
		}, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, np := newNoteEnv(t)
			tc.setup(e)
			_, err := e.complete(context.Background(), false)
			if (err != nil) != tc.fails {
				t.Fatalf("err %v", err)
			}
			if _, wait := sched.AsProviderWait(err); wait {
				t.Fatalf("a wait signal: %v", err)
			}
			seq, notes, _ := np.state()
			if len(notes) != 0 {
				t.Errorf("noted %v", notes)
			}
			if tc.seq != "" && seq != tc.seq {
				t.Errorf("sequence %q, want %q", seq, tc.seq)
			}
			if strings.Contains(seq, "note") {
				t.Errorf("sequence %q", seq)
			}
			e.check()
		})
	}
	t.Run("the pool's own hold", func(t *testing.T) {
		e, np := newNoteEnv(t)
		held := sched.PlanLimit(subProvider, time.Time{}, "", model.Errorf(CodeSubPlanLimit, map[string]any{"provider": subName}, errors.New("held")))
		e.pool.err = held
		_, err := e.complete(context.Background(), false)
		if err != held {
			t.Fatalf("err %v, want the pool's hold as it is", err)
		}
		if seq, notes, _ := np.state(); len(notes) != 0 || seq != "" {
			t.Errorf("sequence %q, notes %v", seq, notes)
		}
		if n := len(e.srv.Hits()); n != 0 {
			t.Errorf("%d requests", n)
		}
		calls, _, _ := e.auth.state()
		if calls != 0 {
			t.Errorf("%d token calls", calls)
		}
	})
}

// seqSink is a request sink that logs the request events into a noterPool's
// seq ("end:<outcome>", "backoff:<wait>"; start, phase and activity left out).
type seqSink struct{ np *noterPool }

func (s seqSink) AddUsage(p, c, h int64)          {}
func (s seqSink) Update(fn func(*model.JobStats)) {}
func (s seqSink) ReportRequest(ev sched.RequestEvent) {
	switch ev.Phase {
	case sched.RequestEnd:
		s.np.log("end:" + ev.Outcome)
	case sched.RequestBackoff:
		s.np.log("backoff:" + ev.RetryIn.String())
	}
}

// The resend with a renewed sign-in is announced as a retry with no wait
// (RequestBackoff, RetryIn 0) right after the renewal, while the refused
// attempt still holds its slot (review R108: another request of the same
// trial job woken by the release must not find the trial failed) — so that
// a provider's trial job is not held for trialSettle (sched/provider_hold.go).
// It uses none of the transport retries; a wait signal is never followed by
// one.
func TestResponsesRenewalAnnouncesRetry(t *testing.T) {
	t.Run("renewed", func(t *testing.T) {
		e, np := newNoteEnv(t)
		e.c.Backoff = nil // no transport retry left: the resend is not one
		e.srv.RequireAuth("Bearer " + subTokB)
		ctx := sched.WithStatsSink(context.Background(), seqSink{np})
		if _, err := e.complete(ctx, false); err != nil {
			t.Fatal(err)
		}
		seq, _, _ := np.state()
		if want := "acquire end:http_error rejected backoff:0s release acquire end:ok release"; seq != want {
			t.Errorf("sequence %q, want %q", seq, want)
		}
		if len(e.rec.waits) != 0 {
			t.Errorf("waited %v", e.rec.waits)
		}
		e.check()
	})
	t.Run("still refused", func(t *testing.T) {
		e, np := newNoteEnv(t)
		e.srv.RequireAuth("Bearer never")
		ctx := sched.WithStatsSink(context.Background(), seqSink{np})
		if _, err := e.complete(ctx, false); err == nil {
			t.Fatal("no error")
		}
		seq, _, _ := np.state()
		if want := "acquire end:http_error rejected backoff:0s release acquire end:http_error note release"; seq != want {
			t.Errorf("sequence %q, want %q", seq, want)
		}
	})
	t.Run("plan limit", func(t *testing.T) {
		e, np := newNoteEnv(t)
		e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429, Body: planLimitBody})
		ctx := sched.WithStatsSink(context.Background(), seqSink{np})
		if _, err := e.complete(ctx, false); err == nil {
			t.Fatal("no error")
		}
		if seq, _, _ := np.state(); seq != "acquire end:http_error note release" {
			t.Errorf("sequence %q", seq)
		}
	})
}

// cancelSink is seqSink that also cancels the request's context at the
// end event number at (1 = the first): after the answer was read and
// classified, before settleResponses runs.
type cancelSink struct {
	seqSink
	at     int
	n      *int
	cancel context.CancelFunc
}

func (s cancelSink) ReportRequest(ev sched.RequestEvent) {
	s.seqSink.ReportRequest(ev)
	if ev.Phase == sched.RequestEnd {
		if *s.n++; *s.n == s.at {
			s.cancel()
		}
	}
}

// A request cancelled once its answer was read in full (review R108): a
// used-up plan is still told to the pool (the service's word, which the
// next job would only get again); a refused sign-in is neither renewed nor
// judged to need the user. The call returns the context's error either way.
func TestResponsesCancelledAfterAnswer(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(e *subEnv)
		at    int
		seq   string
		note  string // the wait reason told to the pool; "" = none
	}{
		{"plan limit", func(e *subEnv) {
			e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429, Body: planLimitBody})
		}, 1, "acquire end:http_error note release", model.WaitPlanLimit},
		{"plan limit in the stream", func(e *subEnv) {
			e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesFailed, Code: "subscription_sharing_usage_limit_exceeded"})
		}, 1, "acquire end:http_error note release", model.WaitPlanLimit},
		{"refused sign-in", func(e *subEnv) {
			e.srv.RequireAuth("Bearer never")
		}, 1, "acquire end:http_error release", ""},
		{"still refused after the renewal", func(e *subEnv) {
			e.srv.RequireAuth("Bearer never")
		}, 2, "acquire end:http_error rejected backoff:0s release acquire end:http_error release", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, np := newNoteEnv(t)
			tc.setup(e)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ends := 0
			ctx = sched.WithStatsSink(ctx, cancelSink{seqSink: seqSink{np}, at: tc.at, n: &ends, cancel: cancel})
			_, err := e.complete(ctx, false)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err %v", err)
			}
			seq, notes, _ := np.state()
			if seq != tc.seq {
				t.Errorf("sequence %q, want %q", seq, tc.seq)
			}
			switch {
			case tc.note == "" && len(notes) != 0:
				t.Errorf("noted %v", notes)
			case tc.note != "":
				w, ok := sched.AsProviderWait(firstErr(notes))
				if len(notes) != 1 || !ok || w.Reason != tc.note || w.ProviderID != subProvider || !isCode(notes[0], CodeSubPlanLimit) {
					t.Errorf("noted %v", notes)
				}
			}
			if _, rejected, _ := e.auth.state(); len(rejected) != tc.at-1 {
				t.Errorf("renewals %v", rejected)
			}
			e.check()
		})
	}
}

func firstErr(errs []error) error {
	if len(errs) == 0 {
		return nil
	}
	return errs[0]
}

// gatedTransport holds the first request until gate is closed (arrived is
// closed when it is there); the others go at once.
type gatedTransport struct {
	rt      http.RoundTripper
	gate    chan struct{}
	arrived chan struct{}
	once    sync.Once
}

func (g *gatedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	first := false
	g.once.Do(func() { first = true; close(g.arrived) })
	if first {
		select {
		case <-g.gate:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
	return g.rt.RoundTrip(r)
}

// With the scheduler's pool: the plan limit is registered by the wire itself
// (no run ends here), and a job's request that waited for the provider's
// only slot meanwhile gets the hold instead of being sent. (Whether the note
// comes before the release is a race here; TestResponsesNoteProviderWait-
// BeforeRelease checks the order itself.)
func TestResponsesNoteProviderWaitRealPool(t *testing.T) {
	ctx := context.Background()
	st, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.SetKV(ctx, model.KVSettingsImported, "1")
	set, err := settings.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	set.Config().DataDir = t.TempDir()
	p := model.Provider{ID: subProvider, Name: subName, Type: model.ProviderChatGPTPlan, MaxConcurrency: 1, BalanceAPI: model.BalanceNone}
	if err := st.InsertProvider(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := set.Load(ctx); err != nil {
		t.Fatal(err)
	}
	pool := sched.NewPoolWithSettings(st, set, sched.PoolOptions{})
	srv := llmtest.NewResponses(t)
	srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429, Body: planLimitBody})
	gt := &gatedTransport{rt: srv.Transport(), gate: make(chan struct{}), arrived: make(chan struct{})}
	c := NewWithSettings(set, pool, nil, t.TempDir(), &http.Client{Transport: gt})
	c.Sleep = (&recorder{}).sleep
	c.SetSubscriptionAuth(&fakeSubAuth{token: subTokA, renewed: subTokB})
	t.Cleanup(func() { probeAuth.Store(nil) })
	tg := target{providerID: subProvider, providerName: subName, ptype: model.ProviderChatGPTPlan, model: subModel}
	run := func(ctx context.Context) <-chan error {
		ch := make(chan error, 1)
		go func() {
			_, err := c.completeResponses(ctx, tg, model.RoleTranslate, subSystem, subUser, false)
			ch <- err
		}()
		return ch
	}

	// An interactive request (no job: never held) takes the only slot and
	// is held at the transport.
	first := run(ctx)
	select {
	case <-gt.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the first request did not go out")
	}
	// A job's request waits for the slot.
	second := run(sched.WithJob(ctx, model.Job{ID: "01JOBW6B", Stage: model.StageTranslate}))
	time.Sleep(100 * time.Millisecond) // time to queue for the slot (it is held either way)
	close(gt.gate)

	wait := func(ch <-chan error, what string) error {
		t.Helper()
		select {
		case err := <-ch:
			return err
		case <-time.After(10 * time.Second):
			t.Fatalf("%s did not end", what)
			return nil
		}
	}
	err1 := wait(first, "the first request")
	if w, ok := sched.AsProviderWait(err1); !ok || w.Reason != model.WaitPlanLimit || !isCode(err1, CodeSubPlanLimit) {
		t.Fatalf("first: %v", err1)
	}
	err2 := wait(second, "the job's request")
	if w, ok := sched.AsProviderWait(err2); !ok || w.Reason != model.WaitPlanLimit {
		t.Fatalf("second: %v", err2)
	}
	if n := len(srv.Hits()); n != 1 {
		t.Errorf("%d requests sent, want 1 (the job's request must get the hold)", n)
	}
	if w, ok := pool.ProviderWaits()[subProvider]; !ok || w.Reason != model.WaitPlanLimit {
		t.Errorf("waits %+v", pool.ProviderWaits())
	}
	if in, _, _ := pool.ProviderStatus(subProvider); in != 0 {
		t.Errorf("slots in use: %d", in)
	}
}

// responsesCatalog reads the catalog of the provider's cached probe; nil
// without settings, without a cache or a catalog, and for a broken cache.
func TestResponsesCatalogFromProbeCache(t *testing.T) {
	ctx := context.Background()
	if got := New(config.Default(), nil, t.TempDir(), nil).responsesCatalog(ctx, subProvider); got != nil {
		t.Errorf("legacy client: %+v", got)
	}
	st, set := w6bSettings(t)
	c := NewWithSettings(set, nil, nil, t.TempDir(), nil)
	if got := c.responsesCatalog(ctx, subProvider); got != nil {
		t.Errorf("never probed: %+v", got)
	}
	catalog := []model.CatalogModel{{ID: subModel, EffortLevels: []string{"low", "medium", "high", "ultra"}, DefaultEffort: "medium"}, {ID: "gpt-other"}}
	if err := set.SetProbedModels(ctx, subProvider, model.ProbedModels{Models: []string{"gpt-other", subModel}, Catalog: catalog}); err != nil {
		t.Fatal(err)
	}
	got := c.responsesCatalog(ctx, subProvider)
	if len(got) != 2 || got[0].ID != subModel || !slices.Equal(got[0].EffortLevels, catalog[0].EffortLevels) || got[1].ID != "gpt-other" {
		t.Errorf("catalog %+v", got)
	}
	if err := set.SetProbedModels(ctx, "prov_models_only", model.ProbedModels{Models: []string{subModel}}); err != nil {
		t.Fatal(err)
	}
	if got := c.responsesCatalog(ctx, "prov_models_only"); got != nil {
		t.Errorf("no catalog: %+v", got)
	}
	if err := st.SetKV(ctx, model.KVProviderModelsPref+"prov_broken", "{not json"); err != nil {
		t.Fatal(err)
	}
	if got := c.responsesCatalog(ctx, "prov_broken"); got != nil {
		t.Errorf("broken cache: %+v", got)
	}
}

func w6bSettings(t *testing.T) (db.Store, *settings.Service) {
	t.Helper()
	ctx := context.Background()
	st, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.SetKV(ctx, model.KVSettingsImported, "1")
	set, err := settings.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	set.Config().DataDir = t.TempDir()
	return st, set
}

// A per_model type (the only one is the Codex track's, whose dialect is not
// here yet; its capabilities are used with the official dialect): the
// truncated answer is sent once more one effort lower, the levels from the
// provider's cached catalog ("ultra" is never sent); without a catalog
// there is no lower step and the truncation is final.
func TestResponsesPerModelTruncationReadsCatalog(t *testing.T) {
	ctx := context.Background()
	_, set := w6bSettings(t)
	catalog := []model.CatalogModel{{ID: subModel, EffortLevels: []string{"low", "medium", "high", "ultra"}}}
	if err := set.SetProbedModels(ctx, subProvider, model.ProbedModels{Models: []string{subModel}, Catalog: catalog}); err != nil {
		t.Fatal(err)
	}
	t.Run("one effort lower", func(t *testing.T) {
		e := newSubEnv(t)
		e.c.set = set
		tg := e.tg
		tg.ptype, tg.effort = model.ProviderCodexCompat, "high"
		plan := e.c.responsesPlanFor(ctx, tg)
		if !plan.fields.reasoning || !slices.Equal(plan.levels, []string{"low", "medium", "high"}) || plan.family != model.FamilyOpenAI {
			t.Fatalf("plan %+v", plan)
		}
		e.srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete}, llmtest.ResponsesAnswer{})
		res, err := e.c.runResponses(ctx, tg, model.RoleTranslate, subSystem, subUser, false, e.auth, plan)
		if err != nil || res.Text == "" {
			t.Fatalf("%+v %v", res, err)
		}
		posts := e.posts()
		if len(posts) != 2 {
			t.Fatalf("%d requests", len(posts))
		}
		for i, want := range []string{"high", "medium"} {
			r, _ := hitBody(t, posts[i])["reasoning"].(map[string]any)
			if r["effort"] != want {
				t.Errorf("request %d: %s", i, posts[i].Body)
			}
		}
		e.check()
	})
	t.Run("no catalog", func(t *testing.T) {
		e := newSubEnv(t)
		e.c.set = set
		tg := e.tg
		tg.providerID, tg.ptype, tg.effort = "prov_never_probed", model.ProviderCodexCompat, "high"
		plan := e.c.responsesPlanFor(ctx, tg)
		if !plan.fields.reasoning || plan.levels != nil {
			t.Fatalf("plan %+v", plan)
		}
		e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete})
		_, err := e.c.runResponses(ctx, tg, model.RoleTranslate, subSystem, subUser, false, e.auth, plan)
		if !errors.Is(err, ErrTruncated) || !isCode(err, CodeTruncated, "tried", "high/0") {
			t.Fatalf("err %v %+v", err, infoOf(err))
		}
		if n := len(e.posts()); n != 1 {
			t.Errorf("%d requests", n)
		}
	})
	t.Run("official track", func(t *testing.T) {
		// chatgpt_plan sends no effort: no reasoning field, no levels, the
		// catalog is not read.
		e := newSubEnv(t)
		e.c.set = set
		if plan := e.c.responsesPlanFor(ctx, e.tg); plan.fields.reasoning || plan.levels != nil {
			t.Fatalf("plan %+v", plan)
		}
	})
}

// parseRetryAfter: legal values as before; a number that is no delay (NaN,
// an infinity, negative, past the range of time.Duration) is no Retry-After.
func TestParseRetryAfterMalformed(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want time.Duration
		ok   bool
	}{
		{"7", 7 * time.Second, true},
		{"0", 0, true},
		{"-0", 0, true},
		{"1.5", 1500 * time.Millisecond, true},
		{" 3 ", 3 * time.Second, true},
		{"100000", MaxRetryAfter, true},
		{"9e9", MaxRetryAfter, true}, // within time.Duration: capped as before
		{"Thu, 01 Jan 1970 00:00:00 GMT", 0, true},
		{"Fri, 31 Dec 9999 23:59:59 GMT", MaxRetryAfter, true},
		{"", 0, false},
		{"soon", 0, false},
		{"1e400", 0, false},
		{"NaN", 0, false},
		{"nan", 0, false},
		{"Inf", 0, false},
		{"+Inf", 0, false},
		{"Infinity", 0, false},
		{"-Inf", 0, false},
		{"9.3e9", 0, false},
		{"1e10", 0, false},
		{"1e30", 0, false},
		{"-5", 0, false},
		{"-0.5", 0, false},
	} {
		d, ok := parseRetryAfter(tc.in)
		if d != tc.want || ok != tc.ok {
			t.Errorf("parseRetryAfter(%q) = %v, %v; want %v, %v", tc.in, d, ok, tc.want, tc.ok)
		}
		if d < 0 {
			t.Errorf("parseRetryAfter(%q): negative wait %v", tc.in, d)
		}
	}
}

// On the OpenAI-compatible wire a 429 whose Retry-After is no delay waits the
// backoff (it went again at once before), and the call log does not call it
// a Retry-After; a legal one is honoured as before.
func TestRetryAfterMalformedTakesBackoff(t *testing.T) {
	for _, tc := range []struct {
		ra   string
		want time.Duration
	}{
		{"NaN", DefaultBackoff[0]},
		{"Inf", DefaultBackoff[0]},
		{"1e30", DefaultBackoff[0]},
		{"-3", DefaultBackoff[0]},
		{"3", 3 * time.Second},
	} {
		t.Run(tc.ra, func(t *testing.T) {
			var n atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if n.Add(1) == 1 {
					w.Header().Set("Retry-After", tc.ra)
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				io.WriteString(w, okBody("fine"))
			}))
			defer srv.Close()
			c, pool, rec := newClient(t, srv.URL)
			res, err := c.Complete(context.Background(), config.RoleTranslate, "s", "u", true)
			if err != nil || res.Text != "fine" {
				t.Fatalf("res %+v err %v", res, err)
			}
			if n.Load() != 2 || !slices.Equal(rec.waits, []time.Duration{tc.want}) {
				t.Errorf("attempts %d waits %v", n.Load(), rec.waits)
			}
			if a, r := pool.counts(); a != 2 || r != 2 {
				t.Errorf("pool acquired %d released %d", a, r)
			}
		})
	}
}

// The subscription wire's Retry-After that is no delay: the backoff, exactly.
func TestResponsesRetryAfterMalformedTakesBackoff(t *testing.T) {
	for _, ra := range []string{"NaN", "+Inf", "1e30", "-1"} {
		t.Run(ra, func(t *testing.T) {
			e := newSubEnv(t)
			e.srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429,
				Body: `{"error":{"code":"rate_limit_exceeded"}}`, Header: http.Header{"Retry-After": {ra}}}, llmtest.ResponsesAnswer{})
			if _, err := e.complete(context.Background(), false); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(e.rec.waits, DefaultBackoff[:1]) {
				t.Errorf("waits %v", e.rec.waits)
			}
			for _, r := range e.calls() {
				if r.Event == "start" && strings.Contains(r.Reason, "retry-after") {
					t.Errorf("reason %q", r.Reason)
				}
			}
			e.check()
		})
	}
}

// llm.sub.time_limit: the params of llm.time_limit plus retries, a text
// without a thinking level; listed in ErrorCodes after the codes before it
// (the init() that appended them is gone).
func TestSubTimeLimitError(t *testing.T) {
	call := callInfo{role: model.RoleTranslate, providerName: subName, model: subModel, timeout: 240 * time.Second}
	err := subTimeLimitError(call, 2, &attemptErr{kind: failTimeLimit, permanent: true, err: errors.New("still streaming")})
	if !isCode(err, CodeSubTimeLimit, "provider", subName, "role", model.RoleTranslate, "retries", 2, "seconds", 240, "model", subModel) {
		t.Fatalf("err %v %+v", err, infoOf(err))
	}
	if n := len(infoOf(err).Params); n != 5 {
		t.Errorf("params %v", infoOf(err).Params)
	}
	d := infoOf(err).Detail
	if strings.Contains(d, "思考") || strings.Contains(d, "档位") || strings.Contains(d, "计费") || !strings.Contains(d, "更快的模型") || !strings.Contains(d, "4m0s") {
		t.Errorf("detail %q", d)
	}
	i := slices.Index(ErrorCodes, CodeSubTimeLimit)
	if i < 0 || i != len(ErrorCodes)-1 || slices.Index(ErrorCodes, CodeSubInvalidRequest) != i-1 ||
		slices.Index(ErrorCodes, CodeSubSignInNeeded) != slices.Index(ErrorCodes, CodeProbeFailed)+1 {
		t.Errorf("ErrorCodes %v", ErrorCodes)
	}
}
