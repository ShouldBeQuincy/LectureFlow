// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/config"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/tariff"
)

// The Responses wire of the official track (wire_responses.go,
// responses_attempt.go) against the in-process fake endpoint: requests go to
// https://api.openai.com/v1/responses by name and never reach a network.

const (
	subTokA     = "tok_test_access_A1"
	subTokB     = "tok_test_access_B2"
	subProvider = "prov_plan_test"
	subName     = "My Plan"
	subModel    = "gpt-6.1-terra" // in the built-in public price table
	subSystem   = "SYSTEM PREFIX"
	subUser     = "USER PART"
)

// subAuthErr is an error of the fake sign-in; user = NeedsUser.
type subAuthErr struct {
	msg  string
	user bool
}

func (e *subAuthErr) Error() string   { return e.msg }
func (e *subAuthErr) NeedsUser() bool { return e.user }

// fakeSubAuth is a SubscriptionAuth: Token gives token, Rejected switches to
// renewed (or fails with rejectErr).
type fakeSubAuth struct {
	mu         sync.Mutex
	token      string
	renewed    string
	tokenErr   error
	rejectErr  error
	tokenCalls int
	rejected   []string
	providers  []string
}

func (f *fakeSubAuth) Token(ctx context.Context, providerID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokenCalls++
	f.providers = append(f.providers, providerID)
	if f.tokenErr != nil {
		return "", f.tokenErr
	}
	return f.token, nil
}

func (f *fakeSubAuth) Rejected(ctx context.Context, providerID, token string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rejected = append(f.rejected, token)
	f.providers = append(f.providers, providerID)
	if f.rejectErr != nil {
		return "", f.rejectErr
	}
	f.token = f.renewed
	return f.renewed, nil
}

func (f *fakeSubAuth) state() (tokenCalls int, rejected, providers []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokenCalls, append([]string(nil), f.rejected...), append([]string(nil), f.providers...)
}

// fakeSubRecorder is a SubscriptionRecorder.
type fakeSubRecorder struct {
	mu      sync.Mutex
	got     []SubscriptionUsage
	ctxErrs []error
	jobs    []string // sched.JobFrom of each call's context
	err     error
}

func (r *fakeSubRecorder) RecordSubscriptionRequest(ctx context.Context, u SubscriptionUsage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, u)
	r.ctxErrs = append(r.ctxErrs, ctx.Err())
	j, _ := sched.JobFrom(ctx)
	r.jobs = append(r.jobs, j.ID)
	return r.err
}

func (r *fakeSubRecorder) all() []SubscriptionUsage {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]SubscriptionUsage(nil), r.got...)
}

// budgetSpy is the old wires' recorder (UsageRecorder and CostRecorder, as
// sched.Pool): the subscription wire must never call it.
type budgetSpy struct{ n atomic.Int32 }

func (b *budgetSpy) RecordUsage(ctx context.Context, providerID string, p, h, c int64) { b.n.Add(1) }
func (b *budgetSpy) RecordRequest(ctx context.Context, providerID, model string, start time.Time, p, h, c int64) (float64, bool) {
	b.n.Add(1)
	return 1, true
}

type subEnv struct {
	t       *testing.T
	srv     *llmtest.ResponsesServer
	c       *HTTPClient
	pool    *feedbackPool
	rec     *recorder
	auth    *fakeSubAuth
	usage   *fakeSubRecorder
	budget  *budgetSpy
	dataDir string
	tg      target
}

// newSubEnv is a client on the fake endpoint with a signed-in fake auth and
// recorder; the provider is model.ProviderChatGPTPlan.
func newSubEnv(t *testing.T) *subEnv {
	t.Helper()
	srv := llmtest.NewResponses(t)
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	pool := &feedbackPool{}
	c := New(cfg, pool, "", &http.Client{Transport: srv.Transport()})
	rec := &recorder{}
	c.Sleep = rec.sleep
	budget := &budgetSpy{}
	c.usage = budget
	auth := &fakeSubAuth{token: subTokA, renewed: subTokB}
	usage := &fakeSubRecorder{}
	c.SetSubscriptionAuth(auth)
	t.Cleanup(func() { probeAuth.Store(nil) }) // whatever a test registered
	c.SetSubscriptionRecorder(usage)
	return &subEnv{t: t, srv: srv, c: c, pool: pool, rec: rec, auth: auth, usage: usage, budget: budget, dataDir: cfg.DataDir,
		tg: target{providerID: subProvider, providerName: subName, ptype: model.ProviderChatGPTPlan, model: subModel, key: "sk-must-not-be-sent"}}
}

func (e *subEnv) complete(ctx context.Context, jsonMode bool) (Result, error) {
	return e.c.completeResponses(ctx, e.tg, model.RoleTranslate, subSystem, subUser, jsonMode)
}

func (e *subEnv) posts() []llmtest.ResponsesHit {
	var out []llmtest.ResponsesHit
	for _, h := range e.srv.Hits() {
		if h.Method == http.MethodPost {
			out = append(out, h)
		}
	}
	return out
}

func (e *subEnv) calls() []callRecord {
	_, recs := readCalls(e.t, e.dataDir)
	return recs
}

func (e *subEnv) ends() []callRecord {
	var out []callRecord
	for _, r := range e.calls() {
		if r.Event == "end" {
			out = append(out, r)
		}
	}
	return out
}

// check asserts what holds after every call: the API pool slots were all
// given back and the old wires' usage recorder was never called.
func (e *subEnv) check() {
	e.t.Helper()
	if a, r := e.pool.counts(); a != r {
		e.t.Errorf("pool: %d acquired, %d released", a, r)
	}
	if n := e.budget.n.Load(); n != 0 {
		e.t.Errorf("the daily budget's recorder was called %d times", n)
	}
}

func (e *subEnv) throttles() int {
	e.pool.mu.Lock()
	defer e.pool.mu.Unlock()
	return len(e.pool.throttled)
}

func hitBody(t *testing.T, h llmtest.ResponsesHit) map[string]any {
	t.Helper()
	var b map[string]any
	if err := json.Unmarshal(h.Body, &b); err != nil {
		t.Fatalf("body %q: %v", h.Body, err)
	}
	return b
}

func inputText(t *testing.T, b map[string]any) string {
	t.Helper()
	in, _ := b["input"].([]any)
	if len(in) != 1 {
		t.Fatalf("input %v", b["input"])
	}
	msg, _ := in[0].(map[string]any)
	parts, _ := msg["content"].([]any)
	if msg["type"] != "message" || msg["role"] != "user" || len(parts) != 1 {
		t.Fatalf("input %v", in)
	}
	part, _ := parts[0].(map[string]any)
	if part["type"] != "input_text" {
		t.Fatalf("part %v", part)
	}
	s, _ := part["text"].(string)
	return s
}

