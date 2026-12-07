// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

// Regression for the schema text fallback: paid overage reported on the text fallback's shape
// pauses the provider as after any answer (the answer itself is returned:
// made and paid for), and its usage is recorded once.

import (
	"testing"

	"lectureflow/internal/ctxbuild"
	"lectureflow/internal/model"
)

func TestSchemaTextCLITextFallbackOveragePauses(t *testing.T) {
	stream := rvStreamWith(t, "", func(row map[string]any) {
		if row["type"] == "rate_limit_event" {
			info := row["rate_limit_info"].(map[string]any)
			info["isUsingOverage"] = true
			info["overageStatus"] = "allowed"
			delete(info, "overageDisabledReason")
		}
	})
	f := useFakeCLI(t)
	tc := newCLITestClient(t)
	f.script("run", "replay "+stream+"\nexit 1\n")
	ctx := WithJSONSchema(tc.ctx("sonnet", ""), ctxbuild.SchemaTranslate)
	res, err := tc.c.Complete(ctx, model.RoleTranslate, "Translate.", "The lecture starts at nine.", true)
	t.Logf("answer %q err %v paused %v usage records %d", res.Text, err, CLIOveragePaused(tc.p.ID), len(tc.subs()))
	if err != nil || res.Text != `{"idx":38,"zh":"placeholder"}` {
		t.Fatalf("Complete = %+v, %v", res, err)
	}
	if !CLIOveragePaused(tc.p.ID) {
		t.Error("paid overage in use did not pause the provider")
	}
	if n := len(tc.subs()); n != 1 {
		t.Errorf("%d usage records", n)
	}
	_, err = tc.c.Complete(ctx, model.RoleTranslate, "Translate.", "Next sentence.", true)
	if err == nil || len(f.runs()) != 1 {
		t.Errorf("a second request ran under the pause: err %v, runs %d", err, len(f.runs()))
	}
}
