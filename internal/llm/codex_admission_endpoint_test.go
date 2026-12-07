// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"net/http"
	"testing"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

// One synthetic principal. Replacing its lifetime does not change its
// identity. Only the local marker of the group is exposed to the endpoint.
type admissionEndpointLogin struct {
	*fakeCodexAuth
	afterRead func()
	group     <-chan struct{}
}

func (a *admissionEndpointLogin) Token(ctx context.Context, id string) (string, error) {
	r, err := a.fakeCodexAuth.Token(ctx, id)
	a.afterRead()
	return r, err
}

func (a *admissionEndpointLogin) CodexRequestCredentials(ctx context.Context, id string, expected <-chan struct{}, rejected string) (codexauth.RequestCredentials, error) {
	r, err := a.fakeCodexAuth.CodexRequestCredentials(ctx, id, expected, rejected)
	if err == nil {
		a.group = r.Login.Done()
	}
	a.afterRead()
	return r, err
}

type markerEndpoint struct {
	calls   int
	matched bool
}

func (e *markerEndpoint) stop(admitted, group, live <-chan struct{}) (*http.Response, error) {
	e.calls++
	e.matched = admitted != nil && admitted == group && group == live
	return nil, errAdmissionObserver
}

func TestCodexAdmissionLocalEndpoint(t *testing.T) {
	set := newSettings(t)
	name, typ := "local", model.ProviderCodexCompat
	if err := set.AckExperimental(t.Context(), typ, settings.ExperimentalTextVersion); err != nil {
		t.Fatal(err)
	}
	p, err := set.CreateProvider(t.Context(), settings.ProviderInput{Name: &name, Type: &typ})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range []string{"inference", "catalog"} {
		for _, when := range []string{"same_generation", "retired_during_read", "retired_at_handoff"} {
			if when == "retired_at_handoff" && entry != "inference" {
				continue // only inference exposes a sent hook
			}
			t.Run(entry+"/"+when, func(t *testing.T) {
				a := &admissionEndpointLogin{fakeCodexAuth: &fakeCodexAuth{fakeSubAuth: &fakeSubAuth{token: subTokA}, account: codexAcct}}
				admitted, _ := a.CodexLoginMarker(t.Context(), p.ID)
				a.afterRead = func() {
					if when == "retired_during_read" {
						a.startNextLogin()
					}
				}
				var end markerEndpoint
				hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					// Discard the whole request. No network, storage, header access,
					// or delegation to another transport, even on a regression.
					live, _ := a.CodexLoginMarker(t.Context(), p.ID)
					return end.stop(admitted, a.group, live)
				})}
				old := probeHTTP
				probeHTTP = hc
				t.Cleanup(func() { probeHTTP = old })
				c := NewWithSettings(set, nil, nil, t.TempDir(), hc)
				c.Backoff = nil
				c.SetSubscriptionAuth(a)
				t.Cleanup(func() { c.SetSubscriptionAuth(nil) })
				ctx := t.Context()
				if when == "retired_at_handoff" {
					ctx = WithSentHook(ctx, a.startNextLogin)
				}
				var err error
				if entry == "catalog" {
					_, err = ProbeCatalog(ctx, p)
				} else {
					_, err = c.Complete(WithTarget(ctx, model.LLMSnapshot{ProviderID: p.ID, Model: "local"}), "summary", "", "", false)
				}
				t.Logf("endpoints=%d grouped_labels_match=%t", end.calls, end.matched)
				if when == "same_generation" {
					if err == nil || end.calls != 1 || !end.matched {
						t.Fatal("the local endpoint must be reached once with the admitted group")
					}
				} else if end.calls != 0 || (codeOf(err) != CodeSubSignInNeeded && probeCode(err) != CodeSubSignInNeeded) {
					t.Fatal("a retired admission must require sign-in before reaching the endpoint")
				}
			})
		}
	}
}
