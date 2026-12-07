// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package settings

import (
	"context"
	"testing"

	"lectureflow/internal/model"
)

func TestFastResponseRoleValidationAndSnapshot(t *testing.T) {
	s, _ := newService(t)
	ack(t, s, model.ProviderCodexCompat)
	codex := createSub(t, s, "Codex", model.ProviderCodexCompat)
	plan := createSub(t, s, "Plan", model.ProviderChatGPTPlan)
	fast := &[]model.ServiceTier{{ID: "priority", Name: "Fast", Description: "1.5x speed"}}
	empty := &[]model.ServiceTier{}
	if err := s.SetProbedModels(bg(), codex.ID, model.ProbedModels{Models: []string{"fast", "empty", "old", "other"}, Catalog: []model.CatalogModel{{ID: "fast", ServiceTiers: fast}, {ID: "empty", ServiceTiers: empty}, {ID: "old"}, {ID: "other", ServiceTiers: &[]model.ServiceTier{{ID: "ultrafast"}}}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetProbedModels(bg(), plan.ID, model.ProbedModels{Models: []string{"fast"}, Catalog: []model.CatalogModel{{ID: "fast", ServiceTiers: fast}}}); err != nil {
		t.Fatal(err)
	}
	s.SetCredentialChecker(model.AuthOAuthCodex, func(context.Context, model.Provider) bool { return true })
	s.SetCredentialChecker(model.AuthOAuthSIWC, func(context.Context, model.Provider) bool { return true })
	for _, tc := range []struct {
		p    model.Provider
		name string
	}{{codex, "empty"}, {codex, "old"}, {codex, "other"}, {codex, "manual"}} {
		if err := s.SetRole(bg(), model.RoleRepair, tc.p.ID, tc.name, model.RoleParams{FastResponse: true}); !hasCode(err, CodeFastResponseUnsupported, map[string]any{"model": tc.name}) {
			t.Errorf("%s/%s: %v", tc.p.Type, tc.name, err)
		}
		if _, err := s.ManualSnapshot(model.StageRepair, ManualTarget{ProviderID: tc.p.ID, Model: tc.name, FastResponse: true}, ""); !hasCode(err, CodeFastResponseUnsupported, map[string]any{"model": tc.name}) {
			t.Errorf("manual %s/%s: %v", tc.p.Type, tc.name, err)
		}
	}
	if err := s.SetRole(bg(), model.RoleRepair, codex.ID, "fast", model.RoleParams{FastResponse: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRole(bg(), model.RoleRepair, plan.ID, "fast", model.RoleParams{FastResponse: true}); err != nil {
		t.Fatalf("official: %v", err)
	}
	if officialSnap, err := s.SnapshotTarget(model.RoleRepair); err != nil || !officialSnap.Params.FastResponse || officialSnap.ProviderID != plan.ID {
		t.Fatalf("official snapshot: %+v %v", officialSnap, err)
	}
	snap, err := s.SnapshotTarget(model.RoleRepair)
	if err != nil || !snap.Params.FastResponse {
		t.Fatalf("snapshot: %+v %v", snap, err)
	}
	if err := s.SetRole(bg(), model.RoleRepair, codex.ID, "empty", model.RoleParams{}); err != nil {
		t.Fatal(err)
	}
	snap, err = s.SnapshotTarget(model.RoleRepair)
	if err != nil || snap.Params.FastResponse {
		t.Fatalf("changed model: %+v %v", snap, err)
	}
}

func TestRiskModelSelectionRemainsAllowed(t *testing.T) {
	s, _ := newService(t)
	ack(t, s, model.ProviderCodexCompat)
	p := createSub(t, s, "Codex", model.ProviderCodexCompat)
	s.SetCredentialChecker(model.AuthOAuthCodex, func(context.Context, model.Provider) bool { return true })
	name := "gpt-daybreak-blue-latest"
	if err := s.SetProbedModels(bg(), p.ID, model.ProbedModels{Models: []string{name}, Catalog: []model.CatalogModel{{ID: name, ModelSpecialty: "cyber"}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRole(bg(), model.RoleRepair, p.ID, name, model.RoleParams{}); err != nil {
		t.Fatalf("risk is advisory: %v", err)
	}
	if _, err := s.ManualSnapshot(model.StageRepair, ManualTarget{ProviderID: p.ID, Model: name}, ""); err != nil {
		t.Fatalf("manual risk is advisory: %v", err)
	}
}
