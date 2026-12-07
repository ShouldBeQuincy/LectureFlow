// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"lectureflow/internal/claudecli"
	"lectureflow/internal/config"
	"lectureflow/internal/db"
	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/settings"
)

const (
	configEnvAlpha   = "RUNTIME_CONFIG_FIXTURE_ALPHA"
	configEnvBeta    = "RUNTIME_CONFIG_FIXTURE_BETA"
	configEnvObserve = "observe-presence-only"
)

type configEnvBits struct{ Alpha, Beta, Runtime, Host bool }

// Only the marked, isolated fake uses this. No values, other environment
// entries, arguments, input or config file are read into its observation.
func observeConfigEnv() *configEnvBits {
	has := func(key string) bool { _, present := os.LookupEnv(key); return present }
	return &configEnvBits{has(configEnvAlpha), has(configEnvBeta), has("RUNTIME"), has("CLAUDECODE")}
}

// This runs inside a test process started with the literal environment below.
// Use the same config parser, settings import and runtime wiring as the app,
// without starting a server, background device discovery or a scheduler.
func exerciseConfigEnv(t *testing.T, source string, ignore bool) {
	t.Helper()
	if source != configEnvAlpha && source != configEnvBeta {
		t.Fatal("unexpected fixture source")
	}
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 12*time.Second)
	defer stop()
	path := filepath.Join(root, "fixture.toml")
	toml := fmt.Sprintf("[llm.providers.example]\nbase_url = \"https://configured.invalid/v1\"\napi_key_env = %q\n", source)
	if err := os.WriteFile(path, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadWith(path, config.Overrides{DataDir: root})
	if err != nil {
		t.Fatal("test config did not load")
	}
	st, err := db.Open(filepath.Join(root, "fixture.db"))
	if err != nil {
		t.Fatal("temporary database did not open")
	}
	defer st.Close()
	set, err := settings.Open(ctx, st, cfg)
	if err != nil {
		t.Fatal("test config was not imported")
	}
	if p, ok := set.Provider("example"); !ok || p.Type != model.ProviderOpenAI || set.Config().LLM.Providers["example"].APIKeyEnv != source {
		t.Fatal("configured provider or its source name was not loaded")
	}
	// Values appear only after the legacy import; the store need not contain
	// even a synthetic provider key. Neither name is recognisable by suffix.
	for _, k := range []string{configEnvAlpha, configEnvBeta, "RUNTIME", "CLAUDECODE"} {
		t.Setenv(k, "fixture")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := &cmdFakeClaude{t: t, dir: root, exe: self}
	t.Setenv(envFakeClaude, root)
	if err := os.WriteFile(filepath.Join(root, configEnvObserve), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.script("run", cliResumeInit+`stdout {"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","num_turns":1,"stop_reason":"end_turn","result":"fixture"}`+"\nexit 0\n")
	if err := set.SetClaudeCLIPath(ctx, self); err != nil {
		t.Fatal("fake path not set")
	}
	if err := set.SetClaudeCLIIgnoreEnv(ctx, ignore); err != nil || set.ClaudeCLIIgnoreEnv() != ignore {
		t.Fatal("billing switch not set")
	}
	name, typ := "fixture CLI", model.ProviderClaudeCLI
	p, err := set.CreateProvider(ctx, settings.ProviderInput{Name: &name, Type: &typ})
	if err != nil {
		t.Fatal("subscription fixture not created")
	}
	if err := set.SetRole(ctx, model.RoleSummary, p.ID, "sonnet", model.RoleParams{}); err != nil {
		t.Fatal("role not assigned")
	}
	usage := planusage.New(planusage.Options{})
	defer usage.Close()
	t.Cleanup(func() { claudecli.SetConfiguredKeyVarSource(nil) })
	cancelCLI := wireClaudeCLI(ctx, set, root, usage)
	defer cancelCLI()
	if s := llm.CLIAuth(ctx, p.ID, true); s.State != llm.CLIAuthSignedIn || !slices.Equal(f.kinds(), []string{"version", "auth"}) {
		t.Fatal("explicit preflight did not complete both fake child calls")
	}
	llm.ForgetCLIStatus() // require a separate cold request preflight
	c := llm.NewWithSettings(set, nil, nil, "", &http.Client{Transport: noNetwork{}})
	c.Backoff = nil
	if r, err := c.Complete(ctx, model.RoleSummary, "fixture", "fixture", false); err != nil || r.Text != "fixture" {
		t.Fatal("configured fixture inference did not return its fixed answer")
	}
	// Change only this isolated driver's in-memory settings after all its
	// calls have finished. The registered callback must not cache the names.
	other := configEnvAlpha
	if source == configEnvAlpha {
		other = configEnvBeta
	}
	provider := cfg.LLM.Providers["example"]
	provider.APIKeyEnv = other
	cfg.LLM.Providers["example"] = provider
	clean := claudecli.CleanEnv([]string{source + "=fixture", other + "=fixture"}, ignore)
	if !slices.Contains(clean, source+"=fixture") || slices.Contains(clean, other+"=fixture") {
		t.Fatal("the CLI environment did not follow the current configured source")
	}
}

func configEnvCalls(t *testing.T, source string, ignore bool) []fakeClaudeCall {
	t.Helper()
	root := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
	defer stop()
	cmd := exec.CommandContext(ctx, self, "-test.run=^TestCLIConfiguredProviderEnv$", "-test.timeout=16s", "--", "config-env-driver", source, strconv.FormatBool(ignore))
	cmd.Dir = root
	cmd.Env = []string{"PATH=" + root, "HOME=" + root, "USERPROFILE=" + root, "SYSTEMROOT=" + root,
		"TMPDIR=" + root, "TEMP=" + root, "TMP=" + root, "APPDATA=" + root, "LOCALAPPDATA=" + root}
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		t.Fatalf("isolated config driver: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "calls.log"))
	if err != nil {
		t.Fatal("no fake calls recorded")
	}
	lines := bytes.Split(bytes.TrimSpace(raw), []byte{'\n'})
	want := []string{"version", "auth", "version", "auth", "run"}
	if len(lines) != len(want) {
		t.Fatalf("fake calls=%d, want %d", len(lines), len(want))
	}
	calls := make([]fakeClaudeCall, len(want))
	for i, line := range lines {
		if err := json.Unmarshal(line, &calls[i]); err != nil || calls[i].Kind != want[i] || calls[i].Presence == nil || calls[i].Args != nil {
			t.Fatalf("call %d: expected %s with presence bits only", i+1, want[i])
		}
	}
	return calls
}

func TestCLIConfiguredProviderEnv(t *testing.T) {
	if n := len(os.Args); n >= 4 && os.Args[n-4] == "--" && os.Args[n-3] == "config-env-driver" {
		ignore, err := strconv.ParseBool(os.Args[n-1])
		if err != nil {
			t.Fatal("invalid switch")
		}
		exerciseConfigEnv(t, os.Args[n-2], ignore)
		return
	}
	for _, source := range []string{configEnvAlpha, configEnvBeta} {
		for _, ignore := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s_ignore_%t", source, ignore), func(t *testing.T) {
				calls := configEnvCalls(t, source, ignore)
				stages := []string{"check_version", "check_auth", "request_version", "request_auth", "inference"}
				for i, stage := range stages {
					bits := calls[i].Presence
					configured, ordinary := bits.Alpha, bits.Beta
					if source == configEnvBeta {
						configured, ordinary = bits.Beta, bits.Alpha
					}
					t.Run(stage, func(t *testing.T) {
						t.Run("controls", func(t *testing.T) {
							if !ordinary || !bits.Runtime || bits.Host {
								t.Errorf("other=%t RUNTIME=%t host=%t; want true/true/false", ordinary, bits.Runtime, bits.Host)
							}
						})
						t.Run("configured_source", func(t *testing.T) {
							if configured {
								t.Error("configured APIKeyEnv name present in fake child; want absent")
							}
						})
					})
				}
			})
		}
	}
}
