// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package settings

// oai-step5, review R104: S1 (no effort in other providers' snapshots), S2
// (the OAuth check inside a transaction), S3 (the notice text version), S4
// (an unconfirmed Experimental provider is unusable) and the warning about
// an invalid confirmation given once.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

// S1: a role row of an API-key provider that holds an effort (a build
// before oai-step5 stored any value, or the database was edited) resolves
// to exactly the snapshot of the same row without it; a per_model
// provider's role keeps its effort.
func TestEffortOnlyInPerModelSnapshots(t *testing.T) {
	s, st := newService(t)
	oa := create(t, s, "OA", model.ProviderOpenAI, "https://api.example.test/v1", fakeKey)
	an := create(t, s, "AN", model.ProviderAnthropic, "https://api.anthropic.com", fakeKey)
	put := func(role, pid, mdl, params string) {
		t.Helper()
		if err := st.UpsertRoleSetting(bg(), model.RoleSetting{Role: role, ProviderID: &pid, Model: &mdl, Params: params}); err != nil {
			t.Fatal(err)
		}
		if err := s.Load(bg()); err != nil {
			t.Fatal(err)
		}
	}
	type target func(string) (model.LLMSnapshot, error)
	snaps := func(role string) (string, string) {
		t.Helper()
		var out [2]string
		for i, f := range []target{s.SnapshotTarget, s.RoleTarget} {
			v, err := f(role)
			if err != nil {
				t.Fatal(err)
			}
			if v.Params.Effort != "" {
				t.Errorf("%s: effort %q in the snapshot", role, v.Params.Effort)
			}
			out[i] = model.MarshalSnapshot(v)
		}
		return out[0], out[1]
	}
	cases := []struct {
		role, pid, mdl, with, without string
	}{
		{model.RoleSummary, oa.ID, "deepseek-chat", `{"effort":"high"}`, `{}`},
		{model.RoleRepair, an.ID, "claude-sonnet-5-5", `{"effort":"low","thinking":"high"}`, `{"thinking":"high"}`},
		{model.RoleTranslate, an.ID, "claude-sonnet-5-5", `{"window":3,"effort":"max"}`, `{"window":3}`},
	}
	for _, tc := range cases { // the three lecture roles configured, for CurrentSnapshots
		put(tc.role, tc.pid, tc.mdl, tc.without)
	}
	for _, tc := range cases {
		put(tc.role, tc.pid, tc.mdl, tc.with)
		snapWith, targetWith := snaps(tc.role)
		cur, err := s.CurrentSnapshots()
		if err != nil {
			t.Fatal(err)
		}
		put(tc.role, tc.pid, tc.mdl, tc.without)
		snapWithout, targetWithout := snaps(tc.role)
		if snapWith != snapWithout || targetWith != targetWithout {
			t.Errorf("%s: with effort %s / %s, without %s / %s", tc.role, snapWith, targetWith, snapWithout, targetWithout)
		}
		if stage := stageOfRole(tc.role); stage != "" && strings.Contains(cur[stage], "effort") {
			t.Errorf("%s: CurrentSnapshots %s", tc.role, cur[stage])
		}
	}
	// a per_model provider keeps it
	ack(t, s, model.ProviderCodexCompat)
	codex := createSub(t, s, "Codex", model.ProviderCodexCompat)
	put(model.RoleSummary, codex.ID, "m-a", `{"effort":"high"}`)
	if v, err := s.SnapshotTarget(model.RoleSummary); err != nil || v.Params.Effort != "high" {
		t.Fatalf("codex snapshot %+v %v", v, err)
	}
}

