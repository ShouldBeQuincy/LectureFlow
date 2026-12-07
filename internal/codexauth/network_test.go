// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexauth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/oauthkit"
)

// headerNames is the sorted set of a request's header names as received.
func headerNames(h http.Header) []string {
	var out []string
	for k := range h {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Each kind of request carries exactly these headers, no more (task rule 4:
// nothing that imitates another client, no cookie, no attestation).
// Accept-Encoding and Content-Length are the HTTP transport's own.
func TestRequestHeadersExactly(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.clock.Advance(2 * time.Hour)
	if _, err := h.c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.c.Logout(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	// a failed sign-in revokes its unused refresh token (best effort)
	h.f.set(func(f *fakeAuth) { f.fedramp = true })
	wantKind(t, h.login().Err, KindNotEntitled)

	base := []string{"Accept-Encoding", "Content-Length", "Content-Type", "User-Agent"}
	withOriginator := []string{"Accept-Encoding", "Content-Length", "Content-Type", "Originator", "User-Agent"}
	ex, ref, rev := h.f.exchanges(), h.f.refreshes(), h.f.requests("/oauth/revoke")
	if len(ex) != 2 || len(ref) != 1 || len(rev) != 2 {
		t.Fatalf("%d exchanges, %d refreshes, %d revocations", len(ex), len(ref), len(rev))
	}
	check := func(what string, r recorded, want []string) {
		t.Helper()
		if got := headerNames(r.header); !slices.Equal(got, want) {
			t.Errorf("%s headers %v, want %v", what, got, want)
		}
	}
	for _, r := range ex {
		check("code exchange", r, base)
	}
	check("refresh", ref[0], withOriginator)
	check("revocation at sign-out", rev[0], base)
	check("revocation of an unused token", rev[1], base)
	if ref[0].header.Get("Originator") != "lectureflow" || ref[0].header.Get("User-Agent") != "LectureFlow" {
		t.Fatal("refresh header values")
	}
}

// No redirect is followed, wherever it points (review R112: a 307 would
// send the refresh token again): the refresh request is sent once.
func TestRedirectsRefused(t *testing.T) {
	for _, tc := range []struct{ status, loc string }{
		{"307", "https://evil.example/oauth/token"},
		{"307", "http://auth.openai.com/oauth/token"},
		{"307", "https://auth.openai.com.evil.example/x"},
		{"308", "https://auth.openai.com:8443/oauth/token"},
		{"307", "https://chatgpt.com/oauth/token"},
		{"307", "/oauth/token"}, // the same origin and path
		{"308", "https://auth.openai.com/oauth/token"},
		{"302", "https://auth.openai.com/oauth/token"},
		{"301", "/oauth/token"},
	} {
		t.Run(tc.status+" "+tc.loc, func(t *testing.T) {
			h := newHarness(t)
			h.mustLogin()
			status, _ := strconv.Atoi(tc.status)
			h.f.tokenReplies = []reply{{status: status, header: map[string]string{"Location": tc.loc}}}
			h.clock.Advance(2 * time.Hour)
			_, err := h.c.AccessToken(ctx10(t))
			e := wantKind(t, err, KindProtocol)
			if e.Code != "redirect_refused" {
				t.Fatalf("code %q (%v)", e.Code, e)
			}
			for _, host := range h.tr.seenHosts() {
				if host != officialHost {
					t.Fatalf("request reached %q", host)
				}
			}
			if n := len(h.f.refreshes()); n != 1 {
				t.Fatalf("the refresh token was sent %d times", n)
			}
			if h.creds.stored(t) == nil {
				t.Fatal("credential cleared")
			}
		})
	}
}

// A redirected code exchange: the one-time code is sent once and the
// sign-in fails as a protocol error.
func TestExchangeRedirectRefused(t *testing.T) {
	h := newHarness(t)
	h.f.tokenReplies = []reply{{status: 307, header: map[string]string{"Location": "/oauth/token"}}}
	e := wantKind(t, h.login().Err, KindProtocol)
	if e.Code != "redirect_refused" || len(h.f.exchanges()) != 1 || h.creds.stored(t) != nil {
		t.Fatalf("code %q, %d exchanges", e.Code, len(h.f.exchanges()))
	}
}

func TestGuardRefusesOtherHosts(t *testing.T) {
	h := newHarness(t)
	for _, u := range []string{"https://evil.example/", "https://api.openai.com/v1/models", "https://chatgpt.com/backend-api/codex/models",
		"http://auth.openai.com/", "https://AUTH.openai.com.evil.example/", "https://user:pw@auth.openai.com/oauth/token"} {
		req, _ := http.NewRequest(http.MethodGet, u, nil)
		_, err := h.c.hc.Do(req)
		var e *Error
		if !errors.As(err, &e) || e.Code != "foreign_host" {
			t.Fatalf("%s: %v", u, err)
		}
	}
	for _, host := range h.tr.seenHosts() {
		t.Fatalf("request reached the transport: %q", host)
	}
	// Host names compare by db.HostKey: ASCII case does not matter.
	req, _ := http.NewRequest(http.MethodGet, "https://AUTH.OpenAI.com/oauth/x", nil)
	resp, err := h.c.hc.Do(req)
	if err != nil {
		t.Fatalf("upper-case official host refused: %v", err)
	}
	resp.Body.Close()
	// No cookie jar: nothing a server sets is ever sent back.
	if h.c.hc.Jar != nil {
		t.Fatal("the client keeps cookies")
	}
}

func TestCustomEndpointsOnFakeServer(t *testing.T) {
	clock := newClock()
	f := newFakeAuth(t, clock)
	creds := &memCreds{}
	c, err := New(Config{
		Credentials: creds, Now: clock.Now, CallbackPorts: []int{0},
		Endpoints: Endpoints{
			Issuer: f.srv.URL, Authorize: f.srv.URL + "/oauth/authorize", Token: f.srv.URL + "/oauth/token", Revoke: f.srv.URL + "/oauth/revoke",
		},
		Transport: &http.Transport{Proxy: nil},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	st, err := c.StartLogin(ctx10(t), LoginOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(st.AuthURL, f.srv.URL+"/oauth/authorize?") {
		t.Fatal("auth URL on another host")
	}
	browserGet(t, f.authorize(t, st.AuthURL))
	end, err := c.WaitLogin(ctx10(t))
	if err != nil || end.State != oauthkit.StateDone {
		t.Fatalf("ended %v %v", end, err)
	}
	if _, err := c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	// The real host is now another origin: refused.
	req, _ := http.NewRequest(http.MethodGet, DefaultTokenURL, nil)
	if _, err := c.hc.Do(req); CodeOf(err) != "foreign_host" {
		t.Fatalf("official host reachable from a test client: %v", err)
	}
}

func TestNewRejectsEndpointsOnAnotherOrigin(t *testing.T) {
	base := Config{Credentials: &memCreds{}}
	for _, mod := range []func(e *Endpoints){
		func(e *Endpoints) { e.Token = "https://evil.example/token" },
		func(e *Endpoints) { e.Revoke = "https://chatgpt.com/oauth/revoke" },
		func(e *Endpoints) { e.Authorize = "https://user:pw@auth.openai.com/oauth/authorize" },
		func(e *Endpoints) { e.Issuer = "not a url" },
	} {
		bad := base
		bad.Endpoints = DefaultEndpoints()
		mod(&bad.Endpoints)
		if _, err := New(bad); err == nil {
			t.Fatalf("endpoints %+v accepted", bad.Endpoints)
		}
	}
	if _, err := New(Config{}); err == nil {
		t.Fatal("missing store accepted")
	}
	c, err := New(base)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if c.origin != "https://auth.openai.com:443" {
		t.Fatalf("origin %q", c.origin)
	}
}

func TestDefaultTransportHonoursProxyEnvironment(t *testing.T) {
	c, err := New(Config{Credentials: &memCreds{}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	g, ok := c.hc.Transport.(*hostGuard)
	if !ok {
		t.Fatalf("transport %T", c.hc.Transport)
	}
	tr, ok := g.next.(*http.Transport)
	if !ok || tr.Proxy == nil {
		t.Fatal("not a clone of http.DefaultTransport with its proxy function")
	}
	if tr == http.DefaultTransport {
		t.Fatal("http.DefaultTransport itself is used")
	}
	if c.hc.Timeout <= 0 || c.hc.CheckRedirect == nil {
		t.Fatal("no timeout or redirect policy")
	}
}

func TestErrorsNeverCarrySecrets(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	rt := h.creds.stored(t).RefreshToken
	// Every kind of failure along the way.
	h.f.tokenReplies = []reply{{status: 400, body: `{"error":"` + rt + ` <b>"}`}}
	h.clock.Advance(2 * time.Hour)
	_, err := h.c.AccessToken(ctx10(t))
	h.note(err)
	if CodeOf(err) != "unrecognized" {
		t.Fatalf("an unsafe error code was kept: %v", err)
	}
	h.creds.set(func(m *memCreds) { m.echoSave = true })
	h.clock.Advance(failureCooldown + time.Second) // the protocol failure's cooldown
	_, err = h.c.AccessToken(ctx10(t))
	wantKind(t, err, KindStorage)
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("the store's text was not scrubbed: %v", err)
	}
	acct, _ := h.c.Account(ctx10(t))
	h.note(acct)
	h.note(acct.Warning)
	h.note(h.c.LoginStatus())
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "account", acct, "status", h.c.LoginStatus())
	for _, s := range []string{fmt.Sprint(acct), fmt.Sprintf("%+v", acct), fmt.Sprintf("%#v", acct), buf.String()} {
		if strings.Contains(s, testEmail) || strings.Contains(s, testAccountID) {
			t.Fatalf("label or account id printed: %s", s)
		}
	}
}

func TestRedactedTypes(t *testing.T) {
	s := &secret{Version: 1, RefreshToken: "tok_test_refresh_x", ClientID: ClientID, AccountID: "acct_test_x", UserID: "user_test_x", AccountLabel: "x@example.invalid"}
	tr := &tokenResponse{AccessToken: "tok_test_access_x", RefreshToken: "tok_test_refresh_y", IDToken: "a.b.c"}
	info := &idInfo{AccountID: "acct_test_x", UserID: "user_test_x", Label: "x@example.invalid"}
	acct := Account{SignedIn: true, Label: "x@example.invalid", AccountID: "acct_test_x", Plan: "plus"}
	cb := &oauthkit.Callback{Code: "code_test_x", Params: url.Values{"code": {"code_test_x"}}}
	st := LoginStatus{State: oauthkit.StateWaiting, AuthURL: "https://auth.openai.com/oauth/authorize?client_id=" + ClientID + "&state=st_test_x"}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "secret", s, "tokens", tr, "claims", info, "account", acct, "callback", cb, "status", st)
	for _, v := range []any{s, tr, info, acct, cb, st} {
		for _, txt := range []string{fmt.Sprint(v), fmt.Sprintf("%+v", v), fmt.Sprintf("%#v", v), buf.String()} {
			for _, secret := range []string{"tok_test_refresh_x", ClientID, "acct_test_x", "user_test_x", "x@example.invalid", "tok_test_access_x", "tok_test_refresh_y", "code_test_x", "st_test_x"} {
				if strings.Contains(txt, secret) {
					t.Fatalf("%T printed %q: %s", v, secret, txt)
				}
			}
		}
	}
}

func TestErrorIsAndKinds(t *testing.T) {
	e := &Error{Kind: KindReauth, Code: "refresh_token_reused", msg: "m"}
	if !errors.Is(e, ErrReauth) || errors.Is(e, ErrConfig) {
		t.Fatal("Is by kind")
	}
	if !errors.Is(e, &Error{Kind: KindReauth, Code: "refresh_token_reused"}) || errors.Is(e, &Error{Kind: KindReauth, Code: "invalid_grant"}) {
		t.Fatal("Is by code")
	}
	wrapped := fmt.Errorf("outer: %w", e)
	if KindOf(wrapped) != KindReauth || CodeOf(wrapped) != "refresh_token_reused" || Retryable(wrapped) {
		t.Fatal("helpers")
	}
	if !strings.HasPrefix(e.Error(), "codexauth: ") {
		t.Fatalf("text %q", e.Error())
	}
	for in, want := range map[error]Kind{
		oauthkit.ErrStateMismatch:     KindStateMismatch,
		oauthkit.ErrTimeout:           KindTimeout,
		oauthkit.ErrCancelled:         KindCancelled,
		oauthkit.ErrClosed:            KindCancelled,
		oauthkit.ErrLoginRunning:      KindLoginRunning,
		oauthkit.ErrPortUnavailable:   KindPortUnavailable,
		oauthkit.ErrMalformedCallback: KindProtocol,
		context.Canceled:              KindCancelled,
		context.DeadlineExceeded:      KindTemporary,
	} {
		got := classify(in)
		if KindOf(got) != want || !errors.Is(got, in) {
			t.Fatalf("%v → %v", in, got)
		}
	}
	leaky := errors.New("boom tok_test_should_not_leak_1234")
	if got := classify(leaky); strings.Contains(got.Error(), "tok_test") || KindOf(got) != KindProtocol {
		t.Fatalf("foreign error kept its text: %v", got)
	}
}

// importsOf are the import paths of the non-test Go files in dir, by file.
func importsOf(t *testing.T, dir string) map[string][]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("%s: %v", dir, err)
	}
	out := map[string][]string{}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			out[name] = append(out[name], path)
		}
	}
	return out
}

// The two OpenAI tracks are independent (task rule 1): this package does
// not import the official one (nor it this one), and has none of its
// identities, endpoints or kv rows. It touches no file either (rule 6:
// never the local Codex CLI's auth.json): no os, os/exec, path/filepath or
// io/fs outside the tests.
func TestIndependentOfTheOfficialTrack(t *testing.T) {
	for name, paths := range importsOf(t, ".") {
		for _, path := range paths {
			switch {
			case path == "os" || strings.HasPrefix(path, "os/") || path == "path/filepath" || path == "io/fs" || path == "io/ioutil":
				t.Errorf("%s imports %s", name, path)
			case strings.HasPrefix(path, "lectureflow/") && path != "lectureflow/internal/db" && path != "lectureflow/internal/oauthkit":
				t.Errorf("%s imports %s", name, path)
			}
		}
	}
	for name, paths := range importsOf(t, filepath.Join("..", "chatgptauth")) {
		if slices.Contains(paths, "lectureflow/internal/codexauth") {
			t.Errorf("%s imports codexauth", name)
		}
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, foreign := range []string{"dynamic_agent_client", "ext_agent_host_id", "chatgpt.host_id", "chatgpt.siwc", "/api/accounts/", "chatgpt.tokens.use", "resource.invoke"} {
			if bytes.Contains(src, []byte(foreign)) {
				t.Errorf("%s mentions the official track's %q", name, foreign)
			}
		}
	}
}
