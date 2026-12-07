// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

// Independent review (2026-12-01, task/p4-tier, "快速回应"): the request body
// of both dialects with the switch on is the body with it off plus the one
// field, nothing else; the headers do not change; a refusal is reported and
// not retried without the field; the switch is never changed by the client;
// a catalog that no longer lists the tier fails before anything is sent;
// the call log keeps the requested and the reported tier.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"lectureflow/internal/db"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
)

const reviewTierField = `,"service_tier":"priority"`

func TestReviewFastTierBodyIsOffBodyPlusOneField(t *testing.T) {
	reqs := []responsesRequest{
		{model: "gpt-test", instructions: respSystem, input: respUser},
		{model: "gpt-test", instructions: respSystem, input: respUser, effort: "low"},
		{model: "gpt-test", instructions: respSystem, input: respUser, effort: "high", format: &responsesFormat{schema: json.RawMessage(respSchema), strict: true}},
	}
	dialects := []struct {
		name string
		mk   func(responsesFields) *responsesDialect
	}{{"codex", codexTestDialect}, {"official", respDialect}}
	for _, d := range dialects {
		for _, fields := range []responsesFields{{}, {reasoning: true}, {reasoning: true, textFormat: true}} {
			for i, r := range reqs {
				off, droppedOff, errOff := d.mk(fields).buildBody(r)
				on := r
				on.fastResponse = true
				fast, droppedOn, errOn := d.mk(fields).buildBody(on)
				if (errOff == nil) != (errOn == nil) || strings.Join(droppedOff, ",") != strings.Join(droppedOn, ",") {
					t.Fatalf("%s %+v #%d: off (%v %v) on (%v %v)", d.name, fields, i, droppedOff, errOff, droppedOn, errOn)
				}
				if errOff != nil {
					continue
				}
				if bytes.Contains(off, []byte("service_tier")) {
					t.Errorf("%s %+v #%d: off body names a tier: %s", d.name, fields, i, off)
				}
				if n := bytes.Count(fast, []byte(reviewTierField)); n != 1 {
					t.Fatalf("%s %+v #%d: %d tier fields: %s", d.name, fields, i, n, fast)
				}
				if got := bytes.Replace(fast, []byte(reviewTierField), nil, 1); !bytes.Equal(got, off) {
					t.Errorf("%s %+v #%d: on body minus the tier is not the off body:\n on: %s\noff: %s", d.name, fields, i, fast, off)
				}
			}
		}
	}
}

