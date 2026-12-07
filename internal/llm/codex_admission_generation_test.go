// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
)

// Mark the two local client instances when the real manager constructs them.
// The store has no backing data. Every lookup stops at this observer.
type admissionReadObserver struct {
	db.Store
	db.OAuthCredentialStore
	current, observed string
	caller            atomic.Pointer[string]
	reads             int
}

var errAdmissionObserver = errors.New("stopped at the local observer")

func (o *admissionReadObserver) GetOAuthCredential(context.Context, string, string) (empty db.OAuthCredential, err error) {
	o.reads++
	if marker := o.caller.Load(); marker != nil {
		o.observed = *marker
	}
	return empty, errAdmissionObserver
}

func TestCodexInferenceAdmissionGeneration(t *testing.T) {
	checkCodexAdmissionGeneration(t, func(ctx context.Context, c *HTTPClient, p model.Provider) error {
		ctx = WithTarget(ctx, model.LLMSnapshot{ProviderID: p.ID, Model: "local-model"})
		_, err := c.Complete(ctx, "summary", "", "", false)
		return err
	})
}

func TestCodexCatalogAdmissionGeneration(t *testing.T) {
	checkCodexAdmissionGeneration(t, func(ctx context.Context, _ *HTTPClient, p model.Provider) error {
		_, err := ProbeCatalog(ctx, p)
		return err
	})
}

func checkCodexAdmissionGeneration(t *testing.T, enter func(context.Context, *HTTPClient, model.Provider) error) {
	t.Helper()
	set := newSettings(t)
	name, kind := "local", model.ProviderCodexCompat
	if err := set.AckExperimental(t.Context(), kind, settings.ExperimentalTextVersion); err != nil {
		t.Fatal(err)
	}
	p, err := set.CreateProvider(t.Context(), settings.ProviderInput{Name: &name, Type: &kind})
	if err != nil {
		t.Fatal(err)
	}
	for _, rotate := range []bool{false, true} {
		name := "same_generation"
		if rotate {
			name = "retired_before_lookup"
		}
		t.Run(name, func(t *testing.T) {
			store := &admissionReadObserver{}
			var created, transportCalls, sendHooks int
			var lastTransportGeneration, admitted string
			var onAdmission func()
			observeTransport := func(marker string) (*http.Response, error) {
				transportCalls++
				lastTransportGeneration = marker
				return nil, errAdmissionObserver
			}
			m := subauth.New(subauth.Options{
				Store: store, Settings: set,
				ExperimentalAcked: func(ptype string) bool {
					ok, err := set.ExperimentalAcked(ptype)
					if ok && err == nil && onAdmission != nil {
						run := onAdmission
						onAdmission = nil
						run()
					}
					return ok && err == nil
				},
				Codex: func(_ string, cfg *codexauth.Config) {
					created++
					marker := "g1"
					if created == 2 {
						marker = "g2"
					}
					store.current = marker
					// Only one client can own this store at a time: the manager
					// drains the retiring entry before constructing the next one.
					// A cold LoginMarker reads before consulting its clock.
					store.caller.Store(&marker)
					// On paths that consult the clock it also marks the caller.
					cfg.Now = func() time.Time {
						store.caller.Store(&marker)
						return time.Now()
					}
					cfg.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) { return observeTransport(marker) })
				},
			})
			t.Cleanup(m.Close)
			// A local account lookup creates g1. The observer supplies only an error,
			// so the next store lookup remains observable even in the same instance.
			if _, err := m.Account(t.Context(), p.ID); err != nil || created != 1 || store.reads != 1 || store.current != "g1" {
				t.Fatal("could not establish the first local client at the store observer")
			}
			store.reads, store.observed = 0, ""
			// The normal notice admission returns the actual settings verdict. The
			// observation is of the local client lifetime at that point in the call.
			onAdmission = func() {
				admitted = store.current
				if rotate {
					// Retire only this empty in-memory client, using its normal lifecycle.
					m.Forget(p.ID)
				}
			}
			hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return observeTransport(store.current) })}
			oldProbe := probeHTTP
			probeHTTP = hc
			t.Cleanup(func() { probeHTTP = oldProbe })
			c := NewWithSettings(set, nil, nil, t.TempDir(), hc)
			c.Backoff = nil
			c.SetSubscriptionAuth(m)
			t.Cleanup(func() { c.SetSubscriptionAuth(nil) })
			ctx := WithSentHook(t.Context(), func() { sendHooks++ })
			err := enter(ctx, c, p)
			changed := errors.Is(err, codexauth.ErrLoginChanged)
			t.Logf("admitted=%s clients=%d reads=%d observed=%q send_hooks=%d transport=%d transport_generation=%q explicit_change=%t",
				admitted, created, store.reads, store.observed, sendHooks, transportCalls, lastTransportGeneration, changed)
			if err == nil || admitted != "g1" || created > 2 || sendHooks != 0 || transportCalls != 0 {
				t.Fatal("expected the public entry to stop before send with the empty store")
			}
			if !rotate && (created != 1 || store.reads != 1 || store.observed != admitted) {
				t.Fatal("the same-generation control must reach the local observer exactly once in g1")
			}
			if rotate && (store.reads != 0 || codeOf(err) != CodeSubSignInNeeded) {
				t.Errorf("retired admission: reads=%d in %q; want zero and a sign-in wait", store.reads, store.observed)
			}
		})
	}
}
