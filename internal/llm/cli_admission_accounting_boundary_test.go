// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"lectureflow/internal/claudecli"
	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
)

type admissionBoundarySlot struct {
	atGrant         func()
	taken, released int
}

func (p *admissionBoundarySlot) Acquire(context.Context, string) (func(), error) {
	p.taken++
	if p.taken != 1 {
		return nil, errors.New("second fixture slot")
	}
	p.atGrant()
	return func() { p.released++ }, nil
}

// Exercise the wired post-slot decision without launching anything (not even
// a fake CLI). The final creator is a count-only stand-in; it has no
// access to the real creator. Hooks, the real local ledger and its calibration are separate.
func TestCLIAdmissionIntentAndLocalLedger(t *testing.T) {
	testCLIAdmission(t, true)
}

func TestCLIAdmissionAfterSlot(t *testing.T) { testCLIAdmission(t, false) }

func testCLIAdmission(t *testing.T, ledger bool) {
	t.Helper()
	for _, tc := range []struct {
		name          string
		slots, intent int
	}{
		{"unchanged", 1, 1}, {"expired_before_grant", 0, 0},
		{"expires_at_grant", 1, 0}, {"cache_ttl_at_grant", 1, 0},
		{"settings_forgotten", 1, 0}, {"observation_replaced", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ANTHROPIC_API_KEY", "fixture-ignored")
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			st, err := db.Open(filepath.Join(t.TempDir(), "usage.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			set := settings.New(st, nil) // no legacy credential import
			if err := set.Load(ctx); err != nil {
				t.Fatal(err)
			}
			name, typ := "fixture", model.ProviderClaudeCLI
			p, err := set.CreateProvider(ctx, settings.ProviderInput{Name: &name, Type: &typ})
			if err != nil {
				t.Fatal(err)
			}
			tg := target{providerID: p.ID, providerName: name, model: "fixture"}
			counts := func() (int, int64) {
				t.Helper()
				rows, err := st.ListUsageDaily(ctx, "")
				if err != nil {
					t.Fatal(err)
				}
				var rowCount int
				var n int64
				for _, r := range rows {
					if r.ProviderID == p.ID {
						rowCount++
						n += r.Requests
					}
				}
				return rowCount, n
			}
			if rows, n := counts(); rows != 0 || n != 0 {
				t.Fatal("fixture ledger is not empty")
			}
			now := time.Unix(1_800_000_000, 0).UTC()
			expires := now.Add(2 * CLIStatusTTL)
			switch tc.name {
			case "expired_before_grant":
				expires = now
			case "expires_at_grant":
				expires = now.Add(time.Second)
			}
			path := filepath.Join(t.TempDir(), "not-a-program.exe")
			if err := os.WriteFile(path, nil, 0o700); err != nil {
				t.Fatal(err)
			}
			// The wire keeps its observation under the path claudecli.Locate
			// answers, links resolved (macOS names its temporary directory
			// through one); under another spelling the observation below
			// would be forgotten before the slot.
			path = realPath(path)
			key := cliStatusKey(path, true)
			factoryCalls := 0
			stopAtCreator := &claudecli.Error{Kind: claudecli.KindStartFailed, Detail: "local count only"}
			s := &cliRuntimeState{createProcess: func() error { factoryCalls++; return stopAtCreator }, resolvedPath: path, rt: CLIRuntime{WorkDir: t.TempDir(), TempDir: t.TempDir(),
				PathOverride: func() string { return path }, IgnoreEnvAPIKey: func(string) bool { return true }},
				status: map[string]cliStatusEntry{key: {at: now, login: &cliLogin{key: key}, status: claudecli.Status{AuthMethod: "claude.ai", LoggedIn: true, Subscription: true, LoginExpiresAt: &expires}}}}
			oldState, oldNow := cliRT, cliNow
			cliRT, cliNow = s, func() time.Time { return now }
			defer func() { cliRT, cliNow = oldState, oldNow }()
			slot := &admissionBoundarySlot{atGrant: func() {
				switch tc.name {
				case "expires_at_grant":
					now = expires
				case "cache_ttl_at_grant":
					now = now.Add(CLIStatusTTL)
				case "settings_forgotten":
					ForgetCLIStatus()
				case "observation_replaced":
					s.status[key] = cliStatusEntry{at: now, login: &cliLogin{key: key}}
				}
			}}
			c := &HTTPClient{pool: slot}
			c.SetSubscriptionRecorder(poolRecorder{sched.NewPoolWithSettings(st, set, sched.PoolOptions{})})
			sent := 0
			events := &sched.StatsRecorder{}
			callCtx := sched.WithStatsSink(WithSentHook(ctx, func() { sent++ }), events)
			_, err = c.completeCLI(callCtx, tg, model.RoleSummary, "fixture system", "fixture user", false)
			if ctx.Err() != nil || err == nil {
				t.Fatal("expected an uncancelled local refusal")
			}
			starts, ends := 0, 0
			for _, ev := range events.Events {
				switch ev.Phase {
				case sched.RequestStart:
					starts++
				case sched.RequestEnd:
					ends++
				}
			}
			if factoryCalls > 0 && !isCode(err, CodeCLICrashed) {
				t.Fatal("the count-only creator did not end the attempt")
			}
			t.Logf("final creator calls=%d (no processes)", factoryCalls)
			rows, recorded := counts()
			t.Logf("slots=%d/%d sent=%d start=%d end=%d local_usage_rows=%d local_usage_requests=%d", slot.taken, slot.released, sent, starts, ends, rows, recorded)
			if factoryCalls != tc.intent || slot.taken != tc.slots || slot.released != tc.slots || sent != tc.intent || starts != tc.intent || ends != tc.intent || rows != 0 || recorded != 0 {
				t.Errorf("want slots=%d/%d sent/start/end=%d and no inference accounting", tc.slots, tc.slots, tc.intent)
			}
			if !ledger {
				return
			}
			// Independent positive control on the very same recorder and DB,
			// after the observation above. No inference made this response.
			c.recordCLIUsage(ctx, tg, model.RoleSummary, cliAttemptOutcome{start: now, resp: claudecli.Response{Usage: claudecli.Usage{Present: true, InputTokens: 2, OutputTokens: 3}}})
			calRows, calRequests := counts()
			t.Logf("synthetic completion: local_usage_rows=%d request_delta=%d", calRows, calRequests-recorded)
			if calRows != 1 || calRequests != recorded+1 {
				t.Error("independent ledger calibration did not write one request")
			}
		})
	}
}
