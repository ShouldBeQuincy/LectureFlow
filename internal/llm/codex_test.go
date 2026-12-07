// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/config"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
)

// The Codex dialect (responses_codex.go) against the in-process fake Codex
// endpoints (llmtest.CodexServer): requests go to https://chatgpt.com by
// name and never reach a network; the sign-in and the account id are fakes.

const (
	codexAcct     = "acct_test_codex_0001"
	codexProvider = "prov_codex_test"
	codexName     = "My Codex"
	codexVersion  = "9.8.7-beta.2"
)

// fakeCodexAuth is fakeSubAuth with the account ids of the Codex track.
type fakeCodexAuth struct {
	*fakeSubAuth
	amu          sync.Mutex
	account      string
	accountErr   error
	accountCalls []string // the provider ids asked for
	login        context.Context
	endLogin     context.CancelFunc
}

func (f *fakeCodexAuth) CodexLoginMarker(context.Context, string) (<-chan struct{}, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	if f.login == nil {
		f.login, f.endLogin = context.WithCancel(context.Background())
	}
	return f.login.Done(), nil
}

// startNextLogin changes only the local generation. A test need not change
// identity or inspect either credential to retire a previously admitted call.
func (f *fakeCodexAuth) startNextLogin() {
	f.amu.Lock()
	defer f.amu.Unlock()
	if f.endLogin != nil {
		f.endLogin()
	}
	f.login, f.endLogin = context.WithCancel(context.Background())
}

func (f *fakeCodexAuth) CodexRequestCredentials(ctx context.Context, id string, login <-chan struct{}, rejected string) (codexauth.RequestCredentials, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	if f.login == nil || login != f.login.Done() {
		return codexauth.RequestCredentials{}, codexauth.ErrLoginChanged
	}
	var tok string
	var err error
	if rejected != "" {
		tok, err = f.fakeSubAuth.Rejected(ctx, id, rejected)
	} else {
		tok, err = f.fakeSubAuth.Token(ctx, id)
	}
	if err != nil {
		return codexauth.RequestCredentials{}, err
	}
	f.accountCalls = append(f.accountCalls, id)
	return codexauth.RequestCredentials{AccessToken: tok, AccountID: f.account, Login: f.login}, f.accountErr
}

func (f *fakeCodexAuth) AccountID(ctx context.Context, providerID string) (string, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	f.accountCalls = append(f.accountCalls, providerID)
	return f.account, f.accountErr
}

func (f *fakeCodexAuth) calls() []string {
	f.amu.Lock()
	defer f.amu.Unlock()
	return append([]string(nil), f.accountCalls...)
}

type codexEnv struct {
	*subEnv
	cs    *llmtest.CodexServer
	cauth *fakeCodexAuth
}

// setVersion sets the application version for one test.
func setVersion(t *testing.T, v string) {
	t.Helper()
	old := currentAppVersion()
	SetAppVersion(v)
	t.Cleanup(func() { SetAppVersion(old) })
}

// newCodexEnv is newSubEnv on the fake Codex endpoints, with a sign-in that
// gives account ids; the target is a model.ProviderCodexCompat provider.
func newCodexEnv(t *testing.T) *codexEnv {
	t.Helper()
	setVersion(t, codexVersion)
	cs := llmtest.NewCodex(t)
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	pool := &feedbackPool{}
	c := New(cfg, pool, "", &http.Client{Transport: cs.Transport()})
	rec := &recorder{}
	c.Sleep = rec.sleep
	budget := &budgetSpy{}
	c.usage = budget
	auth := &fakeCodexAuth{fakeSubAuth: &fakeSubAuth{token: subTokA, renewed: subTokB}, account: codexAcct}
	usage := &fakeSubRecorder{}
	c.SetSubscriptionAuth(auth)
	t.Cleanup(func() { probeAuth.Store(nil) })
	c.SetSubscriptionRecorder(usage)
	e := &subEnv{t: t, srv: cs.ResponsesServer, c: c, pool: pool, rec: rec, auth: auth.fakeSubAuth, usage: usage, budget: budget,
		dataDir: cfg.DataDir, tg: target{providerID: codexProvider, providerName: codexName, ptype: model.ProviderCodexCompat,
			model: subModel, key: "sk-must-not-be-sent"}}
	return &codexEnv{subEnv: e, cs: cs, cauth: auth}
}

// codexTestDialect is the Codex dialect with a fixed test sign-in.
func codexTestDialect(fields responsesFields) *responsesDialect {
	return newCodexResponsesDialect(func(context.Context) (http.Header, error) {
		return http.Header{"Authorization": {respTestToken}, codexAccountHdr: {codexAcct}}, nil
	}, fields)
}

// noAccountLeak fails when a file under dir holds the account id or a token.
func noAccountLeak(t *testing.T, dir string) {
	t.Helper()
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		for _, s := range []string{codexAcct, subTokA, subTokB} {
			if strings.Contains(string(b), s) {
				t.Errorf("%s holds %q", path, s)
			}
		}
		return nil
	})
}

// ---------- the request ----------

