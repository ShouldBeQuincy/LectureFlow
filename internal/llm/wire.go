// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"fmt"

	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// Dispatch by wire (model.ProviderCaps.Wire). Complete, TestConnection and
// ProbeModels were written for two wires, chat completions and Anthropic's
// Messages, and stay exactly that for them. A provider type that speaks
// another wire is taken out before any of that code runs:
//
//	model.WireResponses  wire_responses.go  the two ChatGPT integrations
//	model.WireCLIStream  cli.go             the Claude Code CLI (a subprocess, not HTTP)
//
// Each wire has three entries of the same shape: complete, test the
// connection, list the models. They are responsible for everything the two
// old wires do in Complete: the API pool's slot, the usage report, the call
// log, the error contract of Client.

// completeOtherWire answers a request whose provider speaks neither chat
// completions nor Anthropic's Messages; handled is false for those two.
func (c *HTTPClient) completeOtherWire(ctx context.Context, tg target, role, system, user string, jsonMode bool) (res Result, handled bool, err error) {
	switch model.CapsFor(tg.ptype).Wire {
	case model.WireResponses:
		res, err = c.completeResponses(ctx, tg, role, system, user, jsonMode)
		return res, true, err
	case model.WireCLIStream:
		res, err = c.completeCLI(ctx, tg, role, system, user, jsonMode)
		return res, true, err
	}
	return Result{}, false, nil
}

// testConnectionOtherWire is completeOtherWire's counterpart of "测试连接".
func testConnectionOtherWire(ctx context.Context, p model.Provider, modelName string) (r TestResult, handled bool) {
	switch p.Caps().Wire {
	case model.WireResponses:
		return testConnectionResponses(ctx, p, modelName), true
	case model.WireCLIStream:
		return testConnectionCLI(ctx, p, modelName), true
	}
	return TestResult{}, false
}

// probeModelsOtherWire is completeOtherWire's counterpart of "探测模型".
func probeModelsOtherWire(ctx context.Context, p model.Provider) (ids []string, handled bool, err error) {
	switch p.Caps().Wire {
	case model.WireResponses:
		ids, err = probeModelsResponses(ctx, p)
		return ids, true, err
	case model.WireCLIStream:
		ids, err = probeModelsCLI(ctx, p)
		return ids, true, err
	}
	return nil, false, nil
}

// wireUnavailable is the permanent error of a wire this build cannot send
// yet: retrying the same request changes nothing.
func wireUnavailable(provider string) error {
	return sched.Permanent(model.Errorf(CodeWireUnavailable, map[string]any{"provider": provider},
		fmt.Errorf("提供商「%s」的接入方式在这个版本里还不能使用", provider)))
}

// wireUnavailableProbe is wireUnavailable for "测试连接" and "探测模型".
func wireUnavailableProbe(provider string) error {
	return probeErr(CodeWireUnavailable, map[string]any{"provider": provider},
		fmt.Sprintf("提供商「%s」的接入方式在这个版本里还不能使用", provider))
}
