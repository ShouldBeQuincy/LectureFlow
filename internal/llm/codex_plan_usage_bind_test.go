// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/sched"
)

// The sign-in manager offers both a single-generation read and the older
// individual reads. Stop at whichever boundary the caller selects.
type codexReadCounter struct {
	generation                        chan struct{}
	grouped, token, account, rejected int
	wrongGeneration                   bool
}

var errStopCodexRead = errors.New("stopped at the local read boundary")

func (a *codexReadCounter) CodexLoginMarker(context.Context, string) (<-chan struct{}, error) {
	return a.generation, nil
}

func (a *codexReadCounter) CodexRequestCredentials(_ context.Context, _ string, expected <-chan struct{}, _ string) (codexauth.RequestCredentials, error) {
	a.grouped++
	// The *call* must already have pinned a non-nil marker at admission.
	a.wrongGeneration = expected != a.generation
	return codexauth.RequestCredentials{}, errStopCodexRead
}

func (a *codexReadCounter) Token(context.Context, string) (string, error) {
	a.token++
	return "", errStopCodexRead
}

func (a *codexReadCounter) AccountID(context.Context, string) (string, error) {
	a.account++
	return "", errStopCodexRead
}

func (a *codexReadCounter) Rejected(context.Context, string, string) (string, error) {
	a.rejected++
	return "", errStopCodexRead
}

func TestCodexWireUsesGenerationBoundCredentialRead(t *testing.T) {
	p := model.Provider{ID: codexProvider, Type: model.ProviderCodexCompat}
	for _, entry := range []string{"inference", "catalog"} {
		t.Run(entry, func(t *testing.T) {
			a := &codexReadCounter{generation: make(chan struct{})}
			transportCalls := 0
			stop := roundTripFunc(func(*http.Request) (*http.Response, error) {
				transportCalls++
				return nil, errStopCodexRead
			})
			var err error
			switch entry {
			case "inference":
				c := &HTTPClient{http: &http.Client{Transport: stop}}
				c.SetSubscriptionAuth(a)
				t.Cleanup(func() { c.SetSubscriptionAuth(nil) })
				_, err = c.completeResponses(t.Context(), target{ptype: p.Type, providerID: p.ID, model: "local"}, "summary", "", "", false)
			case "catalog":
				old := probeHTTP
				probeHTTP = &http.Client{Transport: stop}
				t.Cleanup(func() { probeHTTP = old })
				_, err = fetchCatalog(t.Context(), p, a)
			}
			if err == nil || a.grouped != 1 || a.token != 0 || a.account != 0 || a.rejected != 0 || a.wrongGeneration || transportCalls != 0 {
				t.Fatalf("stopped=%t grouped=%d token=%d account=%d rejected=%d wrong_generation=%t transport=%d; want true,1,0,0,0,false,0",
					err != nil, a.grouped, a.token, a.account, a.rejected, a.wrongGeneration, transportCalls)
			}
		})
	}
}

func TestCodexRequiresGroupedAuth(t *testing.T) {
	reader := &codexReadCounter{}
	legacy := struct {
		SubscriptionAuth
		SubscriptionAccount
	}{reader, reader}
	p := model.Provider{ID: codexProvider, Type: model.ProviderCodexCompat}
	var endpoints int
	hc := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { endpoints++; return nil, errStopCodexRead })}
	old := probeHTTP
	probeHTTP = hc
	t.Cleanup(func() { probeHTTP = old })
	c := &HTTPClient{http: hc}
	c.SetSubscriptionAuth(legacy)
	t.Cleanup(func() { c.SetSubscriptionAuth(nil) })
	_, infer := c.completeResponses(t.Context(), target{providerID: p.ID, ptype: p.Type, model: "local"}, "summary", "", "", false)
	_, catalog := ProbeCatalog(t.Context(), p)
	if codeOf(infer) != CodeWireUnavailable || probeCode(catalog) != CodeWireUnavailable || reader.token+reader.account+reader.rejected != 0 || endpoints != 0 {
		t.Fatalf("without grouped source: inference=%s catalog=%s individual_reads=%d", codeOf(infer), probeCode(catalog), reader.token+reader.account+reader.rejected)
	}
}

