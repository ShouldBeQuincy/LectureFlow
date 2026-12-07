// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

// The subscription providers' wiring (oai-step2, .claude/oai-brief-2.md
// W4): the sign-in manager (internal/subauth) and the built-in public price
// table (internal/tariff) that prices their requests at the API's rates.

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"lectureflow/internal/api"
	"lectureflow/internal/codexusage"
	"lectureflow/internal/db"
	"lectureflow/internal/llm"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
	"lectureflow/internal/tariff"
)

// changedProviderAuth is the SSE "changed" kind of a provider's sign-in or
// account (id: the provider's id): the settings page reads its status and
// account again.
const changedProviderAuth = "provider_auth"

// builtinPublicPrices is tariff.BuiltinPublicPrices (tests replace it).
var builtinPublicPrices = tariff.BuiltinPublicPrices

// checkPublicPrices fails the start when the embedded public price table
// cannot be used (a broken build: every subscription request's
// API-equivalent cost depends on it), before anything is written.
func checkPublicPrices() error {
	if _, err := builtinPublicPrices(); err != nil {
		return fmt.Errorf("内置的公开价目表无法使用（安装文件不完整或已损坏），请重新安装 LectureFlow / "+
			"The built-in public price table cannot be used (the installation is incomplete or damaged); reinstall LectureFlow (%s): %w",
			tariff.CodeInvalidPublicPrices, err)
	}
	return nil
}

// newSubAuth builds the sign-in manager over the database and the
// settings: a change of a provider's sign-in or account reaches the pages
// (SSE changed provider_auth), and every successful sign-in calls resume
// with the provider's id (the scheduler's ResumeProvider: jobs that wait
// for provider_auth go on by themselves, oai-step5 W6a). version is the
// application version: the sign-in requests of both tracks say
// "LectureFlow/<version>", the same User-Agent as the Codex-compatible
// requests (oai-step6). adjust (tests) changes its options.
func newSubAuth(st db.Store, set *settings.Service, hub *api.Hub, resume func(providerID string), version string, adjust func(*subauth.Options)) *subauth.Manager {
	o := subauth.Options{
		Store:      st,
		Settings:   set,
		Logger:     slog.Default(),
		OnChange:   func(providerID string) { hub.Changed(changedProviderAuth, providerID) },
		OnSignedIn: resume,
		UserAgent:  codexusage.UserAgent(version),
		// oai-step6: an experimental-track sign-in starts only with the
		// current risk notice confirmed on this computer.
		ExperimentalAcked: func(ptype string) bool { ok, err := set.ExperimentalAcked(ptype); return err == nil && ok },
	}
	if adjust != nil {
		adjust(&o)
	}
	return subauth.New(o)
}

// wireSubscriptions connects the LLM client's subscription wires (oai-step5
// W6a; .claude/research/oai-wiring-notes.md C221, C223): the access tokens
// of their requests come from the sign-in manager (also for the probes of
// those providers: llm registers it package-wide), and the usage of each
// request goes to the scheduler's pool (usage_daily outside the daily
// budget, and the running job's stats). Nothing else records it: the wire
// calls neither sched.ReportUsage nor the CostRecorder for these providers.
//
// No data import or restore needs subauth.Manager.ForgetAll in this
// version: both are staged and applied by relocate.ApplyStaged at the next
// start, before the database opens (the desktop shell restarts the
// service, exitRestart), so the manager of the new process reads the new
// credentials from the start. A provider deleted in the settings loses its
// client through Prune (settings.Service.OnChange).
func wireSubscriptions(c *llm.HTTPClient, subs *subauth.Manager, pool *sched.Pool) {
	c.SetSubscriptionAuth(subs)
	c.SetSubscriptionRecorder(subscriptionRecorder{pool: pool})
}

// unwireSubscriptions takes the stopped manager out of the LLM client (and
// out of llm's package-wide probe registration, which the next app's
// client would replace anyway): a request after the stop fails with
// llm.wire_unavailable instead of asking a closed manager.
func unwireSubscriptions(c *llm.HTTPClient) {
	if c != nil {
		c.SetSubscriptionAuth(nil)
	}
}

// subscriptionRecorder is the llm.SubscriptionRecorder of the app: each
// subscription request's usage, field by field, to the scheduler's
// Pool.RecordSubscriptionRequest (the two structs mean the same, task brief
// W3.4; TestSubscriptionRecorderCopiesEveryField keeps them in step).
type subscriptionRecorder struct{ pool *sched.Pool }

var _ llm.SubscriptionRecorder = subscriptionRecorder{}

func (r subscriptionRecorder) RecordSubscriptionRequest(ctx context.Context, u llm.SubscriptionUsage) error {
	return r.pool.RecordSubscriptionRequest(ctx, toSchedUsage(u))
}

// toSchedUsage is u as the scheduler's type.
func toSchedUsage(u llm.SubscriptionUsage) sched.SubscriptionUsage {
	return sched.SubscriptionUsage{
		ProviderID:       u.ProviderID,
		At:               u.At,
		PromptTokens:     u.PromptTokens,
		CacheHitTokens:   u.CacheHitTokens,
		CompletionTokens: u.CompletionTokens,
		UsageMissing:     u.UsageMissing,
		EquivCost:        u.EquivCost,
		EquivCurrency:    u.EquivCurrency,
	}
}

// stopSubAuth closes the sign-in manager within wait (sign-ins in progress
// are cancelled; Close itself gives up after 15 s).
func stopSubAuth(m *subauth.Manager, wait time.Duration) {
	done := make(chan struct{})
	go func() {
		m.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(wait):
		slog.Warn("graceful stop: did not end in time", "what", "sign-in manager")
	}
}