func TestCodexBodyGolden(t *testing.T) {
	for _, tc := range []struct {
		golden  string
		fields  responsesFields
		req     responsesRequest
		dropped []string
	}{
		{"codex_default.golden", responsesFields{}, responsesRequest{}, nil},
		{"codex_effort.golden", responsesFields{reasoning: true}, responsesRequest{effort: "low"}, nil},
		{"codex_schema.golden", responsesFields{reasoning: true, textFormat: true},
			responsesRequest{effort: "high", format: &responsesFormat{schema: json.RawMessage(respSchema), strict: true}}, nil},
		{"codex_default.golden", responsesFields{}, responsesRequest{effort: "low"}, []string{droppedReasoning}},
	} {
		r := tc.req
		r.model, r.instructions, r.input = "gpt-test-codex", respSystem, respUser
		body, dropped, err := codexTestDialect(tc.fields).buildBody(r)
		if err != nil {
			t.Fatalf("%s: %v", tc.golden, err)
		}
		respGolden(t, tc.golden, body)
		if !slices.Equal(dropped, tc.dropped) {
			t.Errorf("%s: dropped %v, want %v", tc.golden, dropped, tc.dropped)
		}
	}
	// The levels the open-source client maps to other values are never sent.
	for _, effort := range []string{"ultra", "persistent"} {
		if body, _, err := codexTestDialect(responsesFields{reasoning: true}).buildBody(responsesRequest{model: "m", input: "u", effort: effort}); err == nil {
			t.Errorf("%s: built %s", effort, body)
		}
	}
	// The official dialect never gets tools.
	body, _, _ := respDialect(responsesFields{}).buildBody(responsesRequest{model: "m", input: "u"})
	if strings.Contains(string(body), "tools") {
		t.Errorf("official body %s", body)
	}
}

// Only the fields of the first-party plain-text call: no tool_choice,
// parallel_tool_calls, include, client_metadata, prompt_cache_key,
// service_tier or output limits.
func TestCodexBodyFields(t *testing.T) {
	allowed := map[string]bool{"model": true, "instructions": true, "input": true, "stream": true, "store": true, "tools": true, "reasoning": true, "text": true}
	for _, fields := range []responsesFields{{}, {reasoning: true}, {true, true}} {
		body, _, err := codexTestDialect(fields).buildBody(responsesRequest{model: "m", instructions: "s", input: "u", effort: "medium",
			format: &responsesFormat{schema: json.RawMessage(respSchema)}})
		if err != nil {
			t.Fatal(err)
		}
		var top map[string]any
		if err := json.Unmarshal(body, &top); err != nil {
			t.Fatal(err)
		}
		for k := range top {
			if !allowed[k] {
				t.Errorf("fields %+v: %q sent", fields, k)
			}
		}
		if top["stream"] != true || top["store"] != false || !reflect.DeepEqual(top["tools"], []any{}) {
			t.Errorf("body %s", body)
		}
		if strings.Contains(string(body), `"role":"developer"`) || strings.Contains(string(body), `"role":"system"`) {
			t.Errorf("a system message: %s", body)
		}
	}
}

