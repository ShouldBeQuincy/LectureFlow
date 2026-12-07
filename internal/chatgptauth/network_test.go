// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package chatgptauth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/oauthkit"
)

func TestCrossHostRedirectRefused(t *testing.T) {
	for _, loc := range []string{
		"https://evil.example/api/accounts/oauth/token",
		"http://auth.openai.com/api/accounts/oauth/token",
		"https://auth.openai.com.evil.example/x",
		"https://auth.openai.com:8443/api/accounts/oauth/token",
	} {
		t.Run(loc, func(t *testing.T) {
			h := newHarness(t)
			h.mustLogin()
			h.f.tokenReplies = []reply{{status: 307, header: map[string]string{"Location": loc}}}
			h.clock.Advance(2 * time.Hour)
			_, err := h.c.AccessToken(ctx10(t))
			e := wantKind(t, h.note(err), KindProtocol)
			if e.Code != "foreign_redirect" {
				t.Fatalf("code %q (%v)", e.Code, e)
			}
			for _, host := range h.tr.seenHosts() {
				if host != officialHost {
					t.Fatalf("request reached %q", host)
				}
			}
			if h.creds.stored(t) == nil {
				t.Fatal("credential cleared")
			}
			h.assertNoLeak()
		})
	}
}

func TestRedirectThatChangesMethodRefused(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.f.tokenReplies = []reply{{status: 302, header: map[string]string{"Location": "https://auth.openai.com/api/accounts/oauth/token"}}}
	h.clock.Advance(2 * time.Hour)
	_, err := h.c.AccessToken(ctx10(t))
	if e := wantKind(t, err, KindProtocol); e.Code != "redirect_changed_method" {
		t.Fatalf("code %q", e.Code)
	}
}

func TestSameOriginRedirectFollowed(t *testing.T) {
	h := newHarness(t)
	h.f.discReplies = []reply{{status: 302, header: map[string]string{"Location": "/.well-known/openid-configuration"}}}
	h.mustLogin()
	if n := len(h.f.requests("/.well-known/openid-configuration")); n != 2 {
		t.Fatalf("%d discovery requests", n)
	}
}

func TestGuardRefusesOtherHosts(t *testing.T) {
	h := newHarness(t)
	for _, u := range []string{"https://evil.example/", "https://api.openai.com/v1/models", "https://chatgpt.com/", "http://auth.openai.com/", "https://AUTH.openai.com.evil.example/"} {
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
	req, _ := http.NewRequest(http.MethodGet, "https://AUTH.OpenAI.com/.well-known/openid-configuration", nil)
	resp, err := h.c.hc.Do(req)
	if err != nil {
		t.Fatalf("upper-case official host refused: %v", err)
	}
	resp.Body.Close()
}

func TestCustomEndpointsOnFakeServer(t *testing.T) {
	clock := newClock()
	f := newFakeAuth(t, clock)
	f.base = f.srv.URL
	creds, host, cid := &memCreds{}, &memHost{}, &memClientID{}
	c, err := New(Config{
		Credentials: creds, HostID: host, ClientID: cid, Now: clock.Now,
		Endpoints: Endpoints{
			Issuer: f.srv.URL, Authorize: f.srv.URL + "/api/accounts/authorize",
			Token: f.srv.URL + "/api/accounts/oauth/token", Discovery: f.srv.URL + "/.well-known/openid-configuration",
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
	if !strings.HasPrefix(st.AuthURL, f.srv.URL+"/api/accounts/authorize?") {
		t.Fatalf("auth URL on %s", strings.SplitN(st.AuthURL, "?", 2)[0])
	}
	browserGet(t, f.authorize(t, st.AuthURL))
	end, err := c.WaitLogin(ctx10(t))
	if err != nil || end.State != oauthkit.StateDone {
		t.Fatalf("ended %+v %v", end, err)
	}
	if _, err := c.AccessToken(ctx10(t)); err != nil {
		t.Fatal(err)
	}
	// The real host is now another origin: refused.
	req, _ := http.NewRequest(http.MethodGet, DefaultDiscoveryURL, nil)
	if _, err := c.hc.Do(req); CodeOf(err) != "foreign_host" {
		t.Fatalf("official host reachable from a test client: %v", err)
	}
}

func TestNewRejectsEndpointsOnAnotherOrigin(t *testing.T) {
	base := Config{Credentials: &memCreds{}, HostID: &memHost{}, ClientID: &memClientID{}}
	bad := base
	bad.Endpoints = DefaultEndpoints()
	bad.Endpoints.Token = "https://evil.example/token"
	if _, err := New(bad); err == nil {
		t.Fatal("token endpoint on another host accepted")
	}
	bad2 := base
	bad2.Endpoints = DefaultEndpoints()
	bad2.Endpoints.Discovery = "https://user:pw@auth.openai.com/.well-known/openid-configuration"
	if _, err := New(bad2); err == nil {
		t.Fatal("user info accepted")
	}
	if _, err := New(Config{}); err == nil {
		t.Fatal("missing stores accepted")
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
	c, err := New(Config{Credentials: &memCreds{}, HostID: &memHost{}, ClientID: &memClientID{}})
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
	// Every kind of failure along the way.
	h.f.tokenReplies = []reply{{status: 400, body: `{"error":"tok_test_refresh_1 <b>"}`}}
	h.clock.Advance(2 * time.Hour)
	_, err := h.c.AccessToken(ctx10(t))
	h.note(err)
	if CodeOf(err) != "unrecognized" {
		t.Fatalf("an unsafe error code was kept: %v", err)
	}
	h.creds.set(func(m *memCreds) { m.echoSave = true })
	_, err = h.c.AccessToken(ctx10(t))
	wantKind(t, h.note(err), KindStorage)
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("the store's text was not scrubbed: %v", err)
	}
	acct, _ := h.c.Account(ctx10(t))
	h.note(acct.Warning)
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "account", acct, "status", h.c.LoginStatus())
	for _, s := range []string{fmt.Sprint(acct), fmt.Sprintf("%+v", acct), fmt.Sprintf("%#v", acct), buf.String()} {
		if strings.Contains(s, testEmail) {
			t.Fatalf("label printed: %s", s)
		}
	}
	h.assertNoLeak()
}

func TestRedactedTypes(t *testing.T) {
	s := &secret{Version: 1, RefreshToken: "tok_test_refresh_x", ClientID: "oaiapp_test_x", Subject: "sub_test_x", AccountLabel: "x@example.invalid"}
	tr := &tokenResponse{AccessToken: "tok_test_access_x", RefreshToken: "tok_test_refresh_y", IDToken: "a.b.c"}
	cb := &oauthkit.Callback{Code: "code_test_x", Params: url.Values{"code": {"code_test_x"}}}
	st := LoginStatus{State: oauthkit.StateWaiting, AuthURL: "https://auth.openai.com/api/accounts/authorize?client_id=oaiapp_test_x&state=st_x"}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "secret", s, "tokens", tr, "callback", cb, "status", st)
	for _, v := range []any{s, tr, cb, st} {
		for _, txt := range []string{fmt.Sprint(v), fmt.Sprintf("%+v", v), fmt.Sprintf("%#v", v), buf.String()} {
			for _, secret := range []string{"tok_test_refresh_x", "oaiapp_test_x", "sub_test_x", "x@example.invalid", "tok_test_access_x", "tok_test_refresh_y", "code_test_x", "st_x"} {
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
}
