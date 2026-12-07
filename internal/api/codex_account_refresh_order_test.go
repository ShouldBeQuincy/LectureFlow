// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/subauth"
)

// The same user signs in again with a different plan while an account view
// selects its quota source. The generation change discards the old refresh.
// A successful response must still pair the plan and windows of one sign-in.
func TestCodexAccountViewUsesOneLoginAcrossRefresh(t *testing.T) {
	for _, tt := range []struct{ method, suffix string }{{"GET", "/account"}, {"POST", "/account/refresh"}} {
		t.Run(tt.method, func(t *testing.T) {
			accounts := newFakeSubs()
			var changePlan func(model.Provider)
			store := planusage.New(planusage.Options{Sources: map[string]planusage.SourceFunc{
				model.AuthOAuthCodex: func(p model.Provider) (planusage.Source, bool) {
					if change := changePlan; change != nil {
						changePlan = nil
						change(p)
					}
					return nil, false
				},
			}})
			t.Cleanup(store.Close)
			e := newSubEnv(t, accounts, func(s *Server) { s.usage = store })
			provider := e.codexProvider("quota display")
			login := subauth.Account{ProviderID: provider.ID, State: subauth.AuthSignedIn, Label: "example", Plan: "plus"}
			accounts.setAccount(login)
			changePlan = func(p model.Provider) {
				login.Plan = "team"
				accounts.setAccount(login)
				store.Reset(p.ID)
				percent := 73.0
				store.Note(p.ID, model.PlanUsage{Available: true, Plan: "team", Windows: []model.PlanWindow{{ID: "primary", UsedPercent: &percent}}})
			}
			w := httptest.NewRecorder()
			e.srv.Handler().ServeHTTP(w, httptest.NewRequest(tt.method, "/api/providers/"+provider.ID+tt.suffix, nil))
			if changePlan != nil {
				t.Fatal("fixture never reached the account change")
			}
			if w.Code == http.StatusConflict {
				return // rejecting a view superseded by a new sign-in is coherent
			}
			var view ProviderAccountView
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &view) != nil {
				t.Fatalf("unexpected account response: HTTP %d", w.Code)
			}
			if u := view.PlanUsage; u != nil && u.Available && u.Plan != view.Auth.Plan {
				t.Fatalf("one HTTP 200 combined auth plan %q with quota plan %q", view.Auth.Plan, u.Plan)
			}
		})
	}
}

// Opening the account page has a four-second view budget. Resolving the
// active source can itself wait on account storage. Its work may continue,
// but a cancelled caller should be able to stop waiting for it.
func TestCodexQuotaCallerCanLeaveDuringSourceLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		s := planusage.New(planusage.Options{Sources: map[string]planusage.SourceFunc{
			model.AuthOAuthCodex: func(model.Provider) (planusage.Source, bool) {
				close(entered)
				select {
				case <-release:
				case <-time.After(10 * time.Second):
				}
				return nil, false
			},
		}})
		defer s.Close()
		ctx, cancel := context.WithTimeout(t.Context(), accountViewWait)
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, err := s.Refresh(ctx, model.Provider{ID: "fixture", Type: model.ProviderCodexCompat}, false)
			result <- err
		}()
		<-entered
		<-ctx.Done()
		synctest.Wait()
		select {
		case err := <-result:
			close(release)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected the caller's deadline, got %v", err)
			}
		default:
			close(release)
			err := <-result
			t.Fatalf("account deadline passed while Refresh was still waiting for source lookup; after release it returned %v", err)
		}
	})
}
