// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
package subauth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"lectureflow/internal/config"
	"lectureflow/internal/llm"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
)

type siwcUsageRows struct {
	n    int
	last llm.SubscriptionUsage
}

func (r *siwcUsageRows) RecordSubscriptionRequest(_ context.Context, u llm.SubscriptionUsage) error {
	r.n++
	r.last = u
	return nil
}

type siwcTestPool struct {
	onAcquire  func()
	onResponse func()
	waits      int
}

type siwcRoundTrip func(*http.Request) (*http.Response, error)

func (f siwcRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (p *siwcTestPool) Acquire(context.Context, string) (func(), error) {
	if p.onAcquire != nil {
		f := p.onAcquire
		p.onAcquire = nil
		f()
	}
	return func() {}, nil
}
func (p *siwcTestPool) NoteProviderWait(error) bool { p.waits++; return true }

func siwcWire(t *testing.T) (*env, *llm.HTTPClient, *llmtest.ResponsesServer, *siwcTestPool, context.Context) {
	t.Helper()
	withKey(t, 7)
	e := newEnv(t, map[string]string{"p1": plan})
	if st := e.login("p1"); st.State != LoginDone {
		t.Fatalf("login: %+v", st)
	}
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	set := settings.New(e.raw, cfg)
	if err := set.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	srv := llmtest.NewResponses(t)
	pool := &siwcTestPool{}
	c := llm.NewWithSettings(set, pool, nil, t.TempDir(), &http.Client{Transport: siwcRoundTrip(func(r *http.Request) (*http.Response, error) {
		resp, err := srv.Transport().RoundTrip(r)
		if pool.onResponse != nil {
			f := pool.onResponse
			pool.onResponse = nil
			f()
		}
		return resp, err
	})})
	c.SetSubscriptionAuth(e.m)
	t.Cleanup(func() { c.SetSubscriptionAuth(nil) })
	ctx := llm.WithTarget(t.Context(), model.LLMSnapshot{ProviderID: "p1", Model: "gpt-test-list"})
	return e, c, srv, pool, ctx
}

func siwcComplete(c *llm.HTTPClient, ctx context.Context) error {
	_, err := c.Complete(ctx, "summary", "system", "user", false)
	return err
}

func siwcLoginB(t *testing.T, e *env) {
	t.Helper()
	e.fa.mu.Lock()
	e.fa.subject = "sub_test_distinct_account_B"
	e.fa.email = "account_b@example.invalid"
	e.fa.mu.Unlock()
	if st := e.login("p1"); st.State != LoginDone {
		t.Fatal(st)
	}
	a, err := e.m.Account(t.Context(), "p1")
	if err != nil || a.Label != "account_b@example.invalid" {
		t.Fatalf("second sign-in was not B: %v, %v", a, err)
	}
}

func TestSIWCDropCacheRequeuesWithoutSignIn(t *testing.T) {
	e, c, srv, pool, ctx := siwcWire(t)
	pool.onAcquire = func() {
		_, err := useClient(e.m, ctx, "p1", false, func(entry *entry) (bool, error) {
			entry.c.DropCache()
			return true, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	err := siwcComplete(c, ctx)
	if _, ok := sched.AsProviderWait(err); !ok || pool.waits != 0 || len(srv.Hits()) != 0 {
		t.Fatalf("cache replacement stranded the stage: err %v, waits %d, hits %d", err, pool.waits, len(srv.Hits()))
	}
	if err := siwcComplete(c, ctx); err != nil || len(srv.Hits()) != 1 {
		t.Fatalf("current stored sign-in did not continue: %v, hits %d", err, len(srv.Hits()))
	}
}

func TestSIWCAdmissionBeforeCredentialRead(t *testing.T) {
	for _, mode := range []string{"switch", "signout", "renewal"} {
		t.Run(mode, func(t *testing.T) {
			e, c, srv, pool, ctx := siwcWire(t)
			oldToken, err := e.m.Token(ctx, "p1")
			if err != nil {
				t.Fatal(err)
			}
			var newToken string
			pool.onAcquire = func() {
				if mode == "renewal" {
					tok, err := e.m.Token(ctx, "p1")
					if err != nil {
						t.Fatal(err)
					}
					if _, err := e.m.Rejected(ctx, "p1", tok); err != nil {
						t.Fatal(err)
					}
				} else {
					if _, err := e.m.Logout(ctx, "p1"); err != nil {
						t.Fatal(err)
					}
					if mode == "switch" {
						siwcLoginB(t, e)
						newToken, err = e.m.Token(ctx, "p1")
						if err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			c.Backoff = nil
			err = siwcComplete(c, ctx)
			hits := srv.Hits()
			underB := len(hits) == 1 && newToken != "" && hits[0].Header.Get("Authorization") == "Bearer "+newToken && newToken != oldToken
			t.Logf("mode=%s hits=%d sent_under_B=%t err=%v", mode, len(hits), underB, err)
			if mode == "switch" && len(hits) == 1 && !underB {
				t.Fatal("the observed request did not carry B's token")
			}
			if mode == "renewal" {
				if err != nil || len(hits) != 1 {
					t.Fatalf("same login renewal cancelled: %v, %d hits", err, len(hits))
				}
			} else if err == nil || len(hits) != 0 {
				t.Fatalf("retired admission sent: %v, %d hits", err, len(hits))
			}
		})
	}
}

func TestSIWCAdmissionAtTransportHandoff(t *testing.T) {
	for _, mode := range []string{"switch", "signout"} {
		t.Run(mode, func(t *testing.T) {
			e, c, srv, _, ctx := siwcWire(t)
			oldToken, err := e.m.Token(ctx, "p1")
			if err != nil {
				t.Fatal(err)
			}
			ctx = llm.WithSentHook(ctx, func() {
				if _, err := e.m.Logout(ctx, "p1"); err != nil {
					t.Fatal(err)
				}
				if mode == "switch" {
					siwcLoginB(t, e)
				}
			})
			c.Backoff = nil
			err = siwcComplete(c, ctx)
			hits := srv.Hits()
			oldRevoked := len(hits) == 1 && hits[0].Header.Get("Authorization") == "Bearer "+oldToken
			t.Logf("mode=%s hits=%d sent_revoked_A=%t err=%v", mode, len(hits), oldRevoked, err)
			if len(hits) == 1 && !oldRevoked {
				t.Fatal("the observed request did not carry A's revoked token")
			}
			if err == nil || len(hits) != 0 {
				t.Fatalf("retired token sent: %v, %d hits", err, len(hits))
			}
		})
	}
}

func TestSIWCRetryStaysWithAdmittedLogin(t *testing.T) {
	e, c, srv, _, ctx := siwcWire(t)
	srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: 503, Body: `{"error":{"code":"server_error"}}`})
	c.Backoff = []time.Duration{time.Millisecond}
	c.Sleep = func(context.Context, time.Duration) error {
		if _, err := e.m.Logout(ctx, "p1"); err != nil {
			t.Fatal(err)
		}
		siwcLoginB(t, e)
		return nil
	}
	err := siwcComplete(c, ctx)
	hits := srv.Hits()
	t.Logf("hits=%d err=%v", len(hits), err)
	if err == nil || len(hits) != 1 {
		t.Fatalf("retry crossed login: %v, %d hits", err, len(hits))
	}
}

func TestSIWCLateErrorDoesNotChangeNewLogin(t *testing.T) {
	for _, status := range []int{429, 401} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			e, c, srv, pool, ctx := siwcWire(t)
			body := `{"error":{"code":"insufficient_quota"}}`
			if status == 401 {
				body = `{"error":{"code":"invalid_token"}}`
			}
			srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: status, Body: body})
			pool.onResponse = func() {
				if _, err := e.m.Logout(ctx, "p1"); err != nil {
					t.Fatal(err)
				}
				siwcLoginB(t, e)
			}
			c.Backoff = nil
			err := siwcComplete(c, ctx)
			a, aerr := e.m.Account(ctx, "p1")
			t.Logf("status=%d hits=%d waits=%d signed_in=%t err=%v", status, len(srv.Hits()), pool.waits, a.SignedIn(), err)
			if err == nil || aerr != nil || !a.SignedIn() || pool.waits != 0 || len(srv.Hits()) != 1 {
				t.Fatalf("late response affected new login: %v, %v, %d waits, %d hits", err, aerr, pool.waits, len(srv.Hits()))
			}
		})
	}
}