// reviewTierSettings: a settings service holding one provider of ptype and
// the catalog given as its probe cache (no cache when catalog is nil).
func reviewTierSettings(t *testing.T, ptype string, catalog []model.CatalogModel) (*settings.Service, model.Provider) {
	t.Helper()
	ctx := t.Context()
	st, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.SetKV(context.Background(), model.KVSettingsImported, "1"); err != nil {
		t.Fatal(err)
	}
	set, err := settings.Open(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	set.Config().DataDir = t.TempDir()
	if model.CapsFor(ptype).Experimental {
		if err := set.AckExperimental(ctx, ptype, settings.ExperimentalTextVersion); err != nil {
			t.Fatal(err)
		}
	}
	name := "Review " + ptype
	p, err := set.CreateProvider(ctx, settings.ProviderInput{Type: &ptype, Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	if catalog != nil {
		var ids []string
		for _, c := range catalog {
			ids = append(ids, c.ID)
		}
		if err := set.SetProbedModels(ctx, p.ID, model.ProbedModels{Models: ids, Catalog: catalog}); err != nil {
			t.Fatal(err)
		}
	}
	return set, p
}

func reviewPriorityCatalog() []model.CatalogModel {
	return []model.CatalogModel{{ID: subModel, ServiceTiers: &[]model.ServiceTier{{ID: "priority", Name: "Fast", Description: "1.5x speed, increased usage"}}}}
}

// volatileHeaders are the headers that differ between two requests with the
// same settings (ids made per request).
func volatileHeaders(a, b http.Header) map[string]bool {
	out := map[string]bool{}
	for k := range a {
		if strings.Join(a[k], "\x00") != strings.Join(b[k], "\x00") {
			out[k] = true
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			out[k] = true
		}
	}
	return out
}

func reviewHeaderNames(h http.Header) []string {
	var out []string
	for k := range h {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

type reviewWire struct {
	name string
	env  func(t *testing.T) *subEnv
	host string
}

func reviewWires() []reviewWire {
	return []reviewWire{
		{"codex", func(t *testing.T) *subEnv { return newCodexEnv(t).subEnv }, "chatgpt.com"},
		{"official", newSubEnv, "api.openai.com"},
	}
}

// Both dialects, end to end: the field only with the switch on; the same
// headers; the official dialect only ever asks api.openai.com.
func TestReviewFastTierWireBodiesAndHeaders(t *testing.T) {
	for _, w := range reviewWires() {
		t.Run(w.name, func(t *testing.T) {
			e := w.env(t)
			set, p := reviewTierSettings(t, e.tg.ptype, reviewPriorityCatalog())
			e.c.set = set
			e.tg.providerID, e.tg.providerName = p.ID, p.Name
			for _, fast := range []bool{false, false, true} {
				e.tg.fastResponse = fast
				if _, err := e.complete(t.Context(), false); err != nil {
					t.Fatalf("fast=%v: %v", fast, err)
				}
			}
			posts := e.posts()
			if len(posts) != 3 {
				t.Fatalf("%d posts", len(posts))
			}
			for i, h := range posts {
				has := bytes.Contains(h.Body, []byte(`"service_tier":"priority"`))
				if has != (i == 2) || bytes.Count(h.Body, []byte("service_tier")) > 1 {
					t.Errorf("post %d: service_tier present=%v: %s", i, has, h.Body)
				}
				if h.Host != w.host {
					t.Errorf("post %d went to %q", i, h.Host)
				}
			}
			if got := bytes.Replace(posts[2].Body, []byte(reviewTierField), nil, 1); !bytes.Equal(got, posts[0].Body) {
				t.Errorf("the on body minus the field differs from the off body:\n on: %s\noff: %s", posts[2].Body, posts[0].Body)
			}
			vol := volatileHeaders(posts[0].Header, posts[1].Header)
			if strings.Join(reviewHeaderNames(posts[0].Header), ",") != strings.Join(reviewHeaderNames(posts[2].Header), ",") {
				t.Errorf("header names differ:\noff %v\non  %v", reviewHeaderNames(posts[0].Header), reviewHeaderNames(posts[2].Header))
			}
			for k := range posts[2].Header {
				if !vol[k] && strings.Join(posts[0].Header[k], "\x00") != strings.Join(posts[2].Header[k], "\x00") {
					t.Errorf("header %s: off %q on %q", k, posts[0].Header[k], posts[2].Header[k])
				}
			}
			for _, h := range e.srv.Hits() {
				if h.Host != w.host {
					t.Errorf("%s %s went to %q", h.Method, h.Path, h.Host)
				}
			}
		})
	}
}

// A refusal of the field is told as it is: one request, no second one
// without the field, and nothing changes the role's setting.
func TestReviewFastTierRefusalIsNotRetriedWithoutTheField(t *testing.T) {
	refusal := `{"error":{"message":"Unsupported value: 'service_tier' does not support 'priority' with this model.","type":"invalid_request_error","param":"service_tier","code":"unsupported_value"}}`
	for _, w := range reviewWires() {
		for _, a := range []llmtest.ResponsesAnswer{
			{Mode: llmtest.ResponsesHTTPError, Status: http.StatusBadRequest, Body: refusal},
			{Mode: llmtest.ResponsesErrorEvent, Code: "unsupported_value", Param: "service_tier"},
			{Mode: llmtest.ResponsesFailed, Code: "invalid_request_error"},
		} {
			t.Run(w.name, func(t *testing.T) {
				e := w.env(t)
				set, p := reviewTierSettings(t, e.tg.ptype, reviewPriorityCatalog())
				e.c.set = set
				if err := set.SetRole(t.Context(), model.RoleTranslate, p.ID, subModel, model.RoleParams{FastResponse: true}); err != nil {
					t.Fatal(err)
				}
				e.srv.SetDefault(a)
				_, err := e.c.Complete(t.Context(), model.RoleTranslate, subSystem, subUser, false)
				if err == nil {
					t.Fatal("a refused request succeeded")
				}
				posts := e.posts()
				if len(posts) == 0 {
					t.Fatal("nothing was sent")
				}
				for i, h := range posts {
					if !bytes.Contains(h.Body, []byte(`"service_tier":"priority"`)) {
						t.Errorf("mode %d: post %d of %d left the tier out: %s", a.Mode, i, len(posts), h.Body)
					}
				}
				tg, terr := set.RoleTarget(model.RoleTranslate)
				if terr != nil || !tg.Params.FastResponse {
					t.Errorf("the role's switch changed after a refusal: %+v %v", tg.Params, terr)
				}
				t.Logf("mode %d: %d post(s), error: %v", a.Mode, len(posts), err)
			})
		}
	}
}

// Throttling and server errors are retried with the field as it was; the
// switch stays on in the settings.
func TestReviewFastTierRetriesKeepTheField(t *testing.T) {
	for _, w := range reviewWires() {
		t.Run(w.name, func(t *testing.T) {
			e := w.env(t)
			set, p := reviewTierSettings(t, e.tg.ptype, reviewPriorityCatalog())
			e.c.set = set
			if err := set.SetRole(t.Context(), model.RoleTranslate, p.ID, subModel, model.RoleParams{FastResponse: true}); err != nil {
				t.Fatal(err)
			}
			e.srv.Next(
				llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: http.StatusTooManyRequests, Body: `{"error":{"message":"slow down","type":"rate_limit_exceeded"}}`},
				llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: http.StatusBadGateway, Body: `{"error":{"message":"bad gateway"}}`},
			)
			if _, err := e.c.Complete(t.Context(), model.RoleTranslate, subSystem, subUser, false); err != nil {
				t.Fatalf("after two transient failures: %v", err)
			}
			posts := e.posts()
			if len(posts) != 3 {
				t.Fatalf("%d posts, want 3", len(posts))
			}
			for i, h := range posts {
				if !bytes.Contains(h.Body, []byte(`"service_tier":"priority"`)) {
					t.Errorf("post %d left the tier out: %s", i, h.Body)
				}
			}
			if tg, err := set.RoleTarget(model.RoleTranslate); err != nil || !tg.Params.FastResponse {
				t.Errorf("the role's switch changed: %+v %v", tg.Params, err)
			}
		})
	}
}

// The catalog no longer lists the tier (or is unknown): the request fails
// before anything is sent, permanently; nothing is sent without the field.
func TestReviewFastTierCatalogWithoutTierSendsNothing(t *testing.T) {
	for _, w := range reviewWires() {
		for name, cat := range map[string][]model.CatalogModel{
			"no cache":     nil,
			"old cache":    {{ID: subModel}},
			"empty tiers":  {{ID: subModel, ServiceTiers: &[]model.ServiceTier{}}},
			"ultrafast":    {{ID: subModel, ServiceTiers: &[]model.ServiceTier{{ID: "ultrafast"}}}},
			"other models": {{ID: "gpt-other", ServiceTiers: &[]model.ServiceTier{{ID: "priority"}}}},
		} {
			t.Run(w.name+"/"+name, func(t *testing.T) {
				e := w.env(t)
				set, p := reviewTierSettings(t, e.tg.ptype, cat)
				e.c.set = set
				e.tg.providerID, e.tg.providerName = p.ID, p.Name
				e.tg.fastResponse = true
				_, err := e.complete(t.Context(), false)
				if err == nil || !sched.IsPermanent(err) {
					t.Fatalf("want a permanent error: %v", err)
				}
				if n := len(e.posts()); n != 0 {
					t.Fatalf("%d posts sent", n)
				}
				var ce *model.CodedError
				if !errors.As(err, &ce) {
					t.Fatalf("not a coded error: %v", err)
				}
				if ce.Info.Code != CodeSubFastResponseUnavailable {
					t.Errorf("stale tier code %q, want %q", ce.Info.Code, CodeSubFastResponseUnavailable)
				}
				t.Logf("code %q params %v error %v", ce.Info.Code, ce.Info.Params, ce.Err)
			})
		}
	}
}

// The call log keeps what was asked for and what the service says it used;
// a different answer is only noted.
func TestReviewFastTierCallLog(t *testing.T) {
	sse := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_r\",\"status\":\"in_progress\",\"service_tier\":\"auto\"}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_r\",\"status\":\"completed\",\"service_tier\":\"default\",\"usage\":{\"input_tokens\":3,\"output_tokens\":1,\"total_tokens\":4}}}\n\n"
	for _, w := range reviewWires() {
		t.Run(w.name, func(t *testing.T) {
			e := w.env(t)
			set, p := reviewTierSettings(t, e.tg.ptype, reviewPriorityCatalog())
			e.c.set = set
			e.tg.providerID, e.tg.providerName = p.ID, p.Name
			e.tg.fastResponse = true
			e.srv.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesRaw, Raw: sse})
			if _, err := e.complete(t.Context(), false); err != nil {
				t.Fatal(err)
			}
			if n := len(e.posts()); n != 1 {
				t.Fatalf("%d posts", n)
			}
			var starts, ends []callRecord
			for _, r := range e.calls() {
				switch r.Event {
				case "start":
					starts = append(starts, r)
				case "end":
					ends = append(ends, r)
				}
			}
			if len(starts) != 1 || starts[0].RequestedServiceTier != "priority" {
				t.Errorf("start records: %+v", starts)
			}
			if len(ends) != 1 || ends[0].ResponseServiceTier != "default" {
				t.Errorf("end records: %+v", ends)
			}
		})
	}
}