// codexHeaderLines prints the requests' methods, addresses and headers (the
// User-Agent's platform as <os> and <arch>).
func codexHeaderLines(hits []llmtest.ResponsesHit) string {
	var b strings.Builder
	for _, h := range hits {
		u := "https://" + h.Host + h.Path
		if h.Query != "" {
			u += "?" + h.Query
		}
		b.WriteString(h.Method + " " + u + "\n")
		for _, k := range headerNames(h.Header) {
			v := strings.Join(h.Header[k], ", ")
			if k == "User-Agent" {
				v = strings.Replace(v, "("+runtime.GOOS+"; "+runtime.GOARCH+")", "(<os>; <arch>)", 1)
			}
			b.WriteString(k + ": " + v + "\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// The headers of the two requests, golden: Authorization, the account id,
// originator lectureflow and LectureFlow's own User-Agent on both; the POST
// adds Content-Type and Accept. client_version is LectureFlow's version.
func TestCodexHeadersGolden(t *testing.T) {
	setVersion(t, codexVersion)
	cs := llmtest.NewCodex(t)
	hc := &http.Client{Transport: cs.Transport()}
	d := codexTestDialect(responsesFields{})
	body, _, err := d.buildBody(responsesRequest{model: "gpt-test-codex", instructions: respSystem, input: respUser})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := d.send(context.Background(), hc, body, responsesSendOptions{}); err != nil || out.aerr != nil {
		t.Fatalf("send: %v %+v", err, out.aerr)
	}
	if _, _, err := d.fetchModels(context.Background(), hc); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join("testdata", "responses", "codex_headers.golden"))
	if err != nil {
		t.Fatal(err)
	}
	if got := codexHeaderLines(cs.Hits()); got != string(want) {
		t.Errorf("headers differ:\n got\n%s\n want\n%s", got, want)
	}
	// The caller may give the two of the sign-in only; anything else fails
	// before anything is sent, without quoting a value.
	n := len(cs.Hits())
	for name, h := range map[string]http.Header{
		"no account":       {"Authorization": {respTestToken}},
		"a user agent":     {"Authorization": {respTestToken}, codexAccountHdr: {codexAcct}, "User-Agent": {"codex_cli_rs/0.0.0 secret"}},
		"an originator":    {"Authorization": {respTestToken}, codexAccountHdr: {codexAcct}, "Originator": {"codex_cli_rs"}},
		"a session id":     {"Authorization": {respTestToken}, codexAccountHdr: {codexAcct}, "Session-Id": {"secret"}},
		"a luna reserve":   {"Authorization": {respTestToken}, codexAccountHdr: {codexAcct}, "X-Openai-Codex-Luna-Reserve": {"1"}},
		"an attestation":   {"Authorization": {respTestToken}, codexAccountHdr: {codexAcct}, "X-Oai-Attestation": {"secret"}},
		"a cookie":         {"Authorization": {respTestToken}, codexAccountHdr: {codexAcct}, "Cookie": {"cf_clearance=secret"}},
		"no authorization": {codexAccountHdr: {codexAcct}},
	} {
		hdr := h
		d := newCodexResponsesDialect(func(context.Context) (http.Header, error) { return hdr, nil }, responsesFields{})
		_, err := d.send(context.Background(), hc, body, responsesSendOptions{})
		if name == "no account" {
			// Authorization alone passes the dialect's own check; the wire's
			// header function (codexHeader) never gives it without an account.
			continue
		}
		if err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "acct_test") {
			t.Errorf("%s: err %v", name, err)
		}
	}
	if got := len(cs.Hits()); got != n+1 {
		t.Errorf("%d requests sent after the golden ones, want 1 (no account)", got-n)
	}
}

func TestCodexVersionAndUserAgent(t *testing.T) {
	for v, want := range map[string]string{
		"3.3.0": "3.3.0", "v3.3.0-rc.1": "3.3.0", "10.2.33+build.5": "10.2.33", "dev": "0.0.0", "": "0.0.0",
		"0.166.0-codex": "0.0.0", "3.3": "0.0.0", "01.2.3": "0.0.0",
	} {
		setVersion(t, v)
		if got := codexClientVersion(); got != want {
			t.Errorf("%q: client_version %q, want %q", v, got, want)
		}
		ua := codexUserAgent()
		if !strings.HasPrefix(ua, "LectureFlow/") || strings.Contains(strings.ToLower(ua), "codex") {
			t.Errorf("%q: user agent %q", v, ua)
		}
	}
}

// ---------- the wire ----------

// An answer: one POST to the Codex endpoint with exactly the dialect's
// headers, the account id of the provider asked for, the usage recorded;
// neither the account id nor a token in the call log or the debug log.
func TestCodexAnswer(t *testing.T) {
	e := newCodexEnv(t)
	e.c.cfg.LogLevel = "debug"
	res, err := e.complete(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	u := llmtest.DefaultResponsesUsage
	if res != (Result{Text: llmtest.ResponsesDefaultText, PromptTokens: u.Input, CacheHitTokens: u.Cached, CompletionTokens: u.Output}) {
		t.Fatalf("result %+v", res)
	}
	posts := e.posts()
	if len(posts) != 1 {
		t.Fatalf("%d requests", len(posts))
	}
	h := posts[0]
	if h.Host != "chatgpt.com" || h.Path != "/backend-api/codex/responses" {
		t.Errorf("request %s%s", h.Host, h.Path)
	}
	if got := headerNames(h.Header); !slices.Equal(got, []string{"Accept", "Authorization", "Chatgpt-Account-Id", "Content-Type", "Originator", "User-Agent"}) {
		t.Errorf("headers %v", got)
	}
	if h.Header.Get("Authorization") != "Bearer "+subTokA || h.Header.Get(codexAccountHdr) != codexAcct ||
		h.Header.Get("Originator") != "lectureflow" || h.Header.Get("User-Agent") != codexUserAgent() {
		t.Errorf("headers %v", h.Header)
	}
	b := hitBody(t, h)
	if b["model"] != subModel || b["instructions"] != subSystem || inputText(t, b) != subUser || !reflect.DeepEqual(b["tools"], []any{}) {
		t.Errorf("body %s", h.Body)
	}
	if _, ok := b["reasoning"]; ok {
		t.Errorf("reasoning without an effort: %s", h.Body)
	}
	if got := e.cauth.calls(); !slices.Equal(got, []string{codexProvider}) {
		t.Errorf("account ids asked for %v", got)
	}
	got := e.usage.all()
	if len(got) != 1 || got[0].ProviderID != codexProvider || got[0].PromptTokens != u.Input || got[0].EquivCost == nil {
		t.Errorf("usage %+v", got)
	}
	ends := e.ends()
	if len(ends) != 1 || ends[0].Result != "ok" {
		t.Errorf("call log %+v", ends)
	}
	// The debug log was written, without the account id.
	files, _ := filepath.Glob(filepath.Join(e.dataDir, "logs", "llm", "*.jsonl"))
	if len(files) == 0 {
		t.Error("no debug log")
	}
	noAccountLeak(t, e.dataDir)
	e.check()
}

// The effort of the role goes as reasoning.effort; a truncated answer is
// sent once more one level lower, the levels from the cached catalog,
// "ultra" never sent.
func TestCodexEffortAndTruncation(t *testing.T) {
	ctx := context.Background()
	_, set := w6bSettings(t)
	catalog := []model.CatalogModel{{ID: subModel, EffortLevels: []string{"low", "medium", "high", "ultra"}}}
	if err := set.SetProbedModels(ctx, codexProvider, model.ProbedModels{Models: []string{subModel}, Catalog: catalog}); err != nil {
		t.Fatal(err)
	}
	e := newCodexEnv(t)
	e.c.set = set
	e.tg.effort = "high"
	e.srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete}, llmtest.ResponsesAnswer{})
	if _, err := e.complete(ctx, false); err != nil {
		t.Fatal(err)
	}
	posts := e.posts()
	if len(posts) != 2 {
		t.Fatalf("%d requests", len(posts))
	}
	for i, want := range []string{"high", "medium"} {
		r, _ := hitBody(t, posts[i])["reasoning"].(map[string]any)
		if r["effort"] != want || posts[i].Host != "chatgpt.com" {
			t.Errorf("request %d: %s %s", i, posts[i].Host, posts[i].Body)
		}
	}
	e.check()
}

// The two dialects share nothing: the official request has the official
// address and its two headers only, the Codex one the Codex address and its
// own; the account id is asked for the Codex request only. The same holds
// for the catalogs.
func TestCodexDialectsShareNoIdentity(t *testing.T) {
	e := newCodexEnv(t)
	official := e.tg
	official.ptype, official.providerID = model.ProviderChatGPTPlan, subProvider
	if _, err := e.c.completeResponses(context.Background(), official, model.RoleTranslate, subSystem, subUser, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.complete(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	posts := e.posts()
	if len(posts) != 2 {
		t.Fatalf("%d requests", len(posts))
	}
	o, x := posts[0], posts[1]
	if o.Host != "api.openai.com" || o.Path != "/v1/responses" || !slices.Equal(headerNames(o.Header), []string{"Authorization", "Content-Type"}) {
		t.Errorf("official %s%s %v", o.Host, o.Path, o.Header)
	}
	if x.Host != "chatgpt.com" || x.Path != "/backend-api/codex/responses" || x.Header.Get(codexAccountHdr) != codexAcct {
		t.Errorf("codex %s%s %v", x.Host, x.Path, x.Header)
	}
	if strings.Contains(string(o.Body), "tools") {
		t.Errorf("official body %s", o.Body)
	}
	if got := e.cauth.calls(); !slices.Equal(got, []string{codexProvider}) {
		t.Errorf("account ids asked for %v", got)
	}

	old := probeHTTP
	probeHTTP = &http.Client{Transport: e.cs.Transport(), CheckRedirect: checkRedirect}
	t.Cleanup(func() { probeHTTP = old })
	if _, err := ProbeModels(context.Background(), model.Provider{ID: subProvider, Name: subName, Type: model.ProviderChatGPTPlan}); err != nil {
		t.Fatal(err)
	}
	if _, err := ProbeModels(context.Background(), model.Provider{ID: codexProvider, Name: codexName, Type: model.ProviderCodexCompat}); err != nil {
		t.Fatal(err)
	}
	var gets []llmtest.ResponsesHit
	for _, h := range e.srv.Hits() {
		if h.Method == http.MethodGet {
			gets = append(gets, h)
		}
	}
	if len(gets) != 2 {
		t.Fatalf("%d catalog requests", len(gets))
	}
	if g := gets[0]; g.Host != "api.openai.com" || g.Path != "/v1/models" || g.Query != "" || !slices.Equal(headerNames(g.Header), []string{"Authorization"}) {
		t.Errorf("official catalog %s%s?%s %v", g.Host, g.Path, g.Query, g.Header)
	}
	if g := gets[1]; g.Host != "chatgpt.com" || g.Path != "/backend-api/codex/models" || g.Query != "client_version=9.8.7" ||
		!slices.Equal(headerNames(g.Header), []string{"Authorization", "Chatgpt-Account-Id", "Originator", "User-Agent"}) {
		t.Errorf("codex catalog %s%s?%s %v", g.Host, g.Path, g.Query, g.Header)
	}
}

// The account id is the sign-in's: when it cannot be had nothing is sent —
// a sign-in that needs the user waits for it (provider_auth), a temporary
// failure is retried and then llm.sub.token_unavailable; its text never
// shows the error's text.
func TestCodexAccountFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		set     func(a *fakeCodexAuth)
		wait    bool
		code    string
		backoff int
	}{
		{"needs the user", func(a *fakeCodexAuth) { a.accountErr = &subAuthErr{msg: "no account acct_test_codex_0001", user: true} }, true, CodeSubSignInNeeded, 0},
		{"empty", func(a *fakeCodexAuth) { a.account = "" }, true, CodeSubSignInNeeded, 0},
		{"malformed", func(a *fakeCodexAuth) { a.account = "acct test" }, true, CodeSubSignInNeeded, 0},
		{"temporary", func(a *fakeCodexAuth) { a.accountErr = &subAuthErr{msg: "store busy acct_test_codex_0001"} }, false, CodeSubTokenUnavailable, len(DefaultBackoff)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCodexEnv(t)
			tc.set(e.cauth)
			_, err := e.complete(context.Background(), false)
			if _, wait := sched.AsProviderWait(err); wait != tc.wait || !isCode(err, tc.code, "provider", codexName) {
				t.Fatalf("err %v %+v", err, infoOf(err))
			}
			if strings.Contains(err.Error(), "acct_test") || strings.Contains(infoOf(err).Detail, "acct_test") {
				t.Errorf("the error shows the account: %v", err)
			}
			if n := len(e.posts()); n != 0 {
				t.Errorf("%d requests", n)
			}
			if len(e.rec.waits) != tc.backoff {
				t.Errorf("waits %v", e.rec.waits)
			}
			e.check()
		})
	}
}

