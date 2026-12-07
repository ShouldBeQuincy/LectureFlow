// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"lectureflow/internal/api"
	"lectureflow/internal/claudecli"
	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/resources"
)

func TestClaudeCLIUsageWindows(t *testing.T) {
	at := time.Date(2026, time.November, 24, 14, 10, 0, 0, time.FixedZone("test", 3600))
	reset := at.Add(time.Hour).UTC()
	zero, used, tooLarge, negative := 0.0, 0.03, 3.0, -0.01
	l := &claudecli.Limits{Type: "five_hour", ResetsAt: &reset, Status: "allowed_warning", Windows: []claudecli.Window{
		{ID: "five_hour", Utilization: &used}, {ID: "seven_day", Utilization: &zero, Status: "allowed"},
		{ID: "seven_day_sonnet", Status: "rejected"}, {ID: "future_window", Utilization: &tooLarge},
		{ID: "another_window", Utilization: &negative, Status: "unrecognized"}, {ID: "free text"},
	}}
	u := claudePlanUsage("team", l, at)
	if !u.Available || !u.Passive || u.Plan != "team" || u.ManageURL != resources.ClaudeUsageURL || u.FetchedAt != at.UTC() || u.Credits != nil {
		t.Fatalf("account %+v", u)
	}
	three := 3.0
	want := []model.PlanWindow{
		{ID: "five_hour", UsedPercent: &three, Status: "allowed_warning", ResetsAt: &reset},
		{ID: "seven_day", UsedPercent: &zero, Status: "allowed"}, {ID: "seven_day_sonnet", Status: "rejected"},
		{ID: "future_window"}, {ID: "another_window"},
	}
	if !reflect.DeepEqual(u.Windows, want) {
		t.Errorf("windows %+v, want %+v", u.Windows, want)
	}
	l = &claudecli.Limits{Type: "seven_day_opus", ResetsAt: &reset}
	want = []model.PlanWindow{{ID: "seven_day_opus", ResetsAt: &reset}}
	if got := claudePlanUsage("", l, at); !got.Available || !reflect.DeepEqual(got.Windows, want) {
		t.Errorf("only the binding reset was reported: %+v", got)
	}
}

func TestClaudeCLIUsageOverage(t *testing.T) {
	for _, tc := range []struct {
		event claudecli.Overage
		want  string
	}{
		{claudecli.Overage{}, model.OverageUnknown},
		{claudecli.Overage{Known: true}, model.OverageUnknown},
		{claudecli.Overage{Status: "unsupported"}, model.OverageUnknown},
		{claudecli.Overage{Status: "rejected"}, model.OverageOff},
		{claudecli.Overage{Status: "allowed"}, model.OverageAvailable},
		{claudecli.Overage{Status: "allowed_warning", Known: true}, model.OverageAvailable},
		{claudecli.Overage{Status: "rejected", Known: true, InUse: true}, model.OverageInUse},
	} {
		u := claudePlanUsage("", &claudecli.Limits{Overage: tc.event}, time.Now())
		if u.Overage != tc.want || u.Available != (tc.want != model.OverageUnknown) || len(u.Windows) != 0 || u.Credits != nil {
			t.Errorf("event %+v: %+v", tc.event, u)
		}
	}
}

