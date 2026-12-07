// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package settings

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

// ccli-step3: the Claude Code CLI provider type gets the Claude batch
// default (every model of it is a Claude model, aliases included), a
// default concurrency of 2, and two kv settings of this computer.

// cliModelNames are model names of a claude_cli provider: the CLI's aliases
// and full ids.
var cliModelNames = []string{"fable", "opus", "sonnet", "haiku", " Opus ", "claude-opus-5-5", "claude-sonnet-5-5@20261101", ""}

func TestDefaultBatchClaudeCLI(t *testing.T) {
	cli := model.Provider{Type: model.ProviderClaudeCLI}
	if ClaudeBatch(cli) != DefaultAnthropicBatch {
		t.Fatalf("ClaudeBatch(claude_cli) = %d, want %d", ClaudeBatch(cli), DefaultAnthropicBatch)
	}
	for _, m := range cliModelNames {
		if !IsClaudeModelOn(cli, m) {
			t.Errorf("IsClaudeModelOn(claude_cli, %q) = false", m)
		}
		if got := DefaultBatch(cli, m); got != DefaultAnthropicBatch {
			t.Errorf("DefaultBatch(claude_cli, %q) = %d, want %d", m, got, DefaultAnthropicBatch)
		}
	}
	// Elsewhere the model's name still decides, and only the Anthropic
	// family batches by default: an alias on the Anthropic API type is not
	// taken for Claude (it may be any Anthropic-compatible endpoint), and
	// the OpenAI family's subscription types stay at 1 even for a Claude
	// name.
	anthropic := model.Provider{Type: model.ProviderAnthropic, BaseURL: "https://api.anthropic.com"}
	for _, c := range []struct {
		p     model.Provider
		model string
		want  int
	}{
		{anthropic, "opus", 1},
		{anthropic, "fable", 1},
		{anthropic, sonnet, DefaultAnthropicBatch},
		{model.Provider{Type: model.ProviderAnthropic, BaseURL: "https://api.deepseek.com/anthropic"}, sonnet, 1},
		{model.Provider{Type: model.ProviderChatGPTPlan}, sonnet, 1},
		{model.Provider{Type: model.ProviderCodexCompat}, "claude-opus-5-5", 1},
		{model.Provider{Type: model.ProviderOpenAI, BaseURL: "https://openrouter.ai/api/v1"}, "anthropic/claude-sonnet-5-5", 1},
	} {
		if got := DefaultBatch(c.p, c.model); got != c.want {
			t.Errorf("DefaultBatch(%s %s, %q) = %d, want %d", c.p.Type, c.p.BaseURL, c.model, got, c.want)
		}
	}
	// Exactly the Anthropic family's types without an API key run Claude's
	// models only (web/provider_rules.js CLAUDE_ONLY_TYPES; the web test
	// runs every type through both sides).
	for _, typ := range model.ProviderTypes {
		want := typ == model.ProviderClaudeCLI
		if got := claudeOnlyType(typ); got != want {
			t.Errorf("claudeOnlyType(%s) = %v, want %v", typ, got, want)
		}
	}
}

// The snapshot of the current settings names 10 for an alias on claude_cli
// when the role leaves the batch empty; an explicit value is kept.
func TestCurrentSnapshotClaudeCLIDefaultBatch(t *testing.T) {
	s, _ := newService(t)
	cli := createSub(t, s, "CLI", model.ProviderClaudeCLI)
	for _, m := range []string{"fable", "sonnet", "claude-opus-5-5"} {
		setLectureRoles(t, s, cli.ID, m, model.RoleParams{})
		raw, snap := translateSnap(t, s)
		if snap.Params.Batch == nil || *snap.Params.Batch != DefaultAnthropicBatch {
			t.Errorf("claude_cli %s, batch empty: %s", m, raw)
		}
	}
	setLectureRoles(t, s, cli.ID, "haiku", model.RoleParams{Batch: ip(1)})
	if raw, snap := translateSnap(t, s); snap.Params.Batch == nil || *snap.Params.Batch != 1 {
		t.Errorf("claude_cli, batch 1: %s", raw)
	}
}

