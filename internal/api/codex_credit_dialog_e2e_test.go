// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/codexusage"
	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/procutil"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
)

// dialogAuth is the fake sign-in of the end-to-end dialog test: one login
// lifetime at a time (as codexauth gives it), changed by the test's control
// routes while the handlers read it, so every field is behind mu.
type dialogAuth struct {
	mu             sync.Mutex
	login          context.Context
	end            context.CancelFunc
	token, account string
}

func (a *dialogAuth) current() (context.Context, string, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.login, a.token, a.account
}

func (a *dialogAuth) LoginMarker(context.Context) (<-chan struct{}, error) {
	login, _, _ := a.current()
	return login.Done(), nil
}

func (a *dialogAuth) RequestCredentials(_ context.Context, expected <-chan struct{}, _ string) (codexauth.RequestCredentials, error) {
	login, token, account := a.current()
	if expected != login.Done() || login.Err() != nil {
		return codexauth.RequestCredentials{}, codexauth.ErrLoginChanged
	}
	return codexauth.RequestCredentials{AccessToken: token, AccountID: account, Login: login}, nil
}

func (a *dialogAuth) Token(context.Context) (string, error) {
	_, token, _ := a.current()
	return token, nil
}
func (a *dialogAuth) Rejected(ctx context.Context, _ string) (string, error) { return a.Token(ctx) }
func (a *dialogAuth) AccountID(context.Context) (string, error) {
	_, _, account := a.current()
	return account, nil
}

// relogin ends the current login and starts another (same or other account).
func (a *dialogAuth) relogin(account string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.end()
	a.login, a.end = context.WithCancel(context.Background())
	a.account = account
}

// renew is an ordinary token renewal within the same login.
func (a *dialogAuth) renew() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.token += "-renewed"
}

// dialogUpstream is the fake service: one available credit; a consume of a
// request ID seen before is already_redeemed (the service's idempotency),
// a new one is reset. loseNext: the next consume is taken, its answer lost.
type dialogUpstream struct {
	mu        sync.Mutex
	auth      *dialogAuth
	seen      map[string]bool
	writes    int
	lists     int
	loseNext  bool
	afterList func() // runs once after the next list's body was read
}

func (u *dialogUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	const endpoint = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits"
	_, token, account := u.auth.current()
	if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("Chatgpt-Account-Id") != account {
		return nil, errors.New("test: credentials not of the live sign-in")
	}
	w := httptest.NewRecorder()
	u.mu.Lock()
	defer u.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.String() == endpoint:
		u.lists++
		w.WriteString(`{"available_count":1,"credits":[{"id":"test-credit","status":"available","title":"Test credit"}]}`)
		resp := w.Result()
		if f := u.afterList; f != nil {
			u.afterList = nil
			resp.Body = creditListBody{resp.Body, f}
		}
		return resp, nil
	case r.Method == http.MethodPost && r.URL.String() == endpoint+"/consume":
		defer r.Body.Close()
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 2 || body["credit_id"] != "test-credit" {
			return nil, errors.New("test: unexpected consume body")
		}
		u.writes++
		key := body["redeem_request_id"]
		again := u.seen[key]
		u.seen[key] = true
		if u.loseNext {
			u.loseNext = false
			return nil, errors.New("test: the answer was lost")
		}
		if again {
			w.WriteString(`{"code":"already_redeemed"}`)
		} else {
			w.WriteString(`{"code":"reset","windows_reset":2}`)
		}
		return w.Result(), nil
	}
	return nil, errors.New("test: unexpected upstream request")
}

// headWriter keeps the first 16 KB written to it (node's output; a run that
// prints without end cannot grow it) and counts the rest.
type headWriter struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	more int
}

func (w *headWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if room := 16<<10 - w.buf.Len(); room < len(p) {
		w.buf.Write(p[:max(room, 0)])
		w.more += len(p) - max(room, 0)
		return len(p), nil
	}
	w.buf.Write(p)
	return len(p), nil
}

func (w *headWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.more > 0 {
		return fmt.Sprintf("%s\n… %d more bytes", w.buf.String(), w.more)
	}
	return w.buf.String()
}

func creditDialogSettings(t *testing.T) (db.Store, *settings.Service, model.Provider) {
	t.Helper()
	ctx := t.Context()
	d, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	d.SetMaxOpenConns(1)
	if err := db.Migrate(ctx, d); err != nil {
		t.Fatal(err)
	}
	store := db.New(d)
	p := model.Provider{ID: "credit-e2e", Name: "credit test", Type: model.ProviderCodexCompat, MaxConcurrency: 1, RPM: 1, BalanceAPI: model.BalanceNone}
	if err := store.InsertProvider(ctx, p); err != nil {
		t.Fatal(err)
	}
	set := settings.New(store, nil)
	if err := set.AckExperimental(ctx, p.Type, settings.ExperimentalTextVersion); err != nil {
		t.Fatal(err)
	}
	return store, set, p
}

