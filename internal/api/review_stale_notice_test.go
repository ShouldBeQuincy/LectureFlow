// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// Independent review (2026-12-01, task/p4-tier, C): the notice text went from
// version 1 to 2. A valid confirmation of version 1 (not an invalid record)
// must count as none at every entry that reaches the service: the catalog,
// the connection test, the sign-in, "现在重试", the account refresh, the reset
// credits, a role or a retry naming the provider; the stored sign-in is kept
// and nothing signs out; confirming version 2 opens them again; there is no
// way to confirm with the old version number.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/settings"
	"lectureflow/internal/state"
	"lectureflow/internal/subauth"
)

func TestReviewStaleNoticeBlocksEveryEntry(t *testing.T) {
	if settings.ExperimentalTextVersion != 2 {
		t.Fatalf("this review expects the notice at version 2, it is %d", settings.ExperimentalTextVersion)
	}
	ctx := context.Background()
	fake := newFakeSubs()
	e := newSubEnv(t, fake)
	cx := e.codexProvider("Codex")
	fake.setAccount(subauth.Account{ProviderID: cx.ID, State: subauth.AuthSignedIn, Label: testLabel})
	oc, ok := e.st.(db.OAuthCredentialStore)
	if !ok {
		t.Fatal("no credential store")
	}
	secret := []byte(`{"v":1,"refresh_token":"tok_test_review_stale_0001"}`)
	if err := oc.PutOAuthCredential(ctx, db.OAuthCredential{ProviderID: cx.ID, Track: model.TrackCodex, Secret: secret}); err != nil {
		t.Fatal(err)
	}
	if err := e.set.SetProbedModels(ctx, cx.ID, model.ProbedModels{Models: []string{"gpt-6.2-sol"}, Catalog: []model.CatalogModel{{ID: "gpt-6.2-sol"}}}); err != nil {
		t.Fatal(err)
	}
	e.call("PUT", "/api/settings/roles/chapters", map[string]any{"provider_id": cx.ID, "model": "gpt-6.2-sol", "params": map[string]any{}}, http.StatusOK, nil)
	if ok, err := state.RoleConfigured(ctx, e.st, model.RoleChapters); err != nil || !ok {
		t.Fatalf("control: the role is configured while confirmed: %v %v", ok, err)
	}

	// a valid confirmation of the previous text
	old := fmt.Sprintf(`{"at":"2026-11-23T10:00:00Z","text_version":%d}`, settings.ExperimentalTextVersion-1)
	if err := e.st.SetKV(ctx, settings.KVExperimentalAckPrefix+model.ProviderCodexCompat+".ack", old); err != nil {
		t.Fatal(err)
	}
	if err := e.set.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, _ := e.set.ExperimentalAcked(model.ProviderCodexCompat); ok {
		t.Fatal("a confirmation of version 1 counts for version 2")
	}
	p, _ := e.set.Provider(cx.ID)
	if e.set.CredentialReady(ctx, p) {
		t.Error("CredentialReady with the old confirmation")
	}
	if ok, err := state.RoleConfigured(ctx, e.st, model.RoleChapters); err != nil || ok {
		t.Errorf("RoleConfigured with the old confirmation: %v %v", ok, err)
	}
	var s Settings
	e.call("GET", "/api/settings", nil, http.StatusOK, &s)
	if x := s.Experimental[model.ProviderCodexCompat]; x.Acked || x.AckedVersion != settings.ExperimentalTextVersion-1 || x.TextVersion != settings.ExperimentalTextVersion {
		t.Errorf("settings view: %+v", x)
	}
	if v := e.provider(cx.ID); v.ExperimentalAcked == nil || *v.ExperimentalAcked || v.Auth == nil || v.Auth.Error == nil || v.Auth.Error.Code != "subauth.experimental_not_acked" {
		t.Errorf("provider view: acked %v auth %+v", v.ExperimentalAcked, v.Auth)
	}
	entries := []struct {
		method, path string
		body         any
	}{
		{"POST", "/api/providers/" + cx.ID + "/models", nil},
		{"POST", "/api/providers/" + cx.ID + "/test", nil},
		{"POST", "/api/providers/" + cx.ID + "/auth/login", map[string]any{"lang": "zh-CN"}},
		{"POST", "/api/providers/" + cx.ID + "/resume", nil},
		{"POST", "/api/providers/" + cx.ID + "/account/refresh", nil},
		{"GET", "/api/providers/" + cx.ID + "/reset-credits", nil},
		{"POST", "/api/providers/" + cx.ID + "/reset-credits/consume", map[string]any{}},
		{"PUT", "/api/settings/roles/summary", map[string]any{"provider_id": cx.ID, "model": "gpt-6.2-sol", "params": map[string]any{}}},
		{"PATCH", "/api/providers/" + cx.ID, map[string]any{"name": "Codex 2"}},
	}
	for _, c := range entries {
		resp, b := e.do(c.method, c.path, c.body)
		code := ""
		if i := strings.Index(string(b), `"code":"`); i >= 0 {
			rest := string(b)[i+8:]
			code = rest[:strings.IndexByte(rest, '"')]
		}
		t.Logf("%-6s %-48s -> %d %s", c.method, strings.Replace(c.path, cx.ID, "{id}", 1), resp.StatusCode, code)
		if resp.StatusCode < 400 || !strings.Contains(code, "experimental_not_acked") {
			t.Errorf("%s %s with the old confirmation: %d %s", c.method, c.path, resp.StatusCode, b)
		}
	}
	// GET account: no usage of the account, "confirm again"
	resp, b := e.do("GET", "/api/providers/"+cx.ID+"/account", nil)
	t.Logf("GET    /api/providers/{id}/account -> %d %.200s", resp.StatusCode, b)
	if resp.StatusCode == http.StatusOK && !strings.Contains(string(b), "experimental_not_acked") {
		t.Errorf("account read with the old confirmation: %s", b)
	}
	// the old version cannot be confirmed again; nothing signed out; the credential kept
	if info := e.callErrInfo("POST", "/api/experimental/codex_compat/ack", map[string]any{"text_version": settings.ExperimentalTextVersion - 1}, http.StatusBadRequest); info.Code != settings.CodeAckVersionInvalid {
		t.Errorf("an ack of the old text: %+v", info)
	}
	if got := fake.loggedOut(); len(got) != 0 {
		t.Errorf("signed out: %v", got)
	}
	if c, err := oc.GetOAuthCredential(ctx, cx.ID, model.TrackCodex); err != nil || string(c.Secret) != string(secret) {
		t.Errorf("the stored sign-in changed: %v", err)
	}
	// the current text confirmed: usable again with the same sign-in
	e.call("POST", "/api/experimental/codex_compat/ack", map[string]any{"text_version": settings.ExperimentalTextVersion}, http.StatusNoContent, nil)
	if ok, err := state.RoleConfigured(ctx, e.st, model.RoleChapters); err != nil || !ok {
		t.Errorf("RoleConfigured after confirming again: %v %v", ok, err)
	}
	e.call("PUT", "/api/settings/roles/summary", map[string]any{"provider_id": cx.ID, "model": "gpt-6.2-sol", "params": map[string]any{}}, http.StatusOK, nil)
	e.call("POST", "/api/providers/"+cx.ID+"/auth/login", map[string]any{"lang": "zh-CN"}, http.StatusAccepted, nil)
	if c, err := oc.GetOAuthCredential(ctx, cx.ID, model.TrackCodex); err != nil || string(c.Secret) != string(secret) {
		t.Errorf("the stored sign-in after confirming again: %v", err)
	}
}