// attemptEvents is eventLines without the phase and activity events.
func attemptEvents(evs []sched.RequestEvent) string {
	var keep []sched.RequestEvent
	for _, ev := range evs {
		if ev.Phase != sched.RequestPhase && ev.Phase != sched.RequestActivity {
			keep = append(keep, ev)
		}
	}
	return eventLines(keep)
}

func headerNames(h http.Header) []string {
	var out []string
	for k := range h {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// An answer: the text and usage, one request to the official endpoint with
// two headers and the documented body, the usage recorded with its
// API-equivalent cost — not through the daily budget — and logged.
func TestResponsesAnswer(t *testing.T) {
	e := newSubEnv(t)
	st := &sched.StatsRecorder{}
	acc := &Usage{}
	ctx := WithUsage(sched.WithStatsSink(sched.WithJob(context.Background(), model.Job{ID: "01JOBSUB"}), st), acc)
	before := time.Now()
	res, err := e.complete(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	u := llmtest.DefaultResponsesUsage
	if res != (Result{Text: llmtest.ResponsesDefaultText, PromptTokens: u.Input, CacheHitTokens: u.Cached, CompletionTokens: u.Output}) {
		t.Fatalf("result %+v", res)
	}
	hits := e.srv.Hits()
	if len(hits) != 1 {
		t.Fatalf("%d requests", len(hits))
	}
	h := hits[0]
	if h.Method != http.MethodPost || h.Host != "api.openai.com" || h.Path != "/v1/responses" {
		t.Errorf("request %s %s%s", h.Method, h.Host, h.Path)
	}
	if got := headerNames(h.Header); !slices.Equal(got, []string{"Authorization", "Content-Type"}) {
		t.Errorf("headers %v", got)
	}
	if h.Header.Get("Authorization") != "Bearer "+subTokA || h.Header.Get("Content-Type") != "application/json" {
		t.Errorf("headers %v", h.Header)
	}
	b := hitBody(t, h)
	var keys []string
	for k := range b {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"input", "instructions", "model", "store", "stream"}) {
		t.Errorf("body fields %v", keys)
	}
	if b["model"] != subModel || b["instructions"] != subSystem || b["stream"] != true || b["store"] != false || inputText(t, b) != subUser {
		t.Errorf("body %s", h.Body)
	}
	if bytes.Contains(h.Body, []byte("sk-must-not-be-sent")) {
		t.Error("the provider's api_key was sent")
	}
	calls, rejected, providers := e.auth.state()
	if calls != 1 || len(rejected) != 0 || !slices.Equal(providers, []string{subProvider}) {
		t.Errorf("auth: %d tokens, rejected %v, providers %v", calls, rejected, providers)
	}

	got := e.usage.all()
	if len(got) != 1 {
		t.Fatalf("recorded %+v", got)
	}
	g := got[0]
	cost, cur, ok := tariff.EquivCost(model.FamilyOpenAI, subModel, tariff.Tokens{Prompt: u.Input, CacheHit: u.Cached, Completion: u.Output})
	if !ok || cur != "USD" {
		t.Fatalf("price table: %v %q %v", cost, cur, ok)
	}
	if g.ProviderID != subProvider || g.At.Before(before) || g.At.After(time.Now()) || g.UsageMissing ||
		g.PromptTokens != u.Input || g.CacheHitTokens != u.Cached || g.CompletionTokens != u.Output ||
		g.EquivCost == nil || *g.EquivCost != cost || g.EquivCurrency != "USD" {
		t.Errorf("usage %+v", g)
	}
	// (800 uncached × 1.00 + 400 × 0.05 + 300 × 5.00) / 1e6
	if *g.EquivCost < 0.0023199 || *g.EquivCost > 0.0023201 {
		t.Errorf("cost %v", *g.EquivCost)
	}
	// The job's stats are the recorder's (the scheduler's
	// RecordSubscriptionRequest adds them), so the wire leaves them alone;
	// the recorder gets the request's context with the job.
	if s := st.Snapshot(); s.PromptTokens != 0 || s.Requests != 0 || s.EstimatedCost != 0 {
		t.Errorf("job stats %+v", s)
	}
	if e.usage.jobs[0] != "01JOBSUB" || e.usage.ctxErrs[0] != nil {
		t.Errorf("recorder context: job %q, err %v", e.usage.jobs[0], e.usage.ctxErrs[0])
	}
	if tot := acc.Totals(); tot.PromptTokens != u.Input || tot.Requests != 1 {
		t.Errorf("totals %+v", tot)
	}
	if got := attemptEvents(st.Events); got != "start(1) end(1):ok" {
		t.Errorf("events %s", got)
	}
	if got := streamEventLines(st.Events); !strings.Contains(got, "phase(1):writing") {
		t.Errorf("no writing phase: %s", got)
	}
	if e.pool.succeeded != 1 || e.throttles() != 0 {
		t.Errorf("feedback: %d succeeded, %d throttled", e.pool.succeeded, e.throttles())
	}
	e.check()

	recs := e.calls()
	if events(recs) != "start end" {
		t.Fatalf("call log %s", events(recs))
	}
	s, end := recs[0], recs[1]
	if s.API != model.ProviderChatGPTPlan || s.ProviderID != subProvider || !s.Stream || s.MaxTokens != 0 || s.Effort != "" || s.TimeoutS <= 0 {
		t.Errorf("start %+v", s)
	}
	if end.Result != "ok" || end.Status != 200 || end.UsageMissing || len(end.Usage) == 0 || end.ReasoningTokens == nil ||
		*end.ReasoningTokens != u.Reasoning || end.ResponseID != "resp_llmtest" || end.Dropped != nil {
		t.Errorf("end %+v", end)
	}
}

func TestResponsesAttemptMissingContentType(t *testing.T) {
	e := newSubEnv(t)
	e.srv.SetDefault(llmtest.ResponsesAnswer{Text: "answer without content type", OmitContentType: true})
	res, err := e.complete(context.Background(), false)
	if err != nil || res.Text != "answer without content type" || res.PromptTokens != llmtest.DefaultResponsesUsage.Input {
		t.Fatalf("result %+v, err %v", res, err)
	}
	if len(e.srv.Hits()) != 1 {
		t.Fatalf("attempts: %d", len(e.srv.Hits()))
	}
}

// The dispatch of Complete reaches the wire for the official type.
func TestResponsesDispatched(t *testing.T) {
	e := newSubEnv(t)
	res, handled, err := e.c.completeOtherWire(context.Background(), e.tg, model.RoleSummary, subSystem, subUser, false)
	if !handled || err != nil || res.Text != llmtest.ResponsesDefaultText {
		t.Fatalf("handled %v, %+v, %v", handled, res, err)
	}
}

// The Codex track is not wired yet, and nothing is sent without a sign-in.
func TestResponsesUnavailable(t *testing.T) {
	e := newSubEnv(t)
	tg := e.tg
	tg.ptype = model.ProviderCodexCompat
	if _, err := e.c.completeResponses(context.Background(), tg, model.RoleTranslate, "s", "u", false); !sched.IsPermanent(err) || !isCode(err, CodeWireUnavailable, "provider", subName) {
		t.Errorf("codex: %v", err)
	}
	e.c.SetSubscriptionAuth(nil)
	if _, err := e.complete(context.Background(), false); !sched.IsPermanent(err) || !isCode(err, CodeWireUnavailable, "provider", subName) {
		t.Errorf("no auth: %v", err)
	}
	if n := len(e.srv.Hits()); n != 0 {
		t.Errorf("%d requests", n)
	}
	if registeredProbeAuth() != nil {
		t.Error("SetSubscriptionAuth(nil) left the probes' source")
	}
}

// JSON mode without text.format: the user part ends with JSONInstruction; a
// schema the stage attached is not sent and is listed as dropped.
func TestResponsesJSONMode(t *testing.T) {
	e := newSubEnv(t)
	if _, err := e.complete(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	ctx := WithJSONSchema(context.Background(), `{"type":"object","properties":{},"additionalProperties":false}`)
	if _, err := e.complete(ctx, true); err != nil {
		t.Fatal(err)
	}
	posts := e.posts()
	if len(posts) != 2 {
		t.Fatalf("%d requests", len(posts))
	}
	for i, h := range posts {
		b := hitBody(t, h)
		if inputText(t, b) != subUser+JSONInstruction || b["instructions"] != subSystem {
			t.Errorf("request %d: %s", i, h.Body)
		}
		for _, k := range []string{"text", "response_format", "reasoning"} {
			if _, has := b[k]; has {
				t.Errorf("request %d has %q", i, k)
			}
		}
	}
	ends := e.ends()
	if len(ends) != 2 || ends[0].Dropped != nil || !slices.Equal(ends[1].Dropped, []string{"text.format"}) {
		t.Errorf("dropped %v", ends)
	}
	for _, r := range e.calls() {
		if r.Event == "start" && (!r.JSONMode || r.Structured) {
			t.Errorf("start %+v", r)
		}
	}
	e.check()
}

// The system prompt goes into instructions byte for byte (no HTML escaping,
// nothing normalised), the user part into the input.
func TestResponsesPromptBytes(t *testing.T) {
	e := newSubEnv(t)
	system := "固定前缀 <b>&amp;</b> \"q\"\t\\   ✓\n第二行"
	user := "变量 <i>x</i> & y"
	if _, err := e.c.completeResponses(context.Background(), e.tg, model.RoleRepair, system, user, false); err != nil {
		t.Fatal(err)
	}
	h := e.posts()[0]
	b := hitBody(t, h)
	if b["instructions"] != system || inputText(t, b) != user {
		t.Errorf("body %s", h.Body)
	}
	if !bytes.Contains(h.Body, []byte(`<b>&amp;</b>`)) || !bytes.Contains(h.Body, []byte(`<i>x</i> & y`)) {
		t.Errorf("escaped: %s", h.Body)
	}
	// An empty system prompt leaves the field out.
	if _, err := e.c.completeResponses(context.Background(), e.tg, model.RoleRepair, "", user, false); err != nil {
		t.Fatal(err)
	}
	if _, has := hitBody(t, e.posts()[1])["instructions"]; has {
		t.Error("an empty instructions was sent")
	}
}

// A refused token is renewed once and the request sent again with the new
// one, at once.
func TestResponsesReauthOnce(t *testing.T) {
	e := newSubEnv(t)
	e.srv.RequireAuth("Bearer " + subTokB)
	st := &sched.StatsRecorder{}
	res, err := e.complete(sched.WithStatsSink(context.Background(), st), false)
	if err != nil || res.Text != llmtest.ResponsesDefaultText {
		t.Fatalf("%+v %v", res, err)
	}
	posts := e.posts()
	if len(posts) != 2 || posts[0].Header.Get("Authorization") != "Bearer "+subTokA || posts[1].Header.Get("Authorization") != "Bearer "+subTokB {
		t.Fatalf("requests %v", posts)
	}
	calls, rejected, _ := e.auth.state()
	if calls != 1 || !slices.Equal(rejected, []string{subTokA}) {
		t.Errorf("auth: %d tokens, rejected %v", calls, rejected)
	}
	if len(e.rec.waits) != 0 {
		t.Errorf("waited %v", e.rec.waits)
	}
	// The resend is announced with no wait (W6b: a provider's trial job
	// waits for it).
	if got := attemptEvents(st.Events); got != "start(1) end(1):http_error backoff(1):0s start(2) end(2):ok" {
		t.Errorf("events %s", got)
	}
	starts := 0
	for _, r := range e.calls() {
		if r.Event == "start" && r.Attempt == 1 {
			starts++
			if !strings.Contains(r.Reason, "renewed sign-in") {
				t.Errorf("reason %q", r.Reason)
			}
		}
	}
	if starts != 1 {
		t.Errorf("%d second starts", starts)
	}
	if e.throttles() != 0 {
		t.Error("a 401 counted as throttling")
	}
	e.check()
}

// Still refused after the renewal: the provider needs the user to sign in
// (waiting_for provider_auth), after exactly two requests.
func TestResponsesReauthThenProviderAuth(t *testing.T) {
	e := newSubEnv(t)
	e.srv.RequireAuth("Bearer never")
	st := &sched.StatsRecorder{}
	_, err := e.complete(sched.WithStatsSink(context.Background(), st), false)
	w, ok := sched.AsProviderWait(err)
	if !ok || w.Reason != model.WaitProviderAuth || w.ProviderID != subProvider || !sched.IsPermanent(err) ||
		!isCode(err, CodeSubSignInNeeded, "provider", subName, "role", model.RoleTranslate) {
		t.Fatalf("err %v %+v", err, infoOf(err))
	}
	if _, direct := err.(*sched.ProviderWaitError); !direct {
		t.Errorf("wrapped: %T", err)
	}
	if d := infoOf(err).Detail; strings.Contains(d, "点击重试") || !strings.Contains(d, "自动继续") {
		t.Errorf("detail %q", d)
	}
	// A backoff (no wait) before the resend, none after the wait signal.
	if got := streamEventLines(st.Events); got != "start(1) end(1):http_error/401 backoff(1):0s start(2) end(2):http_error/401" {
		t.Errorf("events %s", got)
	}
	if n := len(e.posts()); n != 2 {
		t.Errorf("%d requests", n)
	}
	if _, rejected, _ := e.auth.state(); len(rejected) != 1 {
		t.Errorf("rejected %v", rejected)
	}
	e.check()
}

// A sign-in that needs the user, from Token or from Rejected, is
// provider_auth; its text never holds a token.
func TestResponsesSignInNeedsUser(t *testing.T) {
	t.Run("token", func(t *testing.T) {
		e := newSubEnv(t)
		e.auth.tokenErr = &subAuthErr{msg: "not signed in", user: true}
		st := &sched.StatsRecorder{}
		_, err := e.complete(sched.WithStatsSink(context.Background(), st), false)
		if w, ok := sched.AsProviderWait(err); !ok || w.Reason != model.WaitProviderAuth || !isCode(err, CodeSubSignInNeeded) {
			t.Fatalf("err %v", err)
		}
		if len(st.Events) != 0 {
			t.Errorf("events %s", streamEventLines(st.Events))
		}
		if n := len(e.srv.Hits()); n != 0 {
			t.Errorf("%d requests", n)
		}
		if len(e.rec.waits) != 0 {
			t.Errorf("waited %v", e.rec.waits)
		}
		recs := e.calls()
		if events(recs) != "failed" {
			t.Errorf("call log %s", events(recs))
		}
		e.check()
	})
	t.Run("rejected", func(t *testing.T) {
		e := newSubEnv(t)
		e.srv.RequireAuth("Bearer never")
		e.auth.rejectErr = &subAuthErr{msg: "refresh refused for " + subTokA, user: true}
		_, err := e.complete(context.Background(), false)
		if w, ok := sched.AsProviderWait(err); !ok || w.Reason != model.WaitProviderAuth || !isCode(err, CodeSubSignInNeeded) {
			t.Fatalf("err %v", err)
		}
		if strings.Contains(err.Error(), subTokA) || strings.Contains(infoOf(err).Detail, subTokA) {
			t.Errorf("the token is in the error: %v", err)
		}
		var ae *subAuthErr
		if !errors.As(err, &ae) {
			t.Error("the sign-in's error is not in the chain")
		}
		if n := len(e.posts()); n != 1 {
			t.Errorf("%d requests", n)
		}
		e.check()
	})
	t.Run("empty token", func(t *testing.T) {
		e := newSubEnv(t)
		e.auth.token = ""
		_, err := e.complete(context.Background(), false)
		if w, ok := sched.AsProviderWait(err); !ok || w.Reason != model.WaitProviderAuth {
			t.Fatalf("err %v", err)
		}
		if n := len(e.srv.Hits()); n != 0 {
			t.Errorf("%d requests", n)
		}
	})
}

// A sign-in that fails for a temporary reason is retried with the backoff;
// at the end the error is not permanent and not a provider wait.
func TestResponsesSignInTemporary(t *testing.T) {
	t.Run("token", func(t *testing.T) {
		e := newSubEnv(t)
		e.auth.tokenErr = &subAuthErr{msg: "auth server unreachable"}
		_, err := e.complete(context.Background(), false)
		if _, wait := sched.AsProviderWait(err); wait || sched.IsPermanent(err) ||
			!isCode(err, CodeSubTokenUnavailable, "provider", subName, "retries", len(DefaultBackoff)) {
			t.Fatalf("err %v %+v", err, infoOf(err))
		}
		if !slices.Equal(e.rec.waits, DefaultBackoff) {
			t.Errorf("waits %v", e.rec.waits)
		}
		if calls, _, _ := e.auth.state(); calls != len(DefaultBackoff)+1 {
			t.Errorf("%d token calls", calls)
		}
		if n := len(e.srv.Hits()); n != 0 {
			t.Errorf("%d requests", n)
		}
		e.check()
	})
	t.Run("rejected", func(t *testing.T) {
		e := newSubEnv(t)
		e.srv.RequireAuth("Bearer never")
		e.auth.rejectErr = &subAuthErr{msg: "refresh timed out"}
		_, err := e.complete(context.Background(), false)
		if _, wait := sched.AsProviderWait(err); wait || sched.IsPermanent(err) || !isCode(err, CodeSubTokenUnavailable) {
			t.Fatalf("err %v", err)
		}
		if n := len(e.posts()); n != len(DefaultBackoff)+1 {
			t.Errorf("%d requests", n)
		}
		e.check()
	})
	t.Run("then answered", func(t *testing.T) {
		e := newSubEnv(t)
		e.srv.RequireAuth("Bearer " + subTokB)
		e.auth.token = subTokB
		e.auth.tokenErr = &subAuthErr{msg: "auth server unreachable"}
		var once sync.Once
		e.c.Sleep = func(ctx context.Context, d time.Duration) error {
			once.Do(func() {
				e.auth.mu.Lock()
				e.auth.tokenErr = nil
				e.auth.mu.Unlock()
			})
			return e.rec.sleep(ctx, d)
		}
		res, err := e.complete(context.Background(), false)
		if err != nil || res.Text == "" || len(e.rec.waits) != 1 {
			t.Fatalf("%+v %v, waits %v", res, err, e.rec.waits)
		}
		recs := e.calls()
		if events(recs) != "start end" || recs[0].Attempt != 0 || !strings.Contains(recs[0].Reason, "sign-in unavailable") {
			t.Errorf("call log %+v", recs)
		}
	})
}

// A used-up plan is a plan_limit wait: one request, no backoff, no
// throttling reported to the API pool, never llm.rate_limited — over HTTP and
// inside the stream.
func TestResponsesPlanLimitIsNotThrottling(t *testing.T) {
	limitBody := `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"limit"}}`
	for _, tc := range []struct {
		name  string
		a     llmtest.ResponsesAnswer
		usage bool
	}{
		{"http", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429, Body: limitBody, Header: http.Header{"Retry-After": {"30"}}}, false},
		{"detail", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429, Body: `{"detail":"subscription_sharing_usage_limit_exceeded"}`}, false},
		{"stream", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesFailed, Code: "subscription_sharing_usage_limit_exceeded",
			Usage: &llmtest.ResponsesUsage{Input: 50, Output: 3}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSubEnv(t)
			e.srv.SetDefault(tc.a)
			st := &sched.StatsRecorder{}
			_, err := e.complete(sched.WithStatsSink(context.Background(), st), false)
			w, ok := sched.AsProviderWait(err)
			if !ok || w.Reason != model.WaitPlanLimit || w.ProviderID != subProvider || !w.Until.IsZero() || w.Detail != "" ||
				!sched.IsPermanent(err) || !isCode(err, CodeSubPlanLimit, "provider", subName) || isCode(err, CodeRateLimited) {
				t.Fatalf("err %v %+v", err, infoOf(err))
			}
			// Returned as it is (no wrapper of this package), so a stage's %w
			// keeps it.
			if _, direct := err.(*sched.ProviderWaitError); !direct {
				t.Errorf("wrapped: %T", err)
			}
			if _, ok := sched.AsProviderWait(fmt.Errorf("stage: %w", err)); !ok {
				t.Error("lost through %w")
			}
			if d := infoOf(err).Detail; strings.Contains(d, "点击重试") || !strings.Contains(d, "此应用") {
				t.Errorf("detail %q", d)
			}
			// The scheduler's probe reads the events: no ok / truncated /
			// refused, no phase, no backoff.
			if got := streamEventLines(st.Events); got != "start(1) end(1):http_error/429" {
				t.Errorf("events %s", got)
			}
			if n := len(e.posts()); n != 1 {
				t.Errorf("%d requests", n)
			}
			if len(e.rec.waits) != 0 {
				t.Errorf("waited %v", e.rec.waits)
			}
			if e.throttles() != 0 || e.pool.succeeded != 0 {
				t.Errorf("feedback: %d throttled, %d succeeded", e.throttles(), e.pool.succeeded)
			}
			got := e.usage.all()
			switch {
			case tc.usage && (len(got) != 1 || got[0].PromptTokens != 50 || got[0].CompletionTokens != 3 || got[0].UsageMissing):
				t.Errorf("usage %+v", got)
			case !tc.usage && len(got) != 0:
				t.Errorf("usage of an error answer: %+v", got)
			}
			recs := e.calls()
			if events(recs) != "start end failed" {
				t.Errorf("call log %s", events(recs))
			}
			e.check()
		})
	}
}

