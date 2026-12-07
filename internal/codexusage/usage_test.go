// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexusage

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/model"
)

// fullUsage is a /wham/usage answer with every field the mapping reads (the
// shape of codex-subscription-protocol 5.1; the numbers are made up).
const fullUsage = `{
  "plan_type": "plus",
  "rate_limit": {
    "allowed": true, "limit_reached": false,
    "primary_window":   {"used_percent": 12, "limit_window_seconds": 18000,  "reset_after_seconds": 9000,  "reset_at": 1764000000},
    "secondary_window": {"used_percent": 40.5, "limit_window_seconds": 604800, "reset_after_seconds": 99999, "reset_at": 1764500000}
  },
  "credits": {"has_credits": true, "unlimited": false, "balance": "12.50", "approx_local_messages": [], "approx_cloud_messages": []},
  "spend_control": {"reached": false},
  "additional_rate_limits": [
    {"limit_name": "Fast lane", "metered_feature": "codex_bengalfox",
     "rate_limit": {"primary_window": {"used_percent": 3, "limit_window_seconds": 18000, "reset_at": 1764001000},
                    "secondary_window": {"used_percent": 9, "limit_window_seconds": 604800, "reset_at": 1764600000}},
     "normal_model_slug": "gpt-test"}
  ],
  "rate_limit_reached_type": {"type": "rate_limit_reached"},
  "rate_limit_reset_credits": {"available_count": 3},
  "account_id": "acct_in_body", "user_id": "user_in_body"
}`

func f64(f float64) *float64 { return &f }

func at(sec int64) *time.Time {
	t := time.Unix(sec, 0).UTC()
	return &t
}

func TestUsageMappingFull(t *testing.T) {
	u, err := parseUsage([]byte(fullUsage), testNow)
	if err != nil {
		t.Fatal(err)
	}
	want := model.PlanUsage{
		Available: true, Plan: "plus", ManageURL: ManageURL, FetchedAt: testNow, Overage: "",
		Windows: []model.PlanWindow{
			{ID: "primary", UsedPercent: f64(12), WindowSeconds: 18000, ResetsAt: at(1764000000)},
			{ID: "secondary", UsedPercent: f64(40.5), WindowSeconds: 604800, ResetsAt: at(1764500000)},
			{ID: "codex_bengalfox", Label: "Fast lane", UsedPercent: f64(3), WindowSeconds: 18000, ResetsAt: at(1764001000)},
			{ID: "codex_bengalfox.secondary", Label: "Fast lane", UsedPercent: f64(9), WindowSeconds: 604800, ResetsAt: at(1764600000)},
		},
		Credits: &model.PlanCredits{HasCredits: true, Balance: "12.50"},
	}
	if !reflect.DeepEqual(u, want) {
		got, _ := json.Marshal(u)
		exp, _ := json.Marshal(want)
		t.Errorf("usage\n got  %s\n want %s", got, exp)
	}
	if u.Passive || u.Stale {
		t.Error("an asked-for usage is neither passive nor stale")
	}
}