// A used-up plan: sched.PlanLimit with the reset time the service gave
// (none when it gave none), told to the pool once inside the slot, one
// request, no backoff, no throttling — over HTTP and inside the stream.
func TestCodexUsageLimit(t *testing.T) {
	const resets = 1764000000
	failedRaw := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_x\",\"status\":\"in_progress\"}}\n\n" +
		"event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_x\",\"status\":\"failed\"," +
		"\"error\":{\"code\":\"usage_limit_reached\",\"message\":\"secret\",\"resets_at\":1764000000}}}\n\n"
	quota := func(body string) llmtest.ResponsesAnswer {
		return llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429, Body: body}
	}
	for _, tc := range []struct {
		name  string
		a     llmtest.ResponsesAnswer
		until time.Time
		code  string
	}{
		{"429 with resets_at", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429, Body: llmtest.CodexUsageLimitBody(resets),
			Header: http.Header{"Retry-After": {"5"}}}, time.Unix(resets, 0).UTC(), CodeCodexUsageLimit},
		{"429 without resets_at", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429, Body: llmtest.CodexUsageLimitBody(0)}, time.Time{}, CodeCodexUsageLimit},
		{"in the stream", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesRaw, Raw: failedRaw}, time.Unix(resets, 0).UTC(), CodeCodexUsageLimit},
		{"in the stream without resets_at", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesFailed, Code: "usage_limit_reached"}, time.Time{}, CodeCodexUsageLimit},
		// A used-up quota without a reset time has its own code (review R111).
		{"insufficient_quota", quota(`{"error":{"code":"insufficient_quota"}}`), time.Time{}, CodeCodexQuotaExhausted},
		{"credit_balance_exhausted", quota(`{"error":{"type":"credit_balance_exhausted"}}`), time.Time{}, CodeCodexQuotaExhausted},
		{"organization_usage_limit_exceeded", quota(`{"error":{"code":"organization_usage_limit_exceeded"}}`), time.Time{}, CodeCodexQuotaExhausted},
		{"a quota with a reset time", quota(`{"error":{"code":"credit_balance_exhausted","resets_at":1764000000}}`), time.Unix(resets, 0).UTC(), CodeCodexUsageLimit},
		// error.type classifies when error.code is unknown (review R111 S1).
		{"type behind an unknown code", quota(`{"error":{"code":"some_new_code","type":"usage_limit_reached","resets_at":1764000000}}`), time.Unix(resets, 0).UTC(), CodeCodexUsageLimit},
		// resets_at written as a float with an integral value.
		{"resets_at as a float", quota(`{"error":{"type":"usage_limit_reached","resets_at":1764000000.0}}`), time.Unix(resets, 0).UTC(), CodeCodexUsageLimit},
		{"resets_at as a fraction", quota(`{"error":{"type":"usage_limit_reached","resets_at":1764000000.5}}`), time.Time{}, CodeCodexUsageLimit},
		{"resets_at as a string", quota(`{"error":{"type":"usage_limit_reached","resets_at":"1764000000"}}`), time.Time{}, CodeCodexUsageLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCodexEnv(t)
			np := &noterPool{feedbackPool: e.pool}
			e.c.pool = np
			e.srv.SetDefault(tc.a)
			_, err := e.complete(context.Background(), false)
			w, ok := sched.AsProviderWait(err)
			if !ok || w.Reason != model.WaitPlanLimit || w.ProviderID != codexProvider || !w.Until.Equal(tc.until) || w.Detail != "" ||
				!sched.IsPermanent(err) || !isCode(err, tc.code, "provider", codexName) {
				t.Fatalf("err %v %+v", err, infoOf(err))
			}
			if d := infoOf(err).Detail; !strings.Contains(d, "不会自动改用") || strings.Contains(d, "secret") || strings.Contains(d, "点击重试") {
				t.Errorf("detail %q", d)
			}
			seq, notes, _ := np.state()
			if seq != "acquire note release" || len(notes) != 1 || notes[0] != err {
				t.Errorf("pool %q %v", seq, notes)
			}
			if n := len(e.posts()); n != 1 {
				t.Errorf("%d requests", n)
			}
			if len(e.rec.waits) != 0 || e.throttles() != 0 {
				t.Errorf("waits %v, %d throttled", e.rec.waits, e.throttles())
			}
			e.check()
		})
	}
}