// A manual retry on claude_cli: the same provider keeps the old batch from
// an alias to a full id and back (both are Claude models there); another
// provider's batch is replaced by the target's default.
func TestManualSnapshotClaudeCLIBatch(t *testing.T) {
	s, _ := newService(t)
	s.SetCredentialChecker(model.AuthCLILogin, func(context.Context, model.Provider) bool { return true })
	cli := createSub(t, s, "CLI", model.ProviderClaudeCLI)
	ds := create(t, s, "DeepSeek", model.ProviderOpenAI, "https://api.deepseek.com", fakeKey)
	snapOf := func(p model.Provider, mdl string, batch *int) string {
		return model.MarshalSnapshot(model.LLMSnapshot{ProviderID: p.ID, ProviderName: p.Name, Model: mdl,
			Params: model.RoleParams{Window: ip(3), Batch: batch}, PromptVersion: 2})
	}
	batchOf := func(t *testing.T, p model.Provider, mdl, old string) *int {
		t.Helper()
		got, err := s.ManualSnapshot(model.StageTranslate, ManualTarget{ProviderID: p.ID, Model: mdl}, old)
		if err != nil {
			t.Fatal(err)
		}
		return got.Params.Batch
	}
	eq := func(b *int, want int) bool { return b != nil && *b == want }
	if b := batchOf(t, cli, "claude-opus-5-5", snapOf(cli, "fable", ip(4))); !eq(b, 4) {
		t.Errorf("claude_cli fable(4) -> full id: %v, want 4", b)
	}
	if b := batchOf(t, cli, "sonnet", snapOf(cli, "claude-opus-5-5", nil)); b != nil {
		t.Errorf("claude_cli full id(none) -> alias: %d, want none", *b)
	}
	if b := batchOf(t, cli, "opus", snapOf(ds, "deepseek-flash", nil)); !eq(b, DefaultAnthropicBatch) {
		t.Errorf("deepseek(none) -> claude_cli opus: %v, want %d", b, DefaultAnthropicBatch)
	}
	if b := batchOf(t, ds, "deepseek-flash", snapOf(cli, "opus", ip(10))); b != nil {
		t.Errorf("claude_cli(10) -> deepseek: %d, want none", *b)
	}
}

// A new claude_cli provider runs 2 requests (2 CLI processes) at a time and
// keeps the usual rpm; explicit values win; the other types are unchanged.
func TestClaudeCLIProviderDefaultConcurrency(t *testing.T) {
	s, st := newService(t)
	cli := createSub(t, s, "CLI", model.ProviderClaudeCLI)
	if cli.MaxConcurrency != DefaultClaudeCLIMaxConcurrency || DefaultClaudeCLIMaxConcurrency != 2 || cli.RPM != DefaultRPM {
		t.Fatalf("new claude_cli provider: max_concurrency %d, rpm %d", cli.MaxConcurrency, cli.RPM)
	}
	if row, err := st.GetProvider(bg(), cli.ID); err != nil || row.MaxConcurrency != 2 || row.RPM != DefaultRPM {
		t.Fatalf("stored row: %+v err=%v", row, err)
	}
	spaced, err := s.CreateProvider(bg(), ProviderInput{Name: sp("Spaced"), Type: sp(" claude_cli ")})
	if err != nil || spaced.MaxConcurrency != 2 {
		t.Fatalf("type with spaces: %+v err=%v", spaced, err)
	}
	explicit, err := s.CreateProvider(bg(), ProviderInput{Name: sp("Explicit"), Type: sp(model.ProviderClaudeCLI),
		MaxConcurrency: ip(5), RPM: ip(0)})
	if err != nil || explicit.MaxConcurrency != 5 || explicit.RPM != 0 {
		t.Fatalf("explicit limits: %+v err=%v", explicit, err)
	}
	if plan := createSub(t, s, "Plan", model.ProviderChatGPTPlan); plan.MaxConcurrency != DefaultMaxConcurrency || plan.RPM != DefaultRPM {
		t.Errorf("chatgpt_plan: %d / %d", plan.MaxConcurrency, plan.RPM)
	}
	if a := create(t, s, "Claude", model.ProviderAnthropic, "https://api.anthropic.com", fakeKey); a.MaxConcurrency != DefaultAnthropicMaxConcurrency || a.RPM != DefaultAnthropicRPM {
		t.Errorf("anthropic: %d / %d", a.MaxConcurrency, a.RPM)
	}
	if o := create(t, s, "Other", model.ProviderOpenAI, "https://other.example.test/v1", fakeKey); o.MaxConcurrency != DefaultMaxConcurrency || o.RPM != DefaultRPM {
		t.Errorf("openai: %d / %d", o.MaxConcurrency, o.RPM)
	}
	// an edit later keeps it
	if u, err := s.UpdateProvider(bg(), cli.ID, ProviderInput{Name: sp("CLI 2")}); err != nil || u.MaxConcurrency != 2 {
		t.Errorf("after a rename: %+v %v", u, err)
	}
}

