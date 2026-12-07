// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/resources"
	"lectureflow/internal/subauth"
)

// Only display records and passive observations are used. Neither fixture has
// a credential, an active usage source, a login operation or billing activity.
func TestAccountUsageViewsAfterLocalSignOut(t *testing.T) {
	cache := planusage.New(planusage.Options{})
	t.Cleanup(cache.Close)
	accounts := newFakeSubs()
	e := newSubEnv(t, accounts, func(s *Server) { s.usage = cache })
	v := e.codexProvider("local profile")
	p, _ := e.set.Provider(v.ID)
	panel := resources.New(resources.Deps{Providers: func() []model.Provider { return []model.Provider{p} }, PlanUsage: cache.Get,
		HasNVIDIA: func(context.Context) (bool, error) { return false, nil }, SystemStats: func() resources.System { return resources.System{} }})
	t.Cleanup(panel.Stop)
	e.srv.res = panel
	oldAt := time.Date(2030, 2, 3, 4, 5, 6, 0, time.UTC)
	newAt := oldAt.Add(48 * time.Hour)
	profile := func(name string, at time.Time) subauth.Account {
		return subauth.Account{ProviderID: p.ID, State: subauth.AuthSignedIn, Label: "label-" + name, Plan: "plan-" + name, Since: at, LoginBinding: "local-view-" + name}
	}
	oldAccount, newAccount := profile("amber", oldAt), profile("cedar", newAt)
	sample := func(name, balance, status string, at time.Time, used float64, span int64, unlimited bool) model.PlanUsage {
		reset := at.Add(4 * time.Hour)
		return model.PlanUsage{Available: true, Passive: true, Plan: "plan-" + name, FetchedAt: at, ManageURL: resources.ManageUsageURL(p.Type),
			Windows: []model.PlanWindow{{ID: "window-" + name, Label: "quota-" + name, Status: status, UsedPercent: &used, WindowSeconds: span, ResetsAt: &reset}},
			Credits: &model.PlanCredits{HasCredits: true, Unlimited: unlimited, Balance: balance}}
	}
	old := sample("amber", "1234.56", "allowed_warning", oldAt, 17.375, 18000, true)
	next := sample("cedar", "78.90", "allowed", newAt, 73.625, 604800, false)
	read := func(path string) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		e.srv.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("read-only view %s returned %d", path, w.Code)
		}
		return w.Body.Bytes()
	}
	check := func(stage string, a subauth.Account, u *model.PlanUsage, excludeOld bool) {
		t.Helper()
		accountRaw, resourcesRaw := read("/api/providers/"+p.ID+"/account"), read("/api/resources")
		var account ProviderAccountView
		var snapshot resources.Snapshot
		if err := json.Unmarshal(accountRaw, &account); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(resourcesRaw, &snapshot); err != nil {
			t.Fatal(err)
		}
		if len(snapshot.Providers) != 1 || snapshot.Providers[0].ID != p.ID {
			t.Fatalf("%s: missing resource row", stage)
		}
		row := snapshot.Providers[0]
		if row.Balance != nil || row.BalanceCurrency != nil {
			t.Fatalf("%s: subscription showed an API balance", stage)
		}
		if !reflect.DeepEqual(account.Auth, accountAuthView(a, model.TrackCodex)) {
			t.Fatalf("%s: auth display does not match current local profile", stage)
		}
		wantView := resources.PlanUsageOf(p)
		got, ok := cache.Get(p.ID)
		if u != nil {
			wantView = resources.PlanUsageView(*u)
			if !ok || !reflect.DeepEqual(got, *u) {
				t.Fatalf("%s: cache did not exclusively retain the new sample", stage)
			}
		} else if ok {
			t.Fatalf("%s: unexpected cached sample", stage)
		}
		if !reflect.DeepEqual(account.PlanUsage, wantView) || !reflect.DeepEqual(row.PlanUsage, wantView) {
			t.Fatalf("%s: account or resource usage contains unexpected fields", stage)
		}
		if excludeOld {
			cacheRaw, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			for _, raw := range [][]byte{accountRaw, resourcesRaw, cacheRaw} {
				for _, marker := range []string{oldAccount.Label, oldAccount.Plan, oldAccount.LoginBinding, old.Windows[0].ID, old.Windows[0].Label, old.Windows[0].Status, old.Credits.Balance, "17.375", oldAt.Format(time.RFC3339), old.Windows[0].ResetsAt.Format(time.RFC3339)} {
					if strings.Contains(string(raw), marker) {
						t.Fatalf("%s: former profile field remained visible", stage)
					}
				}
			}
		}
		t.Logf("%s: account/resources/cache agree; sample=%t", stage, u != nil)
	}
	first, second := make(chan struct{}), make(chan struct{})
	accounts.setAccount(oldAccount)
	cache.AdoptLogin(p.ID, first)
	oldReceiver := cache.BindNote(p.ID)
	oldReceiver(old)
	check("A visible control", oldAccount, &old, false)
	close(first)
	cache.Forget(p.ID)
	signedOut := subauth.Account{ProviderID: p.ID, State: subauth.AuthNone}
	accounts.setAccount(signedOut)
	check("signed out", signedOut, nil, true)
	accounts.setAccount(newAccount)
	cache.AdoptLogin(p.ID, second)
	oldReceiver(old)
	cache.AdoptLogin(p.ID, first)
	check("B before first sample", newAccount, nil, true)
	cache.BindNote(p.ID)(next)
	oldReceiver(old)
	cache.AdoptLogin(p.ID, first)
	check("B after sample and late notices", newAccount, &next, true)
}