// A full usage window and a positive credit balance do not tell Codex whether
// a successful request was charged. Only the explicit quota error causes a wait.
func TestCodexNoPaidOverageSignal(t *testing.T) {
	e := newCodexEnv(t)
	set := newSettings(t)
	ctx := t.Context()
	typ, name, allow := model.ProviderCodexCompat, "Codex", false
	if err := set.AckExperimental(ctx, typ, settings.ExperimentalTextVersion); err != nil {
		t.Fatal(err)
	}
	p, err := set.CreateProvider(ctx, settings.ProviderInput{Type: &typ, Name: &name, AllowPaidOverage: &allow})
	if err != nil || p.AllowOverage {
		t.Fatalf("create with overage off: allow=%t, err=%v", p.AllowOverage, err)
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
	ids, reports := sink.all()
	if !slices.Equal(ids, []string{p.ID}) || len(reports) != 1 {
		t.Fatalf("unexpected reports: %v, %d", ids, len(reports))
	}
	u := reports[0]
	if u.Overage != model.OverageUnknown || len(u.Windows) != 1 || u.Windows[0].UsedPercent == nil || *u.Windows[0].UsedPercent != 100 ||
		u.Credits == nil || !u.Credits.HasCredits || u.Credits.Balance != "12.50" {
		t.Fatalf("full window with credits: %+v", u)
	}
	if _, notes, _ := pool.state(); len(notes) != 0 {
		t.Fatalf("unexpected wait after success: %v", notes)
	}
	e.srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429, Body: llmtest.CodexUsageLimitBody(0), Header: headers})
	_, err = e.c.Complete(ctx, model.RoleTranslate, subSystem, subUser, false)
	w, ok := sched.AsProviderWait(err)
	_, notes, _ := pool.state()
	if !ok || w.ProviderID != p.ID || w.Reason != model.WaitPlanLimit || w.Detail != "" || len(notes) != 1 || notes[0] != err {
		t.Fatalf("want only an ordinary quota wait, got %v, notes=%v", err, notes)
	}
}

