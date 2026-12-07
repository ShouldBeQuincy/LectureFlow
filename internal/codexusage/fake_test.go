// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexusage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/codexauth"
)

// The fake Codex account endpoints of these tests: an in-process
// http.RoundTripper (the request's host — chatgpt.com — is never dialled),
// programmable per path, recording every request.

const (
	tokA    = "tok_test_usage_A1"
	tokB    = "tok_test_usage_B2"
	acctID  = "acct_test_0001"
	testUA  = "LectureFlow/9.8.7 (testos; testarch)"
	pathUse = "/backend-api/wham/usage"
	pathCr  = "/backend-api/wham/rate-limit-reset-credits"
	pathCon = "/backend-api/wham/rate-limit-reset-credits/consume"
)

// answer is one scripted answer.
type answer struct {
	status int
	body   string
	header http.Header
	// hang: no answer until the request ends.
	hang bool
	// netErr: the transport fails (the request did reach it).
	netErr bool
}

type hit struct {
	method, host, path string
	header             http.Header
	body               []byte
}

type fakeServer struct {
	mu      sync.Mutex
	queue   map[string][]answer // by path
	def     map[string]answer
	hits    []hit
	require string // the Authorization accepted ("" = any); another is 401
}

func newFake() *fakeServer {
	return &fakeServer{queue: map[string][]answer{}, def: map[string]answer{
		pathUse: {status: 200, body: fullUsage},
		pathCr:  {status: 200, body: fullCredits},
		pathCon: {status: 200, body: `{"code":"reset","credit":{"id":"credit-1"},"windows_reset":2}`},
	}}
}

func (f *fakeServer) next(path string, a ...answer) {
	f.mu.Lock()
	f.queue[path] = append(f.queue[path], a...)
	f.mu.Unlock()
}

func (f *fakeServer) all() []hit {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]hit(nil), f.hits...)
}

func (f *fakeServer) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		r.Body.Close()
	}
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.hits = append(f.hits, hit{r.Method, r.URL.Host, r.URL.Path, r.Header.Clone(), body})
	a, ok := f.def[r.URL.Path]
	if q := f.queue[r.URL.Path]; len(q) > 0 {
		a, f.queue[r.URL.Path], ok = q[0], q[1:], true
	}
	require := f.require
	f.mu.Unlock()
	if !ok {
		a = answer{status: 404, body: `{"error":{"code":"not_found"}}`}
	}
	if require != "" && r.Header.Get("Authorization") != require {
		a = answer{status: 401, body: `{"detail":"fake: not signed in"}`}
	}
	switch {
	case a.hang:
		<-r.Context().Done()
		return nil, r.Context().Err()
	case a.netErr:
		return nil, errors.New("fake: connection reset")
	}
	rec := httptest.NewRecorder()
	for k, v := range a.header {
		rec.Header()[k] = v
	}
	if rec.Header().Get("Content-Type") == "" {
		rec.Header().Set("Content-Type", "application/json")
	}
	rec.WriteHeader(a.status)
	_, _ = io.WriteString(rec, a.body)
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

// fakeAuth is an Auth: Token gives token, Rejected switches to renewed.
type fakeAuth struct {
	mu         sync.Mutex
	login      context.Context
	token      string
	renewed    string
	account    string
	tokenErr   error
	rejectErr  error
	accountErr error
	rejected   []string
	tokens     int
}

func (a *fakeAuth) Token(context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tokens++
	return a.token, a.tokenErr
}

func (a *fakeAuth) Rejected(_ context.Context, tok string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rejected = append(a.rejected, tok)
	if a.rejectErr != nil {
		return "", a.rejectErr
	}
	a.token = a.renewed
	return a.renewed, nil
}

func (a *fakeAuth) AccountID(context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.account, a.accountErr
}

func (a *fakeAuth) LoginMarker(context.Context) (<-chan struct{}, error) {
	return a.login.Done(), nil
}

func (a *fakeAuth) RequestCredentials(ctx context.Context, login <-chan struct{}, rejected string) (codexauth.RequestCredentials, error) {
	if a.login.Done() != login || a.login.Err() != nil {
		return codexauth.RequestCredentials{}, codexauth.ErrLoginChanged
	}
	var token string
	var err error
	if rejected == "" {
		token, err = a.Token(ctx)
	} else {
		token, err = a.Rejected(ctx, rejected)
	}
	if err != nil {
		return codexauth.RequestCredentials{}, err
	}
	return codexauth.RequestCredentials{AccessToken: token, AccountID: a.account, Login: a.login}, a.accountErr
}

// authErr is an error of the fake sign-in; user = NeedsUser.
type authErr struct {
	msg  string
	user bool
}

func (e *authErr) Error() string   { return e.msg }
func (e *authErr) NeedsUser() bool { return e.user }

// logBuf collects the client's log lines.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

var testNow = time.Date(2026, 11, 24, 8, 0, 0, 0, time.UTC)

type env struct {
	t    *testing.T
	srv  *fakeServer
	auth *fakeAuth
	c    *Client
	log  *logBuf
}

func newEnv(t *testing.T) *env {
	t.Helper()
	srv := newFake()
	auth := &fakeAuth{token: tokA, renewed: tokB, account: acctID, login: t.Context()}
	lb := &logBuf{}
	c := New(Options{Auth: auth, Transport: srv, UserAgent: testUA,
		Logger: slog.New(slog.NewTextHandler(lb, &slog.HandlerOptions{Level: slog.LevelDebug})), Now: func() time.Time { return testNow }})
	e := &env{t: t, srv: srv, auth: auth, c: c, log: lb}
	t.Cleanup(e.noLeak)
	return e
}

// noLeak: no token or account id in any log line (every test, in Cleanup).
func (e *env) noLeak() {
	e.t.Helper()
	for _, s := range []string{tokA, tokB, acctID, "tok_test", "acct_test"} {
		if strings.Contains(e.log.String(), s) {
			e.t.Errorf("the log holds %q:\n%s", s, e.log.String())
		}
	}
}

// noSecret fails when err's text holds a token, the account id or a body.
func noSecret(t *testing.T, err error, extra ...string) {
	t.Helper()
	if err == nil {
		return
	}
	for _, s := range append([]string{"tok_test", "acct_test", "fake:", "secret"}, extra...) {
		if strings.Contains(err.Error(), s) {
			t.Errorf("error text holds %q: %v", s, err)
		}
	}
}