// Refusals that the same request would get again fail for good at once.
func TestResponsesPermanentRejections(t *testing.T) {
	for _, tc := range []struct {
		name string
		a    llmtest.ResponsesAnswer
		code string
		kv   []any
	}{
		{"unsupported", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 400,
			Body: `{"error":{"code":"subscription_sharing_unsupported_capability","param":"reasoning.effort","message":"x"}}`},
			CodeSubUnsupportedField, []any{"param", "reasoning.effort", "model", subModel}},
		{"unsupported in stream", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesErrorEvent, Code: "subscription_sharing_unsupported_capability", Param: "text.format"},
			CodeSubUnsupportedField, []any{"param", "text.format"}},
		{"unsupported without param", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 400,
			Body: `{"error":{"code":"subscription_sharing_unsupported_capability"}}`},
			CodeSubUnsupportedField, []any{"param", "unknown"}},
		{"not eligible", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 403,
			Body: `{"error":{"code":"subscription_sharing_user_not_eligible"}}`}, CodeSubNotEligible, []any{"provider", subName}},
		{"model not found", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 404,
			Body: `{"error":{"code":"model_not_found","message":"no"}}`}, CodeSubRejected, []any{"status", 404, "code", "model_not_found"}},
		{"route", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 403,
			Body: `{"error":{"code":"subscription_sharing_route_not_supported"}}`}, CodeSubRejected, []any{"status", 403}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSubEnv(t)
			e.srv.SetDefault(tc.a)
			_, err := e.complete(context.Background(), false)
			if _, wait := sched.AsProviderWait(err); wait || !sched.IsPermanent(err) || !isCode(err, tc.code, tc.kv...) {
				t.Fatalf("err %v %+v", err, infoOf(err))
			}
			if n := len(e.posts()); n != 1 {
				t.Errorf("%d requests", n)
			}
			if _, rejected, _ := e.auth.state(); len(rejected) != 0 {
				t.Errorf("rejected %v", rejected)
			}
			if len(e.rec.waits) != 0 || e.throttles() != 0 {
				t.Errorf("waits %v, %d throttled", e.rec.waits, e.throttles())
			}
			e.check()
		})
	}
}

