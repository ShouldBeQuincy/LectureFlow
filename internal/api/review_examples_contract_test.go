// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"lectureflow/internal/model"
)

// Review (2026-12-01, paid-overage capability gate): the regenerated
// examples (testdata/api/oai_examples.json, written by the mock) carry the
// real handler's capabilities type by type, and the real views carry
// allow_paid_overage exactly where the examples do.
func TestReviewExamplesMatchRealCapabilities(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "api", "oai_examples.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ex struct {
		ProviderTypes map[string]struct {
			Capabilities map[string]any `json:"capabilities"`
		} `json:"provider_types"`
		Providers map[string]map[string]json.RawMessage `json:"providers"`
	}
	if err := json.Unmarshal(raw, &ex); err != nil {
		t.Fatal(err)
	}
	e := newSubEnv(t, newFakeSubs())
	var real map[string]struct {
		Family       string         `json:"family"`
		Capabilities map[string]any `json:"capabilities"`
	}
	e.call("GET", "/api/provider-types", nil, http.StatusOK, &real)
	for _, typ := range model.ProviderTypes {
		got, want := real[typ].Capabilities, ex.ProviderTypes[typ].Capabilities
		if got == nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: real %v\nexample %v", typ, got, want)
		}
	}
	cx := e.codexProvider("Codex")
	var cli ProviderView
	e.call("POST", "/api/providers", map[string]any{"name": "Claude", "type": model.ProviderClaudeCLI}, http.StatusCreated, &cli)
	_, b := e.do("GET", "/api/providers", nil)
	seen := 0
	for _, o := range rawObjects(t, b) {
		var id string
		_ = json.Unmarshal(o["id"], &id)
		key := map[string]string{cx.ID: "codex", cli.ID: "claude_cli"}[id]
		if key == "" {
			continue
		}
		seen++
		exv := ex.Providers[key]
		_, realHas := o["allow_paid_overage"]
		_, exHas := exv["allow_paid_overage"]
		if realHas != exHas {
			t.Errorf("%s: allow_paid_overage in the real view %v, in the example %v", key, realHas, exHas)
		}
		var rc, ec map[string]any
		_ = json.Unmarshal(o["capabilities"], &rc)
		_ = json.Unmarshal(exv["capabilities"], &ec)
		if !reflect.DeepEqual(rc, ec) {
			t.Errorf("%s: capabilities real %v\nexample %v", key, rc, ec)
		}
	}
	if seen != 2 {
		t.Fatalf("views seen: %d", seen)
	}
}
