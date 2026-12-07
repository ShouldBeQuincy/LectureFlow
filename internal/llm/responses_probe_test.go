// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
)

// "测试连接" and "探测模型" of the Responses wire (responses_probe.go): the
// catalog of the in-process fake endpoint, never an inference request.

// probeEnv registers a signed-in fake auth (through a client, as the
// application does) and points probeHTTP at the fake endpoint.
func probeEnv(t *testing.T) (*llmtest.ResponsesServer, *fakeSubAuth, model.Provider) {
	t.Helper()
	e := newSubEnv(t)
	old := probeHTTP
	probeHTTP = &http.Client{Transport: e.srv.Transport(), CheckRedirect: checkRedirect}
	t.Cleanup(func() { probeHTTP = old })
	return e.srv, e.auth, model.Provider{ID: subProvider, Name: subName, Type: model.ProviderChatGPTPlan, APIKey: "sk-must-not-be-sent"}
}

func probeCode(err error) string { return infoOf(err).Code }

// The connection test lists the models with the sign-in's token: no POST,
// nothing spent.
func TestResponsesTestConnection(t *testing.T) {
	srv, auth, p := probeEnv(t)
	r := TestConnection(context.Background(), p, "gpt-test-list")
	if !r.OK || r.Latency <= 0 || r.Error != "" {
		t.Fatalf("%+v", r)
	}
	hits := srv.Hits()
	if len(hits) != 1 {
		t.Fatalf("%d requests", len(hits))
	}
	h := hits[0]
	if h.Method != http.MethodGet || h.Host != "api.openai.com" || h.Path != "/v1/models" {
		t.Errorf("request %s %s%s", h.Method, h.Host, h.Path)
	}
	if got := headerNames(h.Header); !slices.Equal(got, []string{"Authorization"}) || h.Header.Get("Authorization") != "Bearer "+subTokA {
		t.Errorf("headers %v", h.Header)
	}
	if calls, _, providers := auth.state(); calls != 1 || !slices.Equal(providers, []string{subProvider}) {
		t.Errorf("auth %d %v", calls, providers)
	}
	// A model the account does not list: not connected (no model, no test).
	r = TestConnection(context.Background(), p, "gpt-anything")
	if r.OK || testCode(r) != CodeProbeFailed || !strings.Contains(r.Error, "gpt-anything") || r.Latency <= 0 {
		t.Errorf("%+v", r)
	}
	// Without a model the listing is enough.
	if r := TestConnection(context.Background(), p, ""); !r.OK {
		t.Errorf("%+v", r)
	}
}

// The catalog: ProbeModels gives the listed slugs sorted, ProbeCatalog the
// entries in the service's order with what the catalog says of them.
func TestResponsesProbeCatalog(t *testing.T) {
	srv, _, p := probeEnv(t)
	srv.SetModels(http.StatusOK, `{"models":[`+
		`{"slug":"gpt-z","display_name":"GPT Z","visibility":"list","supported_reasoning_levels":[{"effort":"low"},{"effort":"high"}],`+
		`"default_reasoning_level":"low","context_window":272000},`+
		`{"slug":"gpt-hidden","visibility":"hide"},`+
		`{"slug":"gpt-a","visibility":"list"},`+
		`{"slug":"bad slug","visibility":"list"}]}`)
	ids, err := ProbeModels(context.Background(), p)
	if err != nil || !slices.Equal(ids, []string{"gpt-a", "gpt-z"}) {
		t.Fatalf("%v %v", ids, err)
	}
	cat, err := ProbeCatalog(context.Background(), p)
	if err != nil || len(cat) != 2 {
		t.Fatalf("%+v %v", cat, err)
	}
	z, a := cat[0], cat[1]
	if z.ID != "gpt-z" || z.DisplayName != "GPT Z" || !slices.Equal(z.EffortLevels, []string{"low", "high"}) || z.DefaultEffort != "low" || z.ContextWindow != 272000 {
		t.Errorf("gpt-z %+v", z)
	}
	if a.ID != "gpt-a" || a.DisplayName != "" || a.EffortLevels != nil || a.DefaultEffort != "" || a.ContextWindow != 0 {
		t.Errorf("gpt-a %+v", a)
	}
	for _, h := range srv.Hits() {
		if h.Method != http.MethodGet {
			t.Errorf("a %s request", h.Method)
		}
	}
	// A type without a service catalog has none.
	if cat, err := ProbeCatalog(context.Background(), model.Provider{Name: "D", Type: model.ProviderOpenAI}); cat != nil || err != nil {
		t.Errorf("openai: %v %v", cat, err)
	}
}

