// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

// The Claude Code CLI provider's wiring (ccli-step3; design note
// .claude/claude-cli-provider-design.md §4): how the CLI wire runs the CLI
// (llm.ConfigureCLI over the settings and the data directory), the
// cli_login checker of settings.CredentialReady (llm.CLIReady: never waits
// for the CLI), forgetting the preflight's results when a setting it
// depends on changes, and the start's preflight. On a machine without a
// provider that uses the CLI nothing runs the CLI or looks for it.
//
// When does the CLI first run? Not in this file's wiring: with a provider
// that uses the CLI, the first background check (`claude --version` and
// `claude auth status`; nothing is sent to a model) is queued by whatever
// first asks about it — warmClaudeCLI at Start, or before Start the API
// server's views of the provider (api.ClaudeCLIBackend, registered in
// app.go: the startup diagnostics list every provider as soon as the
// server is built), whichever comes first; the other then reads its result.

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"lectureflow/internal/claudecli"
	"lectureflow/internal/dirperm"
	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/settings"
)

// claudeCLIDir is the data directory's folder of the CLI wire: cwd holds
// the runs' empty working directories, tmp their system prompt files.
const claudeCLIDir = "claudecli"

// claudeCLIDirs creates {data_dir}/claudecli/cwd and tmp, private to the
// user (dirperm), and returns them. When that fails the wire's default is
// used instead (a private folder of the system's temporary directory),
// with a warning: the CLI provider must not stop the application.
func claudeCLIDirs(dataDir string) (work, temp string) {
	root := filepath.Join(dataDir, claudeCLIDir)
	work, temp = filepath.Join(root, "cwd"), filepath.Join(root, "tmp")
	for _, d := range []string{root, work, temp} {
		if _, err := dirperm.MkdirPrivate(d); err != nil {
			slog.Warn("claude cli: its folders in the data directory could not be created; a temporary folder is used", "err", err)
			return "", ""
		}
	}
	return work, temp
}

// claudeCLIRuntime is the CLI wire's runtime over the settings: the CLI
// the user chose (kv claude_cli.path), the billing-variable switch (kv
// claude_cli.ignore_env, one for every provider), each provider's
// allow_paid_overage, the directories, and bg for the background checks.
// The functions read the settings' cache only.
func claudeCLIRuntime(set *settings.Service, work, temp string, bg context.Context) llm.CLIRuntime {
	return llm.CLIRuntime{
		WorkDir:         work,
		TempDir:         temp,
		PathOverride:    set.ClaudeCLIPath,
		IgnoreEnvAPIKey: func(string) bool { return set.ClaudeCLIIgnoreEnv() },
		AllowOverage: func(id string) bool {
			p, ok := set.Provider(id)
			return ok && p.Caps().DetectsPaidOverage && p.AllowOverage
		},
		Background: bg,
	}
}

// wireClaudeCLI configures the CLI wire for this data directory, registers
// the cli_login checker and forgets the preflight's results whenever a
// setting it depends on changes (claudeCLIFingerprint). The returned cancel
// ends the background checks (the application's stop; then
// llm.WaitCLIBackground). Nothing here runs the CLI itself (see the top of
// the file for what does, possibly before Start).
func wireClaudeCLI(ctx context.Context, set *settings.Service, dataDir string, usage *planusage.Service) context.CancelFunc {
	claudecli.SetConfiguredKeyVarSource(func() []string {
		providers := set.Config().LLM.Providers
		names := make([]string, 0, len(providers))
		for _, p := range providers {
			if p.APIKeyEnv != "" {
				names = append(names, p.APIKeyEnv)
			}
		}
		return names
	})
	work, temp := claudeCLIDirs(dataDir)
	bg, cancel := context.WithCancel(ctx)
	rt := claudeCLIRuntime(set, work, temp, bg)
	rt.OnLimits = claudeCLIUsageSink(usage)
	llm.ConfigureCLI(rt)
	// settings.CredentialReady's checker must not block (credential.go):
	// CLIReady answers from the last preflight and checks in the background.
	set.SetCredentialChecker(model.AuthCLILogin, func(_ context.Context, p model.Provider) bool {
		return llm.CLIReady(p.ID)
	})
	set.OnChange(claudeCLIWatcher(set))
	return cancel
}

// claudeCLIWatcher is an OnChange hook that forgets the CLI's preflight
// results (llm.ForgetCLIStatus) when claudeCLIFingerprint changed: the path,
// the switch, or a provider that uses the CLI was added, changed or
// deleted. Other settings writes change nothing. The pauses for paid
// overage stay (only the settings page's "重新检测",
// llm.InvalidateCLIStatus, lifts them).
func claudeCLIWatcher(set *settings.Service) func() {
	var mu sync.Mutex
	last := claudeCLIFingerprint(set)
	return func() {
		mu.Lock()
		fp := claudeCLIFingerprint(set)
		changed := fp != last
		last = fp
		mu.Unlock()
		if changed {
			llm.ForgetCLIStatus()
		}
	}
}

// claudeCLIFingerprint is what the CLI's preflight depends on among the
// settings: the chosen executable, the billing-variable switch, and the
// providers that sign in with the CLI, each with everything the user can
// change on it.
func claudeCLIFingerprint(set *settings.Service) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%q %v", set.ClaudeCLIPath(), set.ClaudeCLIIgnoreEnv())
	for _, p := range set.Providers() {
		if p.Caps().Auth == model.AuthCLILogin {
			fmt.Fprintf(&b, "|%q %q %q %d %d %v", p.ID, p.Name, p.Type, p.MaxConcurrency, p.RPM, p.AllowOverage)
		}
	}
	return b.String()
}

// claudeCLIProviders returns the ids of the providers that sign in with
// the CLI, sorted.
func claudeCLIProviders(set *settings.Service) []string {
	var ids []string
	for _, p := range set.Providers() {
		if p.Caps().Auth == model.AuthCLILogin {
			ids = append(ids, p.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

// warmClaudeCLI queues the start's preflight of every provider that uses
// the CLI (llm.WarmCLI: `claude --version` and `claude auth status` in the
// background, one at a time; nothing is sent, a failure is only logged), so
// that the first CredentialReady already knows. Without such a provider it
// does nothing and reports false.
func warmClaudeCLI(set *settings.Service) bool {
	ids := claudeCLIProviders(set)
	if len(ids) == 0 {
		return false
	}
	llm.WarmCLI(ids...)
	return true
}