// Every other class of failure.
func TestCodexErrorClasses(t *testing.T) {
	ok := llmtest.ResponsesAnswer{}
	cloudflare := `<!DOCTYPE html><html><head><title>Attention Required! | Cloudflare</title></head><body><h1>Sorry, you have been blocked</h1> secret</body></html>`
	httpErr := func(status int, body string, h http.Header) llmtest.ResponsesAnswer {
		return llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: status, Body: body, Header: h}
	}
	for _, tc := range []struct {
		name      string
		answers   []llmtest.ResponsesAnswer
		code      string // "" = success
		params    []any
		posts     int
		throttles int
	}{
		{"not included", []llmtest.ResponsesAnswer{httpErr(429, `{"error":{"type":"usage_not_included","message":"secret"}}`, nil)},
			CodeCodexNotIncluded, []any{"provider", codexName}, 1, 0},
		{"workspace denied", []llmtest.ResponsesAnswer{httpErr(403, `{"error":{"code":"codex_workspace_access_denied"}}`, nil)},
			CodeCodexWorkspaceDenied, []any{"provider", codexName}, 1, 0},
		{"workspace not selected", []llmtest.ResponsesAnswer{httpErr(403, `{"error":{"code":"invalid_workspace_selected"}}`, nil)},
			CodeCodexWorkspaceDenied, nil, 1, 0},
		{"cloudflare block", []llmtest.ResponsesAnswer{httpErr(403, cloudflare, http.Header{"Content-Type": {"text/html; charset=UTF-8"}})},
			CodeCodexBlocked, []any{"provider", codexName, "status", 403}, 1, 0},
		{"cloudflare challenge", []llmtest.ResponsesAnswer{httpErr(403, `<html>secret</html>`, http.Header{"Cf-Mitigated": {"challenge"}, "Content-Type": {"text/html"}})},
			CodeCodexBlocked, nil, 1, 0},
		{"403 with a code", []llmtest.ResponsesAnswer{httpErr(403, `{"error":{"code":"forbidden_x","message":"secret cloudflare blocked"}}`, nil)},
			CodeCodexRejected, []any{"status", 403, "code", "forbidden_x", "model", subModel}, 1, 0},
		{"model not found", []llmtest.ResponsesAnswer{httpErr(404, `{"error":{"code":"model_not_found"}}`, nil)},
			CodeCodexRejected, []any{"status", 404, "code", "model_not_found"}, 1, 0},
		{"context length", []llmtest.ResponsesAnswer{httpErr(400, `{"error":{"code":"context_length_exceeded"}}`, nil)},
			CodeCodexRejected, []any{"code", "context_length_exceeded"}, 1, 0},
		{"content policy", []llmtest.ResponsesAnswer{httpErr(400, `{"error":{"code":"cyber_policy"}}`, nil)},
			CodeCodexRejected, []any{"code", "cyber_policy"}, 1, 0},
		{"401 renewed once", []llmtest.ResponsesAnswer{ok}, "", nil, 2, 0},
		{"500 retried", []llmtest.ResponsesAnswer{httpErr(500, `secret`, nil), ok}, "", nil, 2, 0},
		{"throttled and retried", []llmtest.ResponsesAnswer{httpErr(429, `{"error":{"code":"rate_limit_exceeded"}}`, nil), ok}, "", nil, 2, 1},
		{"overloaded and retried", []llmtest.ResponsesAnswer{httpErr(503, `{"error":{"code":"server_is_overloaded"}}`, nil), ok}, "", nil, 2, 1},
		{"capacity and retried", []llmtest.ResponsesAnswer{httpErr(503, `{"error":{"code":"policy_capacity_unavailable"}}`, nil), ok}, "", nil, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCodexEnv(t)
			if tc.name == "401 renewed once" {
				e.srv.RequireAuth("Bearer " + subTokB)
			}
			e.srv.Next(tc.answers...)
			_, err := e.complete(context.Background(), false)
			switch {
			case tc.code == "" && err != nil:
				t.Fatalf("err %v", err)
			case tc.code != "":
				if !sched.IsPermanent(err) || !isCode(err, tc.code, tc.params...) {
					t.Fatalf("err %v %+v", err, infoOf(err))
				}
				if _, wait := sched.AsProviderWait(err); wait {
					t.Errorf("a wait signal: %v", err)
				}
				if d := infoOf(err).Detail; strings.Contains(d, "secret") || strings.Contains(d, "批准") || strings.Contains(d, "认可") || strings.Contains(d, "合作") {
					t.Errorf("detail %q", d)
				}
			}
			if n := len(e.posts()); n != tc.posts {
				t.Errorf("%d requests", n)
			}
			if e.throttles() != tc.throttles {
				t.Errorf("%d throttled", e.throttles())
			}
			e.check()
		})
	}
	// The blocked text says that nothing gets around it.
	e := newCodexEnv(t)
	e.srv.Next(httpErr(403, cloudflare, nil))
	_, err := e.complete(context.Background(), false)
	if d := infoOf(err).Detail; !strings.Contains(d, "防护") || !strings.Contains(d, "不做任何规避") {
		t.Errorf("blocked detail %q", d)
	}
	// The official dialect knows no blocked class: the same page is an
	// ordinary rejection there.
	o := newSubEnv(t)
	o.srv.Next(httpErr(403, cloudflare, nil))
	if _, err := o.complete(context.Background(), false); !isCode(err, CodeSubRejected, "status", 403) {
		t.Errorf("official: %v", err)
	}
}

// planSink collects what SetPlanUsageSink gets.
type planSink struct {
	mu  sync.Mutex
	ids []string
	got []model.PlanUsage
}

func (s *planSink) take(id string, u model.PlanUsage) {
	s.mu.Lock()
	s.ids = append(s.ids, id)
	s.got = append(s.got, u)
	s.mu.Unlock()
}

func (s *planSink) all() ([]string, []model.PlanUsage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ids...), append([]model.PlanUsage(nil), s.got...)
}

