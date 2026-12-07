// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"lectureflow/internal/api"
	"lectureflow/internal/llm"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// The actual glossary_seed jobs, account API and scheduler run against the cmd
// package's fake CLI. The existing subscription harness also has a working fake
// API-key provider and a transport that rejects every unrecognised host.
type cliResumeE2E struct {
	*subE2E
	cli      *cmdFakeClaude
	provider model.Provider
}

func newCLIResumeE2E(t *testing.T) *cliResumeE2E {
	t.Helper()
	cli := useCmdFakeClaude(t)
	s := newSubE2E(t)
	if err := s.app.Settings.SetClaudeCLIPath(s.ctx, cli.exe); err != nil {
		t.Fatal(err)
	}
	p := addCLIProvider(t, s.app, "CLI for glossary", false)
	if err := s.app.Settings.SetRole(s.ctx, model.RoleGlossary, p.ID, "sonnet", model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.app.Close()
		// Existing API-key providers receive their ordinary startup diagnostic
		// (one user message "ping"). Every other POST, even a malformed one
		// that llmtest could not assign to a role, is a routing failure.
		hits, pings := s.fake.Hits(), s.fake.Count(llmtest.RolePing)
		if len(hits) != pings || len(s.resp.Hits()) != 0 || len(s.llmGuard.refused()) != 0 {
			t.Errorf("unexpected HTTP inference: API-key hits %v (%d pings), Responses hits %d, refused hosts %v", hits, pings, len(s.resp.Hits()), s.llmGuard.refused())
		}
	})
	return &cliResumeE2E{subE2E: s, cli: cli, provider: p}
}

func (s *cliResumeE2E) account(recheck bool) api.ProviderAccountView {
	s.t.Helper()
	var a api.ProviderAccountView
	base := "/api/providers/" + s.provider.ID
	if recheck {
		s.do(http.MethodPost, base+"/cli/recheck", nil, "", &a)
	} else {
		s.do(http.MethodGet, base+"/account", nil, "", &a)
	}
	return a
}

func (s *cliResumeE2E) resume() {
	s.t.Helper()
	if got := s.do(http.MethodPost, "/api/providers/"+s.provider.ID+"/resume", nil, "", nil); got != http.StatusNoContent {
		s.t.Fatalf("resume status %d", got)
	}
}

func (s *cliResumeE2E) runs() int {
	n := 0
	for _, kind := range s.cli.kinds() {
		if kind == "run" {
			n++
		}
	}
	return n
}

func (s *cliResumeE2E) expectRuns(want int) {
	s.t.Helper()
	if n := s.runs(); n != want {
		s.t.Fatalf("fake CLI inference calls = %d, want %d", n, want)
	}
}

func (s *cliResumeE2E) replay(name string) {
	s.t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "internal", "claudecli", "testdata", "scripts", name))
	if err != nil {
		s.t.Fatal(err)
	}
	s.cli.script("run", string(b))
}

const cliResumeInit = `stdout {"type":"system","subtype":"init","tools":[],"mcp_servers":[],"model":"claude-sonnet-5-5","apiKeySource":"none","claude_code_version":"2.1.330"}` + "\n"

// A completed glossary request with an explicit billing observation. Omitting
// a reset time forces the overage pause to wait for a user's explicit recheck.
func (s *cliResumeE2E) answer(usingOverage bool) {
	s.cli.script("run", cliResumeInit+fmt.Sprintf(`stdout {"type":"rate_limit_event","rate_limit_info":{"status":"allowed","isUsingOverage":%t}}
stdout {"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","num_turns":1,"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5},"structured_output":%s}
exit 0
`, usingOverage, e2eSeedAnswer))
}

func (s *cliResumeE2E) expectDone(courses ...string) {
	s.t.Helper()
	for _, id := range courses {
		s.waitSeed(id, "glossary resumes", seedDone)
	}
	if w := s.account(false).Wait; w != nil {
		s.t.Fatalf("provider still held after completion: %+v", w)
	}
}

