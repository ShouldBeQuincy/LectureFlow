// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

// Independent review of the security line (B-03), 2026-12-07: the ways an
// Authorization header and a URL with a password are printed. Made-up
// values only.

import (
	"strings"
	"testing"
	"time"
)

const secMark = "ZmlYdHVyZTpTYW1wbGVPbmx5" // looks like base64, no real credential

// No spelling of an Authorization / Proxy-Authorization header leaves its
// value in the detail.
func TestReviewSecAuthorizationSpellings(t *testing.T) {
	for _, raw := range []string{
		"Authorization: Basic " + secMark,
		"authorization:Basic " + secMark,
		"AUTHORIZATION :   Basic   " + secMark,
		"Authorization:\tBasic\t" + secMark,
		"Proxy-Authorization: Basic " + secMark + "==",
		"proxy-authorization: Digest username=\"fixture\", response=\"" + secMark + "\", nonce=\"n\"",
		"Authorization: Negotiate " + secMark,
		"Authorization: NTLM " + secMark,
		"Authorization: " + secMark,
		"Authorization: " + secMark + "==",
		"Authorization:\r\n Basic " + secMark,
		"Authorization: Basic\r\n " + secMark,
		"Authorization: Basic\n\t" + secMark,
		"Authorization: Bearer abc.def, Basic " + secMark,
		`{"authorization":"Basic ` + secMark + `"}`,
		`{"headers":{"Authorization": "Basic ` + secMark + `","x":"y"}}`,
		`{'authorization': 'Basic ` + secMark + `'}`,
		"headers: { authorization: 'Basic " + secMark + "' }",
		`-H "Authorization: Basic ` + secMark + `"`,
		`-H 'Proxy-Authorization: Basic ` + secMark + `'`,
		`curl --proxy-header "Proxy-Authorization: Basic ` + secMark + `" https://example.invalid`,
		"> Proxy-Authorization: Basic " + secMark,
		"x-amz-authorization: AWS4-HMAC-SHA256 Credential=fixture, Signature=" + secMark,
	} {
		if got := stderrDetail(raw); strings.Contains(got, secMark) {
			t.Errorf("value kept\n  in:  %q\n  out: %q", raw, got)
		}
	}
}

// The password of a URL (a proxy's, as the environment or a connection
// error prints it) is removed whatever the host is: an address, one label,
// IPv6. The host stays.
func TestReviewSecURLUserinfo(t *testing.T) {
	const pw = "SamplePassw0rd"
	for raw, want := range map[string]string{
		"HTTPS_PROXY=http://fixture:" + pw + "@proxy.example.invalid:8080":                            "HTTPS_PROXY=http://proxy.example.invalid:8080",
		"HTTPS_PROXY=http://fixture:" + pw + "@10.0.0.5:3128":                                         "HTTPS_PROXY=http://10.0.0.5:3128",
		"https_proxy=http://fixture:" + pw + "@localhost:3128/":                                       "https_proxy=http://localhost:3128/",
		"proxy connection failed: http://fixture:" + pw + "@proxyhost:8080":                           "proxy connection failed: http://proxyhost:8080",
		"connect ECONNREFUSED http://fixture:" + pw + "@[fd00::1]:8080":                               "connect ECONNREFUSED http://[fd00::1]:8080",
		"tunneling socket could not be established, proxy=http://fixture:" + pw + "@192.168.1.1:8080": "tunneling socket could not be established, proxy=http://192.168.1.1:8080",
		"proxy http://fixture:Sample!" + pw + "@proxy.example.invalid:8080 refused":                   "proxy http://proxy.example.invalid:8080 refused",
		"proxy http://fixture:p@ss@" + pw + "@10.0.0.5:8080 refused":                                  "proxy http://10.0.0.5:8080 refused",
		"ALL_PROXY=socks5://fixture:" + pw + "@127.0.0.1:1080":                                        "ALL_PROXY=socks5://127.0.0.1:1080",
		// no user information: unchanged
		"GET https://example.invalid/v1/messages?beta=true failed": "GET https://example.invalid/v1/messages?beta=true failed",
		"see https://example.invalid/docs and retry":               "see https://example.invalid/docs and retry",
	} {
		if got := stderrDetail(raw); got != want {
			t.Errorf("stderrDetail(%q)\n  = %q\n want %q", raw, got, want)
		}
	}
}

// A removed header value leaves a mark, and the lines that are no part of
// the header stay.
func TestReviewSecAuthorizationLeavesAMark(t *testing.T) {
	got := stderrDetail("Error: proxy refused the request\nProxy-Authorization: Basic " + secMark + "\nexit reason: proxy authentication required (407)")
	if want := "Error: proxy refused the request Proxy-Authorization: Basic [redacted] exit reason: proxy authentication required (407)"; got != want {
		t.Errorf("detail %q, want %q", got, want)
	}
	if got, want := stderrDetail("Authorization: "+secMark), "Authorization: [redacted]"; got != want {
		t.Errorf("detail %q, want %q", got, want)
	}
}

// The patterns on long hostile input (the stderr tail is at most
// stderrTailBytes; ten times that here).
func TestReviewSecRedactTime(t *testing.T) {
	n := 10 * stderrTailBytes
	for name, raw := range map[string]string{
		"one long header value":      "Authorization: Basic " + strings.Repeat("A", n),
		"many folded lines":          "Authorization: Basic x" + strings.Repeat("\r\n \t y", n/6),
		"many header starts":         strings.Repeat("authorization", n/13),
		"many headers":               strings.Repeat("Authorization: a b\n", n/19),
		"quotes and colons":          strings.Repeat("authorization\"' : \"'", n/20),
		"scheme characters then end": "Proxy-Authorization: " + strings.Repeat("a!#$%&'*+.^_`|~-", n/16),
		"spaces":                     "Authorization:" + strings.Repeat(" ", n) + "x",
		"continuation spaces":        "Authorization: a b\n" + strings.Repeat(" ", n) + "\n" + strings.Repeat("\n ", n/2),
		"many URL starts":            strings.Repeat("a://", n/4),
		"long user information":      "http://" + strings.Repeat("u:p", n/3),
		"many URLs without an @":     strings.Repeat("http://host.invalid:8080 ", n/25),
	} {
		start := time.Now()
		out := redact(raw)
		el := time.Since(start)
		t.Logf("%-28s %7d bytes: redact %v (out %d bytes)", name, len(raw), el, len(out))
		if el > 5*time.Second {
			t.Errorf("%s: %v", name, el)
		}
	}
}