// The smallest answer, and nulls everywhere: what was not given stays empty,
// never 0; reset_after_seconds never becomes a reset time.
func TestUsageMappingMissingAndNull(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want model.PlanUsage
	}{
		"minimal (the open-source client's test)": {
			`{"plan_type":"plus","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":5,"limit_window_seconds":18000,"reset_after_seconds":100,"reset_at":1764000000},"secondary_window":null}}`,
			model.PlanUsage{Plan: "plus", Windows: []model.PlanWindow{{ID: "primary", UsedPercent: f64(5), WindowSeconds: 18000, ResetsAt: at(1764000000)}}},
		},
		"empty object": {`{}`, model.PlanUsage{}},
		"all null": {
			`{"plan_type":null,"rate_limit":null,"credits":null,"additional_rate_limits":null}`,
			model.PlanUsage{},
		},
		"window fields null": {
			`{"rate_limit":{"primary_window":{"used_percent":null,"limit_window_seconds":null,"reset_at":null,"reset_after_seconds":300}}}`,
			model.PlanUsage{},
		},
		"only the percentage": {
			`{"rate_limit":{"primary_window":{"used_percent":0}}}`,
			model.PlanUsage{Windows: []model.PlanWindow{{ID: "primary", UsedPercent: f64(0)}}},
		},
		"only a reset time": {
			`{"rate_limit":{"secondary_window":{"reset_at":1764500000,"reset_after_seconds":5}}}`,
			model.PlanUsage{Windows: []model.PlanWindow{{ID: "secondary", ResetsAt: at(1764500000)}}},
		},
		"values of other types": {
			`{"plan_type":7,"rate_limit":{"primary_window":{"used_percent":"12","limit_window_seconds":"18000","reset_at":"1764000000"}},"credits":{"has_credits":"yes","balance":5}}`,
			model.PlanUsage{},
		},
		"zero and negative times are none": {
			`{"rate_limit":{"primary_window":{"used_percent":1,"limit_window_seconds":0,"reset_at":0},"secondary_window":{"used_percent":2,"limit_window_seconds":-5,"reset_at":-1}}}`,
			model.PlanUsage{Windows: []model.PlanWindow{{ID: "primary", UsedPercent: f64(1)}, {ID: "secondary", UsedPercent: f64(2)}}},
		},
		"credits without has_credits": {`{"credits":{"unlimited":true,"balance":"3"}}`, model.PlanUsage{}},
		"credits with a numeric balance": {
			`{"credits":{"has_credits":false,"unlimited":null,"balance":0}}`,
			model.PlanUsage{Credits: &model.PlanCredits{HasCredits: false, Balance: "0"}},
		},
		"a plan name that is not an identifier": {`{"plan_type":"Plus Plan <b>"}`, model.PlanUsage{}},
		"additional limits: no feature, repeats, reserved ids, not objects": {
			`{"additional_rate_limits":[1,{"limit_name":"x","rate_limit":{"primary_window":{"used_percent":1}}},` +
				`{"metered_feature":"primary","rate_limit":{"primary_window":{"used_percent":1}}},` +
				`{"metered_feature":"feat_a","limit_name":"A\u0007","rate_limit":{"primary_window":{"used_percent":7}}},` +
				`{"metered_feature":"feat_a","rate_limit":{"primary_window":{"used_percent":8}}},` +
				`{"metered_feature":"Feat B","rate_limit":{"primary_window":{"used_percent":9}}}]}`,
			model.PlanUsage{Windows: []model.PlanWindow{{ID: "feat_a", Label: "A", UsedPercent: f64(7)}}},
		},
	} {
		u, err := parseUsage([]byte(tc.body), testNow)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		w := tc.want
		w.Available, w.ManageURL, w.FetchedAt = true, ManageURL, testNow
		if !reflect.DeepEqual(u, w) {
			got, _ := json.Marshal(u)
			exp, _ := json.Marshal(w)
			t.Errorf("%s\n got  %s\n want %s", name, got, exp)
		}
	}
	for _, bad := range []string{``, `null`, `[]`, `"x"`, `{"plan_type":`} {
		if _, err := parseUsage([]byte(bad), testNow); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

// Usage: one GET to the fixed address with exactly the three headers, and
// the mapping.
func TestUsageRequest(t *testing.T) {
	e := newEnv(t)
	u, err := e.c.Usage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !u.Available || u.Plan != "plus" || len(u.Windows) != 4 || u.FetchedAt != testNow {
		t.Errorf("usage %+v", u)
	}
	hits := e.srv.all()
	if len(hits) != 1 {
		t.Fatalf("%d requests", len(hits))
	}
	h := hits[0]
	if h.method != http.MethodGet || h.host != "chatgpt.com" || h.path != pathUse || len(h.body) != 0 {
		t.Errorf("request %s %s%s %q", h.method, h.host, h.path, h.body)
	}
	want := http.Header{"Authorization": {"Bearer " + tokA}, "Chatgpt-Account-Id": {acctID}, "User-Agent": {testUA}}
	if !reflect.DeepEqual(h.header, want) {
		t.Errorf("headers %v", h.header)
	}
}

// The headers never carry another client's identity: no luna-reserve, no
// originator, no attestation, no cookie; the User-Agent never names
// another client.
func TestRequestHeadersAreLectureFlowsOwn(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.c.Usage(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.ResetCredits(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.ConsumeResetCredit(ctx, "11111111-2222-4333-8444-555555555555", ""); err != nil {
		t.Fatal(err)
	}
	for _, h := range e.srv.all() {
		for k := range h.header {
			switch strings.ToLower(k) {
			case "authorization", "chatgpt-account-id", "user-agent":
			case "content-type":
				if h.method != http.MethodPost {
					t.Errorf("%s %s: Content-Type on a GET", h.method, h.path)
				}
			default:
				t.Errorf("%s %s: header %s", h.method, h.path, k)
			}
		}
		if ua := h.header.Get("User-Agent"); strings.Contains(strings.ToLower(ua), "codex") || !strings.HasPrefix(ua, "LectureFlow/") {
			t.Errorf("User-Agent %q", ua)
		}
	}
	// A User-Agent option that names another client, or is not a header
	// value, is replaced by LectureFlow's own.
	for _, ua := range []string{"codex_cli_rs/0.166.0", "LectureFlow/1 (Codex)", "bad\nvalue", ""} {
		c := New(Options{Auth: e.auth, Transport: e.srv, UserAgent: ua})
		if c.ua != UserAgent("") || strings.Contains(strings.ToLower(c.ua), "codex") {
			t.Errorf("%q: user agent %q", ua, c.ua)
		}
	}
}

func TestUserAgent(t *testing.T) {
	for in, want := range map[string]string{
		"3.3.0": "3.3.0", "v3.3.0-beta.1+build_7": "v3.3.0-beta.1+build_7", "": "dev", "dev": "dev",
		"3.3 0": "dev", "0.166.0-codex": "dev", strings.Repeat("9", 65): "dev", "3.3.0\r\nX: y": "dev",
	} {
		got := UserAgent(in)
		if !strings.HasPrefix(got, "LectureFlow/"+want+" (") || strings.Contains(strings.ToLower(got), "codex") {
			t.Errorf("%q: %q", in, got)
		}
	}
}

// 401: the token is renewed once and the request sent once more; a second
// 401 is the user's (sign in again). The renewal's own failure is its kind.
func TestUsageReauth(t *testing.T) {
	t.Run("renewed", func(t *testing.T) {
		e := newEnv(t)
		e.srv.require = "Bearer " + tokB
		if _, err := e.c.Usage(context.Background()); err != nil {
			t.Fatal(err)
		}
		hits := e.srv.all()
		if len(hits) != 2 || hits[0].header.Get("Authorization") != "Bearer "+tokA || hits[1].header.Get("Authorization") != "Bearer "+tokB {
			t.Fatalf("hits %+v", hits)
		}
		if !reflect.DeepEqual(e.auth.rejected, []string{tokA}) {
			t.Errorf("rejected %v", e.auth.rejected)
		}
	})
	t.Run("refused twice", func(t *testing.T) {
		e := newEnv(t)
		e.srv.require = "Bearer tok_test_never"
		_, err := e.c.Usage(context.Background())
		var ue *Error
		if !errors.As(err, &ue) || ue.Kind != KindSignIn || ue.Status != 401 || !ue.NeedsUser() || ue.Info().Code != CodeSignInNeeded {
			t.Fatalf("err %#v", err)
		}
		if n := len(e.srv.all()); n != 2 {
			t.Errorf("%d requests", n)
		}
		noSecret(t, err)
	})
	t.Run("renewal fails", func(t *testing.T) {
		for _, tc := range []struct {
			err  error
			kind Kind
		}{{&authErr{msg: "refresh tok_test_secret expired", user: true}, KindSignIn}, {&authErr{msg: "auth server down"}, KindTemporary}} {
			e := newEnv(t)
			e.srv.require = "Bearer " + tokB
			e.auth.rejectErr = tc.err
			_, err := e.c.Usage(context.Background())
			var ue *Error
			if !errors.As(err, &ue) || ue.Kind != tc.kind || !errors.Is(err, tc.err) {
				t.Errorf("%v: err %#v", tc.err, err)
			}
			noSecret(t, err)
			if n := len(e.srv.all()); n != 1 {
				t.Errorf("%d requests", n)
			}
		}
	})
}

// The sign-in gives nothing usable: nothing is sent.
func TestSignInFailures(t *testing.T) {
	for name, set := range map[string]func(a *fakeAuth){
		"token needs the user":   func(a *fakeAuth) { a.tokenErr = &authErr{msg: "not signed in", user: true} },
		"empty token":            func(a *fakeAuth) { a.token = "" },
		"token with a space":     func(a *fakeAuth) { a.token = "tok_test a" },
		"account needs the user": func(a *fakeAuth) { a.accountErr = &authErr{msg: "no account", user: true} },
		"empty account":          func(a *fakeAuth) { a.account = "" },
		"account with a newline": func(a *fakeAuth) { a.account = "acct_test\n" },
	} {
		e := newEnv(t)
		set(e.auth)
		_, err := e.c.Usage(context.Background())
		var ue *Error
		if !errors.As(err, &ue) || ue.Kind != KindSignIn || !ue.NeedsUser() {
			t.Errorf("%s: %#v", name, err)
		}
		if n := len(e.srv.all()); n != 0 {
			t.Errorf("%s: %d requests", name, n)
		}
		noSecret(t, err)
	}
	e := newEnv(t)
	e.auth.tokenErr = &authErr{msg: "network"}
	_, err := e.c.Usage(context.Background())
	var ue *Error
	if !errors.As(err, &ue) || ue.Kind != KindTemporary || ue.NeedsUser() || ue.Info().Code != CodeTemporary {
		t.Errorf("temporary: %#v", err)
	}
}

// Every failure class; none quotes the body, none is sent again.
func TestUsageFailures(t *testing.T) {
	cloudflare := `<!DOCTYPE html><html><head><title>Attention Required! | Cloudflare</title></head><body>Sorry, you have been blocked secret</body></html>`
	for name, tc := range map[string]struct {
		a      answer
		kind   Kind
		status int
		code   string
	}{
		"429":                {answer{status: 429, body: `{"error":{"code":"rate_limit_exceeded","message":"secret"}}`}, KindTemporary, 429, "rate_limit_exceeded"},
		"500":                {answer{status: 500, body: `secret`}, KindTemporary, 500, ""},
		"503 overloaded":     {answer{status: 503, body: `{"error":{"type":"server_is_overloaded"}}`}, KindTemporary, 503, "server_is_overloaded"},
		"403 workspace":      {answer{status: 403, body: `{"error":{"code":"codex_workspace_access_denied","message":"secret"}}`}, KindRejected, 403, "codex_workspace_access_denied"},
		"404":                {answer{status: 404, body: `{"detail":"secret"}`}, KindRejected, 404, ""},
		"400 odd code":       {answer{status: 400, body: `{"error":{"code":"Secret Token tok_test_x"}}`}, KindRejected, 400, "other"},
		"403 cloudflare":     {answer{status: 403, body: cloudflare, header: http.Header{"Content-Type": {"text/html"}}}, KindBlocked, 403, ""},
		"403 challenge":      {answer{status: 403, body: `secret`, header: http.Header{"Cf-Mitigated": {"challenge"}}}, KindBlocked, 403, ""},
		"302":                {answer{status: 302, body: ``, header: http.Header{"Location": {"https://elsewhere.invalid/secret"}}}, KindBadAnswer, 302, ""},
		"200 not JSON":       {answer{status: 200, body: `<html>secret</html>`}, KindBadAnswer, 200, ""},
		"200 array":          {answer{status: 200, body: `[1,2]`}, KindBadAnswer, 200, ""},
		"200 too long":       {answer{status: 200, body: `{"x":"` + strings.Repeat("a", maxUsageBody) + `"}`}, KindBadAnswer, 200, ""},
		"network":            {answer{netErr: true}, KindTemporary, 0, ""},
		"403 plain rejected": {answer{status: 403, body: `{"error":{"code":"forbidden"}}`}, KindRejected, 403, "forbidden"},
	} {
		e := newEnv(t)
		e.srv.next(pathUse, tc.a)
		_, err := e.c.Usage(context.Background())
		var ue *Error
		if !errors.As(err, &ue) || ue.Kind != tc.kind || ue.Status != tc.status || ue.Code != tc.code || ue.Op != OpUsage || ue.MaybeSent {
			t.Errorf("%s: %#v", name, err)
			continue
		}
		noSecret(t, err)
		if n := len(e.srv.all()); n != 1 {
			t.Errorf("%s: %d requests", name, n)
		}
		info := ue.Info()
		if len(info.Params) != len(ErrorParams[info.Code]) {
			t.Errorf("%s: params %v for %s", name, info.Params, info.Code)
		}
	}
}

// The caller's cancel and the request's timeout end the call.
func TestUsageCancelAndTimeout(t *testing.T) {
	e := newEnv(t)
	e.srv.next(pathUse, answer{hang: true})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	_, err := e.c.Usage(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancel: %v", err)
	}
	old := usageTimeout
	usageTimeout = 30 * time.Millisecond
	t.Cleanup(func() { usageTimeout = old })
	e.srv.next(pathUse, answer{hang: true})
	_, err = e.c.Usage(context.Background())
	var ue *Error
	if !errors.As(err, &ue) || ue.Kind != KindTemporary || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("timeout: %#v", err)
	}
}

// An Auth that ignores its context cannot hold a call past authTimeout.
func TestAuthTimeout(t *testing.T) {
	old := authTimeout
	authTimeout = 30 * time.Millisecond
	t.Cleanup(func() { authTimeout = old })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	c := New(Options{Auth: blockingAuth{release}, Transport: newFake()})
	start := time.Now()
	_, err := c.Usage(context.Background())
	var ue *Error
	if !errors.As(err, &ue) || ue.Kind != KindTemporary || time.Since(start) > 5*time.Second {
		t.Errorf("err %#v after %s", err, time.Since(start))
	}
}

type blockingAuth struct{ release chan struct{} }

func (b blockingAuth) Token(context.Context) (string, error) { <-b.release; return tokA, nil }
func (b blockingAuth) Rejected(context.Context, string) (string, error) {
	<-b.release
	return tokA, nil
}
func (b blockingAuth) AccountID(context.Context) (string, error) { return acctID, nil }

func TestNoAuth(t *testing.T) {
	c := New(Options{Transport: newFake()})
	_, err := c.Usage(context.Background())
	var ue *Error
	if !errors.As(err, &ue) || ue.Kind != KindSignIn {
		t.Errorf("err %#v", err)
	}
}

func TestErrorCodesListed(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range ErrorCodes {
		if c == "" || seen[c] || !strings.HasPrefix(c, "codexusage.") {
			t.Fatalf("ErrorCodes: %q", c)
		}
		seen[c] = true
		if _, ok := ErrorParams[c]; !ok {
			t.Errorf("%s has no params entry", c)
		}
	}
	if len(ErrorParams) != len(ErrorCodes) {
		t.Errorf("ErrorParams has %d entries, ErrorCodes %d", len(ErrorParams), len(ErrorCodes))
	}
	for _, e := range []*Error{
		{Op: OpUsage, Kind: KindSignIn}, {Op: OpUsage, Kind: KindTemporary}, {Op: OpUsage, Kind: KindRejected, Status: 400, Code: "x"},
		{Op: OpUsage, Kind: KindBlocked}, {Op: OpUsage, Kind: KindBadAnswer}, {Op: OpConsume, Kind: KindInvalid},
		{Op: OpConsume, Kind: KindTemporary, MaybeSent: true},
	} {
		info := e.Info()
		if !seen[info.Code] || len(info.Params) != len(ErrorParams[info.Code]) {
			t.Errorf("%+v: %+v", e, info)
		}
		for _, p := range ErrorParams[info.Code] {
			if _, ok := info.Params[p]; !ok {
				t.Errorf("%s: param %s missing", info.Code, p)
			}
		}
	}
}
