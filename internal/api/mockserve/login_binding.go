// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"

	"lectureflow/internal/api"
	"lectureflow/internal/model"
)

// The mock's HTTP projection of the frozen login_binding field. Explicit
// fields at the outer level take precedence over embedded fields in JSON,
// including after the shared ProviderAuthView gains the same field. Its
// String, GoString and LogValue continue to report just the auth state.
type mockLoginAuth struct {
	api.ProviderAuthView
	LoginBinding string `json:"login_binding,omitempty"`
}

type mockLoginProvider struct {
	api.ProviderView
	Auth *mockLoginAuth `json:"auth,omitempty"`
}

type mockLoginAccount struct {
	Auth mockLoginAuth `json:"auth"`
	api.ProviderAccountView
}

type mockLoginSettings struct {
	api.Settings
	Providers []mockLoginProvider `json:"providers"`
}

func (st *store) loginAuth(p api.ProviderView, auth api.ProviderAuthView) mockLoginAuth {
	v := mockLoginAuth{ProviderAuthView: auth}
	kind := model.CapsFor(p.Type).Auth
	if auth.State != api.AuthStateSignedIn || (kind != model.AuthOAuthSIWC && kind != model.AuthOAuthCodex) {
		return v
	}
	// Account replacement on login/logout also replaces its reference.
	// It is not the credit-list binding, and it contains no account data.
	a := st.oaiSt().acc[p.ID]
	if a != nil && a.state == api.AuthStateSignedIn {
		if a.loginBinding == "" {
			a.loginBinding = rand.Text()
		}
		v.LoginBinding = a.loginBinding
	}
	return v
}

func (st *store) loginProviderView(p api.ProviderView) mockLoginProvider {
	v := mockLoginProvider{ProviderView: p}
	if p.Auth != nil {
		a := st.loginAuth(p, *p.Auth)
		v.Auth = &a
	}
	return v
}

func (st *store) loginAccountView(p api.ProviderView, a api.ProviderAccountView) mockLoginAccount {
	return mockLoginAccount{ProviderAccountView: a, Auth: st.loginAuth(p, a.Auth)}
}

func (st *store) loginProviders(ps []api.ProviderView) []mockLoginProvider {
	vs := make([]mockLoginProvider, 0, len(ps))
	for _, p := range ps {
		vs = append(vs, st.loginProviderView(p))
	}
	return vs
}

// Project only views that actually expose auth. Snapshot while st.mu is
// still held: a concurrent replacement cannot mix two logins in a reply.
func (st *store) loginBoundResponse(id string, v any) any {
	switch r := v.(type) {
	case api.ProviderAccountView:
		if p, ok := st.providerByID(id); ok {
			return st.loginAccountView(p, r)
		}
	case api.ProviderView:
		return st.loginProviderView(r)
	case []api.ProviderView:
		return st.loginProviders(r)
	case api.Settings:
		return mockLoginSettings{Settings: r, Providers: st.loginProviders(r.Providers)}
	}
	return v
}

// Only a zero-byte body means legacy logout. Do not trim the reference,
// or treat a malformed request (including a whitespace-only body) as one.
func logoutBinding(w http.ResponseWriter, r *http.Request) (*string, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err == nil && len(b) == 0 {
		return nil, nil
	}
	var in map[string]*string
	if err != nil || json.Unmarshal(b, &in) != nil || len(in) != 1 || in["login_binding"] == nil {
		return nil, codedErr(http.StatusBadRequest, "request.bad_json", nil, "")
	}
	return in["login_binding"], nil
}