// The x-codex-* headers of every Codex answer reach the sink as a passive
// usage — an error answer's too; not the official dialect's, not without
// headers, nothing without a sink.
func TestCodexPlanUsageSink(t *testing.T) {
	limits := http.Header{"X-Codex-Primary-Used-Percent": {"42.5"}, "X-Codex-Primary-Window-Minutes": {"300"},
		"X-Codex-Primary-Reset-At": {"1764000000"}, "X-Codex-Secondary-Used-Percent": {"7"},
		"X-Codex-Credits-Has-Credits": {"false"}}
	e := newCodexEnv(t)
	sink := &planSink{}
	e.c.SetPlanUsageSink(sink.take)
	e.srv.Next(llmtest.ResponsesAnswer{Header: limits})
	if _, err := e.complete(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	ids, got := sink.all()
	if !slices.Equal(ids, []string{codexProvider}) || len(got) != 1 {
		t.Fatalf("sink %v %+v", ids, got)
	}
	u := got[0]
	if !u.Available || !u.Passive || u.Plan != "" || u.Overage != "" || len(u.Windows) != 2 || u.Credits == nil || u.Credits.HasCredits {
		t.Errorf("usage %+v", u)
	}
	if w := u.Windows[0]; w.ID != "primary" || *w.UsedPercent != 42.5 || w.WindowSeconds != 18000 || w.ResetsAt.Unix() != 1764000000 {
		t.Errorf("primary %+v", w)
	}
	if w := u.Windows[1]; w.ID != "secondary" || *w.UsedPercent != 7 || w.WindowSeconds != 0 || w.ResetsAt != nil {
		t.Errorf("secondary %+v (nothing filled in)", w)
	}
	// An error answer's headers too (the limit reached).
	full := http.Header{"X-Codex-Primary-Used-Percent": {"100"}}
	e.srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 429, Body: llmtest.CodexUsageLimitBody(0), Header: full})
	_, _ = e.complete(context.Background(), false)
	if _, got := sink.all(); len(got) != 2 || *got[1].Windows[0].UsedPercent != 100 {
		t.Errorf("sink after the limit %+v", got)
	}
	// No headers: nothing.
	if _, err := e.complete(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if _, got := sink.all(); len(got) != 2 {
		t.Errorf("sink without headers %+v", got)
	}
	// The official dialect: nothing, whatever its answer's headers.
	official := e.tg
	official.ptype, official.providerID = model.ProviderChatGPTPlan, subProvider
	e.srv.Next(llmtest.ResponsesAnswer{Header: limits})
	if _, err := e.c.completeResponses(context.Background(), official, model.RoleTranslate, subSystem, subUser, false); err != nil {
		t.Fatal(err)
	}
	if _, got := sink.all(); len(got) != 2 {
		t.Errorf("sink after the official answer %+v", got)
	}
	// No sink: dropped.
	e.c.SetPlanUsageSink(nil)
	e.srv.Next(llmtest.ResponsesAnswer{Header: limits})
	if _, err := e.complete(context.Background(), false); err != nil {
		t.Fatal(err)
	}
}

