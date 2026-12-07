// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexusage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"lectureflow/internal/model"
)

// Review R111: every 2xx goes to the parser; one it cannot read is a bad
// answer — a consume's MaybeSent — never a rejection (M1).
func TestAny2xxIsReadNeverRejected(t *testing.T) {
	for _, st := range []int{201, 202, 204} {
		for _, tc := range []struct {
			path string
			call func(c *Client) error
			op   string
		}{
			{pathUse, func(c *Client) error { _, err := c.Usage(context.Background()); return err }, OpUsage},
			{pathCr, func(c *Client) error { _, err := c.ResetCredits(context.Background()); return err }, OpResetCredits},
			{pathCon, func(c *Client) error { _, err := c.ConsumeResetCredit(context.Background(), "key-1", ""); return err }, OpConsume},
		} {
			// Without a body (204, or an empty 202): a bad answer.
			e := newEnv(t)
			e.srv.next(tc.path, answer{status: st})
			err := tc.call(e.c)
			var ue *Error
			if !errors.As(err, &ue) || ue.Kind != KindBadAnswer || ue.Status != st || ue.Op != tc.op || ue.MaybeSent != (tc.op == OpConsume) {
				t.Errorf("%d %s: %#v", st, tc.path, err)
				continue
			}
			if tc.op == OpConsume && ue.Info().Code != CodeConsumeUnknown {
				t.Errorf("%d consume: code %s", st, ue.Info().Code)
			}
			if n := len(e.srv.all()); n != 1 {
				t.Errorf("%d %s: %d requests", st, tc.path, n)
			}
		}
	}
	// A 2xx with a readable body is the answer.
	e := newEnv(t)
	e.srv.next(pathUse, answer{status: 201, body: fullUsage})
	if u, err := e.c.Usage(context.Background()); err != nil || u.Plan != "plus" {
		t.Errorf("201 usage: %+v %v", u, err)
	}
	e.srv.next(pathCon, answer{status: 202, body: `{"code":"reset","credit":{"id":"credit-1"}}`})
	if res, err := e.c.ConsumeResetCredit(context.Background(), "key-2", "credit-1"); err != nil || res.Code != ConsumeReset {
		t.Errorf("202 consume: %+v %v", res, err)
	}
	e.srv.next(pathCr, answer{status: 203, body: `{"available_count":1}`})
	if rc, err := e.c.ResetCredits(context.Background()); err != nil || rc.Available != 1 || !rc.AvailableExact {
		t.Errorf("203 credits: %+v %v", rc, err)
	}
}

// A challenge (cf-mitigated: challenge) is blocked on any status but 2xx,
// and never sent again (suggestion 4). A 2xx is parsed first: one that
// parses is the answer whatever its headers; one that does not is blocked —
// and a consume's is never MaybeSent false (R111 follow-up).
func TestChallengeHeaderAnyStatus(t *testing.T) {
	challenge := http.Header{"Cf-Mitigated": {"challenge"}}
	e := newEnv(t)
	e.srv.next(pathUse, answer{status: 200, body: fullUsage, header: challenge})
	if u, err := e.c.Usage(context.Background()); err != nil || u.Plan != "plus" {
		t.Errorf("200 usage with the header: %+v %v", u, err)
	}
	e.srv.next(pathCon, answer{status: 200, body: `{"code":"reset","credit":{"id":"credit-1"},"windows_reset":2}`, header: challenge})
	if res, err := e.c.ConsumeResetCredit(context.Background(), "key-c1", "credit-1"); err != nil || res.Code != ConsumeReset {
		t.Errorf("200 consume with the header: %+v %v", res, err)
	}
	for _, st := range []int{200, 202, 204} {
		e := newEnv(t)
		e.srv.next(pathUse, answer{status: st, body: `<html>Just a moment...</html>`, header: challenge})
		_, err := e.c.Usage(context.Background())
		var ue *Error
		if !errors.As(err, &ue) || ue.Kind != KindBlocked || ue.Status != st || ue.MaybeSent {
			t.Errorf("%d usage page: %#v", st, err)
		}
		e.srv.next(pathCon, answer{status: st, body: `<html>Just a moment...</html>`, header: challenge})
		_, err = e.c.ConsumeResetCredit(context.Background(), "key-c2", "")
		if !errors.As(err, &ue) || ue.Kind != KindBlocked || !ue.MaybeSent || ue.Info().Code != CodeConsumeUnknown {
			t.Errorf("%d consume page: %#v", st, err)
		}
	}
	for _, st := range []int{403, 429, 503} {
		e := newEnv(t)
		e.srv.next(pathUse, answer{status: st, body: fullUsage, header: http.Header{"Cf-Mitigated": {"challenge"}}})
		_, err := e.c.Usage(context.Background())
		var ue *Error
		if !errors.As(err, &ue) || ue.Kind != KindBlocked || ue.Status != st {
			t.Errorf("%d: %#v", st, err)
		}
		if n := len(e.srv.all()); n != 1 {
			t.Errorf("%d: %d requests", st, n)
		}
		if !BlockedPage(st, http.Header{"Cf-Mitigated": {"Challenge"}}, nil) {
			t.Errorf("%d: BlockedPage", st)
		}
	}
	// The body alone is looked at only for a 403.
	if BlockedPage(503, nil, []byte("cloudflare: you have been blocked")) {
		t.Error("a 503 body was taken as a block page")
	}
}

