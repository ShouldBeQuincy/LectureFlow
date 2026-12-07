// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"lectureflow/internal/claudecli"
)

const fixtureVersionMask = "LF_TEST_CLI_VERSION_MASK"

var fixtureVersionNames = []string{"PATH", "TEMP", "RUNTIME", "CLAUDECODE", "ANTHROPIC_API_KEY", "CLAUDE_CODE_USE_BEDROCK", "DEEPSEEK_API_KEY", "GEMINI_API_KEY", "ZHIPUAI_API_KEY", "OPENAI_API_KEY", "RUNTIME_ONLY_IN_REQUEST", "RUNTIME_ONLY_IN_CALLER"}

// A --version-only stand-in. It reports presence bits, never values. Its
// version is too old to start any other part of preflight, let alone inference.
func printFixtureVersionMask() int {
	if len(os.Args) != 2 || os.Args[1] != "--version" {
		return 2
	}
	mask := 0
	for i, key := range fixtureVersionNames {
		if _, ok := os.LookupEnv(key); ok {
			mask |= 1 << i
		}
	}
	fmt.Printf("0.0.%d\n", mask)
	return 0
}

func TestCLIProbeVersionUsesCleanedRequestEnv(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fixtureVersionMask, "1")
	env := []string{fixtureVersionMask + "=1"}
	for _, key := range fixtureVersionNames {
		if key != "RUNTIME_ONLY_IN_REQUEST" {
			t.Setenv(key, "fixture")
		}
		if key != "RUNTIME_ONLY_IN_CALLER" {
			env = append(env, key+"=fixture")
		}
	}
	s := &cliRuntimeState{}
	e, err := s.probeShared(t.Context(), cliReady{path: exe, env: env, ignoreAPIKey: true}, 0, false)
	if err != nil || claudecli.KindOf(e.versionErr) != claudecli.KindTooOld {
		t.Fatal("version-only fixture did not stop at its version")
	}
	bits, ok := strings.CutPrefix(e.version, "0.0.")
	mask, err := strconv.Atoi(bits)
	if !ok || err != nil {
		t.Fatal("version fixture returned no presence bits")
	}
	present := map[string]bool{}
	for i, key := range fixtureVersionNames {
		present[key] = mask&(1<<i) != 0
	}
	for _, group := range []struct {
		name       string
		keep, drop []string
	}{
		{"runtime_controls", []string{"PATH", "TEMP", "RUNTIME"}, []string{"CLAUDECODE"}},
		{"ignore_billing", nil, []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_USE_BEDROCK"}},
		{"other_providers", nil, []string{"DEEPSEEK_API_KEY", "GEMINI_API_KEY", "ZHIPUAI_API_KEY", "OPENAI_API_KEY"}},
		{"request_snapshot", []string{"RUNTIME_ONLY_IN_REQUEST"}, []string{"RUNTIME_ONLY_IN_CALLER"}},
	} {
		t.Run(group.name, func(t *testing.T) {
			for _, key := range group.keep {
				if !present[key] {
					t.Errorf("%s absent; want present", key)
				}
			}
			for _, key := range group.drop {
				if present[key] {
					t.Errorf("%s present; want absent", key)
				}
			}
		})
	}
}