// The reset credit dialog of the page (web/provider_codex_credits.js, run
// by node in the stand-in DOM) against the real handlers of this package:
// list GET → select → confirm → consume, with sign-ins that change at the
// worst moments, a lost answer, a page reload, a double click and a tab
// that cannot record the request. The fake upstream counts the consumes
// (see web/testdata/provider_codex_credits_e2e.mjs for the cases).
func TestCodexCreditDialogEndToEnd(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for the reset credit dialog checks")
	}
	_, set, p := creditDialogSettings(t)
	login, end := context.WithCancel(context.Background())
	auth := &dialogAuth{login: login, end: end, token: codexTestToken, account: codexTestAccount}
	t.Cleanup(func() { auth.mu.Lock(); auth.end(); auth.mu.Unlock() })
	up := &dialogUpstream{auth: auth, seen: map[string]bool{}}
	client := codexusage.New(codexusage.Options{Auth: auth, Transport: up})
	s := &Server{set: set, now: time.Now, codex: func(model.Provider) *codexusage.Client { return client }}
	subs := newFakeSubs()
	signIns := 0
	signedIn := func() { // the account view's sign-in time moves with each sign-in
		signIns++
		subs.setAccount(subauth.Account{ProviderID: p.ID, State: subauth.AuthSignedIn, Label: "Test account", Since: time.Unix(1764000000+int64(signIns), 0)})
	}
	signedIn()
	s.setupAuthBackends(Deps{Subs: subs})

	mux := http.NewServeMux()
	s.registerV3Routes(func(pattern string, h http.HandlerFunc) { mux.HandleFunc(pattern, h) })
	answer := func(w http.ResponseWriter) {
		up.mu.Lock()
		defer up.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]int{"writes": up.writes, "lists": up.lists})
	}
	mux.HandleFunc("POST /test/state", func(w http.ResponseWriter, _ *http.Request) { answer(w) })
	mux.HandleFunc("POST /test/renew", func(w http.ResponseWriter, _ *http.Request) { auth.renew(); answer(w) })
	mux.HandleFunc("POST /test/relogin", func(w http.ResponseWriter, r *http.Request) {
		account := codexTestAccount
		if r.URL.Query().Get("account") == "other" {
			account = "acct_test_other"
		}
		auth.relogin(account)
		signedIn()
		answer(w)
	})
	mux.HandleFunc("POST /test/relogin-during-next-list", func(w http.ResponseWriter, _ *http.Request) {
		up.mu.Lock()
		up.afterList = func() { auth.relogin("acct_test_late"); signedIn() }
		up.mu.Unlock()
		answer(w)
	})
	mux.HandleFunc("POST /test/lose-next-reply", func(w http.ResponseWriter, _ *http.Request) {
		up.mu.Lock()
		up.loseNext = true
		up.mu.Unlock()
		answer(w)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	runCreditDialogJS(t, node, "provider_codex_credits_e2e.mjs", nil, srv.URL, p.ID)
	up.mu.Lock()
	defer up.mu.Unlock()
	if up.writes != 7 {
		t.Fatalf("the service took %d consumes, want 7", up.writes)
	}
}

// Both API-to-DOM checks run with the same timeout, memory and output limits.
func runCreditDialogJS(t *testing.T, node, script string, input []byte, args ...string) {
	t.Helper()
	webDir, err := filepath.Abs(filepath.Join("..", "..", "web"))
	if err != nil {
		t.Fatal(err)
	}
	fileURL := func(path string) string {
		return (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(path), "/")}).String()
	}
	// As web/nodetest_test.go runs node (INC-4): the safe_assert preload, a
	// capped heap, a time limit and a cap on the whole process's memory.
	runCtx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	nodeArgs := []string{"--import", fileURL(filepath.Join(webDir, "testdata", "safe_assert.mjs")), "--max-old-space-size=1024",
		filepath.Join(webDir, "testdata", script), fileURL(webDir) + "/"}
	cmd := exec.CommandContext(runCtx, node, append(nodeArgs, args...)...)
	cmd.Stdin = bytes.NewReader(input)
	cmd.WaitDelay = 10 * time.Second
	var out headWriter
	cmd.Stdout, cmd.Stderr = &out, &out
	limits := procutil.Limits{MemoryBytes: 2 << 30}
	proc, err := procutil.Start(cmd, limits)
	if err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	usage := proc.Usage()
	proc.Close()
	if usage.MemoryExceeded(limits, err != nil) {
		err = fmt.Errorf("node ran out of its memory cap: %w", err)
	}
	text := out.String()
	if err != nil {
		t.Fatalf("%s: %v\n%s", script, err, text)
	}
	t.Log(strings.TrimSpace(text))
}

// Exercise only the handler's admission check, with no credit or request ID.
// The observer stands in for everything after admission, including consumption.
func TestCreditDialogBindingSentinel(t *testing.T) {
	login, cancel := context.WithCancel(t.Context())
	defer cancel()
	auth := &codexAuth{login: login, token: codexTestToken, account: codexTestAccount}
	s, _, p := creditHandler(t, auth, unexpectedCreditTransport{t})
	live := s.creditBindings.issue(p.ID, login.Done())
	if live == "" {
		t.Fatal("no list binding for the synthetic login")
	}
	for _, tc := range []struct {
		name    string
		binding CreditAccountBinding
		status  int
		visits  int
	}{
		{"unknown marker", "fixture-unlisted-marker", http.StatusPreconditionFailed, 0},
		{"matching marker", live, http.StatusOK, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(map[string]CreditAccountBinding{"account_binding": tc.binding})
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
			r.SetPathValue("id", p.ID)
			w := httptest.NewRecorder()
			visits := 0
			if _, _, accepted := s.resetCreditsProvider(w, r, &creditConfirmation{}); accepted {
				visits++ // Local observation only; no call to a consume handler or transport.
			}
			if w.Code != tc.status || visits != tc.visits {
				t.Fatalf("status=%d observer=%d; want %d/%d", w.Code, visits, tc.status, tc.visits)
			}
			t.Logf("status=%d observer=%d", w.Code, visits)
		})
	}
}
