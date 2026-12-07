// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

//go:build realclaude

package claudecli

// The PoC against a real, signed-in Claude Code (design note §8). Not built
// by default; it uses the subscription (a dozen or so very small requests)
// and is run by hand:
//
//	go test -tags realclaude -run TestRealClaude -count=1 -v -timeout 900s ./internal/claudecli/
//
// LFCLAUDE_PATH overrides where the CLI is (default: Locate); LFCLAUDE_MODEL
// is the model of the small requests (default "haiku"). It prints facts with
// t.Log: event types, shapes, token counts, timings. It never prints account
// fields (email, organization) and no content beyond the fixed test prompts
// and their one-word answers. It skips when no CLI is found or the CLI is
// not signed in with a subscription.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func realEnv(t *testing.T) (path, model string) {
	t.Helper()
	path, err := Locate(os.Getenv("LFCLAUDE_PATH"))
	if err != nil {
		t.Skipf("no Claude Code CLI: %v", err)
	}
	model = os.Getenv("LFCLAUDE_MODEL")
	if model == "" {
		model = "haiku"
	}
	return path, model
}

func realDirs(t *testing.T) (work, temp string) {
	t.Helper()
	dir := t.TempDir()
	work, temp = dir+string(os.PathSeparator)+"cwd", dir+string(os.PathSeparator)+"tmp"
	for _, d := range []string{work, temp} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return work, temp
}

// shapeLog collects what the stream looked like (types, keys), never content.
type shapeLog struct {
	mu     sync.Mutex
	counts map[string]int
	lines  []string
}

