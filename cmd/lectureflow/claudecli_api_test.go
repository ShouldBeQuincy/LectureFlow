// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/api"
	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// ccli-step4: the Claude Code CLI providers' account, "重新检测" and
// settings through the application's real wiring (app.go registers
// api.NewClaudeCLIBackend; claudecli.go configures the wire), against the
// fake CLI of claudecli_test.go. No real CLI runs and nothing is sent to a
// model.

// The fake CLI's `claude auth status` with the account fields the wire must
// never read (obviously fake values).
const (
	cliTestEmail    = "student.cli-test@example.invalid"
	cliTestOrg      = "Example Test Org Invalid"
	cliTestOrgID    = "org-test-0000-cli"
	cliAuthTeam     = `stdout {"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty","subscriptionType":"team","email":"` + cliTestEmail + `","orgId":"` + cliTestOrgID + `","orgName":"` + cliTestOrg + `"}`
	cliAuthSignedIn = cliAuthTeam + "\n"
	cliAuthOut      = "stdout {\"loggedIn\":false,\"authMethod\":\"none\"}\nexit 1\n"
)

// cliAPI is the application's HTTP server with an SSE stream open.
type cliAPI struct {
	t      *testing.T
	srv    *httptest.Server
	events chan api.ChangedEvent
}

func newCLIAPI(t *testing.T, app *App) *cliAPI {
	t.Helper()
	srv := httptest.NewServer(app.Server.Handler())
	c := &cliAPI{t: t, srv: srv, events: make(chan api.ChangedEvent, 256)}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		app.Hub.Close()
		srv.Close()
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/events", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		defer res.Body.Close()
		sc := bufio.NewScanner(res.Body)
		event := ""
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				event = line[len("event: "):]
			case strings.HasPrefix(line, "data: ") && event == "changed":
				var ev api.ChangedEvent
				if json.Unmarshal([]byte(line[len("data: "):]), &ev) == nil {
					select {
					case c.events <- ev:
					default:
					}
				}
			case line == "":
				event = ""
			}
		}
	}()
	waitUntil(t, "the SSE client", func() bool { return app.Hub.Clients() >= 1 })
	return c
}

// call sends a request and decodes a 2xx answer into out; it returns the
// status and the raw body.
func (c *cliAPI) call(method, path string, body any, out any) (int, []byte) {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			c.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.srv.URL+path, rd)
	if err != nil {
		c.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if out != nil && res.StatusCode < 300 {
		if err := json.Unmarshal(b, out); err != nil {
			c.t.Fatalf("%s %s: %v: %s", method, path, err, b)
		}
	}
	return res.StatusCode, b
}

// auth is the provider's auth object in GET /api/providers.
func (c *cliAPI) auth(id string) (api.ProviderAuthView, []byte) {
	c.t.Helper()
	var ps []api.ProviderView
	_, b := c.call("GET", "/api/providers", nil, &ps)
	for _, p := range ps {
		if p.ID == id && p.Auth != nil {
			return *p.Auth, b
		}
	}
	c.t.Fatalf("provider %s not listed with an account: %s", id, b)
	return api.ProviderAuthView{}, nil
}

// waitChanged waits for SSE changed provider_auth of id.
func (c *cliAPI) waitChanged(id string) {
	c.t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case ev := <-c.events:
			if ev.Kind == "provider_auth" && ev.ID == id {
				return
			}
		case <-deadline:
			c.t.Fatalf("no SSE provider_auth for %s", id)
		}
	}
}

// drain forgets the events received so far.
func (c *cliAPI) drain() {
	for {
		select {
		case <-c.events:
		default:
			return
		}
	}
}

