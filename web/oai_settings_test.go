// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenAIAccountAccessibility(t *testing.T) {
	runSubscriptionPage(t, "g14r_b_openai_dom_test.mjs")
}

func TestOpenAISignOutConfirmationGeneration(t *testing.T) {
	runSubscriptionPage(t, "oai_signout_generation_test.mjs")
}

func TestOpenAISubscriptionPageLifecycle(t *testing.T) {
	runSubscriptionPage(t, "provider_lifecycle_openai_test.mjs")
}

// oai-step5 (W5b): the settings page with the subscription providers,
// checked by testdata/oai_settings_test.mjs on the views of
// testdata/api/oai_examples.json: the sign-in rows by state, the sign-in
// (opened from the click, the authorization URL never shown as text),
// sign-out, the provider dialog's "family → option" with the risk notice,
// the roles' capabilities and effort, the API-key providers as before.
func TestOAISettingsPage(t *testing.T) {
	for file, want := range map[string][]string{
		// the shared parts are imported, not copied
		"view_settings.js": {
			"from './provider_sub.js';",
			"from './provider_openai.js';",
			"import * as usage from './provider_usage.js';",
			// "retry now" is sent by provider_usage.js's wait line, not again here
			"onResume: () => loadSoon(),",
			// "sign in again" of the wait line starts the row's sign-in itself
			"onSignIn: () => signInProvider(p.id),",
			// a sign-in type sends no address, key, balance query, prices or tariff
			"const body = { name: nm, max_concurrency: c, rpm: r };",
			// what a provider does not take is not sent
			"if (caps.temperature === false) delete params.temperature;",
			"if (caps.max_output_tokens === false) delete params.max_tokens;",
		},
		"provider_openai.js": {
			"export const CHATGPT_MARK = 'vendor/brand/chatgpt-button/chatgpt-logo-black.svg';",
			"registerAuthBlock('oauth_siwc', chatgptSignIn);",
		},
		// OpenAI's button: white with the black mark on both themes
		"provider_sub.css": {".btn.oai-continue { background: #ffffff; color: #0d0d0d;"},
		"index.html":       {`<link rel="stylesheet" href="provider_sub.css">`},
	} {
		src := readWeb(t, file)
		for _, w := range want {
			if !strings.Contains(src, w) {
				t.Errorf("%s lacks %q", file, w)
			}
		}
	}
	// the authorization URL is opened from the user's click only, never
	// logged nor written out
	sub := readWeb(t, "provider_sub.js")
	if strings.Contains(sub, "console.") {
		t.Error("provider_sub.js logs to the console")
	}
	for _, f := range []string{"provider_openai.js", "view_settings.js"} {
		if strings.Contains(readWeb(t, f), "auth_url") {
			t.Errorf("%s handles the authorization URL itself (provider_sub.js signInBlock does)", f)
		}
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is not installed: the JavaScript checks of testdata/oai_settings_test.mjs need it")
	}
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	url := "file:///" + strings.TrimPrefix(filepath.ToSlash(dir), "/") + "/"
	out, err := runNode(t, node, "oai_settings_test.mjs", url)
	if err != nil || !strings.Contains(string(out), "oai settings checks: ok") {
		t.Fatalf("oai_settings_test.mjs: %v\n%s", err, out)
	}
}

// oai-step5: "临时指定" of the retry dialog on a subscription provider — the
// effort per model from the catalog, only the model's default where it is
// not verified, no output limit where the provider takes none — and the
// rules of provider_rules.js under it (testdata/retry_effort_test.mjs).
func TestRetryEffort(t *testing.T) {
	src := readWeb(t, "actions.js")
	for _, want := range []string{
		"const eff = manualEffort(p, out.model, effort.value);",
		"if (eff) out.effort = eff;",
		"if (!takesMax) maxTokens.value = '';",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("actions.js lacks %q", want)
		}
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed: the JavaScript checks of testdata/retry_effort_test.mjs need it")
	}
	out, err := runNode(t, node, "retry_effort_test.mjs")
	if err != nil || !strings.Contains(string(out), "retry effort checks: ok") {
		t.Fatalf("retry_effort_test.mjs: %v\n%s", err, out)
	}
}

// The official marks are the files as downloaded (web/vendor/brand/SOURCES.md):
// byte for byte, no script, no reference outside the file.
func TestBrandMarksAsProvided(t *testing.T) {
	sums := map[string]string{
		"openai/OAI_OpenAI-Blossom_Black.svg":   "75c1e9fffa5e8c437bec1d67197a73992bca45d166c6ff23215185dea8fae92a",
		"openai/OAI_OpenAI-Blossom_White.svg":   "01d158767c4eec0e47bd617e67759c33da0accd1438be1a8d29dfdb99ce87285",
		"chatgpt-button/chatgpt-logo-black.svg": "b8b9aba7ba591f54bf1805f422bc23f32c44ee993643cc378cc77f766061f7a1",
		"deepseek/logo-mark-light.svg":          "4c9f37448a6d4133476d16e7aa3db699360d16d84118317586520c5aa77b46b5",
		"deepseek/logo-mark-dark.svg":           "357e144b8f2a169a0edb8eb4ef6472c9a6d4b5b8aa945561a61b09bed133e38d",
	}
	sources := readWeb(t, filepath.Join("vendor", "brand", "SOURCES.md"))
	for name, sum := range sums {
		b := readWeb(t, filepath.Join("vendor", "brand", filepath.FromSlash(name)))
		h := sha256.Sum256([]byte(b))
		if got := hex.EncodeToString(h[:]); got != sum {
			t.Errorf("%s: sha256 %s, want %s (the file must stay as provided)", name, got, sum)
		}
		if !strings.Contains(sources, sum+"  "+name) {
			t.Errorf("SOURCES.md does not list %s with its sum", name)
		}
		low := strings.ToLower(b)
		for _, bad := range []string{"<script", "href=", "<image", "url("} {
			if strings.Contains(low, bad) {
				t.Errorf("%s contains %q", name, bad)
			}
		}
	}
	// these five marks and SOURCES.md, nothing else anywhere under it (no
	// Anthropic or Claude mark, no other company's file slipped in)
	root := filepath.Join("vendor", "brand")
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if _, ok := sums[rel]; !ok && rel != "SOURCES.md" {
			t.Errorf("web/vendor/brand has %s, which is not one of the listed marks", rel)
		}
		if n := strings.ToLower(rel); strings.Contains(n, "anthropic") || strings.Contains(n, "claude") {
			t.Errorf("web/vendor/brand has %s", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
