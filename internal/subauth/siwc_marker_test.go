// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
package subauth

import (
	"errors"
	"testing"
)

func TestSIWCRequestTokenRejectsRetiredMarker(t *testing.T) {
	withKey(t, 7)
	e := newEnv(t, map[string]string{"p1": plan})
	if st := e.login("p1"); st.State != LoginDone {
		t.Fatal(st)
	}
	marker, err := e.m.SIWCLoginMarker(t.Context(), "p1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Logout(t.Context(), "p1"); err != nil {
		t.Fatal(err)
	}
	siwcLoginB(t, e)
	if _, err := e.m.SIWCRequestToken(t.Context(), "p1", marker, ""); !errors.Is(err, ErrLoginChanged) {
		t.Fatalf("retired request read the current sign-in: %v", err)
	}
}
