// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// Independent review, rounds 2 and 3 of the engine line: the term writers
// of the HTTP API when nothing interrupts them.

import (
	"context"
	"net/http"
	"testing"

	"lectureflow/internal/model"
	"lectureflow/internal/state"
)

// A term edit whose background check ran (the server's own invalidator, not
// a stand-in) owes nothing to the next start: the marker is gone after every
// kind of edit, and the make-up at a start does no check. Without this the
// marker of every edit would stay and each start would check the course
// again.
func TestReviewEngR3TermEditsClearTheirMarker(t *testing.T) {
	e := newEnv(t)
	c := e.course("C")
	ctx := context.Background()
	settled := func(what string) {
		t.Helper()
		e.srv.WaitInvalidations()
		for _, prefix := range []string{model.KVPendingGlossaryPrefix, model.KVPendingJanitorPrefix} {
			if v, _, err := e.st.GetKV(ctx, prefix+c.ID); err != nil || v != "" {
				t.Errorf("%s: marker %s = %q (%v)", what, prefix, v, err)
			}
		}
		calls := 0
		if err := state.ResumeGlossaryChecks(ctx, e.st, func(context.Context, string, state.StaleCause) error {
			calls++
			return nil
		}); err != nil || calls != 0 {
			t.Errorf("%s: the next start made up %d checks (%v)", what, calls, err)
		}
	}
	var term Term
	e.call("POST", "/api/courses/"+c.ID+"/terms", map[string]string{"en": "sample"}, http.StatusCreated, &term)
	settled("create")
	path := "/api/terms/" + term.ID
	e.call("PATCH", path, map[string]bool{"enabled": false}, http.StatusOK, &term)
	settled("patch")
	e.call("DELETE", path, nil, http.StatusNoContent, nil)
	settled("delete")
}