// Temporary failures and ordinary throttling take the transport retries:
// Backoff, Retry-After (never a negative wait), throttling feedback.
func TestResponsesTransientRetries(t *testing.T) {
	ok := llmtest.ResponsesAnswer{}
	for _, tc := range []struct {
		name      string
		first     llmtest.ResponsesAnswer
		check     func(t *testing.T, waits []time.Duration)
		throttled int
	}{
		{"usage unavailable", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 503,
			Body: `{"error":{"code":"subscription_sharing_usage_unavailable"}}`},
			func(t *testing.T, w []time.Duration) {
				if !slices.Equal(w, DefaultBackoff[:1]) {
					t.Errorf("waits %v", w)
				}
			}, 1},
		{"rate limited", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429,
			Body: `{"error":{"code":"rate_limit_exceeded"}}`, Header: http.Header{"Retry-After": {"7"}}},
			func(t *testing.T, w []time.Duration) {
				if !slices.Equal(w, []time.Duration{7 * time.Second}) {
					t.Errorf("waits %v", w)
				}
			}, 1},
		{"malformed retry-after", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429,
			Body: `{"error":{"code":"rate_limit_exceeded"}}`, Header: http.Header{"Retry-After": {"1e30"}}},
			func(t *testing.T, w []time.Duration) {
				if len(w) != 1 || w[0] < 0 || w[0] > MaxRetryAfter {
					t.Errorf("waits %v", w)
				}
			}, 1},
		{"server error in the stream", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesFailed, Code: "server_error"},
			func(t *testing.T, w []time.Duration) {
				if len(w) != 1 {
					t.Errorf("waits %v", w)
				}
			}, 0},
		{"no ending event", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesNoEnding},
			func(t *testing.T, w []time.Duration) {
				if len(w) != 1 {
					t.Errorf("waits %v", w)
				}
			}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSubEnv(t)
			e.srv.Next(tc.first, ok)
			res, err := e.complete(context.Background(), false)
			if err != nil || res.Text != llmtest.ResponsesDefaultText {
				t.Fatalf("%+v %v", res, err)
			}
			if n := len(e.posts()); n != 2 {
				t.Errorf("%d requests", n)
			}
			tc.check(t, e.rec.waits)
			if e.throttles() != tc.throttled {
				t.Errorf("%d throttled", e.throttles())
			}
			e.check()
		})
	}
	t.Run("exhausted", func(t *testing.T) {
		e := newSubEnv(t)
		e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 500, Body: `{"error":{"code":"server_error"}}`})
		_, err := e.complete(context.Background(), false)
		if sched.IsPermanent(err) || !isCode(err, CodeServerError, "status", 500, "retries", len(DefaultBackoff)) {
			t.Fatalf("err %v %+v", err, infoOf(err))
		}
		if n := len(e.posts()); n != len(DefaultBackoff)+1 {
			t.Errorf("%d requests", n)
		}
		e.check()
	})
}