func (s *shapeLog) observe(typ, sub string, line []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.counts == nil {
		s.counts = map[string]int{}
	}
	key := typ
	if sub != "" {
		key += "/" + sub
	}
	s.counts[key]++
	var m map[string]json.RawMessage
	if json.Unmarshal(line, &m) != nil {
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	switch key {
	case "system/init":
		pick := func(k string) string { return string(m[k]) }
		count := func(k string) int {
			var a []json.RawMessage
			_ = json.Unmarshal(m[k], &a)
			return len(a)
		}
		s.lines = append(s.lines, fmt.Sprintf("init: tools=%s mcp_servers=%s apiKeySource=%s model=%s version=%s agents=%d plugins=%d skills=%d slash_commands=%d memory_paths_present=%v keys=%v",
			pick("tools"), pick("mcp_servers"), pick("apiKeySource"), pick("model"), pick("claude_code_version"),
			count("agents"), count("plugins"), count("skills"), count("slash_commands"), m["memory_paths"] != nil, keys))
	case "rate_limit_event":
		s.lines = append(s.lines, "rate_limit_event: "+string(line)) // holds no content
	case "result":
		s.lines = append(s.lines, fmt.Sprintf("result keys=%v usage=%s modelUsage=%s terminal_reason=%s is_error=%s num_turns=%s",
			keys, m["usage"], m["modelUsage"], m["terminal_reason"], m["is_error"], m["num_turns"]))
	case "system/api_retry":
		s.lines = append(s.lines, fmt.Sprintf("api_retry keys=%v error_status=%s", keys, m["error_status"]))
	}
}

func (s *shapeLog) report(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	t.Logf("event counts: %v", s.counts)
	for _, l := range s.lines {
		t.Log(l)
	}
}

func realRun(t *testing.T, r Request) (Response, error, time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	start := time.Now()
	resp, err := Run(ctx, r)
	return resp, err, time.Since(start)
}

func logResp(t *testing.T, name string, resp Response, err error, d time.Duration) {
	t.Helper()
	if err != nil {
		t.Logf("%s: error after %s: %v (kind %s)", name, d.Round(time.Millisecond), err, KindOf(err))
		return
	}
	cost := "none"
	if resp.ReportedCostUSD != nil {
		cost = fmt.Sprint(*resp.ReportedCostUSD)
	}
	text := resp.Text
	if len(text) > 60 {
		text = text[:60] + "…"
	}
	t.Logf("%s: %s, model %s, turns %d, stop %s, usage %+v, reported cost %s, retries %d, peak memory %d MiB, structured %v, text %q",
		name, d.Round(time.Millisecond), resp.Model, resp.NumTurns, resp.StopReason, resp.Usage, cost, resp.APIRetries,
		resp.peakMemory>>20, resp.Structured != nil, text)
	if resp.Limits != nil {
		t.Logf("%s: limits %+v", name, *resp.Limits)
	}
}

func TestRealClaude(t *testing.T) {
	path, model := realEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	v, err := Version(ctx, path)
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	t.Logf("CLI version %s (minimum %s): %v", v, MinVersion, CheckVersion(v))
	if names := BillingVarsIn(os.Environ()); len(names) > 0 {
		t.Logf("billing / routing variables in this environment (every Run refuses to start): %v", names)
	}

	// §8 item 6: the auth status fields (key names; values only for the
	// non-account ones).
	out, _, code, err := probe(ctx, path, nil, "auth", "status")
	if err != nil {
		t.Fatalf("auth status: %v", err)
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(out, &raw) == nil {
		keys := make([]string, 0, len(raw))
		for k := range raw {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		safe := map[string]bool{"loggedIn": true, "authMethod": true, "apiProvider": true, "apiKeySource": true,
			"loginExpiresAt": true, "subscriptionType": true, "planTier": true, "storedClaudeAiLogin": true}
		var shown []string
		for _, k := range keys {
			if safe[k] {
				shown = append(shown, k+"="+string(raw[k]))
			} else {
				shown = append(shown, k+"=<not shown>")
			}
		}
		t.Logf("auth status (exit %d): %s", code, strings.Join(shown, " "))
	}
	st, err := AuthStatus(ctx, path, nil)
	if err != nil {
		t.Fatalf("AuthStatus: %v", err)
	}
	t.Logf("Status: logged in %v, method %s, provider %s, subscription %v (%s), expires %v",
		st.LoggedIn, st.AuthMethod, st.APIProvider, st.Subscription, st.SubscriptionType, st.LoginExpiresAt)
	if !st.Subscription {
		t.Skip("the CLI is not signed in with a subscription")
	}

	base := func() Request {
		work, temp := realDirs(t)
		return Request{Path: path, Model: model, System: "Reply with the single word pong.", User: "ping",
			Timeout: 3 * time.Minute, IdleTimeout: 90 * time.Second, WorkDir: work, TempDir: temp}
	}

	// §8 items 1, 2, 5, 7: a minimal request, its fixed overhead, the events.
	t.Run("1-minimal", func(t *testing.T) {
		var shapes shapeLog
		r := base()
		r.observe = shapes.observe
		resp, err, d := realRun(t, r)
		logResp(t, "minimal", resp, err, d)
		shapes.report(t)
	})

	// §8 item 3: the same long system prompt twice (a cache hit on the second).
	t.Run("3-cache", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("You are a translation engine. Use the glossary below.\n")
		for i := 1; i <= 400; i++ {
			fmt.Fprintf(&b, "%04d. term-%d -> 译名-%d; keep this mapping exactly.\n", i, i, i)
		}
		b.WriteString("Always answer with the single word ok.")
		for i := 1; i <= 2; i++ {
			r := base()
			r.System, r.User = b.String(), fmt.Sprint("request ", i)
			resp, err, d := realRun(t, r)
			logResp(t, fmt.Sprint("cache run ", i), resp, err, d)
		}
	})

	// §8 item 4: --json-schema with --max-turns 1, 2, 3 against "JSON only".
	t.Run("4-schema", func(t *testing.T) {
		schema := json.RawMessage(`{"type":"object","properties":{"zh":{"type":"string"}},"required":["zh"],"additionalProperties":false}`)
		for _, turns := range []int{1, 2, 3} {
			r := base()
			r.System, r.User, r.Schema, r.MaxTurns = "Translate the user text to Chinese.", "The lecture starts at nine.", schema, turns
			resp, err, d := realRun(t, r)
			logResp(t, fmt.Sprint("schema, max turns ", turns), resp, err, d)
		}
		r := base()
		r.System, r.User = `Translate the user text to Chinese. Respond with JSON only: {"zh": "<translation>"}`, "The lecture starts at nine."
		resp, err, d := realRun(t, r)
		logResp(t, "JSON only, no schema", resp, err, d)
	})

	// §8 item 7: a system prompt of tens of thousands of characters, through
	// the file.
	t.Run("7-long-system-prompt", func(t *testing.T) {
		r := base()
		r.System = strings.Repeat("Glossary line: term -> 术语; keep it exactly.\n", 1000) + "Always answer with the single word ok."
		t.Logf("system prompt: %d bytes", len(r.System))
		resp, err, d := realRun(t, r)
		logResp(t, "long system prompt", resp, err, d)
	})

	// Effort, an alias resolved to a full ID.
	t.Run("effort", func(t *testing.T) {
		r := base()
		r.Model, r.Effort = "sonnet", "low"
		resp, err, d := realRun(t, r)
		logResp(t, "sonnet, effort low", resp, err, d)
	})

	// An unknown model name.
	t.Run("bad-model", func(t *testing.T) {
		r := base()
		r.Model = "claude-not-a-model-0"
		resp, err, d := realRun(t, r)
		logResp(t, "bad model", resp, err, d)
	})

	// §8 item 8: a cancellation mid-answer (whether the subscription counted
	// the request cannot be observed here; only how fast the run ended).
	t.Run("8-cancel", func(t *testing.T) {
		r := base()
		r.System, r.User = "Write a long essay.", "Write 2000 words about lecture transcription."
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		first := make(chan struct{})
		var once sync.Once
		r.OnFirstEvent = func() { once.Do(func() { close(first) }) }
		done := make(chan error, 1)
		go func() {
			_, err := Run(ctx, r)
			done <- err
		}()
		select {
		case <-first:
		case <-time.After(2 * time.Minute):
			t.Fatal("no first event")
		}
		time.Sleep(time.Second)
		start := time.Now()
		cancel()
		err := <-done
		t.Logf("cancel: Run returned %v after %s (the usage of a cancelled request is not observable)", err, time.Since(start).Round(time.Millisecond))
	})
}
