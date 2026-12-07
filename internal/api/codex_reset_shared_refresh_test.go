// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/codexusage"
	"lectureflow/internal/db"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/resources"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
)

type rereadWindowStore struct {
	*planusage.Service
	expirations int
	reads       atomic.Int32
	afterExpire func()
	beforeReply func()
}

func (s *rereadWindowStore) ExpireCurrent(ctx context.Context, id string) bool {
	if !s.Service.ExpireCurrent(ctx, id) {
		return false
	}
	s.expirations++
	if s.afterExpire != nil {
		s.afterExpire()
	}
	return true
}

func localUsageWindow(seconds int64) model.PlanUsage {
	return model.PlanUsage{Available: true, Windows: []model.PlanWindow{{ID: "primary", WindowSeconds: seconds}}}
}

func (s *rereadWindowStore) Usage(context.Context) (model.PlanUsage, error) {
	s.reads.Add(1)
	if s.beforeReply != nil {
		s.beforeReply()
	}
	return localUsageWindow(33), nil
}

// Exercise only the local follow-up. Both generations belong to the same
// provider. The snapshots have different numeric windows so an unexpected
// cache write can be distinguished from a refused or discarded read.
func TestCodexRereadUsageStaysInStartingGeneration(t *testing.T) {
	p := model.Provider{ID: "local", Type: model.ProviderCodexCompat}
	for _, tc := range []struct {
		name      string
		wantReads int32
		wantFresh bool
		wantCache int64
	}{
		{"same_generation", 1, true, 33},
		{"changed_after_expire", 0, false, 22},
		{"changed_during_read", 1, false, 22},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &rereadWindowStore{}
			u.Service = planusage.New(planusage.Options{Sources: map[string]planusage.SourceFunc{
				model.AuthOAuthCodex: func(model.Provider) (planusage.Source, bool) { return u, true },
			}})
			t.Cleanup(u.Close)
			u.Note(p.ID, localUsageWindow(11))
			startG2 := func() {
				u.Reset(p.ID)
				u.Note(p.ID, localUsageWindow(22))
			}
			switch tc.name {
			case "changed_after_expire":
				u.afterExpire = startG2
			case "changed_during_read":
				u.beforeReply = startG2
			}
			s := &Server{usage: u}
			fresh := s.rereadUsage(u.Pin(t.Context(), p.ID), p)
			snapshot, ok := u.Get(p.ID)
			if !ok || !snapshot.Available || len(snapshot.Windows) != 1 {
				t.Fatal("expected a cached usage window for the local provider")
			}
			cached := snapshot.Windows[0].WindowSeconds
			if u.expirations != 1 || u.reads.Load() != tc.wantReads || fresh != tc.wantFresh || cached != tc.wantCache {
				t.Fatalf("expire=%d read=%d refreshed=%t cache=%d; want 1,%d,%t,%d", u.expirations, u.reads.Load(), fresh, cached, tc.wantReads, tc.wantFresh, tc.wantCache)
			}
		})
	}
}

// The outcome is a local value; this test never configures a credit client.
func TestRereadPlanLimitBelongsToStartingLogin(t *testing.T) {
	p := model.Provider{ID: "fixture", Type: model.ProviderCodexCompat}
	for _, change := range []bool{false, true} {
		t.Run(map[bool]string{false: "same_generation", true: "generation_ended"}[change], func(t *testing.T) {
			u := &rereadWindowStore{}
			u.Service = planusage.New(planusage.Options{Sources: map[string]planusage.SourceFunc{model.AuthOAuthCodex: func(model.Provider) (planusage.Source, bool) { return u, true }}})
			defer u.Close()
			u.Note(p.ID, localUsageWindow(11))
			ctx := u.Pin(t.Context(), p.ID)
			if change {
				u.Reset(p.ID)
				u.Note(p.ID, localUsageWindow(22))
			}
			resumes := 0
			s := &Server{usage: u}
			fresh := s.afterCreditUsage(ctx, p, codexusage.ConsumeReset, func(string) { resumes++ })
			want := 1
			if change {
				want = 0
			}
			if int(u.reads.Load()) != want || resumes != want || fresh == change {
				t.Fatalf("read=%d resume=%d fresh=%t; want %d,%d,%t", u.reads.Load(), resumes, fresh, want, want, !change)
			}
		})
	}
}