// A truncated answer of the official track (no effort sent) is llm.truncated
// at once, billed; with efforts (per_model) it is sent once more one effort
// lower.
func TestResponsesTruncation(t *testing.T) {
	t.Run("official", func(t *testing.T) {
		e := newSubEnv(t)
		e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete})
		_, err := e.complete(context.Background(), false)
		if !errors.Is(err, ErrTruncated) || !sched.IsPermanent(err) || !isCode(err, CodeTruncated, "max_tokens", 0, "tried", "default/0") {
			t.Fatalf("err %v %+v", err, infoOf(err))
		}
		if n := len(e.posts()); n != 1 {
			t.Errorf("%d requests", n)
		}
		if got := e.usage.all(); len(got) != 1 || got[0].UsageMissing || got[0].PromptTokens != llmtest.DefaultResponsesUsage.Input {
			t.Errorf("usage %+v", got)
		}
		if ends := e.ends(); len(ends) != 1 || ends[0].Result != "truncated" || ends[0].StopCategory != "max_output_tokens" {
			t.Errorf("end %+v", ends)
		}
		e.check()
	})
	plan := responsesPlan{fields: responsesFields{reasoning: true}, levels: []string{"low", "medium", "high"}, family: model.FamilyOpenAI}
	t.Run("one effort lower", func(t *testing.T) {
		e := newSubEnv(t)
		e.srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete}, llmtest.ResponsesAnswer{})
		tg := e.tg
		tg.effort = "high"
		res, err := e.c.runResponses(context.Background(), tg, model.RoleTranslate, subSystem, subUser, false, e.auth, plan)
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
		var reasons []string
		for _, r := range e.calls() {
			if r.Event == "start" {
				reasons = append(reasons, r.Effort+"|"+r.Reason)
			}
		}
		if !slices.Equal(reasons, []string{"high|", "medium|truncated: reasoning effort high -> medium"}) {
			t.Errorf("starts %v", reasons)
		}
		if len(e.usage.all()) != 2 || len(e.rec.waits) != 0 {
			t.Errorf("usage %+v, waits %v", e.usage.all(), e.rec.waits)
		}
		e.check()
	})
	t.Run("still truncated", func(t *testing.T) {
		e := newSubEnv(t)
		e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete})
		tg := e.tg
		tg.effort = "medium"
		_, err := e.c.runResponses(context.Background(), tg, model.RoleTranslate, subSystem, subUser, false, e.auth, plan)
		if !errors.Is(err, ErrTruncated) || !sched.IsPermanent(err) || !isCode(err, CodeTruncated, "tried", "medium/0, low/0", "retries", 1) {
			t.Fatalf("err %v %+v", err, infoOf(err))
		}
		if n := len(e.posts()); n != 2 {
			t.Errorf("%d requests", n)
		}
	})
	t.Run("lowest effort", func(t *testing.T) {
		e := newSubEnv(t)
		e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete})
		tg := e.tg
		tg.effort = "low"
		if _, err := e.c.runResponses(context.Background(), tg, model.RoleTranslate, subSystem, subUser, false, e.auth, plan); !errors.Is(err, ErrTruncated) {
			t.Fatalf("err %v", err)
		}
		if n := len(e.posts()); n != 1 {
			t.Errorf("%d requests", n)
		}
	})
}

