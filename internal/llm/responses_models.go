// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"lectureflow/internal/model"
)

// The model catalog of a Responses endpoint (responses.go has the dialects):
// GET modelsURL with the dialect's headers answers {"models": [entry, …]}.
//
// The official documentation shows three fields of an entry — slug,
// display_name, visibility — and says to keep the entries whose visibility
// is "list". The second dialect's catalog (codex-subscription-protocol 3)
// has more; of those, supported_reasoning_levels[].effort,
// default_reasoning_level, context_window and priority are read when present
// and left empty when not. Everything else is ignored, and so is an entry
// that is not an object, has no usable slug, repeats a slug or is not
// listed; an optional field of another type is left empty.

// responsesModel is one listed model of a catalog.
type responsesModel struct {
	slug        string
	displayName string // "" = not given
	visibility  string // always "list"
	// reasoningLevels: supported_reasoning_levels[].effort in the catalog's
	// order; nil = not given.
	reasoningLevels []string
	// defaultReasoning: default_reasoning_level; "" = not given.
	defaultReasoning string
	// contextWindow: context_window in tokens; 0 = not given.
	contextWindow int64
	// priority: lower first (the second dialect); nil = not given.
	priority       *int64
	serviceTiers   *[]model.ServiceTier
	modelSpecialty string
}

// Limits of a catalog.
const (
	maxCatalogBytes  = 4 << 20
	maxCatalogModels = 1000
	maxSlugLen       = 128
	maxDisplayName   = 200 // runes
	maxReasonLevels  = 16
	maxServiceTiers  = 16
)

// parseResponsesModels reads a model catalog. An answer that is not a JSON
// object with a "models" array (or holds more than maxCatalogModels entries)
// is an error that names the problem, never the data; a catalog with no
// listed model is an empty list. The catalog's order is kept. skipped counts
// the entries dropped as unusable — not an object, no valid slug, a slug
// seen before — but not the ones that are simply not listed.
func parseResponsesModels(body []byte) (models []responsesModel, skipped int, err error) {
	var top struct {
		Models json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, 0, fmt.Errorf("responses: the model catalog is not a JSON object (%s)", decodeErrorKind(err))
	}
	if len(top.Models) == 0 || top.Models[0] != '[' {
		return nil, 0, errors.New("responses: the model catalog has no models array")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(top.Models, &items); err != nil {
		return nil, 0, fmt.Errorf("responses: the model catalog's models are unreadable (%s)", decodeErrorKind(err))
	}
	if len(items) > maxCatalogModels {
		return nil, 0, fmt.Errorf("responses: the model catalog has more than %d entries", maxCatalogModels)
	}
	out := []responsesModel{}
	seen := map[string]bool{}
	for _, item := range items {
		var e struct {
			Slug           json.RawMessage `json:"slug"`
			DisplayName    json.RawMessage `json:"display_name"`
			Visibility     json.RawMessage `json:"visibility"`
			Levels         json.RawMessage `json:"supported_reasoning_levels"`
			DefaultLevel   json.RawMessage `json:"default_reasoning_level"`
			ContextWindow  json.RawMessage `json:"context_window"`
			Priority       json.RawMessage `json:"priority"`
			ServiceTiers   json.RawMessage `json:"service_tiers"`
			ModelSpecialty json.RawMessage `json:"model_specialty"`
		}
		if !object(item, &e) {
			skipped++
			continue
		}
		slug := rawString(e.Slug)
		if !validSlug(slug) || seen[slug] {
			skipped++
			continue
		}
		seen[slug] = true
		if rawString(e.Visibility) != "list" {
			continue
		}
		m := responsesModel{slug: slug, displayName: cleanDisplayName(rawString(e.DisplayName)), visibility: "list"}
		m.reasoningLevels = reasoningLevels(e.Levels)
		m.serviceTiers = parseServiceTiers(e.ServiceTiers)
		m.modelSpecialty = rawString(e.ModelSpecialty)
		if l := rawString(e.DefaultLevel); identifier(l, maxEffortLen) {
			m.defaultReasoning = l
		}
		var n int64
		if len(e.ContextWindow) > 0 && json.Unmarshal(e.ContextWindow, &n) == nil && n > 0 {
			m.contextWindow = n
		}
		var p int64
		if len(e.Priority) > 0 && string(e.Priority) != "null" && json.Unmarshal(e.Priority, &p) == nil {
			m.priority = &p
		}
		out = append(out, m)
	}
	return out, skipped, nil
}

// Missing or malformed metadata is unknown; an explicit [] remains known empty.
func parseServiceTiers(raw json.RawMessage) *[]model.ServiceTier {
	if len(raw) == 0 || raw[0] != '[' {
		return nil
	}
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil || len(entries) > maxServiceTiers {
		return nil
	}
	out := make([]model.ServiceTier, 0, len(entries))
	for _, entry := range entries {
		var item struct {
			ID          json.RawMessage `json:"id"`
			Name        json.RawMessage `json:"name"`
			Description json.RawMessage `json:"description"`
		}
		if !object(entry, &item) {
			continue
		}
		id := rawString(item.ID)
		if !identifier(id, 32) {
			continue
		}
		name, description := rawString(item.Name), rawString(item.Description)
		if utf8.RuneCountInString(name) > 80 {
			name = ""
		}
		if utf8.RuneCountInString(description) > 240 {
			description = ""
		}
		out = append(out, model.ServiceTier{ID: id, Name: name, Description: description})
	}
	return &out
}

// validSlug: a model slug is sent back in requests, so it must be 1..
// maxSlugLen bytes of [A-Za-z0-9._:-].
func validSlug(s string) bool {
	if s == "" || len(s) > maxSlugLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == ':' || c == '-') {
			return false
		}
	}
	return true
}

