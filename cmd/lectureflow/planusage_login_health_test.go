// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/codexusage"
	"lectureflow/internal/db"
	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/subauth"
)

type healthStore struct {
	db.Store
	db.OAuthCredentialStore
	original      []byte
	reads, writes atomic.Int32
}

func (s *healthStore) GetOAuthCredential(context.Context, string, string) (db.OAuthCredential, error) {
	s.reads.Add(1)
	return db.OAuthCredential{Secret: bytes.Clone(s.original)}, nil
}
func (s *healthStore) PutOAuthCredential(context.Context, db.OAuthCredential) error {
	s.writes.Add(1)
	return errors.New("unexpected write")
}
func (s *healthStore) DeleteOAuthCredential(context.Context, string) error {
	s.writes.Add(1)
	return errors.New("unexpected write")
}

// A catalog observer never releases a successful credential, even if a check regresses.
type healthObserver struct {
	*subauth.Manager
	observed, escaping int
}

func (o *healthObserver) Token(ctx context.Context, id string) (string, error) {
	o.observed++
	v, err := o.Manager.Token(ctx, id)
	if v != "" || err == nil {
		o.escaping++
		return "", errors.New("stopped at observation boundary")
	}
	return "", err
}
func (o *healthObserver) CodexRequestCredentials(ctx context.Context, id string, g <-chan struct{}, rej string) (codexauth.RequestCredentials, error) {
	o.observed++
	v, err := o.Manager.CodexRequestCredentials(ctx, id, g, rej)
	if v.AccessToken != "" || err == nil {
		o.escaping++
		err = errors.New("stopped at observation boundary")
	}
	return codexauth.RequestCredentials{}, err
}
func (o *healthObserver) CodexLoginMarker(ctx context.Context, id string) (<-chan struct{}, error) {
	o.observed++
	v, err := o.Manager.CodexLoginMarker(ctx, id)
	if v != nil || err == nil {
		o.escaping++
		err = errors.New("stopped at observation boundary")
	}
	return nil, err
}

type healthLookup model.Provider

func (p healthLookup) Provider(id string) (model.Provider, bool) {
	return model.Provider(p), p.ID == id
}

type healthTransport func(*http.Request) (*http.Response, error)

func (f healthTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestUsageAndCatalogRequireSignInAfterReload(t *testing.T) {
	ctx := t.Context()
	p := model.Provider{ID: "fixture", Name: "fixture", Type: model.ProviderCodexCompat}
	original, _ := json.Marshal(map[string]any{"v": 1, "client_id": codexauth.ClientID, "account_id": "fixture", "refresh_token": "local-original"})
	st := &healthStore{original: original}
	claims := base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/auth":{"chatgpt_account_id":"fixture","chatgpt_account_is_fedramp":true}}`))
	answer, _ := json.Marshal(map[string]string{"id_token": "e30." + claims + ".local", "access_token": "local-answer", "refresh_token": "local-rotation"})
	var answers, other atomic.Int32
	m := subauth.New(subauth.Options{Settings: healthLookup(p), Store: st, ExperimentalAcked: func(string) bool { return true }, Codex: func(_ string, cfg *codexauth.Config) {
		cfg.Transport = healthTransport(func(*http.Request) (*http.Response, error) {
			if answers.Add(1) != 1 {
				return nil, errors.New("unexpected lookup")
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(answer))}, nil
		})
	}})
	defer m.Close()
	if v, err := m.Token(ctx, p.ID); v != "" || err == nil {
		t.Fatal("refresh did not require sign-in")
	}
	m.Forget(p.ID)
	a, err := m.Account(ctx, p.ID)
	if err != nil || a.State != subauth.AuthExpired || a.Err == nil || !a.Err.NeedsUser() {
		t.Fatal("replacement client did not expose provider_auth disposition")
	}
	q := codexusage.New(codexusage.Options{Auth: codexUsageAuth{m, p.ID}, Transport: healthTransport(func(*http.Request) (*http.Response, error) {
		other.Add(1)
		return nil, errors.New("unexpected usage read")
	})})
	if u, err := q.Usage(ctx); u.Available || err == nil {
		t.Fatal("usage visible from the ended login")
	}
	o := &healthObserver{Manager: m}
	var client llm.HTTPClient
	client.SetSubscriptionAuth(o)
	defer client.SetSubscriptionAuth(nil)
	if models, err := llm.ProbeCatalog(ctx, p); len(models) != 0 || err == nil || o.observed == 0 || o.escaping != 0 {
		t.Fatal("catalog did not stop at the ended login")
	}
	if st.reads.Load() != 1 || st.writes.Load() != 0 || answers.Load() != 1 || other.Load() != 0 || !bytes.Equal(st.original, original) {
		t.Fatalf("store reads=%d writes=%d local answers=%d usage transport=%d", st.reads.Load(), st.writes.Load(), answers.Load(), other.Load())
	}
}