// The official track sends no reasoning effort: a role that asks for one
// fails for good before anything is sent, instead of losing it silently.
func TestResponsesEffortNotSentSilently(t *testing.T) {
	e := newSubEnv(t)
	e.tg.effort = "high"
	_, err := e.complete(context.Background(), false)
	if !sched.IsPermanent(err) || !isCode(err, CodeSubEffortUnsupported, "effort", "high", "provider", subName, "model", subModel) {
		t.Fatalf("err %v %+v", err, infoOf(err))
	}
	if n := len(e.srv.Hits()); n != 0 {
		t.Errorf("%d requests", n)
	}
}

// A refusal is llm.refusal, billed.
func TestResponsesRefusal(t *testing.T) {
	e := newSubEnv(t)
	e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete, Reason: "content_filter"})
	_, err := e.complete(context.Background(), false)
	if !errors.Is(err, ErrRefusal) || !sched.IsPermanent(err) || !isCode(err, CodeRefusal, "category", "content_filter") {
		t.Fatalf("err %v %+v", err, infoOf(err))
	}
	if n := len(e.posts()); n != 1 || len(e.usage.all()) != 1 {
		t.Errorf("%d requests, usage %+v", n, e.usage.all())
	}
	e.check()
}

// An answer without usage: the Result's counts are 0, the request is
// recorded as missing its usage (no cost) and logged so.
func TestResponsesUsageMissing(t *testing.T) {
	e := newSubEnv(t)
	e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesNoUsage})
	st := &sched.StatsRecorder{}
	res, err := e.complete(sched.WithStatsSink(context.Background(), st), false)
	if err != nil || res != (Result{Text: llmtest.ResponsesDefaultText}) {
		t.Fatalf("%+v %v", res, err)
	}
	got := e.usage.all()
	if len(got) != 1 || !got[0].UsageMissing || got[0].PromptTokens != 0 || got[0].CacheHitTokens != 0 || got[0].CompletionTokens != 0 ||
		got[0].EquivCost != nil || got[0].EquivCurrency != "" || got[0].ProviderID != subProvider {
		t.Errorf("usage %+v", got)
	}
	ends := e.ends()
	if len(ends) != 1 || !ends[0].UsageMissing || ends[0].Usage != nil || ends[0].Result != "ok" {
		t.Errorf("end %+v", ends)
	}
	if s := st.Snapshot(); s.Requests != 0 || s.PromptTokens != 0 {
		t.Errorf("job stats %+v", s)
	}
	e.check()
}

// The API-equivalent cost: available for a model of the public price table,
// nil for another one.
func TestResponsesEquivCost(t *testing.T) {
	e := newSubEnv(t)
	e.tg.model = "gpt-test-list"
	if _, err := e.complete(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	got := e.usage.all()
	if len(got) != 1 || got[0].UsageMissing || got[0].PromptTokens == 0 || got[0].EquivCost != nil || got[0].EquivCurrency != "" {
		t.Errorf("usage %+v", got)
	}
}

// Without a SubscriptionRecorder only the call log has the usage; a
// recorder's error does not fail the request; the recorder's context is not
// the job's (spent tokens count after a cancel).
func TestResponsesRecorderOptional(t *testing.T) {
	e := newSubEnv(t)
	e.c.SetSubscriptionRecorder(nil)
	if _, err := e.complete(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if ends := e.ends(); len(ends) != 1 || len(ends[0].Usage) == 0 {
		t.Errorf("end %+v", ends)
	}
	r := &fakeSubRecorder{err: errors.New("disk full")}
	e.c.SetSubscriptionRecorder(r)
	if _, err := e.complete(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if len(r.all()) != 1 || r.ctxErrs[0] != nil {
		t.Errorf("recorded %+v %v", r.all(), r.ctxErrs)
	}
	e.check()
}

// Cancellation ends the request at once with the context's error. Once the
// stream has begun (response.created: the first-event hook) the request is
// recorded with its usage missing; before it, nothing is recorded.
func TestResponsesWireCancel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  llmtest.ResponsesMode
		began bool
	}{
		{"stream began", llmtest.ResponsesHang, true},
		{"before the headers", llmtest.ResponsesHangHeaders, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSubEnv(t)
			e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: tc.mode})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			began := make(chan struct{})
			ctx = WithFirstEventHook(ctx, func() { close(began) })
			go func() {
				if tc.began {
					select {
					case <-began:
					case <-time.After(10 * time.Second):
						t.Error("the stream did not begin")
					}
				} else {
					waitUntil(t, "the request", func() bool { return len(e.srv.Hits()) >= 1 })
				}
				cancel()
			}()
			start := time.Now()
			_, err := e.complete(ctx, false)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err %v", err)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("took %s", d)
			}
			got := e.usage.all()
			if len(e.rec.waits) != 0 || (tc.began && (len(got) != 1 || !got[0].UsageMissing)) || (!tc.began && len(got) != 0) {
				t.Errorf("waits %v, usage %+v", e.rec.waits, got)
			}
			if ends := e.ends(); len(ends) != 1 || ends[0].Result != "canceled" || ends[0].UsageMissing != tc.began {
				t.Errorf("end %+v", ends)
			}
			e.check()
		})
	}
}

