// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func TestCrashAuthorizationCommaBoundaries(t *testing.T) {
	const header = "Authorization: Digest realm=\"fixture\","
	const next = "Authorization: Digest [redacted]\n"
	for _, context := range []string{"    at connect (net.js:10:5)", "\tstatus: 407", "  'Accept',\n  '*/*'"} {
		for _, params := range []string{"", "\n  nonce=\"fixture\","} {
			if got := redact(header + params + "\n" + context); got != next+context {
				t.Errorf("continuation %q, context %q: got %q", params, context, got)
			}
		}
	}
}

func TestCrashAuthorizationNameBoundaries(t *testing.T) {
	for _, in := range []string{"reauthorization: needed", "authorization_endpoint=https://example.invalid/authorize",
		"AuthorizationError: timeout", "authorizationUrl: https://example.invalid/", "authorizationValue=missing"} {
		if got := redact(in); got != in {
			t.Errorf("ordinary text %q became %q", in, got)
		}
	}
	for _, in := range []string{`["Authorization","fixtureopaque==","Accept","*/*"]`, `["Authorization","value=fixtureopaque","Accept","*/*"]`} {
		if got, want := redact(in), `["Authorization","[redacted]","Accept","*/*"]`; got != want {
			t.Errorf("header pair: got %q, want %q", got, want)
		}
	}
	if got, want := redact(`{"name":"Authorization","header_value":"Token fixtureopaque","status":407}`), `{"name":"Authorization","header_value":"[redacted]","status":407}`; got != want {
		t.Errorf("named header value: got %q, want %q", got, want)
	}
}

func TestCrashDetailOmitsProxyPassword(t *testing.T) {
	const marker = "sample-only-passphrase"
	stderr := "proxy connection failed: http://fixture:" + marker + "@proxy.example.invalid:8080"
	err := noResult(errors.New("synthetic exit"), stderr, 0, MinVersion, nil)
	var detail *Error
	if !errors.As(err, &detail) || detail.Kind != KindCrashed {
		t.Fatal("expected a classified CLI crash")
	}
	if strings.Contains(detail.Detail, marker) {
		t.Error("CLI crash detail retained the synthetic proxy password")
	}
}

func TestCrashDetailOmitsBasicAuthorization(t *testing.T) {
	value := base64.StdEncoding.EncodeToString([]byte("fixture:sample-only"))
	err := noResult(errors.New("synthetic exit"), "Proxy-Authorization: Basic "+value, 0, MinVersion, nil)
	var detail *Error
	if !errors.As(err, &detail) || detail.Kind != KindCrashed {
		t.Fatal("expected a classified CLI crash")
	}
	if strings.Contains(err.Error(), value) {
		t.Error("CLI crash detail retained the synthetic Basic credential")
	}
}

func TestCrashDetailKeepsSchemeAndOtherLines(t *testing.T) {
	for _, header := range []string{"Authorization", "pRoXy-AuThOrIzAtIoN"} {
		for _, scheme := range []string{"Basic", "Digest", "Bearer", "Custom-Auth"} {
			detail := stderrDetail("before\n" + header + ": " + scheme + " fixture=one, signature=two\r\n continued=three\r\nafter")
			if detail != "before "+header+": "+scheme+" [redacted] continued=three after" {
				t.Errorf("detail = %q", detail)
			}
		}
	}
	const ordinary = "proxy connection failed with exit code 3"
	if got := stderrDetail(ordinary); got != ordinary {
		t.Errorf("ordinary detail = %q", got)
	}
}

