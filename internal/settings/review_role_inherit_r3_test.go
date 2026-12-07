// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package settings

// Independent review, round 3 (2026-12-01, task/p4-tier): the other place
// that copies one role's model into another without the user choosing it —
// the one-time import of a legacy config.toml writes the glossary role's
// provider and model into syllabus_format (helpers.go importLegacy). A
// Daybreak / Mythos model must not be chosen that way (TASK2 B.4).

import (
	"testing"

	"lectureflow/internal/model"
)

func TestReviewLegacyImportDoesNotCopyRiskModels(t *testing.T) {
	st := openStore(t)
	cfg := legacyConfig(t)
	g := cfg.LLM.Roles[model.RoleGlossary]
	g.Model = "claude-mythos-5-2"
	cfg.LLM.Roles[model.RoleGlossary] = g
	s := New(st, cfg)
	if imported, err := s.ImportLegacy(bg()); err != nil || !imported {
		t.Fatalf("import: %v %v", imported, err)
	}
	if err := s.Load(bg()); err != nil {
		t.Fatal(err)
	}
	for _, r := range s.Roles() {
		if r.Role == model.RoleSyllabusFormat && r.Model != nil && model.ModelRisk(*r.Model, "") != "" {
			t.Errorf("the legacy import copied the glossary role's %q into syllabus_format", *r.Model)
		}
	}
}
