// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

// v3.4.1 (openai_compat.go): OpenAI's own API gets reasoning_effort from the
// role's thinking level and service_tier "priority" from its fast response
// switch; every other OpenAI-compatible provider is sent neither.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"lectureflow/internal/model"
)

const (
	errEffortValue = `{"error":{"message":"Unsupported value: 'reasoning_effort' does not support 'xhigh' with this model.","type":"invalid_request_error","param":"reasoning_effort","code":"unsupported_value"}}`
	errEffortParam = `{"error":{"message":"Unsupported parameter: 'reasoning_effort' is not supported with this model.","type":"invalid_request_error","param":"reasoning_effort","code":"unsupported_parameter"}}`
)

func reqString(req jsonReq, field string) string {
	var s string
	_ = json.Unmarshal(req[field], &s)
	return s
}

func thinkingParams(level string, fast bool) model.RoleParams {
	p := model.RoleParams{FastResponse: fast}
	if level != "" {
		p.Thinking = &level
	}
	return p
}

func TestOpenAIOfficialReasoningEffortAndPriority(t *testing.T) {
	for _, tc := range []struct {
		level, effort string
		fast          bool
		maxTokens     string // max_completion_tokens as sent ("" = none)
	}{
		{"", "", false, ""},
		{model.ThinkingLow, "low", false, "10240"},
		{model.ThinkingHigh, "high", true, "16384"},
		{model.ThinkingMax, "xhigh", true, "32768"},
		{"", "", true, ""},
	} {
		var got jsonReq
		e := newCompatEnv(t, func(req jsonReq) (int, string) {
			got = req
			return http.StatusOK, okBody("ok")
		})
		p := e.provider("OpenAI", model.ProviderOpenAI, officialBase)
		if _, err := e.complete(p, "gpt-6.2-sol", model.RoleRepair, thinkingParams(tc.level, tc.fast), false); err != nil {
			t.Fatalf("%+v: %v", tc, err)
		}
		if g := reqString(got, fieldReasoningEffort); g != tc.effort || reqHas(got, fieldReasoningEffort) != (tc.effort != "") {
			t.Errorf("%+v: reasoning_effort %q (present %v)", tc, g, reqHas(got, fieldReasoningEffort))
		}
		if g := reqString(got, "service_tier"); (g == serviceTierPriority) != tc.fast || reqHas(got, "service_tier") != tc.fast {
			t.Errorf("%+v: service_tier %q", tc, g)
		}
		if reqHas(got, "thinking") {
			t.Errorf("%+v: DeepSeek's thinking field sent to OpenAI", tc)
		}
		if reqHas(got, fieldTemperature) != (tc.effort == "") {
			t.Errorf("%+v: temperature present %v", tc, reqHas(got, fieldTemperature))
		}
		if g := string(got[fieldMaxCompletionTokens]); g != tc.maxTokens {
			t.Errorf("%+v: max_completion_tokens %q, want %q", tc, g, tc.maxTokens)
		}
		if reqHas(got, fieldMaxTokens) {
			t.Errorf("%+v: max_tokens sent", tc)
		}
	}
}

// Thinking off and fast response off: the body is what it was before v3.4.1.
func TestOpenAIOfficialOffBodyUnchanged(t *testing.T) {
	e := newCompatEnv(t, func(jsonReq) (int, string) { return http.StatusOK, okBody("ok") })
	p := e.provider("OpenAI", model.ProviderOpenAI, officialBase)
	if _, err := e.complete(p, "gpt-5.5", model.RoleRepair, model.RoleParams{}, false); err != nil {
		t.Fatal(err)
	}
	want := `{"model":"gpt-5.5","messages":[{"role":"system","content":"SYS"},{"role":"user","content":"USR"}],"temperature":0.1,"stream":false}`
	if got := e.sent(); len(got) != 1 || got[0] != want {
		t.Fatalf("sent %q, want %s", got, want)
	}
}

// A relay (and DeepSeek) is sent neither field, whatever the snapshot holds.
func TestOpenAIFieldsOnlyForOfficialAPI(t *testing.T) {
	var got jsonReq
	e := newCompatEnv(t, func(req jsonReq) (int, string) {
		got = req
		return http.StatusOK, okBody("ok")
	})
	relay := e.provider("Relay", model.ProviderOpenAI, "")
	if _, err := e.complete(relay, "gpt-6.2-sol", model.RoleRepair, thinkingParams(model.ThinkingHigh, true), false); err != nil {
		t.Fatal(err)
	}
	if reqHas(got, fieldReasoningEffort) || reqHas(got, "service_tier") || reqHas(got, "thinking") {
		t.Fatalf("relay got OpenAI's fields: %v", got)
	}
	ds := e.provider("DeepSeek", model.ProviderOpenAI, "https://api.deepseek.com")
	if _, err := e.complete(ds, "deepseek-v4-pro", model.RoleRepair, thinkingParams(model.ThinkingHigh, true), false); err != nil {
		t.Fatal(err)
	}
	if reqString(got, fieldReasoningEffort) != model.ThinkingHigh || reqHas(got, "service_tier") || !reqHas(got, "thinking") {
		t.Fatalf("DeepSeek's request changed: %v", got)
	}
}

