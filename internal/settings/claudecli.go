// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package settings

// The settings of the Claude Code CLI provider type (model.ProviderClaudeCLI,
// ccli-step3; design note .claude/claude-cli-provider-design.md §3, §4 and
// §9 question 3) that are not one provider's: they belong to this computer.
//
//   - kv claude_cli.path: the CLI executable the user chose ("" or absent =
//     the CLI's own search: PATH, then the official install location). Plain
//     text, not a credential. Checked lightly only (ClaudeCLIPathError);
//     whether a CLI is there is the preflight's to say (internal/llm).
//   - kv claude_cli.ignore_env: "1" = the CLI processes LectureFlow starts
//     run without the environment's billing / routing variables
//     (ANTHROPIC_API_KEY and the like), so the subscription the CLI is signed
//     in with is used even though the environment names an API key. One
//     switch for every provider: the environment is the process's. Off by
//     default: such a variable then refuses the CLI with a message naming it.
//
// Both are this installation's: an import of another data directory keeps
// the current ones (internal/relocate; a path is machine-specific). Reads
// come from the cache Load fills and never touch the database. A successful
// write runs the OnChange hooks, like every other settings write; the
// application forgets the CLI's preflight results there (cmd/lectureflow:
// this package cannot import internal/llm).

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"lectureflow/internal/db"
	"lectureflow/internal/media"
	"lectureflow/internal/model"
)

// The kv keys of the two settings.
const (
	KVClaudeCLIPath      = "claude_cli.path"
	KVClaudeCLIIgnoreEnv = "claude_cli.ignore_env"
)

// MaxClaudeCLIPathLen bounds the stored CLI path, in bytes: far above any
// real install location, low enough to keep nonsense out.
const MaxClaudeCLIPathLen = 4096

// DefaultClaudeCLIMaxConcurrency is max_concurrency of a new provider whose
// wire starts one CLI process per request (model.WireCLIStream: about
// 450 MiB of memory each, design note §4 and §10) when the input names none.
// Its rpm is DefaultRPM, as for any other type.
const DefaultClaudeCLIMaxConcurrency = 2

// claudeCLISettings is the cache of the two kv rows.
type claudeCLISettings struct {
	path      string
	ignoreEnv bool
}

// loadClaudeCLI reads the two kv rows (Load). A stored path that
// ClaudeCLIPathError refuses (it was not written by SetClaudeCLIPath) is
// not used, with a warning: the CLI is then searched for as without one.
func loadClaudeCLI(ctx context.Context, st db.Store) (claudeCLISettings, error) {
	var c claudeCLISettings
	v, ok, err := st.GetKV(ctx, KVClaudeCLIPath)
	if err != nil {
		return c, err
	}
	if p := strings.TrimSpace(v); ok && p != "" {
		if ClaudeCLIPathError(p) != nil {
			slog.Warn("settings: the stored Claude Code CLI path is not valid; the CLI is searched for instead", "key", KVClaudeCLIPath)
		} else {
			c.path = filepath.Clean(p)
		}
	}
	v, ok, err = st.GetKV(ctx, KVClaudeCLIIgnoreEnv)
	if err != nil {
		return c, err
	}
	c.ignoreEnv = ok && kvOn(v)
	return c, nil
}

// kvOn reads a stored switch: "1" or "true" (any case) is on, anything else
// (absent, "", "0") off.
func kvOn(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true":
		return true
	}
	return false
}

// ClaudeCLIPath returns the CLI executable the user chose; "" = none (the
// CLI's own search). Cache only.
func (s *Service) ClaudeCLIPath() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cli.path
}

// ClaudeCLIIgnoreEnv reports whether the CLI processes run without the
// environment's billing / routing variables (default false). Cache only.
func (s *Service) ClaudeCLIIgnoreEnv() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cli.ignoreEnv
}

