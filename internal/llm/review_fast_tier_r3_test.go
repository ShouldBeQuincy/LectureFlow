// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

// Independent review, round 3 (2026-12-01, task/p4-tier): a role saved with
// "快速回应" on whose model's catalog no longer declares the priority tier
// fails with its own code and sends nothing; once the user turns the switch
// off, the same role's requests go out again, without the field.

import (
	"bytes"
	"errors"
	"testing"

	"lectureflow/internal/model"
)

func TestReviewFastTierStaleThenTurnedOff(t *testing.T) {
	for _, w := range reviewWires() {
		t.Run(w.name, func(t *testing.T) {
			e := w.env(t)
			set, p := reviewTierSettings(t, e.tg.ptype, reviewPriorityCatalog())
			e.c.set = set
			if err := set.SetRole(t.Context(), model.RoleTranslate, p.ID, subModel, model.RoleParams{FastResponse: true}); err != nil {
				t.Fatal(err)
			}
			// the catalog refreshed: the model no longer declares the tier
			if err := set.SetProbedModels(t.Context(), p.ID, model.ProbedModels{Models: []string{subModel},
				Catalog: []model.CatalogModel{{ID: subModel, ServiceTiers: &[]model.ServiceTier{}}}}); err != nil {
				t.Fatal(err)
			}
			_, err := e.c.Complete(t.Context(), model.RoleTranslate, subSystem, subUser, false)
			var ce *model.CodedError
			if !errors.As(err, &ce) || ce.Info.Code != CodeSubFastResponseUnavailable {
				t.Fatalf("stale switch: %v", err)
			}
			if n := len(e.posts()); n != 0 {
				t.Fatalf("%d posts with a stale switch", n)
			}
			// turned off by the user: requests go out again, without the field
			if err := set.SetRole(t.Context(), model.RoleTranslate, p.ID, subModel, model.RoleParams{}); err != nil {
				t.Fatal(err)
			}
			if _, err := e.c.Complete(t.Context(), model.RoleTranslate, subSystem, subUser, false); err != nil {
				t.Fatalf("after turning it off: %v", err)
			}
			posts := e.posts()
			if len(posts) != 1 {
				t.Fatalf("after turning it off: %d posts", len(posts))
			}
			if bytes.Contains(posts[0].Body, []byte("service_tier")) {
				t.Fatalf("after turning it off the body still names a tier: %s", posts[0].Body)
			}
		})
	}
}
