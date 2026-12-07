// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

// Independent review of the security line, round 3 (2026-12-07): what the
// narrower authorization rule (the value only) leaves. Made-up values only.

import (
	"strings"
	"testing"
)

// secR3Opaque is no base64 of "user:password" (it has "_" and "-"): only the
// header rules can take it out.
const secR3Opaque = "tok_Q7x9-Zk3LmN8pRt5v"

// A parameter list folded after a comma (Digest, AWS4) belongs to the
// header: its continuation lines go with it, the line after them stays.
func TestReviewSecR3FoldedParameterList(t *testing.T) {
	m := secR3Opaque
	for _, tc := range []struct{ raw, want string }{
		{"Authorization: Digest username=\"u\", realm=\"r\",\n  nonce=\"n\", response=\"" + m + "\"\n    at connect (net.js:10:5)\nstatus: 407",
			"Authorization: Digest [redacted]\n    at connect (net.js:10:5)\nstatus: 407"},
		{"Authorization: Digest username=\"u\",\r\n  realm=\"r\",\r\n  response=\"" + m + "\"\r\nstatus: 407",
			"Authorization: Digest [redacted]\nstatus: 407"},
		{"Proxy-Authorization: AWS4-HMAC-SHA256 Credential=AKIAFIXTURE/20261207/x/y/aws4_request,\n  SignedHeaders=host,\n  Signature=" + m + "\nstatus: 403",
			"Proxy-Authorization: AWS4-HMAC-SHA256 [redacted]\nstatus: 403"},
		{"Authorization:\n  Digest username=\"u\",\n  response=\"" + m + "\"\nstatus: 407",
			"Authorization:[redacted]\nstatus: 407"},
		// a complete value: the next line is not the header's
		{"Authorization: Token " + m + "\n    at connect (net.js:10:5)", "Authorization: [redacted]\n    at connect (net.js:10:5)"},
	} {
		if got := redact(tc.raw); got != tc.want {
			t.Errorf("redact(%q)\n  got  %q\n  want %q", tc.raw, got, tc.want)
		}
	}
}

// Other places a header's name and value are printed next to each other.
func TestReviewSecR3NameAndValueForms(t *testing.T) {
	m := secR3Opaque
	for _, tc := range []struct{ raw, want string }{
		{`{"name":"Authorization","value":"Token ` + m + `"},{"name":"Accept","value":"*/*"}`, `{"name":"Authorization","value":"[redacted]"},{"name":"Accept","value":"*/*"}`},
		{`{ name: 'Proxy-Authorization', value: 'Token ` + m + `' }, status: 407`, `{ name: 'Proxy-Authorization', value: '[redacted]' }, status: 407`},
		{"name=Authorization, value=Token " + m, "name=Authorization, value=[redacted]"},
		{"HTTP_AUTHORIZATION=Token " + m, "HTTP_AUTHORIZATION=[redacted]"},
		{"HTTP_PROXY_AUTHORIZATION=Token " + m, "HTTP_PROXY_AUTHORIZATION=[redacted]"},
		{"Proxy_Authorization: Token " + m, "Proxy_Authorization: [redacted]"},
		{"ProxyAuthorization: Token " + m, "ProxyAuthorization: [redacted]"},
		// still an array of pairs, and no header at all
		{`[["Authorization","Token ` + m + `"],["Accept","*/*"]]`, `[["Authorization","[redacted]"],["Accept","*/*"]]`},
		{"reauthorization: needed, state=running", "reauthorization: needed, state=running"},
		{"Proxy-Authenticate: Basic realm=\"corp proxy\"", "Proxy-Authenticate: Basic realm=\"corp proxy\""},
	} {
		if got := redact(tc.raw); got != tc.want {
			t.Errorf("redact(%q)\n  got  %q\n  want %q", tc.raw, got, tc.want)
		}
		if once := redact(tc.raw); redact(once) != once {
			t.Errorf("a second pass changes %q to %q", once, redact(once))
		}
	}
}

// The spellings of the first review, with a value no other rule knows, in
// Windows line endings and nested: no value stays, what follows does.
func TestReviewSecR3ValueOnlyKeepsNoValue(t *testing.T) {
	m := secR3Opaque
	for _, tc := range []struct{ raw, keep string }{
		{"Authorization: Token " + m + " (rejected)\r\n    at connect (net.js:10:5)\r\nstatus: 407\r\n", "status: 407"},
		{"Authorization: " + m + " rejected by proxy\nrun claude login", "run claude login"},
		{`curl -H "Authorization: Token ` + m + `" -H "Accept: */*" https://h.invalid/x`, `-H "Accept: */*" https://h.invalid/x`},
		{"error: bad header 'Authorization: Token " + m + "' from proxy; retry", "from proxy; retry"},
		{"headers: {\r\n  authorization:\r\n    'Token " + m + "',\r\n  cookie: 'x'\r\n}\r\nstatus: 407", "status: 407"},
		{"rawHeaders: [\n  'Proxy-Authorization',\n  'Token " + m + "',\n  'Accept',\n  '*/*'\n]", "'Accept'"},
		{`{"request":{"headers":{"Authorization":"Token \"` + m + `\" x","X":"y"}},"status":401}`, `"X":"y"}},"status":401}`},
		{`body="{\"authorization\":\"Token ` + m + `\",\"k\":\"v\"}" status=401`, `\"k\":\"v\"}" status=401`},
		{"Authorization: Token ab+cd/ef==" + m + "==\nnext line", "next line"},
		{"AUTHORIZATION\t:\tNegotiate " + m, "Negotiate [redacted]"},
		{`authorization => "Token ` + m + `"`, "authorization =[redacted]"},
		{"headers=map[Authorization:[Token " + m + "] Accept:[*/*]]\nstatus: 407", "status: 407"},
	} {
		got := redact(tc.raw)
		if strings.Contains(got, m) {
			t.Errorf("value kept\n  in:  %q\n  out: %q", tc.raw, got)
		}
		if !strings.Contains(got, tc.keep) {
			t.Errorf("%q is gone\n  in:  %q\n  out: %q", tc.keep, tc.raw, got)
		}
	}
}