func TestCodexUsageBindsBeforeCredentialRead(t *testing.T) {
	usage := planusage.New(planusage.Options{})
	t.Cleanup(usage.Close)
	var binds, reads, deliveries int
	c := &HTTPClient{}
	c.SetPlanUsageSinkFactory(func(id string) func(model.PlanUsage) {
		binds++
		receiver := usage.BindNote(id)
		return func(u model.PlanUsage) {
			deliveries++
			receiver(u)
		}
	})
	d := &responsesDialect{header: func(context.Context) (http.Header, error) {
		reads++
		if binds != reads {
			t.Errorf("at read %d there were %d receiver bindings", reads, binds)
		}
		if reads == 1 {
			// Only the in-memory generation changes, at the read boundary.
			usage.Reset(codexProvider)
			n := 22.0
			usage.Note(codexProvider, model.PlanUsage{Available: true, Windows: []model.PlanWindow{{ID: "primary", UsedPercent: &n}}})
		}
		return nil, nil
	}}
	c.bindPlanUsage(d, codexProvider)
	for i, tc := range []struct {
		report string
		want   float64
	}{{"11", 22}, {"33", 33}} {
		if _, err := d.header(t.Context()); err != nil {
			t.Fatal(err)
		}
		// Feed only a usage measurement to the observer. No request is made.
		d.observe(0, http.Header{"X-Codex-Primary-Used-Percent": {tc.report}})
		if got := usedPercent(t, usage); got != tc.want || binds != i+1 || reads != i+1 || deliveries != i+1 {
			t.Errorf("observation %d: cache=%g (want %g), binds=%d reads=%d deliveries=%d (want %d each)", i+1, got, tc.want, binds, reads, deliveries, i+1)
		}
	}
}

// gatePool holds every Acquire until gate closes; entered gets one value
// per Acquire that started waiting (the request has queued: its dialect is
// built, no credential was fetched yet).
type gatePool struct {
	fakePool
	gate    chan struct{}
	entered chan struct{}
}

func (p *gatePool) Acquire(ctx context.Context, provider string) (func(), error) {
	select {
	case p.entered <- struct{}{}:
	default:
	}
	select {
	case <-p.gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return p.fakePool.Acquire(ctx, provider)
}

var _ sched.APIPool = (*gatePool)(nil)

// usedPercent is the provider's primary window as the usage service holds
// it (-1: no window).
func usedPercent(t *testing.T, usage *planusage.Service) float64 {
	t.Helper()
	u, ok := usage.Get(codexProvider)
	if !ok || len(u.Windows) != 1 || u.Windows[0].UsedPercent == nil {
		return -1
	}
	return *u.Windows[0].UsedPercent
}

// A queue slot cannot transfer a call into a subsequent sign-in. Only a new
// admission can publish the new generation's 73% snapshot.
func TestCodexPlanUsageQueuedAcrossSignIn(t *testing.T) {
	e := newCodexEnv(t)
	usage := planusage.New(planusage.Options{})
	defer usage.Close()
	e.c.SetPlanUsageSinkFactory(usage.BindNote)
	gp := &gatePool{gate: make(chan struct{}), entered: make(chan struct{}, 1)}
	e.c.pool = gp
	var endpoints int
	e.c.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		endpoints++ // no read of the request and no downstream transport
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}, "X-Codex-Primary-Used-Percent": {"73"}}, Body: io.NopCloser(strings.NewReader(llmtest.ResponsesSSE("ok", nil)))}, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := e.complete(ctx, false)
		done <- err
	}()
	select {
	case <-gp.entered:
	case err := <-done:
		t.Fatalf("the request ended before it queued: %v", err)
	case <-ctx.Done():
		t.Fatal("the request did not queue")
	}
	e.cauth.startNextLogin() // same principal; only its local lifetime changes
	usage.Reset(codexProvider)
	close(gp.gate)
	select {
	case err := <-done:
		w, ok := sched.AsProviderWait(err)
		if !ok || w.Reason != model.WaitProviderAuth || codeOf(err) != CodeSubSignInNeeded || endpoints != 0 {
			t.Fatalf("retired: wait=%t endpoints=%d; want provider_auth and zero endpoints", ok, endpoints)
		}
	case <-ctx.Done():
		t.Fatal("the request did not finish")
	}
	if _, ok := usage.Get(codexProvider); ok {
		t.Fatal("the retired call changed the new snapshot")
	}
	if _, err := e.complete(ctx, false); err != nil || endpoints != 1 {
		t.Fatalf("new admission: ok=%t endpoints=%d; want true,1", err == nil, endpoints)
	}
	if got := usedPercent(t, usage); got != 73 {
		t.Fatalf("the new sign-in's own answer was dropped: %v%%, want 73%%", got)
	}
}

// A refused token renewed within one sign-in (HTTP 401, then the renewed
// token) is the same sign-in: the second attempt's answer counts.
func TestCodexPlanUsageAcrossTokenRenewal(t *testing.T) {
	e := newCodexEnv(t)
	usage := planusage.New(planusage.Options{})
	defer usage.Close()
	e.c.SetPlanUsageSinkFactory(usage.BindNote)
	e.srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: http.StatusUnauthorized, Body: `{"error":{"code":"invalid_token"}}`},
		llmtest.ResponsesAnswer{Header: http.Header{"X-Codex-Primary-Used-Percent": {"42"}}})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := e.complete(ctx, false); err != nil {
		t.Fatal(err)
	}
	if hits := e.posts(); len(hits) != 2 || hits[1].Header.Get("Authorization") != "Bearer "+subTokB {
		t.Fatalf("expected one renewal: %d requests", len(hits))
	}
	if got := usedPercent(t, usage); got != 42 {
		t.Fatalf("the renewed attempt's answer was dropped: %v%%, want 42%%", got)
	}
}
