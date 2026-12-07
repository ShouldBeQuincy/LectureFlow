// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"errors"
	"testing"

	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// The two wires Complete was written for are never taken out of it.
func TestOldWiresAreNotDispatched(t *testing.T) {
	c := &HTTPClient{}
	for _, pt := range []string{model.ProviderOpenAI, model.ProviderAnthropic, "", "something-else"} {
		if _, handled, err := c.completeOtherWire(context.Background(), target{ptype: pt}, "translate", "s", "u", false); handled || err != nil {
			t.Errorf("%q: handled %v, err %v", pt, handled, err)
		}
		p := model.Provider{Name: "P", Type: pt}
		if _, handled := testConnectionOtherWire(context.Background(), p, "m"); handled {
			t.Errorf("%q: test connection dispatched", pt)
		}
		if _, handled, err := probeModelsOtherWire(context.Background(), p); handled || err != nil {
			t.Errorf("%q: probe dispatched (%v)", pt, err)
		}
	}
}

// Every other provider type leaves Complete before any chat-completions or
// Anthropic code runs. Until its wire is implemented the request fails for
// good, with a code that names the provider and nothing else. (The Claude
// Code CLI's wire is implemented: TestCLIWireIsDispatched, cli_test.go.)
func TestOtherWiresAreDispatched(t *testing.T) {
	c := &HTTPClient{}
	for _, pt := range []string{model.ProviderChatGPTPlan, model.ProviderCodexCompat} {
		tg := target{ptype: pt, providerName: "Sub", key: "must-not-appear", model: "m"}
		_, handled, err := c.completeOtherWire(context.Background(), tg, "translate", "system text", "user text", true)
		if !handled {
			t.Fatalf("%s: not dispatched", pt)
		}
		if err == nil || !sched.IsPermanent(err) || !isCode(err, CodeWireUnavailable, "provider", "Sub") {
			t.Errorf("%s: %v", pt, err)
		}
		p := model.Provider{Name: "Sub", Type: pt}
		r, handled := testConnectionOtherWire(context.Background(), p, "m")
		if !handled || r.OK || testCode(r) != CodeWireUnavailable {
			t.Errorf("%s: test connection %+v (handled %v)", pt, r, handled)
		}
		ids, handled, err := probeModelsOtherWire(context.Background(), p)
		var ce *model.CodedError
		if !handled || ids != nil || !errors.As(err, &ce) || ce.Info.Code != CodeWireUnavailable {
			t.Errorf("%s: probe %v %v (handled %v)", pt, ids, err, handled)
		}
	}
}

// A provider that does not sign in with a key is not asked for one by the
// public entries either: it reaches its own wire.
func TestProbeOfSubscriptionProviderNeedsNoKey(t *testing.T) {
	p := model.Provider{Name: "Plan", Type: model.ProviderChatGPTPlan}
	if r := TestConnection(context.Background(), p, "m"); r.OK || testCode(r) != CodeWireUnavailable {
		t.Errorf("TestConnection: %+v", r)
	}
	var ce *model.CodedError
	if _, err := ProbeModels(context.Background(), p); !errors.As(err, &ce) || ce.Info.Code != CodeWireUnavailable {
		t.Errorf("ProbeModels: %v", err)
	}
}
