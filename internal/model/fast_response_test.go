// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package model

import "testing"

func TestFastResponseCapabilityAndCatalog(t *testing.T) {
	if !CapsFor(ProviderCodexCompat).FastResponse || !CapsFor(ProviderChatGPTPlan).FastResponse {
		t.Fatal("both Responses providers must support fast response")
	}
	cat := []CatalogModel{{ID: "yes", ServiceTiers: &[]ServiceTier{{ID: "priority", Name: "Fast", Description: "1.5x speed"}}}, {ID: "empty", ServiceTiers: &[]ServiceTier{}}, {ID: "other", ServiceTiers: &[]ServiceTier{{ID: "ultrafast"}}}}
	for _, tc := range []struct {
		id   string
		want bool
	}{{"yes", true}, {"empty", false}, {"other", false}, {"manual", false}} {
		if got := SupportsFastResponse(ProviderCodexCompat, tc.id, cat); got != tc.want {
			t.Errorf("%s: %v", tc.id, got)
		}
		if got := SupportsFastResponse(ProviderChatGPTPlan, tc.id, cat); got != tc.want {
			t.Errorf("official %s: %v", tc.id, got)
		}
	}
}

func TestFastResponseSnapshotComparison(t *testing.T) {
	if sameParams(RoleParams{}, RoleParams{FastResponse: true}) || !sameParams(RoleParams{FastResponse: true}, RoleParams{FastResponse: true}) {
		t.Fatal("the retry diff must include fast response")
	}
}
