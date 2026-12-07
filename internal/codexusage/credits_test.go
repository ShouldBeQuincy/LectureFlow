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

	"lectureflow/internal/codexauth"
)

// fullCredits is a credits list as codex-subscription-protocol 6.1 shows it
// (the open-source client's test data, ids and texts made up).
const fullCredits = `{
  "credits": [
    {"id": "credit-2", "reset_type": "codex_rate_limits", "status": "available",
     "granted_at": "2026-06-18T00:00:00Z", "expires_at": null},
    {"id": "credit-1", "reset_type": "codex_rate_limits", "status": "available",
     "granted_at": "2026-06-17T00:00:00Z", "expires_at": "2026-07-17T00:00:00Z",
     "redeem_started_at": null, "redeemed_at": null,
     "profile_image_url": "https://example.invalid/p.png", "profile_user_id": "@friend",
     "title": "Full reset (Weekly + 5 hr)", "description": "Ready to redeem"},
    {"id": "credit-3", "reset_type": "codex_rate_limits", "status": "redeemed",
     "granted_at": "2026-06-01T00:00:00Z", "expires_at": "2026-07-01T00:00:00+02:00"}
  ],
  "available_count": 2,
  "total_earned_count": 4
}`

func tm(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t.UTC()
}

func tp(s string) *time.Time {
	t := tm(s)
	return &t
}

