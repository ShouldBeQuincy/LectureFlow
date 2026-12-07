// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

import (
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestConfiguredKeyVarsPreserveRuntime(t *testing.T) {
	configuredKeys.RLock()
	before := configuredKeys.source
	configuredKeys.RUnlock()
	t.Cleanup(func() { SetConfiguredKeyVarSource(before) })
	protected := strings.Fields("PATH PATHEXT SYSTEMROOT WINDIR COMSPEC HOME USERPROFILE APPDATA LOCALAPPDATA TEMP TMP HTTP_PROXY HTTPS_PROXY NO_PROXY ALL_PROXY")
	base := []string{"LF_FIXTURE_FIRST=1", "LF_FIXTURE_SECOND=1", "ANTHROPIC_API_KEY=fixture", "CLAUDE_CONFIG_DIR=fixture", "CLAUDECODE=fixture"}
	for _, key := range protected {
		if runtime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		base = append(base, key+"=fixture")
	}
	names := append(slices.Clone(protected), "LF_FIXTURE_FIRST", "ANTHROPIC_API_KEY", "CLAUDE_CONFIG_DIR", "CLAUDECODE")
	if runtime.GOOS == "windows" {
		names[len(protected)] = "lf_fixture_first"
	}
	SetConfiguredKeyVarSource(func() []string { return names })
	for _, ignore := range []bool{false, true} {
		clean := CleanEnv(base, ignore)
		for _, entry := range base[5:] {
			if !slices.Contains(clean, entry) {
				t.Errorf("protected variable not preserved: %s", strings.SplitN(entry, "=", 2)[0])
			}
		}
		if keys := envKeys(clean); keys["LF_FIXTURE_FIRST"] || !keys["LF_FIXTURE_SECOND"] || keys["ANTHROPIC_API_KEY"] == ignore || !keys["CLAUDE_CONFIG_DIR"] || keys["CLAUDECODE"] {
			t.Errorf("configured and CLI-specific names were not classified independently (ignore=%t)", ignore)
		}
	}
	SetConfiguredKeyVarSource(func() []string { return []string{"LF_FIXTURE_SECOND"} })
	if keys := envKeys(CleanEnv(base, false)); !keys["LF_FIXTURE_FIRST"] || keys["LF_FIXTURE_SECOND"] {
		t.Error("replacing the source kept an old name")
	}
	SetConfiguredKeyVarSource(func() []string { return []string{"DISABLE_AUTOUPDATER"} })
	// A configured name must lose its inherited value, but the app still
	// supplies its own fixed guard. A second clean for a probe is identical.
	const marker = "lf-fixture-guard-input"
	for _, inherited := range [][]string{nil, {"DISABLE_AUTOUPDATER=" + marker}} {
		out := inherited
		for pass := 1; pass <= 2; pass++ {
			out = CleanEnv(out, false)
			guards := 0
			for _, kv := range out {
				if strings.Contains(kv, marker) {
					t.Error("an inherited fixture value survived")
				}
				k, _, _ := strings.Cut(kv, "=")
				if envName(k) == "DISABLE_AUTOUPDATER" {
					guards++
					if kv != "DISABLE_AUTOUPDATER=1" {
						t.Error("guard did not have its application-supplied value")
					}
				}
			}
			if guards != 1 {
				t.Errorf("pass %d: guard count=%d, want 1", pass, guards)
			}
		}
	}
	SetConfiguredKeyVarSource(nil)
	if keys := envKeys(CleanEnv(base, false)); !keys["LF_FIXTURE_FIRST"] || !keys["LF_FIXTURE_SECOND"] || !keys["DISABLE_AUTOUPDATER"] {
		t.Error("clearing the source kept a configured name")
	}
}

func TestCleanEnvProviderKeySources(t *testing.T) {
	const marker = "=fixture"
	provider := []string{"DEEPSEEK_API_KEY", "GEMINI_API_KEY", "ZHIPUAI_API_KEY", "OPENAI_API_KEY"}
	billing := []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_USE_BEDROCK"}
	host := []string{"CLAUDECODE", "ANTHROPIC_MODEL"}
	controls := []string{"PATH", "TEMP", "RUNTIME", "RUNTIME_UNRELATED_API_KEY", "CLAUDE_CONFIG_DIR"}
	var base []string
	for _, group := range [][]string{provider, billing, host, controls} {
		for _, key := range group {
			base = append(base, key+marker)
		}
	}
	for _, mode := range []struct {
		name   string
		ignore bool
	}{{"default", false}, {"ignore_billing", true}} {
		t.Run(mode.name, func(t *testing.T) {
			out := CleanEnv(base, mode.ignore)
			keys := envKeys(out)
			check := func(t *testing.T, group []string, keep bool) {
				t.Helper()
				for _, k := range group {
					if keys[k] != keep || keep && !slices.Contains(out, k+marker) {
						t.Errorf("%s present=%t, want preserved=%t", k, keys[k], keep)
					}
				}
			}
			t.Run("provider_sources", func(t *testing.T) { check(t, provider, false) })
			t.Run("existing_rules", func(t *testing.T) {
				check(t, billing, !mode.ignore)
				check(t, host, false)
				check(t, controls, true)
				if !slices.Contains(out, "DISABLE_AUTOUPDATER=1") {
					t.Error("missing default auto-update guard")
				}
			})
		})
	}
}