// Only a User-Agent of LectureFlow's own is sent as given (S3).
func TestUserAgentOptionMustBeLectureFlows(t *testing.T) {
	srv := newFake()
	auth := &fakeAuth{token: tokA, account: acctID}
	for ua, kept := range map[string]bool{
		"LectureFlow/3.3.0 (windows; amd64)": true, "LectureFlow/dev": true,
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64)": false, "curl/8.4.0": false, "lectureflow/3.3.0": false,
		"LectureFlow 3.3.0": false, "LectureFlow/1 codex": false, "LectureFlow/" + strings.Repeat("x", 300): false,
	} {
		c := New(Options{Auth: auth, Transport: srv, UserAgent: ua})
		if got := c.ua == ua; got != kept {
			t.Errorf("%q: sent as %q", ua, c.ua)
		}
		if !strings.HasPrefix(c.ua, "LectureFlow/") {
			t.Errorf("%q: %q", ua, c.ua)
		}
	}
}

// Values out of a generous range are not given (suggestion 3).
func TestUsageBounds(t *testing.T) {
	body := `{"rate_limit":{"primary_window":{"used_percent":1001,"limit_window_seconds":18000},` +
		`"secondary_window":{"used_percent":5,"limit_window_seconds":400000000}},` +
		`"credits":{"has_credits":true,"balance":1e13}}`
	u, err := parseUsage([]byte(body), testNow)
	if err != nil {
		t.Fatal(err)
	}
	want := []model.PlanWindow{{ID: "primary", WindowSeconds: 18000}, {ID: "secondary", UsedPercent: f64(5)}}
	if !reflect.DeepEqual(u.Windows, want) || u.Credits == nil || u.Credits.Balance != "" {
		t.Errorf("windows %+v credits %+v", u.Windows, u.Credits)
	}
	for in, want := range map[string]string{
		"12.50": "12.50", "-3": "-3", "0": "0", "1e5": "", "Inf": "", "NaN": "", "0x10": "", "1e400": "",
		"10000000000000": "", "USD 4.20": "USD 4.20", " 7 ": "7", "": "",
	} {
		if got := balanceText(in); got != want {
			t.Errorf("balance %q: %q, want %q", in, got, want)
		}
	}
}

// Header percentages are plain decimals within the bound; lengths too.
func TestHeaderBounds(t *testing.T) {
	for _, v := range []string{"0x1p-2", "Inf", "NaN", "+5", "1e2", "1001", "5.", ".5", "1_0"} {
		if u, ok := FromHeaders(hdr("x-codex-primary-used-percent", v), testNow); ok {
			t.Errorf("%q: %+v", v, u)
		}
	}
	u, ok := FromHeaders(hdr("x-codex-primary-used-percent", "100.0", "x-codex-primary-window-minutes", "999999999",
		"x-codex-credits-has-credits", "1", "x-codex-credits-balance", "1e3"), testNow)
	if !ok || len(u.Windows) != 1 || *u.Windows[0].UsedPercent != 100 || u.Windows[0].WindowSeconds != 0 || u.Credits.Balance != "" {
		t.Errorf("%+v %+v", u.Windows, u.Credits)
	}
}

// More families than the cap: the main one is always kept, the others by
// name (suggestion 2).
func TestHeaderFamiliesCap(t *testing.T) {
	for round := 0; round < 20; round++ {
		h := hdr("x-codex-primary-used-percent", "50")
		for i := 0; i < maxHeaderFamilies+4; i++ {
			h.Set(fmt.Sprintf("x-codex-f%02d-primary-used-percent", i), "1")
		}
		u, ok := FromHeaders(h, testNow)
		if !ok || len(u.Windows) != maxHeaderFamilies || u.Windows[0].ID != "primary" {
			t.Fatalf("windows %d, first %+v", len(u.Windows), u.Windows[0])
		}
		for i, w := range u.Windows[1:] {
			if want := fmt.Sprintf("codex_f%02d", i); w.ID != want {
				t.Fatalf("window %d: %s, want %s", i+1, w.ID, want)
			}
		}
	}
}