func TestResetCreditsMapping(t *testing.T) {
	e := newEnv(t)
	rc, err := e.c.ResetCredits(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := ResetCredits{Login: t.Context().Done(), Available: 2, AvailableExact: true, TotalEarned: 4, TotalEarnedKnown: true, Credits: []ResetCredit{
		// the soonest to expire first; the one that does not expire last
		{ID: "credit-3", Type: "codex_rate_limits", Status: CreditRedeemed, GrantedAt: tm("2026-06-01T00:00:00Z"), ExpiresAt: tp("2026-06-30T22:00:00Z")},
		{ID: "credit-1", Type: "codex_rate_limits", Status: CreditAvailable, Title: "Full reset (Weekly + 5 hr)", Description: "Ready to redeem",
			GrantedAt: tm("2026-06-17T00:00:00Z"), ExpiresAt: tp("2026-07-17T00:00:00Z")},
		{ID: "credit-2", Type: "codex_rate_limits", Status: CreditAvailable, GrantedAt: tm("2026-06-18T00:00:00Z")},
	}}
	if !reflect.DeepEqual(rc, want) {
		got, _ := json.Marshal(rc)
		exp, _ := json.Marshal(want)
		t.Errorf("credits\n got  %s\n want %s", got, exp)
	}
	h := e.srv.all()[0]
	if h.method != http.MethodGet || h.host != "chatgpt.com" || h.path != pathCr || len(h.body) != 0 ||
		!reflect.DeepEqual(h.header, http.Header{"Authorization": {"Bearer " + tokA}, "Chatgpt-Account-Id": {acctID}, "User-Agent": {testUA}}) {
		t.Errorf("request %+v", h)
	}
}

func TestResetCreditsEdgeCases(t *testing.T) {
	for name, tc := range map[string]struct {
		body    string
		want    ResetCredits
		skipped int
	}{
		"empty":        {`{}`, ResetCredits{Credits: []ResetCredit{}}, 0},
		"credits null": {`{"credits":null,"available_count":null,"total_earned_count":null}`, ResetCredits{Credits: []ResetCredit{}}, 0},
		"count only":   {`{"available_count":3}`, ResetCredits{Available: 3, AvailableExact: true, Credits: []ResetCredit{}}, 0},
		"no count: listed": {`{"credits":[{"id":"a","status":"available"},{"id":"b","status":"redeeming"},{"id":"c","status":"available"}]}`,
			ResetCredits{Available: 2, Credits: []ResetCredit{{ID: "a", Status: "available"}, {ID: "b", Status: "redeeming"}, {ID: "c", Status: "available"}}}, 0},
		"unusable entries": {`{"credits":[1,{"status":"available"},{"id":""},{"id":"has space"},{"id":"x","expires_at":"soon"},{"id":"ok","status":"weird","reset_type":"Not Ident","title":"T\u0000itle"}],"available_count":1}`,
			ResetCredits{Available: 1, AvailableExact: true, Credits: []ResetCredit{{ID: "ok", Status: CreditUnknown, Title: "Title"}}}, 5},
		"bad times are zero": {`{"credits":[{"id":"z","status":"available","granted_at":"yesterday"}],"available_count":1}`,
			ResetCredits{Available: 1, AvailableExact: true, Credits: []ResetCredit{{ID: "z", Status: "available"}}}, 0},
	} {
		rc, skipped, err := parseCredits([]byte(tc.body))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !reflect.DeepEqual(rc, tc.want) || skipped != tc.skipped {
			t.Errorf("%s: %+v (skipped %d)", name, rc, skipped)
		}
	}
	for _, bad := range []string{`[]`, `null`, `"x"`, ``} {
		if _, _, err := parseCredits([]byte(bad)); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
	// Too many credits: the first maxCredits.
	var b strings.Builder
	b.WriteString(`{"credits":[`)
	for i := 0; i < maxCredits+5; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"id":"c` + strings.Repeat("x", i%3) + `_` + string(rune('a'+i%26)) + `","status":"available"}`)
	}
	b.WriteString(`],"available_count":200}`)
	rc, _, err := parseCredits([]byte(b.String()))
	if err != nil || len(rc.Credits) != maxCredits || rc.Available != 200 {
		t.Errorf("many: %d credits, available %d, %v", len(rc.Credits), rc.Available, err)
	}
}

// The four result codes; the redeem request id and the credit id go out as
// given (the credit id left out when ""), exactly once.
func TestConsumeResults(t *testing.T) {
	const key = "0b0c3f8e-6a1d-4c55-9a8e-2f3b4c5d6e7f"
	for _, tc := range []struct {
		body, credit string
		want         ConsumeResult
	}{
		{`{"code":"reset","credit":{"id":"credit-1"},"windows_reset":2}`, "credit-1", ConsumeResult{Code: ConsumeReset, CreditID: "credit-1", WindowsReset: 2, WindowsResetKnown: true}},
		{`{"code":"already_redeemed","credit":{"id":"credit-1"},"windows_reset":2}`, "credit-1", ConsumeResult{Code: ConsumeAlreadyRedeemed, CreditID: "credit-1", WindowsReset: 2, WindowsResetKnown: true}},
		{`{"code":"nothing_to_reset"}`, "", ConsumeResult{Code: ConsumeNothingToReset}},
		{`{"code":"no_credit","credit":null,"windows_reset":null}`, "credit-9", ConsumeResult{Code: ConsumeNoCredit}},
		{`{"code":"reset","credit":{"id":"bad id"},"windows_reset":1.5}`, "", ConsumeResult{Code: ConsumeReset}},
	} {
		e := newEnv(t)
		e.srv.next(pathCon, answer{status: 200, body: tc.body})
		res, err := e.c.ConsumeResetCredit(context.Background(), key, tc.credit)
		if err != nil || res != tc.want {
			t.Errorf("%s: %+v %v", tc.body, res, err)
		}
		hits := e.srv.all()
		if len(hits) != 1 {
			t.Fatalf("%d requests", len(hits))
		}
		h := hits[0]
		wantBody := `{"redeem_request_id":"` + key + `"}`
		if tc.credit != "" {
			wantBody = `{"redeem_request_id":"` + key + `","credit_id":"` + tc.credit + `"}`
		}
		if h.method != http.MethodPost || h.host != "chatgpt.com" || h.path != pathCon || string(h.body) != wantBody {
			t.Errorf("request %s %s%s %s", h.method, h.host, h.path, h.body)
		}
		if !reflect.DeepEqual(h.header, http.Header{"Authorization": {"Bearer " + tokA}, "Chatgpt-Account-Id": {acctID},
			"User-Agent": {testUA}, "Content-Type": {"application/json"}}) {
			t.Errorf("headers %v", h.header)
		}
	}
}

// Nothing is sent for a key or credit id that is not an id.
func TestConsumeInvalidArguments(t *testing.T) {
	e := newEnv(t)
	for _, tc := range [][2]string{{"", ""}, {"a b", ""}, {strings.Repeat("k", 129), ""}, {"ok-key", "bad id"}, {"ok-key", "x\"y"}} {
		_, err := e.c.ConsumeResetCredit(context.Background(), tc[0], tc[1])
		var ue *Error
		if !errors.As(err, &ue) || ue.Kind != KindInvalid || ue.MaybeSent || ue.Info().Code != CodeInvalidRequest {
			t.Errorf("%q: %#v", tc, err)
		}
	}
	if n := len(e.srv.all()); n != 0 {
		t.Errorf("%d requests", n)
	}
}

// A failure after the request may have reached the service is MaybeSent
// (consume_unknown) and never sent again; one the service answered without
// using anything is not.
func TestConsumeFailuresAreNotRetried(t *testing.T) {
	const key = "key-1"
	for name, tc := range map[string]struct {
		a         answer
		kind      Kind
		maybeSent bool
	}{
		"network":      {answer{netErr: true}, KindTemporary, true},
		"500":          {answer{status: 500, body: `secret`}, KindTemporary, true},
		"200 garbage":  {answer{status: 200, body: `<html>secret`}, KindBadAnswer, true},
		"unknown code": {answer{status: 200, body: `{"code":"maybe"}`}, KindBadAnswer, true},
		"redirect":     {answer{status: 307, header: http.Header{"Location": {"https://elsewhere.invalid/"}}}, KindBadAnswer, true},
		"400":          {answer{status: 400, body: `{"error":{"code":"invalid_request","message":"secret"}}`}, KindRejected, false},
		"429":          {answer{status: 429, body: `{}`}, KindTemporary, false},
		"cloudflare":   {answer{status: 403, body: `cloudflare: you have been blocked (secret)`}, KindBlocked, false},
	} {
		e := newEnv(t)
		e.srv.next(pathCon, tc.a)
		_, err := e.c.ConsumeResetCredit(context.Background(), key, "credit-1")
		var ue *Error
		if !errors.As(err, &ue) || ue.Kind != tc.kind || ue.MaybeSent != tc.maybeSent || ue.Op != OpConsume {
			t.Errorf("%s: %#v", name, err)
			continue
		}
		if (ue.Info().Code == CodeConsumeUnknown) != tc.maybeSent {
			t.Errorf("%s: code %s", name, ue.Info().Code)
		}
		noSecret(t, err)
		if n := len(e.srv.all()); n != 1 {
			t.Errorf("%s: %d requests (a failure is never sent again)", name, n)
		}
	}
	// A timeout: the request may have arrived.
	old := consumeTimeout
	consumeTimeout = 30 * time.Millisecond
	t.Cleanup(func() { consumeTimeout = old })
	e := newEnv(t)
	e.srv.next(pathCon, answer{hang: true})
	_, err := e.c.ConsumeResetCredit(context.Background(), key, "")
	var ue *Error
	if !errors.As(err, &ue) || !ue.MaybeSent || ue.Info().Code != CodeConsumeUnknown || len(e.srv.all()) != 1 {
		t.Errorf("timeout: %#v", err)
	}
}

type creditSessionAuth struct {
	Auth
	login context.Context
	read  func(<-chan struct{}, string) (codexauth.RequestCredentials, error)
}

func (a creditSessionAuth) LoginMarker(context.Context) (<-chan struct{}, error) {
	return a.login.Done(), nil
}

func (a creditSessionAuth) RequestCredentials(_ context.Context, login <-chan struct{}, rejected string) (codexauth.RequestCredentials, error) {
	return a.read(login, rejected)
}

func TestCreditLoginListAndRenewal(t *testing.T) {
	login, end := context.WithCancel(t.Context())
	defer end()
	legacy := &fakeAuth{}
	srv := newFake()
	srv.next(pathCon, answer{status: http.StatusUnauthorized})
	var calls, renewals int
	auth := creditSessionAuth{Auth: legacy, login: login, read: func(expected <-chan struct{}, rejected string) (codexauth.RequestCredentials, error) {
		calls++
		// Only the original list may discover the current login. Every
		// later operation uses the list's marker, including the first POST.
		if calls > 1 && expected != login.Done() {
			return codexauth.RequestCredentials{}, errors.New("missing list login")
		}
		s := codexauth.RequestCredentials{AccessToken: tokA, AccountID: acctID, Login: login}
		if rejected != "" {
			if rejected != tokA {
				return codexauth.RequestCredentials{}, errors.New("unexpected rejected token")
			}
			renewals++
			s.AccessToken = tokB
		}
		return s, nil
	}}
	c := New(Options{Auth: auth, Transport: srv})
	list, err := c.ResetCredits(t.Context())
	if err != nil || list.Login != login.Done() {
		t.Fatalf("list has no matching login: %v", err)
	}
	confirmed, err := c.PinCreditLogin(WithCreditLogin(t.Context(), list.Login))
	if err != nil || calls != 1 {
		t.Fatalf("pinning must only read the local login marker: %v", err)
	}
	res, err := c.ConsumeResetCredit(context.WithoutCancel(confirmed), "test-request", "credit-1")
	if err != nil || res.Code != ConsumeReset || renewals != 1 || legacy.tokens != 0 {
		t.Fatalf("same-login renewal failed: %v", err)
	}
	hits := srv.all()
	if len(hits) != 3 || hits[0].path != pathCr || hits[1].path != pathCon || hits[2].path != pathCon || string(hits[1].body) != string(hits[2].body) {
		t.Fatal("expected a list and the same confirmed request twice")
	}
	for i, tok := range []string{tokA, tokA, tokB} {
		if hits[i].header.Get("Authorization") != "Bearer "+tok || hits[i].header.Get(accountHdr) != acctID {
			t.Fatal("request was not signed with the expected token and account")
		}
	}
}

func TestCreditLoginEndedBeforeFirstSend(t *testing.T) {
	login, end := context.WithCancel(t.Context())
	defer end()
	srv := newFake()
	current := codexauth.RequestCredentials{AccessToken: tokA, AccountID: acctID, Login: login}
	auth := creditSessionAuth{Auth: &fakeAuth{}, login: login, read: func(<-chan struct{}, string) (codexauth.RequestCredentials, error) { return current, nil }}
	c := New(Options{Auth: auth, Transport: srv})
	list, err := c.ResetCredits(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	queued, err := c.PinCreditLogin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	other, endOther := context.WithCancel(t.Context())
	defer endOther()
	current.Login = other // even an identical account and token cannot stand in for this login
	check := func(ctx context.Context) {
		t.Helper()
		_, err := c.ConsumeResetCredit(ctx, "test-request", "credit-1")
		var e *Error
		if !errors.Is(err, codexauth.ErrLoginChanged) || !errors.As(err, &e) || e.MaybeSent || len(srv.all()) != 1 {
			t.Fatalf("stale confirmation should send no request: %v", err)
		}
	}
	check(WithCreditLogin(t.Context(), list.Login))
	check(WithCreditLogin(queued, other.Done())) // a list must agree with the POST's entry login
	check(WithCreditLogin(WithCreditLogin(queued, nil), other.Done()))
	end()
	check(context.WithoutCancel(queued))
	check(WithCreditLogin(t.Context(), nil))
	legacy := &fakeAuth{token: tokB, account: "acct_test_other"}
	c = New(Options{Auth: struct{ Auth }{legacy}, Transport: srv}) // only separate token and account lookups
	check(WithCreditLogin(t.Context(), other.Done()))
	check(t.Context()) // an old HTTP client still requires an entry login
	if _, err := c.PinCreditLogin(t.Context()); !errors.Is(err, codexauth.ErrLoginChanged) {
		t.Fatalf("pinned a sessionless adapter: %v", err)
	}
	if _, err := c.ResetCredits(t.Context()); !errors.Is(err, codexauth.ErrLoginChanged) || len(srv.all()) != 1 || legacy.tokens != 0 {
		t.Fatalf("a credit request used the unbound credential path: %v", err)
	}
}

type creditTransportFunc func(*http.Request) (*http.Response, error)

func (f creditTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCreditLogoutDuringWriteHasUnknownOutcome(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	login, logout := context.WithCancel(ctx)
	defer logout()
	auth := &fakeAuth{token: tokA, account: acctID, login: login}
	sends := 0
	tr := creditTransportFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		sends++
		if r.Method != http.MethodPost || r.URL.String() != consumeURL || r.Header.Get(accountHdr) != acctID {
			t.Error("the confirmation reached a different billing path")
		}
		logout() // there is no answer telling whether the write took effect
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	c := New(Options{Auth: auth, Transport: tr})
	_, err := c.ConsumeResetCredit(ctx, "test-request", "credit-1")
	var e *Error
	if !errors.As(err, &e) || !e.MaybeSent || e.Info().Code != CodeConsumeUnknown || ctx.Err() != nil || sends != 1 || len(auth.rejected) != 0 {
		t.Fatalf("the interrupted write must remain unknown after one send: %v, sends %d", err, sends)
	}
}

func TestCreditLoginChangeAfterRefusal(t *testing.T) {
	login, end := context.WithCancel(t.Context())
	defer end()
	other, endOther := context.WithCancel(t.Context())
	defer endOther()
	for _, tc := range []struct {
		name, account string
		next          context.Context
	}{
		{"same account signed in again", acctID, other},
		{"different account", "acct_test_other", other},
		{"mismatched account on renewal", "acct_test_other", login},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFake()
			srv.next(pathCon, answer{status: http.StatusUnauthorized})
			auth := creditSessionAuth{Auth: &fakeAuth{}, login: login, read: func(expected <-chan struct{}, rejected string) (codexauth.RequestCredentials, error) {
				if rejected == "" {
					return codexauth.RequestCredentials{AccessToken: tokA, AccountID: acctID, Login: login}, nil
				}
				if expected != login.Done() || rejected != tokA {
					return codexauth.RequestCredentials{}, errors.New("renewal lost its original sign-in")
				}
				return codexauth.RequestCredentials{AccessToken: tokB, AccountID: tc.account, Login: tc.next}, nil
			}}
			c := New(Options{Auth: auth, Transport: srv})
			_, err := c.ConsumeResetCredit(t.Context(), "test-request", "credit-1")
			var e *Error
			if !errors.Is(err, codexauth.ErrLoginChanged) || !errors.As(err, &e) || e.MaybeSent || len(srv.all()) != 1 {
				t.Fatalf("another sign-in must not resend a refused request: %v", err)
			}
		})
	}
}

// A refused token: renewed once and the same request — the same key — sent
// once more. The sign-in failing before anything is sent is not MaybeSent.
func TestConsumeReauthKeepsTheKey(t *testing.T) {
	e := newEnv(t)
	e.srv.require = "Bearer " + tokB
	res, err := e.c.ConsumeResetCredit(context.Background(), "key-7", "credit-1")
	if err != nil || res.Code != ConsumeReset {
		t.Fatalf("%+v %v", res, err)
	}
	hits := e.srv.all()
	if len(hits) != 2 || string(hits[0].body) != string(hits[1].body) || !strings.Contains(string(hits[1].body), `"key-7"`) {
		t.Fatalf("hits %+v", hits)
	}
	e2 := newEnv(t)
	e2.auth.tokenErr = &authErr{msg: "down"}
	_, err = e2.c.ConsumeResetCredit(context.Background(), "key-7", "")
	var ue *Error
	if !errors.As(err, &ue) || ue.MaybeSent || ue.Kind != KindTemporary || len(e2.srv.all()) != 0 {
		t.Errorf("sign-in down: %#v", err)
	}
}
