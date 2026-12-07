// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

// Independent review (2026-12-01, task/p4-tier): runs the review's DOM
// checks of the "快速回应" switch and the Daybreak / Mythos questions, the
// front end's risk rule against model.ModelRisk, and the two node checks the
// change added (fast_response_test.mjs, model_risk_test.mjs), which no Go
// test of web/ starts.

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"lectureflow/internal/model"
)

func reviewNode(t *testing.T) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is not installed")
	}
	return node
}

func reviewWebURL(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	return "file:///" + strings.TrimPrefix(filepath.ToSlash(dir), "/") + "/"
}

func TestReviewTierRiskUI(t *testing.T) {
	out, err := runNode(t, reviewNode(t), "review_tier_risk_ui_test.mjs", reviewWebURL(t))
	t.Logf("%s", out)
	if err != nil || !strings.Contains(string(out), "review tier/risk UI checks: ok") {
		t.Fatalf("review_tier_risk_ui_test.mjs: %v", err)
	}
}

func TestReviewModelRiskSameAsGo(t *testing.T) {
	ids := []string{"gpt-6-luna", "claude-opus-5-5", "someday-model", "mythology-1", "day-break", "myth", "my-thos",
		"daybreak", "DAYBREAK", "gpt-DayBreak-blue", "gpt-daybreak-blue-latest", "anthropic/claude-mythos-5-2",
		"claude-MYTHOS-5-2", "mythos", "claude-fable-1", "DAYBREAK", "mythoſ", "ｍｙｔｈｏｓ",
		"İmythos", "gpt-6.2-sol", "", " daybreak ", "openai/gpt-daybreak:free"}
	specs := []string{"", "cyber", "CYBER", "Cyber", " cyber", "cyber ", "cybersecurity", "coding", "ｃｙｂｅｒ", "cybеr"}
	var cases [][2]string
	for _, id := range ids {
		cases = append(cases, [2]string{id, ""})
	}
	for _, s := range specs {
		cases = append(cases, [2]string{"gpt-6.2-sol", s})
	}
	in, _ := json.Marshal(cases)
	stdout, stderr, err := runNodeIO(t, reviewNode(t), "review_model_risk_parity_test.mjs", in)
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	var got struct {
		Out []struct {
			Risk      string `json:"risk"`
			InCatalog string `json:"inCatalog"`
		} `json:"out"`
		Sorted []string `json:"sorted"`
		First  string   `json:"first"`
	}
	if err := json.Unmarshal(stdout, &got); err != nil || len(got.Out) != len(cases) {
		t.Fatalf("%v: %s", err, stdout)
	}
	var catalog []model.CatalogModel
	var all []string
	for i, c := range cases {
		want := model.ModelRisk(c[0], c[1])
		catalog = append(catalog, model.CatalogModel{ID: c[0], ModelSpecialty: c[1]})
		all = append(all, c[0])
		if got.Out[i].Risk != want {
			t.Errorf("%q %q: js %q, go %q", c[0], c[1], got.Out[i].Risk, want)
		}
		t.Logf("%-32q %-16q -> go %q js %q", c[0], c[1], want, got.Out[i].Risk)
	}
	// sorting and the first ordinary model: the same answer from both sides
	// (the catalog holds one entry per id; later duplicates of an id are
	// the specialty cases of gpt-6.2-sol, so compare on the unique ids)
	var uniq []string
	var ucat []model.CatalogModel
	for i, id := range all {
		if !slices.Contains(uniq, id) {
			uniq = append(uniq, id)
			ucat = append(ucat, catalog[i])
		}
	}
	goSorted := append([]string(nil), uniq...)
	model.SortRiskModels(goSorted, ucat)
	jsSorted := []string{}
	for _, id := range got.Sorted {
		if !slices.Contains(jsSorted, id) {
			jsSorted = append(jsSorted, id)
		}
	}
	t.Logf("go sorted %q\njs sorted %q", goSorted, jsSorted)
	if strings.Join(goSorted, "|") != strings.Join(jsSorted, "|") {
		t.Errorf("sorted differently:\ngo %q\njs %q", goSorted, jsSorted)
	}
	if goFirst := model.FirstOrdinaryCatalogModel(uniq, ucat); goFirst != got.First {
		t.Errorf("first ordinary: go %q js %q", goFirst, got.First)
	}
}

// The two checks the change added under testdata/ are not started by any Go
// test of web/; run here they pass or fail as written.
func TestReviewOrphanTierChecks(t *testing.T) {
	for _, f := range []string{"fast_response_test.mjs", "model_risk_test.mjs"} {
		out, err := runNode(t, reviewNode(t), f)
		if err != nil {
			t.Errorf("%s: %v\n%s", f, err, out)
		}
	}
}

func TestPresetRiskSelectionWired(t *testing.T) {
	src := readWeb(t, "onboarding_providers.js")
	if n := strings.Count(src, "safePresetModel("); n != 2 {
		t.Fatalf("preset preview and onboarding apply must both use the risk-safe choice; found %d calls", n)
	}
}