func TestClaudeCLIResumePlanLimitE2E(t *testing.T) {
	s := newCLIResumeE2E(t)
	s.replay("plan-weekly-limit.txt")
	first := s.course("Plan limit")
	st := s.waitSeed(first, "weekly limit", waitingFor(model.WaitPlanLimit))
	if st.ErrorInfo == nil || st.ErrorInfo.Code != llm.CodeCLIPlanLimit {
		t.Fatalf("weekly limit job error: %+v", st.ErrorInfo)
	}
	if w := s.account(false).Wait; w == nil || w.WaitingFor != model.WaitPlanLimit || w.Until != "" {
		t.Fatalf("weekly limit with no reported reset time: %+v", w)
	}
	second := s.course("Queued behind plan limit")
	s.waitSeed(second, "same provider held", waitingFor(model.WaitPlanLimit))
	s.expectRuns(1)

	// Both jobs are already queued. Give the scheduler time to attempt both
	// during a trial that returns a new reset time. Only one CLI run may start.
	reset := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	s.cli.script("run", cliResumeInit+fmt.Sprintf(`sleep 300ms
stdout {"type":"rate_limit_event","rate_limit_info":{"status":"rejected","rateLimitType":"five_hour","resetsAt":%d}}
stdout {"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error","api_error_status":429,"result":"Plan limit"}
exit 1
`, reset.Unix()))
	s.resume()
	wantWait := model.WaitPlanLimitUntil(reset)
	waitUntil(t, "one refused trial publishes its reset time", func() bool {
		w := s.account(false).Wait
		return w != nil && w.WaitingFor == wantWait && w.Until == reset.Format(time.RFC3339)
	})
	for _, id := range []string{first, second} {
		s.waitSeed(id, "held again after the trial", waitingFor(wantWait))
	}
	s.expectRuns(2)

	s.answer(false)
	s.resume()
	s.expectDone(first, second)
	s.expectRuns(4)
}

func TestClaudeCLIResumeOverageE2E(t *testing.T) {
	s := newCLIResumeE2E(t)
	s.answer(true)
	// The request that first reports overage already has an answer. Keep it
	// and hold subsequent work, even though the CLI is signed in.
	s.waitSeed(s.course("Overage observed"), "first answer retained", seedDone)
	waiting := []string{s.course("Paused A"), s.course("Paused B"), s.course("Paused C")}
	for _, id := range waiting {
		s.waitSeed(id, "paid overage", waitingFor(model.WaitPlanLimitOverage))
	}
	s.expectRuns(1)
	if w := s.account(false).Wait; w == nil || w.Detail != sched.DetailOverage || w.Until != "" {
		t.Fatalf("overage hold: %+v", w)
	}

	// No reset time has been reported. Ordinary retry cannot consume a paid
	// trial. A signed-in recheck can, but the first such trial still reports
	// overage, so exactly one of three pending courses can finish.
	s.resume()
	waitUntil(t, "ordinary retry returns to the overage hold", func() bool {
		w := s.account(false).Wait
		return w != nil && w.WaitingFor == model.WaitPlanLimitOverage
	})
	s.expectRuns(1)
	if a := s.account(true); a.Auth.State != api.AuthStateSignedIn {
		t.Fatalf("recheck: %s", a.Auth)
	}
	waitUntil(t, "one paid trial and two held courses", func() bool {
		done, held := 0, 0
		for _, id := range waiting {
			st := s.seed(id)
			if seedDone(st) {
				done++
			} else if waitingFor(model.WaitPlanLimitOverage)(st) {
				held++
			}
		}
		return done == 1 && held == 2
	})
	s.expectRuns(2)

	// One recheck and one answer on the subscription release both remaining
	// jobs without a second click. All four answers are recorded locally.
	s.answer(false)
	s.account(true)
	s.expectDone(waiting...)
	s.expectRuns(4)
	if u := s.usageRow(s.provider.ID); u.Requests != 4 || u.PromptTokens != 40 || u.CompletionTokens != 20 || u.EstimatedCost != 0 {
		t.Fatalf("recorded CLI usage: %+v", u)
	}
}

func TestClaudeCLIResumeAuthorizationE2E(t *testing.T) {
	s := newCLIResumeE2E(t)
	s.replay("auth-401.txt")
	first := s.course("Authorization expires")
	st := s.waitSeed(first, "CLI returned 401", waitingFor(model.WaitProviderAuth))
	if st.ErrorInfo == nil || st.ErrorInfo.Code != llm.CodeCLISignedOut || st.ErrorInfo.Params["expired"] != true {
		t.Fatalf("401 job error: %+v", st.ErrorInfo)
	}
	second := s.course("Queued behind sign-in")
	s.waitSeed(second, "provider needs sign-in", waitingFor(model.WaitProviderAuth))
	s.expectRuns(1)

	// A terminal may now report a valid API key. This is still unusable for
	// a CLI subscription, so recheck must leave both jobs parked.
	s.cli.script("auth", `stdout {"loggedIn":true,"authMethod":"api_key","apiProvider":"firstParty","apiKeySource":"ANTHROPIC_API_KEY"}`)
	a := s.account(true)
	if a.Auth.State != api.AuthStateWrongBilling || a.Auth.Error == nil || a.Auth.Error.Code != llm.CodeCLIWrongBilling || a.Wait == nil || a.Wait.WaitingFor != model.WaitProviderAuth {
		t.Fatalf("API-key recheck: auth %s, wait %+v", a.Auth, a.Wait)
	}
	s.expectRuns(1)

	s.cli.script("auth", cliAuthSignedIn)
	s.answer(false)
	if a := s.account(true); a.Auth.State != api.AuthStateSignedIn {
		t.Fatalf("subscription recheck: %s", a.Auth)
	}
	s.expectDone(first, second)
	s.expectRuns(3)
}