// The provider list shows "checking" at once, checks in the background
// (one preflight however often it is read), tells the page and then shows
// what the CLI reported — the plan, never the account; "重新检测" asks
// again and ends the provider's wait once the CLI is usable; the settings
// are read and written, and a change has the CLI checked again.
func TestClaudeCLIAPIWiring(t *testing.T) {
	logs := &syncBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	f := useCmdFakeClaude(t)
	f.script("auth", cliAuthSignedIn)
	app := newCLITestApp(t, f)
	p := addCLIProvider(t, app, "Claude CLI", false)
	c := newCLIAPI(t, app)
	var bodies [][]byte

	start := time.Now()
	a, b := c.auth(p.ID)
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("the provider list took %s", took)
	}
	if a.State != api.AuthStateError || a.Error == nil || a.Error.Code != api.CodeCLIChecking {
		t.Fatalf("before the first check: %+v %+v", a, a.Error)
	}
	for range 10 {
		c.auth(p.ID) // already queued: no second check
	}
	c.waitChanged(p.ID)
	waitCLIChecks(t)
	a, b = c.auth(p.ID)
	bodies = append(bodies, b)
	if a.State != api.AuthStateSignedIn || a.AccountLabel != "team" || a.CLIVersion != "2.1.330" || !samePath(a.CLIPath, f.exe) || a.Error != nil {
		t.Fatalf("after the check: %+v", a)
	}
	if k := f.kinds(); !slices.Equal(k, []string{"version", "auth"}) {
		t.Fatalf("calls %v, want one preflight", k)
	}
	var acc api.ProviderAccountView
	_, b = c.call("GET", "/api/providers/"+p.ID+"/account", nil, &acc)
	bodies = append(bodies, b)
	if acc.Auth.State != api.AuthStateSignedIn || acc.PlanUsage == nil || acc.PlanUsage.ManageURL != "https://claude.ai/settings/usage" {
		t.Fatalf("account: %+v", acc)
	}

	// signed out in a terminal, then "重新检测": not usable, the wait stays
	if !app.Sched.Pool().NoteProviderWait(sched.ProviderAuth(p.ID, errors.New("signed out"))) {
		t.Fatal("no wait registered")
	}
	f.script("auth", cliAuthOut)
	c.drain()
	acc = api.ProviderAccountView{}
	status, b := c.call("POST", "/api/providers/"+p.ID+"/cli/recheck", nil, &acc)
	bodies = append(bodies, b)
	if status != http.StatusOK || acc.Auth.State != api.AuthStateNone || acc.Auth.Error == nil || acc.Auth.Error.Code != llm.CodeCLISignedOut ||
		acc.Auth.Error.Params["provider"] != "Claude CLI" || acc.Wait == nil || acc.Wait.WaitingFor != model.WaitProviderAuth {
		t.Fatalf("recheck signed out: %d %s", status, b)
	}
	c.waitChanged(p.ID)
	// signed in again: usable, the wait ends
	f.script("auth", cliAuthSignedIn)
	acc = api.ProviderAccountView{}
	status, b = c.call("POST", "/api/providers/"+p.ID+"/cli/recheck", nil, &acc)
	bodies = append(bodies, b)
	if status != http.StatusOK || acc.Auth.State != api.AuthStateSignedIn || acc.Wait != nil {
		t.Fatalf("recheck signed in: %d %s", status, b)
	}
	if _, waiting := app.Sched.Pool().ProviderWaits()[p.ID]; waiting {
		t.Fatal("the provider still waits after a usable recheck")
	}
	if k := f.kinds(); len(k) != 6 {
		t.Fatalf("calls %v, want three preflights", k)
	}

	// the settings: the chosen CLI, the switch; a change is checked again
	var s api.ClaudeCLISettings
	c.call("GET", "/api/settings/claude-cli", nil, &s)
	if !samePath(s.Path, f.exe) || s.IgnoreEnv || s.PathAuto != "" {
		t.Fatalf("settings: %+v", s)
	}
	f.script("auth", "sleep 2s\n"+cliAuthSignedIn) // a slow CLI
	c.drain()
	s = api.ClaudeCLISettings{}
	if status, b := c.call("PUT", "/api/settings/claude-cli", map[string]any{"ignore_env": true}, &s); status != http.StatusOK || !s.IgnoreEnv || !samePath(s.Path, f.exe) {
		t.Fatalf("PUT: %d %s", status, b)
	}
	if !app.Settings.ClaudeCLIIgnoreEnv() {
		t.Fatal("the switch was not stored")
	}
	c.waitChanged(p.ID)
	start = time.Now()
	if a, _ := c.auth(p.ID); a.Error == nil || a.Error.Code != api.CodeCLIChecking {
		t.Fatalf("while the CLI is checked again: %+v", a)
	}
	if took := time.Since(start); took > 1500*time.Millisecond {
		t.Fatalf("the provider list took %s while the CLI was slow", took)
	}
	c.waitChanged(p.ID)
	waitCLIChecks(t)
	if a, _ := c.auth(p.ID); a.State != api.AuthStateSignedIn {
		t.Fatalf("after the settings' check: %+v", a)
	}
	if k := f.kinds(); len(k) != 8 {
		t.Fatalf("calls %v, want four preflights", k)
	}
	// this application has no desktop shell: a new path is refused (only
	// the desktop app's file dialog can grant one), the stored one stays
	status, b = c.call("PUT", "/api/settings/claude-cli", map[string]any{"path": filepath.Join(t.TempDir(), "claude.exe")}, nil)
	var eb api.ErrorBody
	if status != http.StatusForbidden || json.Unmarshal(b, &eb) != nil || eb.Error.Code != api.CodeClaudeCLIPathDesktopOnly {
		t.Fatalf("a new path in web mode: %d %s", status, b)
	}
	if !samePath(app.Settings.ClaudeCLIPath(), f.exe) {
		t.Fatalf("a refused path was stored: %q", app.Settings.ClaudeCLIPath())
	}

	// the diagnostics' seam (api.AuthWaiter) over the real wire: the fresh
	// usable result, without running the CLI again
	if a := api.NewClaudeCLIBackend(nil).WaitAuthView(context.Background(), p); a.State != api.AuthStateSignedIn || a.AccountLabel != "team" {
		t.Fatalf("WaitAuthView: %+v", a)
	}
	if k := f.kinds(); len(k) != 8 {
		t.Fatalf("calls %v after WaitAuthView, want four preflights", k)
	}

	// nothing of the account anywhere; no inference
	waitCLIChecks(t)
	for _, b := range append(bodies, []byte(logs.String())) {
		for _, secret := range []string{cliTestEmail, cliTestOrg, cliTestOrgID, "example.invalid"} {
			if strings.Contains(string(b), secret) {
				t.Errorf("%q reached a view or the log: %s", secret, b)
			}
		}
	}
	for _, k := range f.kinds() {
		if k == "run" {
			t.Fatal("an inference run was started")
		}
	}
}

// samePath: a and b name the same file. The app shows the CLI by its
// resolved path, and the test's own executable may be named through a link
// (macOS's temporary directory is under /var, a link to /private/var).
func samePath(a, b string) bool {
	real := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	return strings.EqualFold(real(a), real(b))
}