func TestSIWCLateSuccessfulAnswerKeepsProviderUsage(t *testing.T) {
	e, c, srv, pool, ctx := siwcWire(t)
	rows := &siwcUsageRows{}
	c.SetSubscriptionRecorder(rows)
	binderCalls := 0
	c.SetPlanUsageLoginBinder(func(string, <-chan struct{}) (func(model.PlanUsage), func() bool) {
		binderCalls++
		return nil, nil
	})
	pool.onResponse = func() {
		if _, err := e.m.Logout(ctx, "p1"); err != nil {
			t.Fatal(err)
		}
		siwcLoginB(t, e)
	}
	res, err := c.Complete(ctx, "summary", "system", "user", false)
	t.Logf("hits=%d usage_rows=%d binder_calls=%d waits=%d err=%v", len(srv.Hits()), rows.n, binderCalls, pool.waits, err)
	if err != nil || res.Text != llmtest.ResponsesDefaultText || len(srv.Hits()) != 1 || rows.n != 1 ||
		rows.last.ProviderID != "p1" || rows.last.UsageMissing || rows.last.PromptTokens != llmtest.DefaultResponsesUsage.Input ||
		binderCalls != 0 || pool.waits != 0 {
		t.Fatalf("late answer: result=%q err=%v, %d hits, %d rows, last=%+v, binder=%d, waits=%d",
			res.Text, err, len(srv.Hits()), rows.n, rows.last, binderCalls, pool.waits)
	}
}