func TestResponsesProbeCatalogRiskModelsLast(t *testing.T) {
	srv, _, p := probeEnv(t)
	srv.SetModels(http.StatusOK, `{"models":[`+
		`{"slug":"gpt-daybreak-blue","visibility":"list"},`+
		`{"slug":"gpt-a","visibility":"list"},`+
		`{"slug":"gpt-mythos","visibility":"list"},`+
		`{"slug":"gpt-b","visibility":"list"}]}`)
	cat, err := ProbeCatalog(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(cat))
	for _, item := range cat {
		ids = append(ids, item.ID)
	}
	if want := []string{"gpt-a", "gpt-b", "gpt-daybreak-blue", "gpt-mythos"}; !slices.Equal(ids, want) {
		t.Errorf("catalog order %v, want %v", ids, want)
	}
}

// A refused token is renewed once, as for a request.
func TestResponsesProbeReauth(t *testing.T) {
	srv, auth, p := probeEnv(t)
	srv.RequireAuth("Bearer " + subTokB)
	ids, err := ProbeModels(context.Background(), p)
	if err != nil || !slices.Equal(ids, []string{"gpt-test-list"}) {
		t.Fatalf("%v %v", ids, err)
	}
	if _, rejected, _ := auth.state(); !slices.Equal(rejected, []string{subTokA}) {
		t.Errorf("rejected %v", rejected)
	}
	srv.RequireAuth("Bearer never")
	r := TestConnection(context.Background(), p, "")
	if r.OK || testCode(r) != CodeSubSignInNeeded {
		t.Errorf("%+v", r)
	}
}

// The probes' errors: llm.sub.* for the sign-in, the plan and the account,
// llm.probe.* for the rest; never the server's text or a token.
func TestResponsesProbeErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		code   string
	}{
		{"plan limit", 429, `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"SERVER-TEXT"}}`, CodeSubPlanLimit},
		{"not eligible", 403, `{"error":{"code":"subscription_sharing_user_not_eligible","message":"SERVER-TEXT"}}`, CodeSubNotEligible},
		{"other status", 500, `SERVER-TEXT`, CodeProbeHTTP},
		{"not a catalog", 200, `{"data":["SERVER-TEXT"]}`, CodeProbeBadModelList},
		{"not json", 200, `SERVER-TEXT`, CodeProbeBadModelList},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, p := probeEnv(t)
			srv.SetModels(tc.status, tc.body)
			_, err := ProbeModels(context.Background(), p)
			if probeCode(err) != tc.code {
				t.Fatalf("err %v %+v", err, infoOf(err))
			}
			r := TestConnection(context.Background(), p, "")
			if r.OK || testCode(r) != tc.code {
				t.Errorf("test %+v", r)
			}
			for _, s := range []string{err.Error(), r.Error, infoOf(err).Detail} {
				if strings.Contains(s, "SERVER-TEXT") || strings.Contains(s, subTokA) {
					t.Errorf("leaked: %s", s)
				}
			}
		})
	}
	t.Run("sign-in needs the user", func(t *testing.T) {
		srv, auth, p := probeEnv(t)
		auth.tokenErr = &subAuthErr{msg: "not signed in", user: true}
		if _, err := ProbeModels(context.Background(), p); probeCode(err) != CodeSubSignInNeeded {
			t.Errorf("err %v", err)
		}
		auth.tokenErr = &subAuthErr{msg: "auth server unreachable"}
		if r := TestConnection(context.Background(), p, ""); r.OK || testCode(r) != CodeSubTokenUnavailable || r.ErrorInfo.Params["provider"] != subName {
			t.Errorf("%+v", r)
		}
		if n := len(srv.Hits()); n != 0 {
			t.Errorf("%d requests", n)
		}
	})
	t.Run("not registered or another track", func(t *testing.T) {
		srv, _, p := probeEnv(t)
		codex := p
		codex.Type = model.ProviderCodexCompat
		if r := TestConnection(context.Background(), codex, ""); testCode(r) != CodeWireUnavailable {
			t.Errorf("codex %+v", r)
		}
		probeAuth.Store(nil)
		if _, err := ProbeModels(context.Background(), p); probeCode(err) != CodeWireUnavailable {
			t.Errorf("unregistered %v", err)
		}
		if n := len(srv.Hits()); n != 0 {
			t.Errorf("%d requests", n)
		}
	})
}