// kvCountStore counts the kv reads of the store.
type kvCountStore struct {
	db.Store
	gets atomic.Int64
}

func (s *kvCountStore) GetKV(ctx context.Context, key string) (string, bool, error) {
	s.gets.Add(1)
	return s.Store.GetKV(ctx, key)
}

// cliPaths are an absolute path of this system, the same path written with
// a ".." step, and its cleaned form.
func cliPaths() (abs, dotted, cleaned string) {
	if runtime.GOOS == "windows" {
		return `C:\Tools\claude\claude.exe`, `C:\Tools\x\..\claude\claude.exe`, `C:\Tools\claude\claude.exe`
	}
	return "/opt/claude/bin/claude", "/opt/x/../claude/bin/claude", "/opt/claude/bin/claude"
}

func TestClaudeCLIPathSetting(t *testing.T) {
	st := &kvCountStore{Store: openStore(t)}
	st.SetKV(bg(), model.KVSettingsImported, "1")
	s, err := Open(bg(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	var hooks atomic.Int64
	s.OnChange(func() { hooks.Add(1) })
	if s.ClaudeCLIPath() != "" || s.ClaudeCLIIgnoreEnv() {
		t.Fatalf("defaults: %q %v", s.ClaudeCLIPath(), s.ClaudeCLIIgnoreEnv())
	}

	abs, dotted, cleaned := cliPaths()
	if err := s.SetClaudeCLIPath(bg(), "  "+dotted+" "); err != nil {
		t.Fatal(err)
	}
	if got := s.ClaudeCLIPath(); got != cleaned {
		t.Fatalf("path %q, want %q", got, cleaned)
	}
	if v, _, _ := st.Store.GetKV(bg(), KVClaudeCLIPath); v != cleaned {
		t.Fatalf("stored %q", v)
	}
	if hooks.Load() != 1 {
		t.Fatalf("OnChange ran %d times after one write", hooks.Load())
	}

	// reads come from the cache
	before := st.gets.Load()
	for range 100 {
		_ = s.ClaudeCLIPath()
		_ = s.ClaudeCLIIgnoreEnv()
	}
	if st.gets.Load() != before {
		t.Fatalf("reads went to the database: %d kv reads", st.gets.Load()-before)
	}

	// refused: nothing stored, no hook
	long := abs + strings.Repeat("a", MaxClaudeCLIPathLen)
	refused := []string{"claude.exe", `bin\claude.exe`, "./claude", abs + "\x00x", long, `\\server\share\claude.exe`,
		"//server/share/claude", "file:///C:/Tools/claude.exe", "https://example.test/claude"}
	if runtime.GOOS == "windows" {
		refused = append(refused, `\Tools\claude.exe`, `C:claude.exe`, `\\?\UNC\server\share\claude.exe`, "/opt/claude")
	} else {
		refused = append(refused, `C:\Tools\claude.exe`)
	}
	for _, p := range refused {
		err := s.SetClaudeCLIPath(bg(), p)
		if !errors.Is(err, ErrInvalid) || codeOf(err) != "" || strings.HasPrefix(err.Error(), "invalid settings") || err.Error() == "" {
			t.Errorf("%q: err %v (code %q)", p, err, codeOf(err))
		}
		if ClaudeCLIPathError(strings.TrimSpace(p)) == nil {
			t.Errorf("ClaudeCLIPathError(%q) = nil", p)
		}
	}
	if s.ClaudeCLIPath() != cleaned || hooks.Load() != 1 {
		t.Fatalf("after refused writes: %q, %d hooks", s.ClaudeCLIPath(), hooks.Load())
	}
	if err := ClaudeCLIPathError(abs); err != nil {
		t.Errorf("ClaudeCLIPathError(%q) = %v", abs, err)
	}

	// another service on the same database reads it
	s2, err := Open(bg(), st.Store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s2.ClaudeCLIPath() != cleaned {
		t.Fatalf("reloaded: %q", s2.ClaudeCLIPath())
	}

	// "" and spaces clear it
	for i, clear := range []string{"", "   "} {
		if err := s.SetClaudeCLIPath(bg(), abs); err != nil {
			t.Fatal(err)
		}
		if err := s.SetClaudeCLIPath(bg(), clear); err != nil {
			t.Fatal(err)
		}
		if s.ClaudeCLIPath() != "" {
			t.Fatalf("clear %q: %q", clear, s.ClaudeCLIPath())
		}
		if want := int64(1 + 2*(i+1)); hooks.Load() != want {
			t.Fatalf("hooks %d, want %d", hooks.Load(), want)
		}
	}
	if err := s.Load(bg()); err != nil || s.ClaudeCLIPath() != "" {
		t.Fatalf("after clearing and a reload: %q %v", s.ClaudeCLIPath(), err)
	}
}

// A stored path no SetClaudeCLIPath wrote (relative, or a network path) is
// not used: the CLI is searched for instead.
func TestClaudeCLIPathStoredInvalid(t *testing.T) {
	s, st := newService(t)
	abs, _, _ := cliPaths()
	for _, v := range []string{"claude.exe", `\\server\share\claude.exe`, abs + "\x00"} {
		if err := st.SetKV(bg(), KVClaudeCLIPath, v); err != nil {
			t.Fatal(err)
		}
		if err := s.Load(bg()); err != nil {
			t.Fatal(err)
		}
		if got := s.ClaudeCLIPath(); got != "" {
			t.Errorf("stored %q read as %q", v, got)
		}
	}
	if err := st.SetKV(bg(), KVClaudeCLIPath, " "+abs+" "); err != nil {
		t.Fatal(err)
	}
	if err := s.Load(bg()); err != nil || s.ClaudeCLIPath() != abs {
		t.Fatalf("stored with spaces: %q %v", s.ClaudeCLIPath(), err)
	}
}

func TestClaudeCLIIgnoreEnvSetting(t *testing.T) {
	s, st := newService(t)
	var hooks atomic.Int64
	s.OnChange(func() { hooks.Add(1) })
	if err := s.SetClaudeCLIIgnoreEnv(bg(), true); err != nil {
		t.Fatal(err)
	}
	if !s.ClaudeCLIIgnoreEnv() || hooks.Load() != 1 {
		t.Fatalf("on: %v, %d hooks", s.ClaudeCLIIgnoreEnv(), hooks.Load())
	}
	if v, _, _ := st.GetKV(bg(), KVClaudeCLIIgnoreEnv); v != "1" {
		t.Fatalf("stored %q", v)
	}
	s2, err := Open(bg(), st, nil)
	if err != nil || !s2.ClaudeCLIIgnoreEnv() {
		t.Fatalf("reloaded: %v %v", s2.ClaudeCLIIgnoreEnv(), err)
	}
	if err := s.SetClaudeCLIIgnoreEnv(bg(), false); err != nil {
		t.Fatal(err)
	}
	if s.ClaudeCLIIgnoreEnv() || hooks.Load() != 2 {
		t.Fatalf("off: %v, %d hooks", s.ClaudeCLIIgnoreEnv(), hooks.Load())
	}
	if v, _, _ := st.GetKV(bg(), KVClaudeCLIIgnoreEnv); v != "0" {
		t.Fatalf("stored %q", v)
	}
	// what Load takes for on
	for v, want := range map[string]bool{"1": true, "true": true, " TRUE ": true, "0": false, "": false, "yes": false, "on": false} {
		if err := st.SetKV(bg(), KVClaudeCLIIgnoreEnv, v); err != nil {
			t.Fatal(err)
		}
		if err := s.Load(bg()); err != nil {
			t.Fatal(err)
		}
		if s.ClaudeCLIIgnoreEnv() != want {
			t.Errorf("stored %q read as %v", v, !want)
		}
	}
}

// A failed write changes nothing and runs no hook.
func TestClaudeCLISettingWriteFails(t *testing.T) {
	st := openStore(t)
	st.SetKV(bg(), model.KVSettingsImported, "1")
	s, err := Open(bg(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	var hooks atomic.Int64
	s.OnChange(func() { hooks.Add(1) })
	st.Close()
	abs, _, _ := cliPaths()
	if err := s.SetClaudeCLIPath(bg(), abs); err == nil {
		t.Fatal("write to a closed database succeeded")
	}
	if err := s.SetClaudeCLIIgnoreEnv(bg(), true); err == nil {
		t.Fatal("write to a closed database succeeded")
	}
	if s.ClaudeCLIPath() != "" || s.ClaudeCLIIgnoreEnv() || hooks.Load() != 0 {
		t.Fatalf("after failed writes: %q %v, %d hooks", s.ClaudeCLIPath(), s.ClaudeCLIIgnoreEnv(), hooks.Load())
	}
}