// The idle timeout ends a stream that stopped sending (llm.idle_timeout, not
// permanent); it is at least MinIdleTimeout.
func TestResponsesWireIdleTimeout(t *testing.T) {
	e := newSubEnv(t)
	vt := &virtualIdle{}
	e.c.newIdleTimer = vt.new
	e.c.Backoff = nil
	e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHang})
	idle := time.Duration(model.DefaultLLMIdleTimeoutS) * time.Second
	done := make(chan struct{})
	go func() {
		defer close(done)
		waitUntil(t, "the request", func() bool {
			created, _, _ := vt.counts()
			return created >= 1 && len(e.srv.Hits()) >= 1
		})
		vt.advance(idle)
	}()
	_, err := e.complete(context.Background(), false)
	<-done
	if sched.IsPermanent(err) || !isCode(err, CodeIdleTimeout, "seconds", idle.Seconds()) {
		t.Fatalf("err %v %+v", err, infoOf(err))
	}
	if ends := e.ends(); len(ends) != 1 || ends[0].Result != "idle" {
		t.Errorf("end %+v", ends)
	}
	for _, r := range e.calls() {
		if r.Event == "start" && (r.IdleTimeoutS == nil || time.Duration(*r.IdleTimeoutS)*time.Second < MinIdleTimeout) {
			t.Errorf("start %+v", r)
		}
	}
	e.check()
}

// The attempt timeout caps the whole attempt: a stream still delivering
// events when it runs out is llm.sub.time_limit (this wire's llm.time_limit,
// task W6b), permanent, not sent again (review R101, SEC4 M4) — the idle
// timeout alone would never end it.
func TestResponsesTimeLimit(t *testing.T) {
	defer func(d time.Duration) { MaxAttemptTimeout = d }(MaxAttemptTimeout)
	// The window in which the last event must lie is a quarter of the
	// attempt timeout (stillStreamingWindow): 500 ms, far above the gaps.
	MaxAttemptTimeout = 2 * time.Second
	e := newSubEnv(t)
	e.c.newIdleTimer = (&virtualIdle{}).new // the idle timeout never runs out here
	e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesChunked, Text: strings.Repeat("x", 800), Gap: 10 * time.Millisecond})
	_, err := e.complete(context.Background(), false)
	if !sched.IsPermanent(err) || !isCode(err, CodeSubTimeLimit, "provider", subName, "model", subModel) {
		t.Fatalf("err %v %+v", err, infoOf(err))
	}
	if n := len(e.posts()); n != 1 {
		t.Errorf("%d requests", n)
	}
	if ends := e.ends(); len(ends) != 1 || ends[0].Result != "time_limit" {
		t.Errorf("end %+v", ends)
	}
	e.check()
}

// No redirect is followed — to another host or the same one — whatever the
// caller's HTTP client allows: a 3xx is a bad response.
func TestResponsesNoRedirect(t *testing.T) {
	for _, loc := range []string{"https://elsewhere.invalid/v1/responses", "https://api.openai.com/v1/responses"} {
		t.Run(loc, func(t *testing.T) {
			e := newSubEnv(t)
			e.c.http = &http.Client{Transport: e.srv.Transport(), CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
			e.c.Backoff = nil
			e.srv.SetDefault(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: http.StatusTemporaryRedirect, Body: `{}`,
				Header: http.Header{"Location": {loc}}})
			_, err := e.complete(context.Background(), false)
			if sched.IsPermanent(err) || !isCode(err, CodeBadResponse) {
				t.Fatalf("err %v %+v", err, infoOf(err))
			}
			hits := e.srv.Hits()
			if len(hits) != 1 || hits[0].Host != "api.openai.com" {
				t.Errorf("requests %+v", hits)
			}
			if ends := e.ends(); len(ends) != 1 || ends[0].Result != "bad_response" || ends[0].Status != 307 {
				t.Errorf("end %+v", ends)
			}
		})
	}
	// The clients of the wire and of its probes: no cookie jar, no redirect.
	jar := &stubJar{}
	hc := subscriptionClient(&http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return nil }})
	if hc.Jar != nil || hc.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Errorf("client %+v", hc)
	}
}

type stubJar struct{}

func (stubJar) SetCookies(*url.URL, []*http.Cookie) {}
func (stubJar) Cookies(*url.URL) []*http.Cookie     { return nil }

