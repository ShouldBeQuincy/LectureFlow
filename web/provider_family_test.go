// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"lectureflow/internal/settings"
)

// oai-step5: the provider dialog and the provider rows tell DeepSeek by
// provider_rules.js isDeepSeek, which must answer as settings.IsDeepSeek
// (balance_api "deepseek", or the host of base_url as url.Parse,
// Hostname() and strings.ToLower read it is deepseek.com or a subdomain).
// new URL() reads some hosts otherwise (IDNA, percent escapes, a backslash,
// a scheme-less "//host"); each case is held against the back end.
func TestProviderIsDeepSeekMirrorsBackend(t *testing.T) {
	cases := [][2]string{
		{"https://api.deepseek.com", "none"},
		{"https://api.deepseek.com/v1", ""},
		{"https://API.DEEPSEEK.COM:443/v1", "none"},
		{"https://deepseek.com", "none"},
		{"http://deepseek.com:8080", "none"},
		{"  https://api.deepseek.com  ", "none"},
		{"https://x.y.deepseek.com/", "none"},
		{"https://user:pw@api.deepseek.com/v1", "none"},
		{"https://api.deepseek.com.evil.example", "none"},
		{"https://notdeepseek.com", "none"},
		{"https://deepseek.co", "none"},
		{"https://api.deepseek.com./v1", "none"}, // a trailing dot: Go keeps it
		{"https://openrouter.ai/api/v1", "none"},
		{"https://openrouter.ai/api/v1", "deepseek"}, // the balance query decides
		{"", "deepseek"},
		{"", "none"},
		{"not a url", "none"},
		{"api.deepseek.com", "none"},             // no scheme: a path for Go
		{"//api.deepseek.com/v1", "none"},        // no scheme, an authority: Go reads the host
		{"///api.deepseek.com/v1", "none"},       // three slashes: no host
		{"https:api.deepseek.com", "none"},       // opaque
		{"https://api.deepseek.com:abc", "none"}, // a bad port: refused
		{"https://deep%73eek.com", "none"},       // an escaped ASCII byte in a host: refused
		{"https://api.deepseek.com/%zz", "none"}, // a broken escape in the path: refused
		{"https://api.deepseek.com/#%zz", "none"},
		{"https://api.deepseek.com\\v1", "none"},         // a backslash in the host: refused by Go
		{"https://x[.deepseek.com/v1", "none"},           // "[" not first: refused
		{"https://[::1]/v1", "none"},                     // an IPv6 literal
		{"https://\uFF44eepseek.com", "none"},            // full-width d: Go keeps it
		{"https://deepsee\u212A.com", "none"},            // KELVIN SIGN: Go lowers it to k
		{"https://api.deepsee\u212A.com", "none"},        // (and a subdomain)
		{"https://deepseek\u3002com", "none"},            // ideographic full stop
		{"https://xn--deepseek-xyz.com", "none"},         // punycode of something else
		{"https://api.deepseek.com:443:1/v1", "none"},    // two colons on https: refused
		{"ftp://a:b:1@api.deepseek.com/x", "none"},       // userinfo
		{"https://a%zz@api.deepseek.com", "none"},        // a broken escape in the userinfo
		{"https://a b@api.deepseek.com", "none"},         // a space in the userinfo
		{"\u0085https://api.deepseek.com\u3000", "none"}, // Go's TrimSpace
		{"\uFEFFhttps://api.deepseek.com", "none"},       // not trimmed by Go
		{"https://api.deepseek.com?x=1", "none"},
		{"https://api.deepseek.com?", "none"},
		{"HTTPS://Api.DeepSeek.Com", "none"},
		{"https://api.deep\u0130seek.com", "none"},  // U+0130 lowers to i: not deepseek
		{"https://api.deepseek.com/\u00E9", "none"}, // non-ASCII path only
		{"https://api.deepseek.com/\x7f", "none"},   // a control byte: refused
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed: the JavaScript checks of testdata/provider_family_test.mjs need it")
	}
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	in, err := json.Marshal(cases)
	if err != nil {
		t.Fatal(err)
	}
	url := "file:///" + strings.TrimPrefix(filepath.ToSlash(dir), "/") + "/"
	out, stderr, err := runNodeIO(t, node, "provider_family_test.mjs", in, url)
	if err != nil {
		t.Fatalf("provider_family_test.mjs: %v\n%s", err, stderr)
	}
	var got []bool
	if err := json.Unmarshal(out, &got); err != nil || len(got) != len(cases) {
		t.Fatalf("provider_family_test.mjs answered %q (%v)", out, err)
	}
	trues := 0
	for i, c := range cases {
		want := settings.IsDeepSeek(c[0], c[1])
		if want {
			trues++
		}
		if got[i] != want {
			t.Errorf("isDeepSeek(%q, %q) = %v, settings.IsDeepSeek %v", c[0], c[1], got[i], want)
		}
	}
	// (the cases cover both answers)
	if trues < 5 || trues > len(cases)-5 {
		t.Errorf("only %d of %d cases are DeepSeek", trues, len(cases))
	}
}

// The family a provider view is shown under (provider_rules.js
// providerFamilyOf): a sign-in type's view names it; an API-key view does
// not, and is read from its type and address.
func TestProviderFamilyOfViews(t *testing.T) {
	views := []map[string]any{
		{"type": "openai", "base_url": "https://api.deepseek.com", "balance_api": "deepseek"},
		{"type": "openai", "base_url": "https://openrouter.ai/api/v1", "balance_api": "deepseek"},
		{"type": "openai", "base_url": "https://api.openai.com/v1", "balance_api": "none"},
		{"type": "openai", "base_url": "https://eu.api.openai.com/v1", "balance_api": "none"},
		{"type": "openai", "base_url": "https://myres.openai.azure.com/openai", "balance_api": "none"},
		{"type": "openai", "base_url": "http://localhost:11434/v1", "balance_api": "none"},
		{"type": "anthropic", "base_url": "https://api.anthropic.com", "balance_api": "none"},
		{"type": "anthropic", "base_url": "https://api.deepseek.com/anthropic", "balance_api": "none"},
		{"type": "chatgpt_plan", "base_url": "", "family": "openai", "capabilities": map[string]any{"auth": "oauth_siwc"}},
		{"type": "claude_cli", "base_url": "", "family": "anthropic", "capabilities": map[string]any{"auth": "cli_login"}},
		// an API-key view that names a family: still read from its address
		{"type": "openai", "base_url": "https://openrouter.ai/api/v1", "family": "openai", "capabilities": map[string]any{"auth": "api_key"}},
	}
	want := []string{"deepseek", "deepseek", "openai", "openai", "", "", "anthropic", "deepseek", "openai", "anthropic", ""}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed: the JavaScript checks of testdata/provider_family_test.mjs need it")
	}
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	in, err := json.Marshal(views)
	if err != nil {
		t.Fatal(err)
	}
	url := "file:///" + strings.TrimPrefix(filepath.ToSlash(dir), "/") + "/"
	out, stderr, err := runNodeIO(t, node, "provider_family_test.mjs", in, url, "family")
	if err != nil {
		t.Fatalf("provider_family_test.mjs family: %v\n%s", err, stderr)
	}
	var got []string
	if err := json.Unmarshal(out, &got); err != nil || len(got) != len(views) {
		t.Fatalf("provider_family_test.mjs answered %q (%v)", out, err)
	}
	for i := range views {
		if got[i] != want[i] {
			t.Errorf("providerFamilyOf(%v) = %q, want %q", views[i], got[i], want[i])
		}
	}
}
