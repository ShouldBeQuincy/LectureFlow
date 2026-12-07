// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// Review (2026-12-01, paid-overage capability gate): a Codex row whose
// allow_overage column is still true from an older build authorises nothing
// through the API. A paid-overage hold is injected (the Codex wire never
// reports one) so that every route that could end such a hold is exercised:
// none of the edits ends it, the stale bit is never shown, and a refused
// opt-in writes nothing.
func TestReviewCodexStaleOverageAuthorisesNothing(t *testing.T) {
	e := newSubEnv(t, newFakeSubs())
	cx := e.codexProvider("Codex")
	ctx := t.Context()
	stale := func() {
		t.Helper()
		p, err := e.st.GetProvider(ctx, cx.ID)
		if err != nil {
			t.Fatal(err)
		}
		p.AllowOverage = true
		if err := e.st.UpdateProvider(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err := e.set.Load(ctx); err != nil {
			t.Fatal(err)
		}
	}
	stored := func() model.Provider {
		t.Helper()
		p, err := e.st.GetProvider(ctx, cx.ID)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	held := func(what string) {
		t.Helper()
		if w := e.provider(cx.ID).Wait; w == nil || w.WaitingFor != model.WaitPlanLimitOverage {
			t.Fatalf("%s: the paid-overage hold ended: %+v", what, w)
		}
		if w := e.sc.ProviderWaits()[cx.ID]; w.Detail != sched.DetailOverage {
			t.Fatalf("%s: scheduler hold %+v", what, w)
		}
	}
	stale()
	if !e.sc.Pool().NoteProviderWait(sched.PlanLimit(cx.ID, time.Time{}, sched.DetailOverage, errors.New("overage"))) {
		t.Fatal("no hold registered")
	}
	held("injected")

	// never shown: the list, the single view after a PATCH, the account route
	_, b := e.do("GET", "/api/providers", nil)
	found := false
	for _, o := range rawObjects(t, b) {
		var id string
		if json.Unmarshal(o["id"], &id) != nil || id != cx.ID {
			continue
		}
		found = true
		if _, ok := o["allow_paid_overage"]; ok {
			t.Fatalf("listed with allow_paid_overage: %s", b)
		}
		var caps map[string]any
		if err := json.Unmarshal(o["capabilities"], &caps); err != nil || caps["detects_paid_overage"] != false {
			t.Fatalf("capabilities.detects_paid_overage = %v (%v)", caps["detects_paid_overage"], err)
		}
	}
	if !found {
		t.Fatal("codex not listed")
	}
	if _, b := e.do("GET", "/api/providers/"+cx.ID+"/account", nil); bytes.Contains(b, []byte("allow_paid_overage")) {
		t.Fatalf("account route shows it: %s", b)
	}

	// an ordinary edit: accepted, clears the bit, the hold stays
	var view map[string]json.RawMessage
	e.call("PATCH", "/api/providers/"+cx.ID, map[string]any{"rpm": 7}, http.StatusOK, &view)
	if _, ok := view["allow_paid_overage"]; ok {
		t.Fatal("PATCH answer shows allow_paid_overage")
	}
	if p := stored(); p.AllowOverage || p.RPM != 7 {
		t.Fatalf("after rpm edit: overage=%v rpm=%d", p.AllowOverage, p.RPM)
	}
	held("rpm edit")

	// explicit off on a stale row: accepted, the hold stays
	stale()
	e.call("PATCH", "/api/providers/"+cx.ID, map[string]any{"allow_paid_overage": false}, http.StatusOK, nil)
	if stored().AllowOverage {
		t.Fatal("explicit off kept the stale bit")
	}
	held("explicit off")

	// opt-in on a stale row (together with another field): refused, nothing
	// written, the hold stays
	stale()
	info := e.callErrInfo("PATCH", "/api/providers/"+cx.ID, map[string]any{"allow_paid_overage": true, "rpm": 9}, http.StatusBadRequest)
	if info.Code != "settings.provider_field_unsupported" || info.Params["field"] != "allow_paid_overage" {
		t.Fatalf("opt-in: %+v", info)
	}
	if p := stored(); !p.AllowOverage || p.RPM != 7 {
		t.Fatalf("refused opt-in wrote: overage=%v rpm=%d", p.AllowOverage, p.RPM)
	}
	held("refused opt-in")

	// renaming with the stale bit still stored: accepted, the hold stays
	e.call("PATCH", "/api/providers/"+cx.ID, map[string]any{"name": "Codex renamed"}, http.StatusOK, nil)
	if p := stored(); p.AllowOverage || p.Name != "Codex renamed" {
		t.Fatalf("rename: overage=%v name=%q", p.AllowOverage, p.Name)
	}
	held("rename")
}

// Review (2026-12-01): the Claude CLI keeps the switch exactly as before —
// shown and off by default, kept by an edit without it, an explicit off and
// an edit without it do not end a paid-overage hold, turning it on does.
func TestReviewClaudeCLIOverageUnchanged(t *testing.T) {
	e := newSubEnv(t, newFakeSubs())
	var cli ProviderView
	e.call("POST", "/api/providers", map[string]any{"name": "Claude", "type": model.ProviderClaudeCLI}, http.StatusCreated, &cli)
	if cli.AllowPaidOverage == nil || *cli.AllowPaidOverage || cli.Capabilities == nil || !cli.Capabilities.DetectsPaidOverage {
		t.Fatalf("default: %+v %+v", cli.AllowPaidOverage, cli.Capabilities)
	}
	e.sc.Pool().NoteProviderWait(sched.PlanLimit(cli.ID, time.Time{}, sched.DetailOverage, errors.New("overage")))
	// a fresh view per answer: decoding into the same struct would keep a
	// "wait" the next answer omits
	patch := func(body map[string]any) ProviderView {
		t.Helper()
		var pv ProviderView
		e.call("PATCH", "/api/providers/"+cli.ID, body, http.StatusOK, &pv)
		return pv
	}
	for _, body := range []map[string]any{{"rpm": 3}, {"allow_paid_overage": false}} {
		pv := patch(body)
		if pv.AllowPaidOverage == nil || *pv.AllowPaidOverage || pv.Wait == nil || pv.Wait.WaitingFor != model.WaitPlanLimitOverage {
			t.Fatalf("%v: %+v %+v", body, pv.AllowPaidOverage, pv.Wait)
		}
	}
	if pv := patch(map[string]any{"allow_paid_overage": true}); pv.AllowPaidOverage == nil || !*pv.AllowPaidOverage || pv.Wait != nil {
		t.Fatalf("opt-in: %+v %+v", pv.AllowPaidOverage, pv.Wait)
	}
	if pv := patch(map[string]any{"rpm": 4}); pv.AllowPaidOverage == nil || !*pv.AllowPaidOverage {
		t.Fatalf("an edit without the field lost it: %+v", pv.AllowPaidOverage)
	}
	if v := e.provider(cli.ID); v.AllowPaidOverage == nil || !*v.AllowPaidOverage {
		t.Fatalf("GET: %+v", v.AllowPaidOverage)
	}
	if p, err := e.st.GetProvider(t.Context(), cli.ID); err != nil || !p.AllowOverage {
		t.Fatalf("stored: %+v %v", p.AllowOverage, err)
	}
}
