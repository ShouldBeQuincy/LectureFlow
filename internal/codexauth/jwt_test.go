// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexauth

import (
	"strings"
	"testing"
	"time"
)

func TestParseIDToken(t *testing.T) {
	auth := func(m map[string]any) map[string]any {
		base := map[string]any{"chatgpt_account_id": "acct_test_1"}
		for k, v := range m {
			base[k] = v
		}
		return base
	}
	cases := []struct {
		name   string
		claims map[string]any
		want   idInfo
	}{
		{"all claims", map[string]any{"email": "a_test@example.invalid", claimAuth: auth(map[string]any{
			"chatgpt_user_id": "user_test_1", "user_id": "legacy_test_1", "chatgpt_plan_type": "Plus"})},
			idInfo{AccountID: "acct_test_1", UserID: "user_test_1", Plan: "plus", Label: "a_test@example.invalid"}},
		{"legacy user id, profile email", map[string]any{claimProfile: map[string]any{"email": "p_test@example.invalid"},
			claimAuth: auth(map[string]any{"user_id": "legacy_test_1"})},
			idInfo{AccountID: "acct_test_1", UserID: "legacy_test_1", Label: "p_test@example.invalid"}},
		{"odd plan and user id dropped", map[string]any{claimAuth: auth(map[string]any{"chatgpt_plan_type": "pro plus!", "chatgpt_user_id": "a b"})},
			idInfo{AccountID: "acct_test_1"}},
		{"plan not a string", map[string]any{claimAuth: auth(map[string]any{"chatgpt_plan_type": 3})}, idInfo{AccountID: "acct_test_1"}},
		{"fedramp bool", map[string]any{claimAuth: auth(map[string]any{"chatgpt_account_is_fedramp": true})}, idInfo{AccountID: "acct_test_1", FedRAMP: true}},
		{"fedramp string", map[string]any{claimAuth: auth(map[string]any{"chatgpt_account_is_fedramp": "True"})}, idInfo{AccountID: "acct_test_1", FedRAMP: true}},
		{"fedramp false", map[string]any{claimAuth: auth(map[string]any{"chatgpt_account_is_fedramp": false})}, idInfo{AccountID: "acct_test_1"}},
		{"control characters in the email", map[string]any{"email": "a\x00b_test@example.invalid\n", claimAuth: auth(nil)},
			idInfo{AccountID: "acct_test_1", Label: "ab_test@example.invalid"}},
	}
	for _, tc := range cases {
		info, err := parseIDToken(fakeJWT(tc.claims, "sig"))
		if err != nil || *info != tc.want {
			t.Errorf("%s: %+v %v", tc.name, info, err)
		}
	}
	// A padded payload decodes too.
	tok := fakeJWT(map[string]any{claimAuth: auth(nil), "x": "y"}, "sig")
	parts := strings.Split(tok, ".")
	if info, err := parseIDToken(parts[0] + "." + parts[1] + "==." + parts[2]); err != nil || info.AccountID != "acct_test_1" {
		t.Errorf("padded: %v", err)
	}

	for _, bad := range []struct{ raw, code string }{
		{"", "malformed"},
		{"a.b", "malformed"},
		{"a.b.c.d", "malformed"},
		{"a..c", "malformed"},
		{"a.!!!.c", "malformed"},
		{"a." + b64([]byte("[1,2]")) + ".c", "malformed"},
		{"a." + b64([]byte("null")) + ".c", "malformed"},
		{strings.Repeat("a", maxJWT) + ".b.c", "malformed"},
		{fakeJWT(map[string]any{"email": "x"}, "s"), "no_account_id"},
		{fakeJWT(map[string]any{claimAuth: "not an object"}, "s"), "no_account_id"},
		{fakeJWT(map[string]any{claimAuth: map[string]any{"chatgpt_account_id": ""}}, "s"), "no_account_id"},
		{fakeJWT(map[string]any{claimAuth: map[string]any{"chatgpt_account_id": strings.Repeat("a", 257)}}, "s"), "bad_account_id"},
		{fakeJWT(map[string]any{claimAuth: map[string]any{"chatgpt_account_id": "accté"}}, "s"), "bad_account_id"},
	} {
		_, err := parseIDToken(bad.raw)
		if KindOf(err) != KindIDToken || CodeOf(err) != bad.code {
			t.Errorf("%.40q: %v, want %s", bad.raw, err, bad.code)
		}
	}
}

func TestAccessExpiry(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	for _, tc := range []struct {
		raw  string
		want time.Time
		ok   bool
	}{
		{fakeJWT(map[string]any{"exp": 1_800_000_000}, "s"), at, true},
		{fakeJWT(map[string]any{"exp": "1800000000"}, "s"), at, true},
		{fakeJWT(map[string]any{"exp": 1_800_000_000.7}, "s"), at, true},
		{fakeJWT(map[string]any{}, "s"), time.Time{}, false},
		{fakeJWT(map[string]any{"exp": -5}, "s"), time.Time{}, false},
		{fakeJWT(map[string]any{"exp": 1e15}, "s"), time.Time{}, false},
		{fakeJWT(map[string]any{"exp": "soon"}, "s"), time.Time{}, false},
		{"tok_test_opaque", time.Time{}, false},
	} {
		got, ok := accessExpiry(tc.raw)
		if ok != tc.ok || ok && !got.Equal(tc.want) {
			t.Errorf("%.60s: %v %v", tc.raw, got, ok)
		}
	}
}

func TestOAuthErrorShapes(t *testing.T) {
	for body, want := range map[string]string{
		`{"error":"invalid_grant"}`:                    "invalid_grant",
		`{"error":"REFRESH_TOKEN_REUSED"}`:             "refresh_token_reused",
		`{"error":{"code":"refresh_token_expired"}}`:   "refresh_token_expired",
		`{"error":{"message":"x"},"code":"top_level"}`: "top_level",
		`{"code":"refresh_token_invalidated"}`:         "refresh_token_invalidated",
		`{"error":"has space"}`:                        "unrecognized",
		`{"error":null}`:                               "",
		`not json`:                                     "",
		`{"detail":"x"}`:                               "",
	} {
		if got := oauthError([]byte(body)); got != want {
			t.Errorf("%s: %q, want %q", body, got, want)
		}
	}
}