// ClaudeCLIPathError checks a CLI path the user typed (spaces around it
// already trimmed; "" is no path and not checked here): it must be
// absolute, at most MaxClaudeCLIPathLen bytes, without NUL, and on a drive
// of this computer — not a UNC, device or URL path (media.UnsafeStoredPath:
// checking such a path for a file already connects to another computer).
// Whether a file is there is not looked at. The error is ErrInvalid with a
// Chinese message; it has no code of its own yet (the API answers it as
// settings.message).
func ClaudeCLIPathError(p string) error {
	switch {
	case strings.ContainsRune(p, 0):
		return invalidMsg("Claude Code CLI 的路径含有无效字符")
	case len(p) > MaxClaudeCLIPathLen:
		return invalidMsg(fmt.Sprintf("Claude Code CLI 的路径太长（最多 %d 字节）", MaxClaudeCLIPathLen))
	case media.UnsafeStoredPath(p):
		return invalidMsg("Claude Code CLI 的路径必须是这台电脑上的文件，不能是网络路径或网址")
	case !filepath.IsAbs(p):
		return invalidMsg("Claude Code CLI 的路径必须是完整的绝对路径")
	}
	return nil
}

// SetClaudeCLIPath stores the CLI executable the user chose, cleaned
// (filepath.Clean); "" (after trimming spaces) removes the choice, and the
// CLI is searched for again. The path is checked by ClaudeCLIPathError
// only. On success the OnChange hooks run.
func (s *Service) SetClaudeCLIPath(ctx context.Context, path string) error {
	p := strings.TrimSpace(path)
	if p != "" {
		if err := ClaudeCLIPathError(p); err != nil {
			return err
		}
		p = filepath.Clean(p)
	}
	return s.setClaudeCLI(ctx, KVClaudeCLIPath, p, func(c *claudeCLISettings) { c.path = p })
}

// SetClaudeCLIIgnoreEnv switches whether the CLI processes run without the
// environment's billing / routing variables. On success the OnChange hooks
// run.
func (s *Service) SetClaudeCLIIgnoreEnv(ctx context.Context, on bool) error {
	v := "0"
	if on {
		v = "1"
	}
	return s.setClaudeCLI(ctx, KVClaudeCLIIgnoreEnv, v, func(c *claudeCLISettings) { c.ignoreEnv = on })
}

// setClaudeCLI writes one of the two kv rows and its cached value under
// wmu (as every write), then runs the OnChange hooks.
func (s *Service) setClaudeCLI(ctx context.Context, key, value string, apply func(*claudeCLISettings)) error {
	s.wmu.Lock()
	err := s.st.SetKV(ctx, key, value)
	if err == nil {
		s.mu.Lock()
		apply(&s.cli)
		s.mu.Unlock()
	}
	s.wmu.Unlock()
	if err != nil {
		return err
	}
	s.changed()
	return nil
}

// invalidError is an ErrInvalid whose text is a Chinese message alone and
// that has no code (the API answers it as settings.message).
type invalidError struct{ msg string }

func (e *invalidError) Error() string { return e.msg }
func (e *invalidError) Unwrap() error { return ErrInvalid }

func invalidMsg(msg string) error { return &invalidError{msg: msg} }

// claudeOnlyType reports whether every model of a provider of type ptype is
// a Claude model, whatever its name: a type of the Anthropic family that
// does not take an API key (the Claude Code CLI) runs Anthropic's own models
// only, and its usual model names are the CLI's aliases (fable, opus,
// sonnet, haiku), which do not say "claude". An API-key type of the family
// may be any Anthropic-compatible endpoint (Kimi, GLM, DeepSeek, …), so
// there the model's name decides (IsClaudeModel).
// web/provider_rules.js CLAUDE_ONLY_TYPES lists the same types.
func claudeOnlyType(ptype string) bool {
	caps := model.CapsFor(ptype)
	return caps.Family == model.FamilyAnthropic && caps.Auth != model.AuthAPIKey
}
