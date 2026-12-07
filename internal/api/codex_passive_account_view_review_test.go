// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/subauth"
)

// This fixture has a single synthetic account and an anonymous window.
func reviewSeedPassiveView(t *testing.T, ce *codexEnv) model.Provider {
	t.Helper()
	p, ok := ce.set.Provider(ce.p.ID)
	if !ok {
		t.Fatal("the synthetic provider is missing")
	}
	percent := 42.0
	ce.usage.Note(p.ID, model.PlanUsage{Available: true, Passive: true, FetchedAt: ce.clk.Now(), Windows: []model.PlanWindow{{ID: "primary", UsedPercent: &percent}}})
	return p
}

func TestG3ExpiredAccountViewHidesPassiveSnapshot(t *testing.T) {
	ce := newCodexEnv(t)
	p := reviewSeedPassiveView(t, ce)
	ce.fake.setAccount(subauth.Account{ProviderID: p.ID, State: subauth.AuthExpired})
	auth := ce.srv.authView(t.Context(), p)
	view := ce.srv.accountViewOf(t.Context(), p, auth)
	if view.Auth.State != AuthStateExpired {
		t.Fatal("the fixture did not produce an expired auth view")
	}
	if u := view.PlanUsage; u != nil && u.Available {
		t.Fatal("an expired auth view advertises an available passive snapshot")
	}
}

type reviewCanceledUsageRead struct {
	PlanUsageService
	canceled bool
}

func (s *reviewCanceledUsageRead) Refresh(context.Context, model.Provider, bool) (model.PlanUsage, error) {
	s.canceled = true
	return model.PlanUsage{}, context.Canceled
}

type reviewCountAuthReads struct {
	AuthBackend
	usage       *reviewCanceledUsageRead
	revalidated bool
}

func (a *reviewCountAuthReads) AuthView(ctx context.Context, p model.Provider) ProviderAuthView {
	if a.usage.canceled {
		a.revalidated = true
	}
	return a.AuthBackend.AuthView(ctx, p)
}

func TestG3AccountViewRevalidatesCanceledUsageRead(t *testing.T) {
	ce := newCodexEnv(t)
	p := reviewSeedPassiveView(t, ce)
	usage := &reviewCanceledUsageRead{PlanUsageService: ce.usage}
	ce.srv.usage = usage
	auth := &reviewCountAuthReads{AuthBackend: ce.srv.authBackend(p), usage: usage}
	ce.srv.SetAuthBackend(p.Caps().Auth, auth)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, ce.path("/account"), nil)
	w := httptest.NewRecorder()
	ce.srv.Handler().ServeHTTP(w, r)
	if !usage.canceled {
		t.Fatal("the account read did not reach the invalidated lookup")
	}
	if w.Code == http.StatusConflict {
		return
	}
	var view ProviderAccountView
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &view) != nil {
		t.Fatalf("unexpected account response: HTTP %d", w.Code)
	}
	if u := view.PlanUsage; u != nil && u.Available && !auth.revalidated {
		t.Fatal("the account read used a snapshot after a canceled lookup without revalidating the auth view")
	}
}
