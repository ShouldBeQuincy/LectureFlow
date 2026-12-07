// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"lectureflow/internal/llm/llmtest"
)

// The model catalog of the Responses adapter (responses_models.go).

func TestResponsesModelsOfficialShape(t *testing.T) {
	ms, skipped, err := parseResponsesModels([]byte(`{"models":[
		{"slug":"gpt-a","display_name":"GPT A","visibility":"list"},
		{"slug":"gpt-hidden","display_name":"Hidden","visibility":"hide"},
		{"slug":"gpt-none","display_name":"None","visibility":"none"},
		{"slug":"gpt-novis","display_name":"No visibility"},
		{"slug":"gpt-b","visibility":"list"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []responsesModel{{slug: "gpt-a", displayName: "GPT A", visibility: "list"}, {slug: "gpt-b", visibility: "list"}}
	// Entries that are merely not listed are not counted as skipped.
	if !reflect.DeepEqual(ms, want) || skipped != 0 {
		t.Errorf("got %+v, skipped %d", ms, skipped)
	}
}

// The second dialect's fields are read when present and leniently.
func TestResponsesModelsOptionalFields(t *testing.T) {
	ms, _, err := parseResponsesModels([]byte(`{"models":[
		{"slug":"gpt-6.2-x","display_name":"GPT-6.2-X","visibility":"list","priority":1,"default_reasoning_level":"low",
		 "supported_reasoning_levels":[{"effort":"low","description":"Fast"},{"effort":"medium"},{"effort":"low"},"high",{"effort":"bad level"},{"effort":7},null],
		 "context_window":500000,"upgrade":{"model":"y"},"service_tiers":[{"id":"priority"}],"model_messages":{"instructions_template":"…"}},
		{"slug":"gpt-wrong-types","display_name":42,"visibility":"list","priority":"1","default_reasoning_level":5,
		 "supported_reasoning_levels":"low","context_window":-3},
		{"slug":"gpt-empty-levels","visibility":"list","supported_reasoning_levels":[],"context_window":1.5},
		{"slug":"gpt-nulls","visibility":"list","priority":null,"context_window":null,"default_reasoning_level":null,"supported_reasoning_levels":null}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 4 {
		t.Fatalf("%+v", ms)
	}
	m := ms[0]
	if m.slug != "gpt-6.2-x" || m.displayName != "GPT-6.2-X" || m.priority == nil || *m.priority != 1 || m.defaultReasoning != "low" ||
		!reflect.DeepEqual(m.reasoningLevels, []string{"low", "medium", "high"}) || m.contextWindow != 500000 {
		t.Errorf("full: %+v", m)
	}
	if m := ms[1]; m.displayName != "" || m.priority != nil || m.defaultReasoning != "" || m.reasoningLevels != nil || m.contextWindow != 0 {
		t.Errorf("wrong types: %+v", m)
	}
	if m := ms[2]; m.reasoningLevels == nil || len(m.reasoningLevels) != 0 || m.contextWindow != 0 {
		t.Errorf("empty levels: %+v", m)
	}
	// null is not given, never 0.
	if m := ms[3]; m.priority != nil || m.contextWindow != 0 || m.defaultReasoning != "" || m.reasoningLevels != nil {
		t.Errorf("nulls: %+v", m)
	}
}

func TestResponsesModelsEntriesSkipped(t *testing.T) {
	ms, skipped, err := parseResponsesModels([]byte(`{"models":[
		"a string", null, 5, [],
		{"display_name":"no slug","visibility":"list"},
		{"slug":"","visibility":"list"},
		{"slug":"has space","visibility":"list"},
		{"slug":"ctl\u0007","visibility":"list"},
		{"slug":"non-ascii-é","visibility":"list"},
		{"slug":"a/b","visibility":"list"},
		{"slug":"a+b","visibility":"list"},
		{"slug":"q?x=1","visibility":"list"},
		{"slug":7,"visibility":"list"},
		{"slug":"` + strings.Repeat("x", 129) + `","visibility":"list"},
		{"slug":"ok","display_name":"` + "First \\u200b\\u0007 name " + strings.Repeat("长", 300) + `","visibility":"list"},
		{"slug":"ok","display_name":"Second","visibility":"list"},
		{"slug":"Gpt_6.2:latest-X","visibility":"list"},
		{"slug":"vis-type","visibility":["list"]}],"extra":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 2 || ms[0].slug != "ok" || !strings.HasPrefix(ms[0].displayName, "First  name 长") ||
		len([]rune(ms[0].displayName)) != maxDisplayName || ms[1].slug != "Gpt_6.2:latest-X" {
		t.Errorf("%+v", ms)
	}
	// 4 not objects, 10 without a valid slug, 1 repeat; the unlisted one is
	// not counted.
	if skipped != 15 {
		t.Errorf("skipped %d", skipped)
	}
}

func TestResponsesModelsBadCatalog(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":        `<html>SECRET</html>`,
		"array":           `[{"slug":"SECRET"}]`,
		"no models":       `{"data":[{"id":"SECRET"}]}`,
		"models object":   `{"models":{"slug":"SECRET"}}`,
		"models null":     `{"models":null}`,
		"models a string": `{"models":"SECRET"}`,
		"too many":        `{"models":[` + strings.Repeat(`{"slug":"SECRET","visibility":"list"},`, maxCatalogModels) + `{}]}`,
	} {
		ms, _, err := parseResponsesModels([]byte(body))
		if err == nil || ms != nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: %v %v", name, ms, err)
		}
	}
	// No listed model: an empty list, not an error.
	if ms, skipped, err := parseResponsesModels([]byte(`{"models":[]}`)); err != nil || ms == nil || len(ms) != 0 || skipped != 0 {
		t.Errorf("empty: %v %v", ms, err)
	}
}

// fetchModels against the fake endpoint, in process.
func TestResponsesFetchModels(t *testing.T) {
	srv := llmtest.NewResponses(t)
	hc := &http.Client{Transport: srv.Transport()}
	d := respDialect(responsesFields{})
	ms, skipped, err := d.fetchModels(context.Background(), hc)
	if err != nil || len(ms) != 1 || ms[0].slug != "gpt-test-list" || ms[0].displayName != "GPT Test" || skipped != 0 {
		t.Fatalf("%+v %d %v", ms, skipped, err)
	}
	srv.SetModels(http.StatusOK, `{"models":[{"slug":"bad slug","visibility":"list"},{"slug":"good","visibility":"list"}]}`)
	if ms, skipped, err := d.fetchModels(context.Background(), hc); err != nil || len(ms) != 1 || skipped != 1 {
		t.Errorf("skipped: %+v %d %v", ms, skipped, err)
	}
	srv.SetModels(http.StatusOK, `{"models":"SECRET"}`)
	if _, _, err := d.fetchModels(context.Background(), hc); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("bad catalog: %v", err)
	}
	srv.SetModels(http.StatusServiceUnavailable, `{"error":{"code":"subscription_sharing_usage_unavailable","message":"SECRET"}}`)
	_, _, err = d.fetchModels(context.Background(), hc)
	if re, ok := err.(*responsesError); !ok || re.f.class != respClassTransient || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("503: %v", err)
	}
	srv.SetModels(http.StatusOK, `{"models":[`+strings.Repeat(" ", maxCatalogBytes)+`]}`)
	if _, _, err := d.fetchModels(context.Background(), hc); err == nil || !strings.Contains(err.Error(), fmt.Sprint(maxCatalogBytes)) {
		t.Errorf("too long: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := d.fetchModels(ctx, hc); err != context.Canceled {
		t.Errorf("cancelled: %v", err)
	}
}