// cleanDisplayName drops control and format characters and cuts a display
// name at maxDisplayName runes; invalid UTF-8 gives "".
func cleanDisplayName(s string) string {
	if !utf8.ValidString(s) {
		return ""
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if n == maxDisplayName {
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

// reasoningLevels reads supported_reasoning_levels: an array of
// {"effort": "<level>", …} (a plain "<level>" string is taken too); levels
// that are not identifiers and repeats are skipped; nil when the field is
// absent or not an array.
func reasoningLevels(raw json.RawMessage) []string {
	var items []json.RawMessage
	if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &items) != nil {
		return nil
	}
	out := []string{}
	for _, it := range items {
		var lv struct {
			Effort json.RawMessage `json:"effort"`
		}
		level := rawString(it)
		if level == "" && object(it, &lv) {
			level = rawString(lv.Effort)
		}
		if !identifier(level, maxEffortLen) || slices.Contains(out, level) || len(out) == maxReasonLevels {
			continue
		}
		out = append(out, level)
	}
	return out
}

// fetchModels reads d's model catalog with hc; skipped as in
// parseResponsesModels. A non-200 answer is a *responsesError (its class:
// reauth for 401, …), a transport failure or cancel the transport's or the
// context's error, an unreadable catalog parseResponsesModels' error; none
// quotes the answer.
func (d *responsesDialect) fetchModels(ctx context.Context, hc *http.Client) (models []responsesModel, skipped int, err error) {
	hdr, err := d.requestHeaders(ctx, false)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.modelsURL, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("responses: %w", err)
	}
	req.Header = hdr
	resp, err := d.do(hc, req)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, 0, cerr
		}
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
	if cerr := ctx.Err(); cerr != nil {
		return nil, 0, cerr // a body cut by the cancel is no catalog
	}
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		_, f := d.httpFailure(resp.StatusCode, resp.Header, b[:min(len(b), maxErrorBody)])
		return nil, 0, &responsesError{f: f}
	}
	blocked := func() error {
		// A 200 of the Codex endpoint with a challenge header whose body is
		// not the catalog: the bot protection's page.
		_, f := blockedFailure(resp.StatusCode)
		return &responsesError{f: f}
	}
	if len(b) > maxCatalogBytes {
		if d.challenged(resp.Header) {
			return nil, 0, blocked()
		}
		return nil, 0, fmt.Errorf("responses: the model catalog is longer than %d bytes", maxCatalogBytes)
	}
	models, skipped, err = parseResponsesModels(b)
	if err != nil && d.challenged(resp.Header) {
		return nil, 0, blocked()
	}
	return models, skipped, err
}