func TestCodexResetSharesCompletedAccountRefresh(t *testing.T) {
	store, err := db.Open(filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	set := settings.New(store, nil)
	name, kind := "Test Codex", model.ProviderCodexCompat
	if err := set.AckExperimental(t.Context(), kind, settings.ExperimentalTextVersion); err != nil {
		t.Fatal(err)
	}
	p, err := set.CreateProvider(t.Context(), settings.ProviderInput{Name: &name, Type: &kind})
	if err != nil {
		t.Fatal(err)
	}
	auth := newFakeSubs()
	auth.setAccount(subauth.Account{ProviderID: p.ID, State: subauth.AuthSignedIn})

	for _, tc := range []struct {
		name      string
		answer    llmtest.WhamAnswer
		refreshed bool
	}{
		{"upstream_503", llmtest.WhamAnswer{Status: http.StatusServiceUnavailable}, false},
		{"new_window", llmtest.WhamAnswer{Body: `{"rate_limit":{"primary_window":{"used_percent":3}}}`}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &testClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
			// Only the in-process transport; both endpoints use scripted answers.
			upstream := &llmtest.CodexServer{ResponsesServer: &llmtest.ResponsesServer{}}
			upstream.RequireAuth("Bearer " + codexTestToken)
			upstream.SetUsage(llmtest.WhamAnswer{Body: llmtest.DefaultCodexUsage})
			upstream.SetConsume(&llmtest.WhamAnswer{Body: `{"code":"reset"}`})
			// D51: the fake sign-in has one live login (reset credits need it).
			signIn := codexAuth{login: t.Context(), token: codexTestToken, account: codexTestAccount}
			client := codexusage.New(codexusage.Options{Auth: signIn, Now: clk.Now, Transport: upstream.Transport()})

			// Source lookup runs in the caller. Let the account handler complete its
			// query after the reset has expired the snapshot and before the reset's
			// Refresh checks the interval. Both requests use the real cache and client.
			var competingRequest func()
			usage := planusage.New(planusage.Options{Now: clk.Now, Sources: map[string]planusage.SourceFunc{
				model.AuthOAuthCodex: func(model.Provider) (planusage.Source, bool) {
					if run := competingRequest; run != nil {
						competingRequest = nil
						run()
					}
					return client, true
				},
			}})
			t.Cleanup(usage.Close)
			s := &Server{set: set, usage: usage, now: clk.Now, codex: func(model.Provider) *codexusage.Client { return client }}
			s.setupAuthBackends(Deps{Subs: auth})
			mux := http.NewServeMux()
			s.registerV3Routes(func(pattern string, h http.HandlerFunc) { mux.HandleFunc(pattern, h) })
			post := func(path, body string, out any) {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, "/api/providers/"+p.ID+path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					t.Fatalf("POST %s: HTTP %d, %s", path, w.Code, w.Body)
				}
				if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
					t.Fatalf("POST %s: %v, %s", path, err, w.Body)
				}
			}

			var before, competing ProviderAccountView
			post("/account/refresh", "", &before)
			old := before.PlanUsage
			if old == nil || !old.Available || old.Stale || len(old.Windows) != 2 || old.Windows[0].UsedPercent == nil || *old.Windows[0].UsedPercent != 12 {
				t.Fatalf("initial account usage: %+v", old)
			}
			clk.add(time.Second) // still inside ForceMinInterval
			upstream.SetUsage(tc.answer)
			competingRequest = func() { post("/account/refresh", "", &competing) }
			var reset struct {
				Code      string               `json:"code"`
				Usage     *resources.PlanUsage `json:"plan_usage"`
				Refreshed *bool                `json:"plan_usage_refreshed"`
			}
			post("/reset-credits/consume", `{"redeem_request_id":"a0a0a0a0-1111-4222-8333-444444444444"}`, &reset)
			hits := upstream.Hits()
			if len(hits) != 3 || !strings.HasSuffix(hits[0].Path, "/wham/usage") || !strings.HasSuffix(hits[1].Path, "/consume") || !strings.HasSuffix(hits[2].Path, "/wham/usage") {
				t.Fatalf("expected a seed query, a consume and one shared usage query; got %d requests", len(hits))
			}
			u := reset.Usage
			if reset.Code != codexusage.ConsumeReset || u == nil || !u.Available || !reflect.DeepEqual(u, competing.PlanUsage) {
				t.Fatalf("consume code %q, reset usage %+v, competing usage %+v", reset.Code, u, competing.PlanUsage)
			}
			if tc.refreshed {
				if u.Stale || u.Error != nil || u.FetchedAt != clk.Now().Format(time.RFC3339) || len(u.Windows) != 1 || u.Windows[0].UsedPercent == nil || *u.Windows[0].UsedPercent != 3 {
					t.Fatalf("expected the new window: %+v", u)
				}
			} else {
				want := *old
				want.Stale, want.Error = true, u.Error
				if u.Error == nil || u.Error.Code != codexusage.CodeTemporary || !reflect.DeepEqual(u, &want) {
					t.Fatalf("expected the old snapshot with the refresh error: %+v", u)
				}
			}
			if reset.Refreshed == nil {
				t.Fatal("reset response omitted plan_usage_refreshed")
			}
			if *reset.Refreshed != tc.refreshed {
				t.Errorf("HTTP 200: available=%t stale=%t used_percent=%g plan_usage_refreshed=%t, want refreshed=%t", u.Available, u.Stale, *u.Windows[0].UsedPercent, *reset.Refreshed, tc.refreshed)
			}
		})
	}
}