// Neither a token nor the answer nor the server's error text reaches an
// error, the call log, the debug log or the service log.
func TestResponsesNoSecretsInLogsOrErrors(t *testing.T) {
	const (
		token      = "tok_test_SECRET_access_7f3a"
		renewed    = "tok_test_SECRET_renewed_9c1d"
		answer     = "ANSWER-SECRET-TEXT"
		serverText = "SERVER-MESSAGE-SECRET"
	)
	logs := &lockedBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	e := newSubEnv(t)
	e.c.cfg.LogLevel = "debug"
	e.auth.token, e.auth.renewed = token, renewed
	e.srv.Next(
		// a 401 that echoes the token, then the answer with the renewed one
		llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 401,
			Body: `{"error":{"code":"invalid_token","message":"token ` + token + ` ` + serverText + `"}}`},
		llmtest.ResponsesAnswer{Text: answer},
		// a plan limit, an unsupported field, a failed stream: each with text
		llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429,
			Body: `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"` + serverText + ` ` + renewed + `"}}`},
		llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 400,
			Body: `{"error":{"code":"subscription_sharing_unsupported_capability","param":"x","message":"` + serverText + `"}}`},
		llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 500, Body: serverText + " " + renewed},
		llmtest.ResponsesAnswer{Text: answer, Mode: llmtest.ResponsesIncomplete},
	)
	e.c.Backoff = nil
	var errs []error
	for i := 0; i < 5; i++ {
		_, err := e.complete(context.Background(), false)
		errs = append(errs, err)
	}
	if errs[0] != nil || errs[1] == nil || errs[2] == nil || errs[3] == nil || errs[4] == nil {
		t.Fatalf("errors %v", errs)
	}
	// A sign-in that, refused, fails with an error quoting the token it
	// was given back.
	e.srv.RequireAuth("Bearer nobody")
	e.auth.rejectErr = &subAuthErr{msg: "refresh failed for " + renewed, user: true}
	_, err := e.complete(context.Background(), false)
	if w, ok := sched.AsProviderWait(err); !ok || w.Reason != model.WaitProviderAuth {
		t.Fatalf("err %v", err)
	}
	errs = append(errs, err)

	var all strings.Builder
	for _, err := range errs {
		if err == nil {
			continue
		}
		info := infoOf(err)
		fmt.Fprintf(&all, "%s\n%s\n%v\n", err.Error(), info.Detail, info.Params)
	}
	files, _ := filepath.Glob(filepath.Join(callLogDir(e.dataDir), "*.jsonl"))
	debugSeen := false
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(filepath.Base(f), callsPrefix) {
			debugSeen = true
			if !bytes.Contains(b, []byte(subSystem)) {
				t.Errorf("the debug log %s lacks the request", f)
			}
		}
		all.Write(b)
	}
	if !debugSeen {
		t.Error("no debug log was written")
	}
	all.WriteString(logs.String())
	for _, s := range []string{token, renewed, answer, serverText, "Bearer", "sk-must-not-be-sent", "llmtest: the request failed"} {
		if strings.Contains(all.String(), s) {
			t.Errorf("%q leaked:\n%s", s, all.String())
		}
	}
}

// Exercise the debug writer with labels in the private headers. The visible
// header and request body are positive controls for the SPEC §12 debug record.
func TestResponsesDebugRequestMetadata(t *testing.T) {
	const requestBody = `{"instructions":"garden-format-sample"}`
	headers := http.Header{
		"Authorization":      {"apricot-format-sample"},
		"X-Api-Key":          {"peach-format-sample"},
		"Chatgpt-Account-Id": {"plum-format-sample"},
		"Content-Type":       {"application/json"},
		"Originator":         {"lectureflow"},
	}
	for _, level := range []string{"info", "debug"} {
		t.Run(level, func(t *testing.T) {
			c := &HTTPClient{cfg: &config.Config{LogLevel: level}, logDir: t.TempDir()}
			c.debugLog(context.Background(), callInfo{}, headers, []byte(requestBody), 0, http.StatusOK, nil, nil, 0)
			data, err := os.ReadFile(filepath.Join(c.logDir, debugNoJob+debugLogExt))
			if level == "info" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("expected the debug record to be absent at info level")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var entry debugEntry
			if json.Unmarshal(data, &entry) != nil || !bytes.Contains(entry.Request, []byte("garden-format-sample")) {
				t.Fatal("the debug record did not retain the request body")
			}
			if entry.Headers["Content-Type"] != "application/json" || entry.Headers["Originator"] != "lectureflow" {
				t.Error("the debug record did not retain the public headers")
			}
			for _, name := range []string{"Authorization", "X-Api-Key", "Chatgpt-Account-Id"} {
				if _, present := entry.Headers[name]; present || bytes.Contains(data, []byte(headers.Get(name))) {
					t.Errorf("the debug record retained private header metadata for %s", name)
				}
			}
		})
	}
}

// The ordinary call log receives the reported token counts. A free-text
// annotation in the usage metadata is outside those counts (design §4.3).
func TestResponsesCallLogUsageMetadata(t *testing.T) {
	const marker = "orchard format annotation"
	usage := json.RawMessage(`{"input_tokens":9,"output_tokens":4,"total_tokens":13,"unknown_number":8,"note":"` + marker + `","input_tokens_details":{"cached_tokens":0,"nested":"` + marker + `"},"output_tokens_details":{"reasoning_tokens":2,"extra":99}}`)
	out := respRead(t, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n"+
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":"+string(usage)+"}}\n\n")
	if out.aerr != nil || !out.hasUsage {
		t.Fatal("the format fixture did not produce a completed result with usage")
	}

	log := newCallLog(t.TempDir())
	when := time.Now()
	log.now = func() time.Time { return when }
	log.end(context.Background(), callInfo{api: model.ProviderChatGPTPlan, stream: true}, 0,
		attemptOutcome{status: http.StatusOK, stream: &out.streamOutcome}, nil)
	line, err := os.ReadFile(filepath.Join(log.dir, callsPrefix+when.Format(callLogDay)+callLogExt))
	if err != nil {
		t.Fatal(err)
	}
	var record callRecord
	if json.Unmarshal(line, &record) != nil || record.Event != "end" {
		t.Fatal("the call log did not contain the end record")
	}
	counts, info := mapResponsesUsage(record.Usage)
	if info.missing || counts.PromptTokens != 9 || counts.CompletionTokens != 4 || info.reasoningTokens == nil || *info.reasoningTokens != 2 {
		t.Fatal("the call log did not retain the reported token counts")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(record.Usage, &fields) != nil || string(fields["total_tokens"]) != "13" || string(fields["input_tokens_details"]) != `{"cached_tokens":0}` || string(fields["output_tokens_details"]) != `{"reasoning_tokens":2}` || len(fields) != 5 {
		t.Error("expected only the reported numeric fields, including a reported zero")
	}
	if bytes.Contains(line, []byte(marker)) {
		t.Error("the call log retained the free-text usage annotation")
	}
}

// The request's attempt timeout leaves room for the answer and reasoning,
// and is capped.
func TestResponsesTimeout(t *testing.T) {
	c := New(config.Default(), nil, t.TempDir(), nil)
	tg := target{providerID: "p", providerName: "P", ptype: model.ProviderChatGPTPlan, model: "m"}
	d, _ := c.responsesTimeout(tg, model.RoleSummary)
	want := c.baseTimeout() + time.Duration(responsesReasoningAllowance)*ThinkingTimeoutPerToken
	if d != want {
		t.Errorf("summary %s, want %s", d, want)
	}
	// A role with a long answer gets the reasoning allowance on top of it
	// (not the larger of the two).
	long, _ := c.responsesTimeout(tg, model.RoleSyllabusFormat)
	if want := c.baseTimeout() + time.Duration(BaseMaxTokensSyllabus+responsesReasoningAllowance-TimeoutFreeTokens)*ThinkingTimeoutPerToken; long != want {
		t.Errorf("syllabus %s, want %s", long, want)
	}
	tg.batch = 20
	if b, _ := c.responsesTimeout(tg, model.RoleTranslate); b <= d || b > MaxAttemptTimeout {
		t.Errorf("translate batch %s", b)
	}
}
