// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package model

import (
	"net/url"
	"strings"
)

// OpenAI's own API behind an API-key provider (type ProviderOpenAI at
// api.openai.com; user 2026-12-11, v3.4.1). Its chat completions take two
// fields no other OpenAI-compatible service is sent:
//
//   - reasoning_effort, from the role's "深度思考" level (settings.
//     SupportsThinking; llm/openai_compat.go maps the levels), and
//   - service_tier "priority", from the role's fast response switch
//     (RoleParams.FastResponse): OpenAI's priority processing.
//
// Both depend on the provider's address, not only on its type, so the type's
// row of the capability table (CapsFor) is unchanged and Provider.Caps adds
// FastResponse for such a provider. Relays and proxies, whatever models they
// serve, are not OpenAI's own API and are sent neither field.

// IsOpenAIOfficial reports whether baseURL is OpenAI's own API:
// api.openai.com, or one of its regional hosts (eu.api.openai.com, ...).
func IsOpenAIOfficial(baseURL string) bool {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return false
	}
	h := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	return h == "api.openai.com" || strings.HasSuffix(h, ".api.openai.com")
}

// OpenAIOfficial reports whether p is an API-key provider of OpenAI's own
// API (type ProviderOpenAI, IsOpenAIOfficial).
func (p Provider) OpenAIOfficial() bool {
	return p.Type == ProviderOpenAI && IsOpenAIOfficial(p.BaseURL)
}

// FastResponseFor reports whether a role of p may ask for the priority
// service tier with modelID: on OpenAI's own API for every model (no list
// says which models offer it; a model without it is served at the standard
// tier, which the call log records), elsewhere where the type allows it and
// the model's catalog entry declares the tier (SupportsFastResponse).
func (p Provider) FastResponseFor(modelID string, catalog []CatalogModel) bool {
	if p.Type == ProviderOpenAI {
		return p.OpenAIOfficial()
	}
	return SupportsFastResponse(p.Type, modelID, catalog)
}