type siwcHookAuth struct {
	*Manager
	afterMarker func()
}

func (a *siwcHookAuth) SIWCLoginMarker(ctx context.Context, id string) (<-chan struct{}, error) {
	marker, err := withClient(a.Manager, ctx, id, func(e *entry) (<-chan struct{}, error) {
		acc, err := e.c.Account(ctx)
		return acc.login, err
	})
	if a.afterMarker != nil {
		f := a.afterMarker
		a.afterMarker = nil
		f()
	}
	return marker, err
}
func (a *siwcHookAuth) SIWCRequestToken(ctx context.Context, id string, _ <-chan struct{}, rejected string) (string, error) {
	if rejected != "" {
		return a.Manager.Rejected(ctx, id, rejected)
	}
	return a.Manager.Token(ctx, id)
}

func TestSIWCCatalogAndConnectionAdmission(t *testing.T) {
	for _, connection := range []bool{false, true} {
		name := "catalog"
		if connection {
			name = "connection"
		}
		t.Run(name, func(t *testing.T) {
			e, c, srv, _, ctx := siwcWire(t)
			old := http.DefaultTransport
			http.DefaultTransport = srv.Transport()
			t.Cleanup(func() { http.DefaultTransport = old })
			auth := &siwcHookAuth{Manager: e.m, afterMarker: func() {
				if _, err := e.m.Logout(ctx, "p1"); err != nil {
					t.Fatal(err)
				}
				siwcLoginB(t, e)
			}}
			c.SetSubscriptionAuth(auth)
			p := model.Provider{ID: "p1", Name: "Provider p1", Type: plan}
			var err error
			if connection {
				r := llm.TestConnection(ctx, p, "gpt-test-list")
				if r.OK {
					t.Fatal("connection used the new login")
				}
				if r.ErrorInfo == nil {
					t.Fatal("connection returned no error info")
				}
				err = &siwcProbeError{code: r.ErrorInfo.Code}
			} else {
				_, err = llm.ProbeCatalog(ctx, p)
			}
			t.Logf("connection=%t hits=%d err=%v", connection, len(srv.Hits()), err)
			if err == nil || len(srv.Hits()) != 0 {
				t.Fatalf("catalog crossed login: %v, %d hits", err, len(srv.Hits()))
			}
		})
	}
}

func TestSIWCLateCatalogDoesNotBelongToNewLogin(t *testing.T) {
	e, c, srv, _, ctx := siwcWire(t)
	old := http.DefaultTransport
	http.DefaultTransport = siwcRoundTrip(func(r *http.Request) (*http.Response, error) {
		resp, err := srv.Transport().RoundTrip(r)
		if _, eerr := e.m.Logout(ctx, "p1"); eerr != nil {
			t.Fatal(eerr)
		}
		siwcLoginB(t, e)
		return resp, err
	})
	t.Cleanup(func() { http.DefaultTransport = old })
	_ = c
	p := model.Provider{ID: "p1", Name: "Provider p1", Type: plan}
	cat, err := llm.ProbeCatalog(ctx, p)
	t.Logf("hits=%d catalog=%d err=%v", len(srv.Hits()), len(cat), err)
	if err == nil || len(cat) != 0 || len(srv.Hits()) != 1 {
		t.Fatalf("old catalog accepted for new login: %v, %d models, %d hits", err, len(cat), len(srv.Hits()))
	}
}

type siwcProbeError struct{ code string }

func (e *siwcProbeError) Error() string { return e.code }