// An old account's response arrives after the new account's first response.
// Neither account has an active usage source to correct a late passive write.
func TestCodexPlanUsageAcrossSignIn(t *testing.T) {
	e := newCodexEnv(t)
	usage := planusage.New(planusage.Options{})
	defer usage.Close()
	e.c.SetPlanUsageSinkFactory(usage.BindNote)

	const percent = "X-Codex-Primary-Used-Percent"
	e.srv.Next(llmtest.ResponsesAnswer{Header: http.Header{percent: {"91"}}},
		llmtest.ResponsesAnswer{Header: http.Header{percent: {"17"}}})
	oldReady, releaseOld := make(chan struct{}), make(chan struct{})
	transport := e.c.http.Transport
	e.c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(r)
		if err == nil && resp.Header.Get(percent) == "91" {
			close(oldReady)
			select {
			case <-releaseOld:
			case <-r.Context().Done():
				resp.Body.Close()
				return nil, r.Context().Err()
			}
		}
		return resp, err
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	oldDone := make(chan struct{})
	var oldErr error
	var oldResult Result
	go func() {
		defer close(oldDone)
		oldResult, oldErr = e.complete(ctx, false)
	}()
	defer func() { cancel(); <-oldDone }()
	select {
	case <-oldReady:
	case <-oldDone:
		t.Fatalf("old request ended before its headers were held: %v", oldErr)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	usage.Forget(codexProvider)
	e.cauth.startNextLogin()
	e.cauth.amu.Lock()
	e.cauth.account = "acct_test_codex_0002"
	e.cauth.amu.Unlock()
	usage.Reset(codexProvider)
	if _, err := e.complete(ctx, false); err != nil {
		t.Fatal(err)
	}
	checkUsage := func() {
		t.Helper()
		u, ok := usage.Get(codexProvider)
		if !ok || !u.Passive || len(u.Windows) != 1 || u.Windows[0].UsedPercent == nil {
			t.Fatalf("missing passive usage window: %+v", u)
		}
		if got := *u.Windows[0].UsedPercent; got != 17 {
			t.Fatalf("new account usage = %v%%, want 17%%", got)
		}
	}
	checkUsage()
	close(releaseOld)
	<-oldDone
	if oldErr != nil || oldResult.Text != llmtest.ResponsesDefaultText {
		t.Fatalf("late Codex answer: text %q, err %v", oldResult.Text, oldErr)
	}
	if records := e.usage.all(); len(records) != 2 || records[0].UsageMissing || records[1].UsageMissing {
		t.Fatalf("late Codex answer did not retain both provider-level usage records: %+v", records)
	}
	checkUsage()
}

// ---------- the catalog ----------

func codexProbeEnv(t *testing.T) (*codexEnv, model.Provider) {
	t.Helper()
	e := newCodexEnv(t)
	old := probeHTTP
	probeHTTP = &http.Client{Transport: e.cs.Transport(), CheckRedirect: checkRedirect}
	t.Cleanup(func() { probeHTTP = old })
	return e, model.Provider{ID: codexProvider, Name: codexName, Type: model.ProviderCodexCompat, APIKey: "sk-must-not-be-sent"}
}

// The catalog: listed models by priority, the levels that go on the wire,
// hidden ones left out; no inference request ever.
func TestCodexProbeCatalog(t *testing.T) {
	e, p := codexProbeEnv(t)
	cat, err := ProbeCatalog(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	want := []model.CatalogModel{
		{ID: "gpt-test-first", DisplayName: "GPT Test First", EffortLevels: []string{"minimal", "medium"}, DefaultEffort: "medium", ContextWindow: 500000},
		{ID: "gpt-test-codex", DisplayName: "GPT Test Codex", EffortLevels: []string{"low", "medium", "high"}, DefaultEffort: "low", ContextWindow: 272000},
		{ID: "gpt-test-noprio", DisplayName: "No Priority"},
	}
	if !reflect.DeepEqual(cat, want) {
		t.Errorf("catalog %+v", cat)
	}
	ids, err := ProbeModels(context.Background(), p)
	if err != nil || !slices.Equal(ids, []string{"gpt-test-codex", "gpt-test-first", "gpt-test-noprio"}) {
		t.Errorf("ids %v %v", ids, err)
	}
	if r := TestConnection(context.Background(), p, "gpt-test-first"); !r.OK {
		t.Errorf("test %+v", r)
	}
	if r := TestConnection(context.Background(), p, "gpt-test-hidden"); r.OK || testCode(r) != CodeProbeFailed {
		t.Errorf("hidden model %+v", r)
	}
	for _, h := range e.srv.Hits() {
		if h.Method != http.MethodGet || h.Host != "chatgpt.com" || h.Path != "/backend-api/codex/models" || h.Query != "client_version=9.8.7" {
			t.Errorf("request %s %s%s?%s", h.Method, h.Host, h.Path, h.Query)
		}
		if h.Header.Get(codexAccountHdr) != codexAcct || h.Header.Get("Originator") != "lectureflow" {
			t.Errorf("headers %v", h.Header)
		}
	}
	if n := len(e.posts()); n != 0 {
		t.Errorf("%d inference requests", n)
	}
}

func TestCodexProbeFailures(t *testing.T) {
	cloudflare := `<html><title>Just a moment...</title>cloudflare</html>`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		code   string
	}{
		{"blocked", 403, cloudflare, CodeCodexBlocked},
		{"usage limit", 429, llmtest.CodexUsageLimitBody(1764000000), CodeCodexUsageLimit},
		{"not included", 429, `{"error":{"type":"usage_not_included"}}`, CodeCodexNotIncluded},
		{"workspace", 403, `{"error":{"code":"codex_workspace_access_denied"}}`, CodeCodexWorkspaceDenied},
		{"other", 400, `{"error":{"code":"bad"}}`, CodeProbeHTTP},
	} {
		e, p := codexProbeEnv(t)
		e.srv.SetModels(tc.status, tc.body)
		_, err := ProbeCatalog(context.Background(), p)
		if probeCode(err) != tc.code || infoOf(err).Params["provider"] != codexName && tc.code != CodeProbeHTTP {
			t.Errorf("%s: %v %+v", tc.name, err, infoOf(err))
		}
	}
	// 401: renewed once.
	e, p := codexProbeEnv(t)
	e.srv.RequireAuth("Bearer " + subTokB)
	if _, err := ProbeCatalog(context.Background(), p); err != nil {
		t.Errorf("renewal: %v", err)
	}
	// A sign-in source without account ids: not usable, nothing sent.
	e2, p2 := codexProbeEnv(t)
	e2.c.SetSubscriptionAuth(e2.auth) // the plain fakeSubAuth
	if _, err := ProbeCatalog(context.Background(), p2); probeCode(err) != CodeWireUnavailable {
		t.Errorf("no account source: %v", err)
	}
	if n := len(e2.srv.Hits()); n != 0 {
		t.Errorf("%d requests", n)
	}
	// The account id that cannot be had: the sign-in's codes.
	e3, p3 := codexProbeEnv(t)
	e3.cauth.accountErr = &subAuthErr{msg: "acct_test_codex_0001 unknown", user: true}
	_, err := ProbeCatalog(context.Background(), p3)
	if probeCode(err) != CodeSubSignInNeeded || strings.Contains(err.Error(), "acct_test") {
		t.Errorf("account: %v", err)
	}
}

// ---------- what the package never does ----------

// Nothing in this package ever uses a reset credit, sends the Luna Reserve
// opt-in or an attestation, or keeps cookies for the Codex endpoints.
func TestCodexForbiddenThingsAreAbsent(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, en := range entries {
		name := en.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			code, _, _ := strings.Cut(line, "//")
			low := strings.ToLower(code)
			for _, bad := range []string{"consumeresetcredit", "luna", "attestation", "cookiejar", "cf_clearance", "codex_cli_rs"} {
				if strings.Contains(low, bad) {
					t.Errorf("%s:%d: %q in %s", name, i+1, bad, strings.TrimSpace(line))
				}
			}
		}
	}
}

func TestCodexErrorCodesListed(t *testing.T) {
	for _, c := range []string{CodeCodexUsageLimit, CodeCodexNotIncluded, CodeCodexWorkspaceDenied, CodeCodexBlocked, CodeCodexRejected} {
		if !slices.Contains(ErrorCodes, c) || !strings.HasPrefix(c, "llm.codex.") {
			t.Errorf("%s not listed", c)
		}
	}
	// Each text: what happened and what to do; never approval or partnership.
	call := callInfo{role: model.RoleTranslate, providerName: codexName, model: subModel}
	f := responsesFailure{class: respClassPlanLimit, code: "usage_limit_reached"}
	d := &responsesDialect{kind: dialectCodex}
	for _, err := range []error{
		d.planLimitError(call, 0, f),
		d.notEligibleError(call, 0, responsesFailure{class: respClassNotEligible, code: codexNotIncluded}),
		d.notEligibleError(call, 0, responsesFailure{class: respClassNotEligible, code: "codex_workspace_access_denied"}),
		d.blockedError(call, 0, responsesFailure{class: respClassBlocked, status: 403}),
		d.rejectedError(call, 0, &attemptErr{status: 400, body: "permanent, code x"}, responsesFailure{code: "x"}),
	} {
		detail := infoOf(err).Detail
		for _, bad := range []string{"批准", "认可", "合作", "官方支持的", "OpenAI 授权"} {
			if strings.Contains(detail, bad) {
				t.Errorf("%s: %q in %q", codeOf(err), bad, detail)
			}
		}
		if infoOf(err).Params["provider"] != codexName {
			t.Errorf("%s: params %v", codeOf(err), infoOf(err).Params)
		}
	}
}
