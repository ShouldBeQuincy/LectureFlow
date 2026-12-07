// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/codexusage"
	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/subauth"
)

// A read-only variant. The original dialogAuth end-to-end fixture is separate.
// Only the two handler-generated views cross into the fake DOM; no listener,
// provider credentials, login flow or consumption route is available to it.
func TestCodexCreditDialogManagerRead(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for the reset credit manager view checks")
	}
	store, set, p := creditDialogSettings(t)
	at := time.Unix(1764000000, 0).UTC()
	seed, err := json.Marshal(map[string]any{"v": 1, "client_id": codexauth.ClientID, "refresh_token": "fixture-only",
		"account_id": codexTestAccount, "account_label": "Fixture account", "signed_in_at": at, "issued_at": at})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.(db.OAuthCredentialStore).PutOAuthCredential(t.Context(), db.OAuthCredential{ProviderID: p.ID, Track: db.OAuthTrackCodex, Secret: seed}); err != nil {
		t.Fatal(err)
	}
	var lookups, lists, unexpected atomic.Int32
	manager := subauth.New(subauth.Options{Store: store, Settings: set, Now: func() time.Time { return at },
		ExperimentalAcked: func(kind string) bool { ack, _ := set.ExperimentalAcked(kind); return ack },
		Codex: func(_ string, cfg *codexauth.Config) {
			cfg.Endpoints = codexauth.Endpoints{Issuer: "https://fixture.invalid", Authorize: "https://fixture.invalid/unused", Token: "https://fixture.invalid/read", Revoke: "https://fixture.invalid/unused"}
			cfg.Transport = creditBindingRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost || r.URL.String() != "https://fixture.invalid/read" {
					unexpected.Add(1)
					return nil, errors.New("unexpected local credential fixture operation")
				}
				lookups.Add(1)
				w := httptest.NewRecorder()
				writeJSON(w, http.StatusOK, map[string]any{"access_token": codexTestToken, "expires_in": 3600})
				return w.Result(), nil
			})
		},
	})
	t.Cleanup(manager.Close)
	guards := &dialogManagerReads{m: manager, id: p.ID}
	readList := creditBindingRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != "/backend-api/wham/rate-limit-reset-credits" ||
			r.Header.Get("Authorization") != "Bearer "+codexTestToken || r.Header.Get("Chatgpt-Account-Id") != codexTestAccount {
			unexpected.Add(1)
			return nil, errors.New("unexpected local list fixture operation")
		}
		lists.Add(1)
		w := httptest.NewRecorder()
		w.WriteString(`{"available_count":1,"credits":[{"id":"fixture-card","status":"available","title":"Fixture card"}]}`)
		return w.Result(), nil
	})
	client := codexusage.New(codexusage.Options{Auth: guards, Transport: readList})
	s := &Server{set: set, now: func() time.Time { return at }, codex: func(model.Provider) *codexusage.Client { return client }}
	s.setupAuthBackends(Deps{Subs: manager})
	read := func(h http.HandlerFunc) json.RawMessage {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.SetPathValue("id", p.ID)
		w := httptest.NewRecorder()
		h(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("local view: status=%d", w.Code)
		}
		return w.Body.Bytes()
	}
	account := read(s.getProviderAccount)
	list := read(s.listResetCredits)
	views, err := json.Marshal(map[string]any{"id": p.ID, "account": account, "list": list, "afterList": read(s.getProviderAccount)})
	if err != nil {
		t.Fatal(err)
	}
	runCreditDialogJS(t, node, "provider_credit_manager_view.mjs", views, "manager-views")
	if guards.markers.Load() != 1 || guards.credentials.Load() != 1 || lookups.Load() != 1 || lists.Load() != 1 || unexpected.Load() != 0 {
		t.Fatalf("marker=%d credentials=%d fixture lookups=%d list=%d unexpected=%d; want 1/1/1/1/0", guards.markers.Load(), guards.credentials.Load(), lookups.Load(), lists.Load(), unexpected.Load())
	}
	t.Log("manager marker=1, manager credential read=1, in-process fixture lookup=1, read-only list=1, unexpected=0")
}

// The same per-provider adapter as the application, with counts of the two
// session-aware reads. There is only one synthetic provider and one login.
type dialogManagerReads struct {
	m                    *subauth.Manager
	id                   string
	markers, credentials atomic.Int32
}

func (a *dialogManagerReads) LoginMarker(ctx context.Context) (<-chan struct{}, error) {
	a.markers.Add(1)
	return a.m.CodexLoginMarker(ctx, a.id)
}

func (a *dialogManagerReads) RequestCredentials(ctx context.Context, login <-chan struct{}, rejected string) (codexauth.RequestCredentials, error) {
	a.credentials.Add(1)
	return a.m.CodexRequestCredentials(ctx, a.id, login, rejected)
}

func (a *dialogManagerReads) Token(ctx context.Context) (string, error) { return a.m.Token(ctx, a.id) }
func (a *dialogManagerReads) Rejected(ctx context.Context, token string) (string, error) {
	return a.m.Rejected(ctx, a.id, token)
}
func (a *dialogManagerReads) AccountID(ctx context.Context) (string, error) {
	return a.m.AccountID(ctx, a.id)
}