// Spellings of an authorization value the header pattern does not know.
func TestCrashAuthorizationFormats(t *testing.T) {
	for _, raw := range []string{
		// a raw token with no scheme, followed by more text on the line:
		// the token is taken for the scheme and kept
		"Authorization: " + secMark + " (rejected by proxy)",
		// Node's rawHeaders / an array of pairs
		"rawHeaders: [ 'Proxy-Authorization', 'Basic " + secMark + "' ]",
		`["Authorization","Basic ` + secMark + `"]`,
		// key=value
		"Proxy-Authorization=Basic " + secMark,
		"authorization=Basic " + secMark,
		// the header and its value in separate log attributes
		"header=Proxy-Authorization value=\"Basic " + secMark + "\"",
		"Basic " + secMark + " was rejected (407)",
	} {
		if got := stderrDetail(raw); strings.Contains(got, secMark) {
			t.Errorf("value kept\n  in:  %q\n  out: %q", raw, got)
		}
	}
}

// Preserve the stack, status, other object fields and the login hint.
func TestCrashAuthorizationPreservesContext(t *testing.T) {
	for _, tc := range []struct{ name, raw, keep string }{
		{"stack trace after the header", "Error: proxy refused the request\nAuthorization: Basic " + secMark + "\n    at connect (net.js:10:5)\n    at main (cli.js:1:1)\nexit reason: proxy authentication required (407)", "at connect"},
		{"util.inspect of a request", "request failed {\n  headers: {\n    authorization: 'Bearer abc.def.ghi',\n    'content-type': 'application/json'\n  },\n  status: 407,\n  message: 'Proxy Authentication Required'\n}", "status: 407"},
		{"one-line JSON error", `{"error":{"message":"Missing Authorization: header","type":"invalid_request_error","status":401}}`, "invalid_request_error"},
		{"prose", "Authorization: token expired, run claude login to sign in again", "run claude login"},
	} {
		got := stderrDetail(tc.raw)
		t.Logf("%s\n  in:  %q\n  out: %q", tc.name, tc.raw, got)
		if !strings.Contains(got, tc.keep) {
			t.Errorf("%s: %q is gone from the detail", tc.name, tc.keep)
		}
	}
}

func TestCrashAuthorizationFieldBoundaries(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{`{"nested":{"Authorization":"Digest username=\"fixture\", response=\"hidden\"","next":"keep"}}`, `{"nested":{"Authorization":"Digest [redacted]","next":"keep"}}`},
		{"Authorization: Bearer\n fixturehidden\n    at main\nstatus: 407", "Authorization: Bearer [redacted] at main status: 407"},
		{"Authorization:\r\n fixturehidden\n    status: 407", "Authorization:[redacted] status: 407"},
		{"Authorization: opaqueValue rejected by proxy\n    at connect", "Authorization: [redacted] at connect"},
		{`headers: ['Authorization', 'Basic ` + secMark + `', 'result', 'retry']`, `headers: ['Authorization', 'Basic [redacted]', 'result', 'retry']`},
		{`proxy=socks5://fixture:private@localhost error Authorization: Basic ` + secMark + "\n status: 407", "proxy=socks5://localhost error Authorization: Basic [redacted] status: 407"},
		{"Basic authentication failed", "Basic authentication failed"},
		{`header=Proxy-Authorization value="opaque-fixture" status=407`, `header=Proxy-Authorization value="[redacted]" status=407`},
		{"Authorization: X-Fixture\n opaqueCredential==\n status: 407", "Authorization: [redacted] status: 407"},
		{"Authorization: opaqueCredential\n    at main", "Authorization: [redacted] at main"},
		{"Authorization: opaqueCredential\n    status=407", "Authorization: [redacted] status=407"},
		{`body="{\"nested\":{\"Authorization\":\"Digest first\\\"second\",\"next\":\"keep\"}}"`, `body="{\"nested\":{\"Authorization\":\"Digest [redacted]\",\"next\":\"keep\"}}"`},
		{`proxy=http:\/\/fixture:private@localhost\/v1 status=407`, `proxy=http:\/\/localhost\/v1 status=407`},
	} {
		if got := stderrDetail(tc.raw); got != tc.want {
			t.Errorf("detail = %q, want %q", got, tc.want)
		}
	}
}