// An in-flight response may arrive after the provider was disabled or deleted.
func TestClaudeCLIUsageSealed(t *testing.T) {
	changed := make(chan string, 8)
	store := planusage.New(planusage.Options{OnChange: func(id string) { changed <- id }})
	defer store.Close()
	waitChange := func() {
		t.Helper()
		select {
		case id := <-changed:
			if id != "cli" {
				t.Fatalf("changed provider %q", id)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("no account usage change notification")
		}
	}
	note := claudeCLIUsageSink(store)
	l := &claudecli.Limits{Type: "five_hour", Status: "allowed"}
	bound := store.BindNote("cli")
	note("cli", "team", l, time.Now())
	waitChange()
	note("cli", "", nil, time.Time{})
	waitChange()
	bound(model.PlanUsage{Available: true})
	if _, ok := store.Get("cli"); ok {
		t.Fatal("an old receiver brought back the cleared account")
	}
	note("cli", "pro", l, time.Now())
	if v, ok := store.Get("cli"); !ok || v.Plan != "pro" {
		t.Fatalf("new login's usage: %+v, %v", v, ok)
	}
	// A receiver bound before any answer arrived is cleared as well.
	note("cli", "", nil, time.Time{})
	waitChange()
	early := store.BindNote("cli")
	note("cli", "", nil, time.Time{})
	early(model.PlanUsage{Available: true, Plan: "team"})
	if v, ok := store.Get("cli"); ok {
		t.Fatalf("a receiver bound before the first answer brought back the cleared account: %+v", v)
	}
	note("cli", "pro", l, time.Now())
	if v, ok := store.Get("cli"); !ok || v.Plan != "pro" {
		t.Fatalf("usage after clearing an unanswered receiver: %+v, %v", v, ok)
	}
	store.Forget("cli")
	note("cli", "", nil, time.Time{})
	note("cli", "team", l, time.Now())
	if _, ok := store.Get("cli"); ok {
		t.Fatal("clearing the CLI unsealed a forgotten provider")
	}
}

// Exercise the same bound receiver as the original seal check. Do not
// substitute Note or a test implementation if this checkout has no BindNote.
func TestClaudeCLIUsageOriginalBoundReceiver(t *testing.T) {
	s := planusage.New(planusage.Options{})
	defer s.Close()
	b, ok := any(s).(interface {
		BindNote(string) func(model.PlanUsage)
	})
	if !ok {
		t.Fatal("planusage.Service has no BindNote: the original receiver cannot be exercised on this candidate")
	}
	note := claudeCLIUsageSink(s)
	at := time.Unix(1800000000, 0)
	marker := func(plan string, seconds int) model.PlanUsage {
		return model.PlanUsage{Available: true, Plan: plan, FetchedAt: at.Add(time.Duration(seconds) * time.Second)}
	}
	for _, id := range []string{"with-sample", "no-sample-yet"} {
		t.Run(id, func(t *testing.T) {
			old := b.BindNote(id)
			if old == nil {
				t.Fatal("missing original receiver")
			}
			if id == "with-sample" {
				note(id, "seed-marker", &claudecli.Limits{Type: "five_hour", Status: "allowed"}, at)
				if v, ok := s.Get(id); !ok || v.Plan != "seed-marker" {
					t.Fatal("seed was not visible before clear")
				}
			} else if _, ok := s.Get(id); ok {
				t.Fatal("binding alone created a sample")
			}
			note(id, "", nil, time.Time{})
			if _, ok := s.Get(id); ok {
				t.Fatal("clear retained a snapshot before the late callback")
			}
			old(marker("late-marker", 1)) // call the saved receiver, not a freshly bound one
			if v, ok := s.Get(id); ok {
				t.Errorf("old receiver repopulated cleared usage: plan=%q", v.Plan)
			}
			current := b.BindNote(id)
			if current == nil {
				t.Fatal("clear prevented binding a new live receiver")
			}
			current(marker("current-marker", 2))
			if v, ok := s.Get(id); !ok || v.Plan != "current-marker" {
				t.Fatal("current receiver did not publish the positive control")
			}
			s.Forget(id)
			note(id, "", nil, time.Time{})
			current(marker("after-forget", 3))
			if _, ok := s.Get(id); ok || b.BindNote(id) != nil {
				t.Fatal("clearing a forgotten provider unsealed it")
			}
		})
	}
}

// The app's normal inference path feeds both views. Reading them (including
// an explicit account refresh), and a busy or ending job, sends no CLI command.
func TestClaudeCLIUsageApp(t *testing.T) {
	f := useCmdFakeClaude(t)
	app := newCLITestApp(t, f)
	ctx := context.Background()
	// No devices on this temporary installation. Its API providers already
	// point to the loopback llmtest server.
	if err := app.Store.SetKV(ctx, api.KVHardwareLast, `{}`); err != nil {
		t.Fatal(err)
	}
	p := addCLIProvider(t, app, "CLI", false)
	h := app.Server.Handler()
	call := func(method, path string, status int, body any) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		if rec.Code != status {
			t.Fatalf("%s %s: %d, want %d: %s", method, path, rec.Code, status, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), body); err != nil {
			t.Fatal(err)
		}
	}
	base := "/api/providers/" + p.ID
	var conflict api.ErrorBody
	callsBeforeRefresh := f.kinds()
	call("POST", base+"/account/refresh", http.StatusConflict, &conflict)
	if conflict.Error.Code != "provider.capability_unavailable" || conflict.Error.Params["capability"] != "account_usage" || !slices.Equal(f.kinds(), callsBeforeRefresh) {
		t.Fatalf("active refresh: %+v, CLI calls %v", conflict, f.kinds())
	}
	const initEvent = `stdout {"type":"system","subtype":"init","tools":[],"mcp_servers":[],"apiKeySource":"none","model":"claude-sonnet-5-5"}` + "\n"
	const rateEvent = `stdout {"type":"rate_limit_event","rate_limit_info":{"status":"allowed","rateLimitType":"five_hour","overageStatus":"rejected","isUsingOverage":false,"unifiedWindows":{"five_hour":{"utilization":0.03,"resetsAt":1800000000,"status":"allowed"},"seven_day":{"utilization":0,"status":"allowed_warning"}}}}` + "\n"
	const result = `stdout {"type":"result","subtype":"success","is_error":false,"result":"ok","num_turns":1,"stop_reason":"end_turn","usage":{"input_tokens":800,"output_tokens":99},"total_cost_usd":2.5}` + "\n"
	snap := model.LLMSnapshot{ProviderID: p.ID, ProviderName: p.Name, Model: "sonnet"}
	complete := func(event string) {
		t.Helper()
		f.script("run", initEvent+event+result)
		if _, err := app.llm.Complete(llm.WithTarget(ctx, snap), model.RoleSummary, "system", "input", false); err != nil {
			t.Fatal(err)
		}
	}
	complete(rateEvent)
	waitCLIChecks(t)
	calls := f.kinds()
	if !slices.Equal(calls, []string{"version", "auth", "run"}) {
		t.Fatalf("initial request: %v", calls)
	}
	// Signed in: the CLI's account usage still has no active query.
	conflict = api.ErrorBody{}
	call("POST", base+"/account/refresh", http.StatusConflict, &conflict)
	if conflict.Error.Code != "provider.capability_unavailable" || conflict.Error.Params["capability"] != "account_usage" || !slices.Equal(f.kinds(), calls) {
		t.Fatalf("active refresh once signed in: %+v, CLI calls %v", conflict, f.kinds())
	}
	var account api.ProviderAccountView
	call("GET", base+"/account", http.StatusOK, &account)
	u := account.PlanUsage
	if u == nil || !u.Passive || !u.Available || u.Plan != "team" || u.FetchedAt == "" || u.Overage != model.OverageOff || len(u.Windows) != 2 {
		t.Fatalf("account: %+v", u)
	}
	five, week := u.Windows[0], u.Windows[1]
	if five.ID != "five_hour" || five.UsedPercent == nil || *five.UsedPercent != 3 || five.ResetsAt == nil || five.ResetsAt.Unix() != 1800000000 ||
		week.ID != "seven_day" || week.UsedPercent == nil || *week.UsedPercent != 0 || week.Status != "allowed_warning" {
		t.Fatalf("account windows: %+v", u.Windows)
	}
	var raw json.RawMessage
	call("GET", "/api/resources", http.StatusOK, &raw)
	var res resources.Snapshot
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(res.Providers, func(r resources.Provider) bool { return r.ID == p.ID })
	if i < 0 || !reflect.DeepEqual(res.Providers[i].PlanUsage, u) {
		t.Fatalf("resource and account usage differ: %+v, %+v", res.Providers, u)
	}
	var wire struct {
		Providers []struct {
			Usage struct {
				Windows []map[string]json.RawMessage `json:"windows"`
			} `json:"plan_usage"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	windows := wire.Providers[i].Usage.Windows
	if len(windows) != 2 || string(windows[0]["id"]) != `"five_hour"` || string(windows[0]["status"]) != `"allowed"` ||
		string(windows[1]["id"]) != `"seven_day"` || string(windows[1]["status"]) != `"allowed_warning"` {
		t.Fatalf("resource JSON window fields: %v", windows)
	}
	jSnap, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	job := model.Job{ID: "cli-job", Stage: model.StageSummary, Status: model.StatusRunning, ConfigSnapshot: string(jSnap)}
	app.usageAct.Job(job)
	if slices.Contains(app.usageAct.busy(), p.ID) {
		t.Fatal("a passive-only provider was scheduled for an account query")
	}
	app.usageAct.poll()
	job.Status = model.StatusDone
	app.usageAct.Job(job)
	waitCLIChecks(t)
	if !slices.Equal(f.kinds(), calls) {
		t.Fatalf("usage reads started the CLI: %v", f.kinds())
	}
	// Even an explicit recheck with identical public account fields ends
	// the old observation. It only checks the fake's version and sign-in.
	var rechecked api.ProviderAccountView
	call("POST", base+"/cli/recheck", http.StatusOK, &rechecked)
	if rechecked.Auth.State != "signed_in" || rechecked.PlanUsage == nil || rechecked.PlanUsage.Available || len(rechecked.PlanUsage.Windows) != 0 {
		t.Fatalf("after recheck: %+v", rechecked)
	}
	if !slices.Equal(f.kinds()[len(calls):], []string{"version", "auth"}) {
		t.Fatalf("recheck: %v", f.kinds())
	}
	complete("")
	var unknown api.ProviderAccountView
	call("GET", base+"/account", http.StatusOK, &unknown)
	if unknown.PlanUsage == nil || unknown.PlanUsage.Available || unknown.PlanUsage.FetchedAt != "" || len(unknown.PlanUsage.Windows) != 0 {
		t.Fatalf("local tokens or cost created account usage: %+v", unknown.PlanUsage)
	}
	complete(rateEvent)
	if v, ok := app.PlanUsage.Get(p.ID); !ok || !v.Available {
		t.Fatal("the new login did not accept its next event")
	}
	if err := app.Settings.SetClaudeCLIPath(ctx, filepath.Join(t.TempDir(), "absent-cli")); err != nil {
		t.Fatal(err)
	}
	if _, ok := app.PlanUsage.Get(p.ID); ok {
		t.Fatal("changing the executable kept the old account")
	}
	if err := app.Settings.SetClaudeCLIPath(ctx, f.exe); err != nil {
		t.Fatal(err)
	}
	complete(rateEvent)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	req := httptest.NewRequest("DELETE", base, nil).WithContext(cancelled)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if _, exists := app.Settings.Provider(p.ID); !exists {
		t.Fatal("cancelled deletion removed the provider")
	}
	if _, ok := app.PlanUsage.Get(p.ID); !ok {
		t.Fatal("cancelled deletion sealed the live account")
	}
	var deleted api.ProviderDeleteResult
	call("DELETE", base, http.StatusOK, &deleted)
	if deleted.SignOut != nil {
		t.Fatal("deleting the CLI provider tried to sign it out")
	}
	app.PlanUsage.Note(p.ID, model.PlanUsage{Available: true})
	if _, ok := app.PlanUsage.Get(p.ID); ok {
		t.Fatal("deleted account accepted a late report")
	}
}