// xhigh refused: sent again at once with high, learned for the model; a
// model without reasoning: sent again without the field (and with the
// temperature), learned.
func TestOpenAIOfficialEffortRefusals(t *testing.T) {
	var efforts []string
	e := newCompatEnv(t, func(req jsonReq) (int, string) {
		eff := reqString(req, fieldReasoningEffort)
		if !reqHas(req, fieldReasoningEffort) {
			eff = "-"
		}
		efforts = append(efforts, reqModel(req)+":"+eff)
		switch {
		case reqModel(req) == "gpt-5" && eff == effortXHigh:
			return http.StatusBadRequest, errEffortValue
		case reqModel(req) == "gpt-4.1" && eff != "-":
			return http.StatusBadRequest, errEffortParam
		}
		return http.StatusOK, okBody("ok")
	})
	p := e.provider("OpenAI", model.ProviderOpenAI, officialBase)
	for range 2 {
		if _, err := e.complete(p, "gpt-5", model.RoleRepair, thinkingParams(model.ThinkingMax, false), false); err != nil {
			t.Fatal(err)
		}
		if _, err := e.complete(p, "gpt-4.1", model.RoleRepair, thinkingParams(model.ThinkingHigh, false), false); err != nil {
			t.Fatal(err)
		}
	}
	want := "gpt-5:xhigh gpt-5:high gpt-4.1:high gpt-4.1:- gpt-5:high gpt-4.1:-"
	if got := strings.Join(efforts, " "); got != want {
		t.Fatalf("efforts sent %q, want %q", got, want)
	}
	bodies := e.sent()
	if last := bodies[len(bodies)-1]; !strings.Contains(last, `"temperature":0.1`) {
		t.Fatalf("a request without reasoning_effort lost its temperature: %s", last)
	}
	e.noWaits()
}

// A refused service tier is the call's error: never dropped on the user's
// behalf.
func TestOpenAIOfficialPriorityRefusalNotDropped(t *testing.T) {
	const errTier = `{"error":{"message":"Invalid service_tier.","type":"invalid_request_error","param":"service_tier","code":"invalid_value"}}`
	e := newCompatEnv(t, func(jsonReq) (int, string) { return http.StatusBadRequest, errTier })
	p := e.provider("OpenAI", model.ProviderOpenAI, officialBase)
	if _, err := e.complete(p, "gpt-5.5", model.RoleRepair, thinkingParams("", true), false); err == nil {
		t.Fatal("a refused service tier succeeded")
	}
	for _, b := range e.sent() {
		if !strings.Contains(b, `"service_tier":"priority"`) {
			t.Fatalf("a request went without the tier: %s", b)
		}
	}
}

const emptyLengthBody = `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`

// A cut-off answer without text after a refusal lowered the effort (review
// of v3.4.1): the truncation ladder goes to the next level that sends less,
// else doubles max_tokens; it never sends the same request again.
func TestOpenAIOfficialLadderAfterRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, model, level, refuse string // refuse: "xhigh" = the value, "param" = the field
		want                       string
	}{
		{"xhigh refused", "gpt-5", model.ThinkingMax, "xhigh", "xhigh/32768 high/32768 low/32768 low/65536"},
		{"field refused", "o-old", model.ThinkingHigh, "param", "high/16384 -/16384 -/32768 -/65536"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seq []string
			e := newCompatEnv(t, func(req jsonReq) (int, string) {
				eff := reqString(req, fieldReasoningEffort)
				if !reqHas(req, fieldReasoningEffort) {
					eff = "-"
				}
				seq = append(seq, eff+"/"+string(req[fieldMaxCompletionTokens]))
				switch {
				case tc.refuse == "xhigh" && eff == effortXHigh:
					return http.StatusBadRequest, errEffortValue
				case tc.refuse == "param" && eff != "-":
					return http.StatusBadRequest, errEffortParam
				}
				return http.StatusOK, emptyLengthBody
			})
			p := e.provider("OpenAI", model.ProviderOpenAI, officialBase)
			if _, err := e.complete(p, tc.model, model.RoleRepair, thinkingParams(tc.level, false), false); err == nil {
				t.Fatal("a cut-off answer succeeded")
			}
			if got := strings.Join(seq, " "); got != tc.want {
				t.Fatalf("sent %q, want %q", got, tc.want)
			}
			bodies := e.sent()
			for i := 1; i < len(bodies); i++ {
				if bodies[i] == bodies[i-1] {
					t.Errorf("request %d is the same as request %d: %s", i+1, i, bodies[i])
				}
			}
		})
	}
}

// What was learned only goes down: a late refusal of xhigh does not undo
// "none" (review of v3.4.1).
func TestOpenAIOfficialEffortLearningOnlyLowers(t *testing.T) {
	e := newCompatEnv(t, func(jsonReq) (int, string) { return http.StatusOK, okBody("ok") })
	p := e.provider("OpenAI", model.ProviderOpenAI, officialBase)
	tg := target{providerID: p.ID, ptype: model.ProviderOpenAI, baseURL: officialBase, model: "m", thinking: model.ThinkingMax}
	e.c.learnEffortRefused(tg, model.RoleRepair, "high") // none
	e.c.learnEffortRefused(tg, model.RoleRepair, effortXHigh)
	if got := e.c.openAIEffort(tg); got != "" {
		t.Fatalf("effort after none then a late xhigh refusal: %q, want none", got)
	}
	tg.model = "n"
	e.c.learnEffortRefused(tg, model.RoleRepair, effortXHigh) // high
	e.c.learnEffortRefused(tg, model.RoleRepair, effortXHigh)
	if got := e.c.openAIEffort(tg); got != effortHigh {
		t.Fatalf("effort after xhigh refused twice: %q, want high", got)
	}
	e.c.learnEffortRefused(tg, model.RoleRepair, effortHigh) // none
	if got := e.c.openAIEffort(tg); got != "" {
		t.Fatalf("effort after high refused: %q, want none", got)
	}
}
