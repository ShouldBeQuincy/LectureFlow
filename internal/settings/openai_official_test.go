// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package settings

import (
	"testing"

	"lectureflow/internal/model"
)

// v3.4.1: an API-key provider of OpenAI's own API offers "深度思考" and fast
// response (any model, no catalog); a relay of the same type offers neither,
// and the other types are unchanged.
func TestOpenAIOfficialThinkingAndFastResponse(t *testing.T) {
	s, _ := newService(t)
	official := create(t, s, "OpenAI", model.ProviderOpenAI, "https://api.openai.com/v1", "sk-test")
	regional := create(t, s, "OpenAI EU", model.ProviderOpenAI, "https://eu.api.openai.com/v1", "sk-test")
	relay := create(t, s, "Relay", model.ProviderOpenAI, "https://relay.example.com/v1", "sk-test")
	deepseek := create(t, s, "DeepSeek", model.ProviderOpenAI, "https://api.deepseek.com", "sk-test")

	for _, tc := range []struct {
		p              model.Provider
		thinking, fast bool
	}{{official, true, true}, {regional, true, true}, {relay, false, false}, {deepseek, true, false}} {
		if got := SupportsThinking(tc.p); got != tc.thinking {
			t.Errorf("%s: SupportsThinking = %v, want %v", tc.p.Name, got, tc.thinking)
		}
		if got := tc.p.Caps().FastResponse; got != tc.fast {
			t.Errorf("%s: Caps().FastResponse = %v, want %v", tc.p.Name, got, tc.fast)
		}
		high := model.ThinkingHigh
		err := s.SetRole(bg(), model.RoleRepair, tc.p.ID, "gpt-6.2-sol", model.RoleParams{Thinking: &high, FastResponse: true})
		switch {
		case tc.thinking && tc.fast:
			if err != nil {
				t.Fatalf("%s: SetRole: %v", tc.p.Name, err)
			}
			snap, err := s.SnapshotTarget(model.RoleRepair)
			if err != nil || !snap.Params.FastResponse || model.ThinkingOf(snap.Params) != model.ThinkingHigh {
				t.Fatalf("%s: snapshot %+v %v", tc.p.Name, snap.Params, err)
			}
			if _, err := s.ManualSnapshot(model.StageRepair, ManualTarget{ProviderID: tc.p.ID, Model: "gpt-5.5", Thinking: &high, FastResponse: true}, ""); err != nil {
				t.Errorf("%s: manual snapshot: %v", tc.p.Name, err)
			}
		case err == nil:
			t.Errorf("%s: SetRole with thinking and fast response accepted", tc.p.Name)
		}
		if !tc.fast {
			if err := s.SetRole(bg(), model.RoleRepair, tc.p.ID, "gpt-6.2-sol", model.RoleParams{FastResponse: true}); !hasCode(err, CodeFastResponseUnsupported, map[string]any{"model": "gpt-6.2-sol"}) {
				t.Errorf("%s: fast response alone: %v", tc.p.Name, err)
			}
		}
	}
	// The type's row is unchanged: only the provider at OpenAI's address adds it.
	if model.CapsFor(model.ProviderOpenAI).FastResponse {
		t.Error("CapsFor(openai).FastResponse changed")
	}
}