// S2: CredentialReady called (wrongly) inside a transaction of the same
// store returns "not ready" within the OAuth check's timeout instead of
// waiting for the connection the transaction holds; it says why.
func TestCredentialReadyInTransactionGivesUp(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(lockedWriter{&buf, &mu}, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	s, st := newService(t)
	plan := createSub(t, s, "Plan", model.ProviderChatGPTPlan)
	putCredential(t, st, plan.ID, model.TrackSIWC, fakeOAuthSecret)
	if !s.CredentialReady(bg(), plan) {
		t.Fatal("control: not ready outside a transaction")
	}
	type result struct {
		ready   bool
		elapsed time.Duration
	}
	done := make(chan result, 1)
	go func() {
		start := time.Now()
		var ready bool
		_ = st.Tx(bg(), func(tx db.Store) error {
			ready = s.CredentialReady(bg(), plan)
			return nil
		})
		done <- result{ready, time.Since(start)}
	}()
	select {
	case r := <-done:
		if r.ready || r.elapsed < oauthCheckTimeout-500*time.Millisecond {
			t.Fatalf("in a transaction: ready %v after %v", r.ready, r.elapsed)
		}
	case <-time.After(oauthCheckTimeout + 10*time.Second):
		t.Fatal("CredentialReady inside a transaction did not return")
	}
	mu.Lock()
	out := buf.String()
	mu.Unlock()
	if !strings.Contains(out, "must not be called inside a database transaction") || strings.Contains(out, "tok_test_") {
		t.Fatalf("log:\n%s", out)
	}
	if !s.CredentialReady(bg(), plan) {
		t.Fatal("not ready afterwards")
	}
}

// S3: a stored confirmation counts only for the current notice text or a
// later one; ackCovers is that rule for any current version.
func TestAckCoversCurrentTextOnly(t *testing.T) {
	for _, tc := range []struct {
		stored, current int
		want            bool
	}{{1, 1, true}, {2, 1, true}, {1, 2, false}, {2, 3, false}, {3, 3, true}, {4, 3, true}} {
		if got := ackCovers(ExperimentalAck{TextVersion: tc.stored}, tc.current); got != tc.want {
			t.Errorf("stored %d, current %d: %v", tc.stored, tc.current, got)
		}
	}
	// below the current version: no confirmation, also through the service
	if ExperimentalTextVersion > 1 {
		s, st := newService(t)
		old := fmt.Sprintf(`{"at":"2026-11-23T10:00:00Z","text_version":%d}`, ExperimentalTextVersion-1)
		if err := st.SetKV(bg(), "experimental.codex_compat.ack", old); err != nil {
			t.Fatal(err)
		}
		if err := s.Load(bg()); err != nil {
			t.Fatal(err)
		}
		if ok, _ := s.ExperimentalAcked(model.ProviderCodexCompat); ok {
			t.Fatal("an older text's confirmation counts")
		}
	}
}

// S4: an Experimental provider without a confirmation here (it came with an
// imported database) cannot be used, changed, chosen or named, and no
// checker is asked for it; it can be deleted. Once confirmed, all as usual.
func TestUnconfirmedExperimentalProviderUnusable(t *testing.T) {
	s, st := newService(t)
	insert := func(name string) model.Provider {
		t.Helper()
		p := model.Provider{ID: db.NewID(), Name: name, Type: model.ProviderCodexCompat, MaxConcurrency: 4, RPM: 60,
			BalanceAPI: model.BalanceNone, CreatedAt: db.Now()}
		if err := st.InsertProvider(bg(), p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	imp := insert("Imported Codex")
	gone := insert("Imported Codex 2")
	putCredential(t, st, imp.ID, model.TrackCodex, fakeOAuthSecret2)
	pid, mdl := imp.ID, "m-a"
	if err := st.UpsertRoleSetting(bg(), model.RoleSetting{Role: model.RoleChapters, ProviderID: &pid, Model: &mdl, Params: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Load(bg()); err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	s.SetCredentialChecker(model.AuthOAuthCodex, func(ctx context.Context, p model.Provider) bool {
		asked.Add(1)
		return s.oauthCredentialStored(ctx, p)
	})
	notAcked := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, ErrInvalid) || !hasCode(err, CodeExperimentalNotAcked, nil) {
			t.Errorf("%s: %v", what, err)
		}
	}
	p, _ := s.Provider(imp.ID)
	if s.CredentialReady(bg(), p) || asked.Load() != 0 {
		t.Fatalf("ready %v, checker asked %d times", s.CredentialReady(bg(), p), asked.Load())
	}
	snap := model.MarshalSnapshot(model.LLMSnapshot{ProviderID: imp.ID, ProviderName: imp.Name, Model: "m-a"})
	if ok, info := s.SnapshotUsableInfo(model.StageRepair, snap); ok || info == nil || info.Code != CodeExperimentalNotAcked || info.Detail == "" {
		t.Fatalf("SnapshotUsableInfo %v %+v", ok, info)
	}
	_, err := s.UpdateProvider(bg(), imp.ID, ProviderInput{RPM: ip(10)})
	notAcked("update", err)
	_, err = s.UpdateProvider(bg(), imp.ID, ProviderInput{AllowPaidOverage: bp(true)})
	notAcked("allow_paid_overage", err)
	notAcked("set role", s.SetRole(bg(), model.RoleRepair, imp.ID, "m-a", model.RoleParams{}))
	_, err = s.ManualSnapshot(model.StageRepair, ManualTarget{ProviderID: imp.ID, Model: "m-a"}, "")
	notAcked("manual", err)
	if got, _ := st.GetProvider(bg(), imp.ID); got.RPM != 60 || got.AllowOverage {
		t.Fatalf("changed although refused: %+v", got)
	}
	if _, ok := s.Roles()[model.RoleRepair]; ok {
		t.Fatal("role written although refused")
	}
	if _, err := s.DeleteProvider(bg(), gone.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if asked.Load() != 0 {
		t.Fatalf("the checker was asked %d times", asked.Load())
	}

	ack(t, s, model.ProviderCodexCompat)
	if !s.CredentialReady(bg(), p) || asked.Load() != 1 {
		t.Fatalf("confirmed: ready %v, asked %d", s.CredentialReady(bg(), p), asked.Load())
	}
	if ok, info := s.SnapshotUsableInfo(model.StageRepair, snap); !ok || info != nil {
		t.Fatalf("confirmed: SnapshotUsableInfo %v %+v", ok, info)
	}
	if _, err := s.UpdateProvider(bg(), imp.ID, ProviderInput{RPM: ip(10), AllowPaidOverage: bp(true)}); !hasCode(err, CodeProviderFieldUnsupported, map[string]any{"field": "allow_paid_overage"}) {
		t.Fatalf("confirmed: unsupported overage: %v", err)
	}
	if u, err := s.UpdateProvider(bg(), imp.ID, ProviderInput{RPM: ip(10)}); err != nil || u.RPM != 10 || u.AllowOverage {
		t.Fatalf("confirmed: update %+v %v", u, err)
	}
	if err := s.SetRole(bg(), model.RoleRepair, imp.ID, "m-a", model.RoleParams{}); err != nil {
		t.Fatalf("confirmed: set role %v", err)
	}
	if _, err := s.ManualSnapshot(model.StageRepair, ManualTarget{ProviderID: imp.ID, Model: "m-a"}, ""); err != nil {
		t.Fatalf("confirmed: manual %v", err)
	}
}

// An invalid stored confirmation is warned about once, not at every Load;
// a different invalid value is warned about again.
func TestInvalidAckWarnedOnce(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(lockedWriter{&buf, &mu}, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return strings.Count(buf.String(), "risk confirmation is not valid")
	}
	s, st := newService(t)
	set := func(v string, loads int) {
		t.Helper()
		if err := st.SetKV(bg(), "experimental.codex_compat.ack", v); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < loads; i++ {
			if err := s.Load(bg()); err != nil {
				t.Fatal(err)
			}
		}
	}
	set("not json", 3)
	if n := count(); n != 1 {
		t.Fatalf("warnings after three loads: %d", n)
	}
	set(`{"at":"yesterday","text_version":1}`, 2)
	if n := count(); n != 2 {
		t.Fatalf("another invalid value: %d", n)
	}
	set(`{"at":"2026-11-23T10:00:00Z","text_version":1}`, 2)
	set("", 1)
	if n := count(); n != 2 {
		t.Fatalf("valid or none: %d", n)
	}
	set("not json", 1)
	if n := count(); n != 3 {
		t.Fatalf("invalid again after a valid one: %d", n)
	}
}
