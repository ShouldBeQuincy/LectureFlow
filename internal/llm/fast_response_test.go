// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"bytes"
	"testing"
)

func TestFastResponseBody(t *testing.T) {
	d := codexTestDialect(responsesFields{})
	for _, tc := range []struct {
		fast bool
		want bool
	}{{true, true}, {false, false}} {
		b, _, err := d.buildBody(responsesRequest{model: "m", input: "u", fastResponse: tc.fast})
		if err != nil {
			t.Fatal(err)
		}
		if got := bytes.Contains(b, []byte(`"service_tier":"priority"`)); got != tc.want {
			t.Errorf("fast=%v: %s", tc.fast, b)
		}
	}
	b, _, err := respDialect(responsesFields{}).buildBody(responsesRequest{model: "m", input: "u", fastResponse: true})
	if err != nil || !bytes.Contains(b, []byte(`"service_tier":"priority"`)) {
		t.Fatalf("official: %s %v", b, err)
	}
	b, _, err = respDialect(responsesFields{}).buildBody(responsesRequest{model: "m", input: "u"})
	if err != nil || bytes.Contains(b, []byte("service_tier")) {
		t.Fatalf("official off: %s %v", b, err)
	}
}

func TestFastResponseCatalogMetadata(t *testing.T) {
	ms, _, err := parseResponsesModels([]byte(`{"models":[{"slug":"fast","visibility":"list","service_tiers":[{"id":"priority","name":"Fast","description":"2x speed"}],"model_specialty":"cyber"},{"slug":"empty","visibility":"list","service_tiers":[]},{"slug":"old","visibility":"list"},{"slug":"other","visibility":"list","service_tiers":[{"id":"ultrafast"}]},{"slug":"bad","visibility":"list","service_tiers":[{"id":"priority","description":7}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if official := catalogModel(ms[0]); official.ModelSpecialty != "cyber" || official.ServiceTiers == nil {
		t.Fatalf("official catalog metadata: %+v", official)
	}
	cat := codexCatalog(ms)
	if len(cat) != 5 || cat[4].ModelSpecialty != "cyber" || cat[4].ServiceTiers == nil || (*cat[4].ServiceTiers)[0].Description != "2x speed" || cat[0].ServiceTiers == nil || len(*cat[0].ServiceTiers) != 0 || cat[1].ServiceTiers != nil || (*cat[3].ServiceTiers)[0].Description != "" {
		t.Fatalf("catalog: %+v", cat)
	}
}

func TestFastResponseReportedTierMetadata(t *testing.T) {
	sse := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_test\",\"status\":\"completed\",\"service_tier\":\"default\"}}\n\n"
	out := respRead(t, sse)
	if out.aerr != nil || out.meta.serviceTier != "default" {
		t.Fatalf("metadata: %+v %+v", out.meta, out.aerr)
	}
	created := "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_test\",\"service_tier\":\"priority\"}}\n\n"
	withoutEndTier := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_test\",\"status\":\"completed\"}}\n\n"
	out = respRead(t, created+withoutEndTier)
	if out.aerr != nil || out.meta.serviceTier != "priority" {
		t.Fatalf("created metadata: %+v %+v", out.meta, out.aerr)
	}
}
