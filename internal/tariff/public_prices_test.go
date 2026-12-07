// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package tariff

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
)

// The public API prices (public_prices.go) and the embedded table.

// wantOpenAI is the table of siwc-official-notes section 9 (the pricing
// page, Standard tier, read 2026-11-23), copied by hand: the embedded file
// must hold exactly these.
var wantOpenAI = []struct {
	id                    string
	input, cached, output float64
	long                  *LongContextPrice
	note                  bool
}{
	{"gpt-6.2-astra", 8.00, 0.40, 40.00, nil, false},
	{"gpt-6.2-sol", 2.00, 0.10, 10.00, &LongContextPrice{ThresholdTokens: 272000, Input: 4.00, CachedInput: 0.20, Output: 15.00}, false},
	{"gpt-6.1-sol", 2.00, 0.10, 10.00, nil, false},
	{"gpt-6.1-terra", 1.00, 0.05, 5.00, nil, false},
	{"gpt-6-astra", 10.00, 1.00, 50.00, nil, false},
	{"gpt-6-sol", 2.00, 0.20, 10.00, nil, false},
	{"gpt-6-luna", 0.10, 0.01, 0.50, nil, false},
	{"gpt-5.6-sol", 4.00, 0.40, 20.00, nil, true},
	{"gpt-5.6-terra", 2.00, 0.20, 12.00, nil, false},
	{"gpt-5.6-luna", 0.20, 0.02, 1.20, nil, false},
	{"gpt-5.5", 5.00, 0.50, 30.00, &LongContextPrice{ThresholdTokens: 272000, Input: 10.00, CachedInput: 1.00, Output: 45.00}, false},
	{"gpt-5.4", 2.50, 0.25, 15.00, nil, false},
}

func TestBuiltinPublicPrices(t *testing.T) {
	p, err := BuiltinPublicPrices()
	if err != nil {
		t.Fatal(err)
	}
	if fs := p.Families(); strings.Join(fs, ",") != "anthropic,openai" {
		t.Errorf("families %v", fs)
	}
	s, ok := p.Section("openai")
	if !ok || s.Source != "https://developers.openai.com/api/docs/pricing" || s.AsOf != "2026-11-23" || s.Currency != "USD" ||
		s.Unit != PublicPriceUnit || s.Family != "openai" || s.Note == "" {
		t.Fatalf("openai section %+v", s)
	}
	if len(s.Models) != len(wantOpenAI) {
		t.Fatalf("%d models, want %d", len(s.Models), len(wantOpenAI))
	}
	for i, w := range wantOpenAI {
		m := s.Models[i]
		if m.ID != w.id || m.Input != w.input || m.CachedInput != w.cached || m.Output != w.output || (m.Note != "") != w.note ||
			m.Currency != "USD" || m.Source != s.Source || m.AsOf != "2026-11-23" || m.Override ||
			m.CacheWrite5m != nil || m.CacheWrite1h != nil { // the source lists no cache write prices

			t.Errorf("model %d: %+v", i, m)
		}
		if (m.LongContext == nil) != (w.long == nil) || w.long != nil && *m.LongContext != *w.long {
			t.Errorf("%s: long context %+v", w.id, m.LongContext)
		}
	}
	// The Anthropic section (the pricing page read 2026-11-23,
	// .claude/research/anthropic-public-prices-2026-11-23.md): the four
	// current models whose ids are known, with both cache write prices;
	// Haiku 5.5's dearer prices above a 100,000-token prompt.
	a, ok := p.Section("anthropic")
	if !ok || a.Source != "https://platform.claude.com/docs/en/about-claude/pricing" || a.AsOf != "2026-11-23" ||
		a.Currency != "USD" || a.Unit != PublicPriceUnit || a.Note == "" || len(a.Models) != len(wantAnthropic) {
		t.Fatalf("anthropic section %+v", a)
	}
	for i, w := range wantAnthropic {
		m := a.Models[i]
		if m.ID != w.id || m.Input != w.input || m.CachedInput != w.cached || m.Output != w.output ||
			m.CacheWrite5m == nil || *m.CacheWrite5m != w.write5m || m.CacheWrite1h == nil || *m.CacheWrite1h != w.write1h ||
			m.Currency != "USD" || m.Source != a.Source || m.AsOf != "2026-11-23" || m.Override {
			t.Errorf("anthropic model %d: %+v", i, m)
		}
		if (m.LongContext == nil) != (w.long == nil) {
			t.Errorf("%s: long context %+v", w.id, m.LongContext)
		} else if w.long != nil {
			lc := m.LongContext
			if lc.ThresholdTokens != w.long.ThresholdTokens || lc.Input != w.long.Input || lc.CachedInput != w.long.CachedInput ||
				lc.Output != w.long.Output || lc.CacheWrite5m == nil || *lc.CacheWrite5m != 0.625 || lc.CacheWrite1h == nil || *lc.CacheWrite1h != 1.00 {
				t.Errorf("%s: long context %+v", w.id, lc)
			}
		}
	}
}

// wantAnthropic is the Anthropic section of the embedded file (USD per
// million tokens: input, cache read, output, 5-minute and 1-hour cache
// writes).
var wantAnthropic = []struct {
	id                                      string
	input, cached, output, write5m, write1h float64
	long                                    *LongContextPrice
}{
	{"claude-fable-5-2", 8.00, 0.20, 40.00, 10.00, 16.00, nil},
	{"claude-opus-5-5", 4.00, 0.20, 20.00, 5.00, 8.00, nil},
	{"claude-sonnet-5-5", 2.00, 0.10, 10.00, 2.50, 4.00, nil},
	{"claude-haiku-5-5", 0.10, 0.01, 0.50, 0.125, 0.20, &LongContextPrice{ThresholdTokens: 100000, Input: 0.50, CachedInput: 0.05, Output: 2.50}},
}

// Anthropic amounts worked out by hand: the cache writes at their own
// prices, Haiku 5.5's long-context prices for a prompt (input, cache reads
// and writes together) over 100,000 tokens.
func TestEquivCostAnthropic(t *testing.T) {
	for _, tc := range []struct {
		model string
		t     Tokens
		want  float64
	}{
		// 10 uncached × 2 + 300 read × 0.10 + 50 1h writes × 4 + 20 × 10
		{"claude-sonnet-5-5", Tokens{Prompt: 360, CacheHit: 300, Completion: 20, CacheWrite1h: 50}, (10*2.0 + 300*0.10 + 50*4.0 + 20*10.0) / 1e6},
		// the real 2.1.330 sample a1: 2 uncached, 685 1h writes, 4 out
		{"claude-haiku-5-5", Tokens{Prompt: 687, Completion: 4, CacheWrite1h: 685}, (2*0.10 + 685*0.20 + 4*0.50) / 1e6},
		// at 100,000 still the standard prices ...
		{"claude-haiku-5-5", Tokens{Prompt: 100_000, CacheHit: 60_000, CacheWrite5m: 40_000}, (60_000*0.01 + 40_000*0.125) / 1e6},
		// ... one token over, the dearer ones for the whole request
		{"claude-haiku-5-5", Tokens{Prompt: 100_001, CacheHit: 60_000, CacheWrite5m: 40_000, Completion: 1_000},
			(1*0.50 + 60_000*0.05 + 40_000*0.625 + 1_000*2.50) / 1e6},
		{"claude-opus-5-5", Tokens{Prompt: 1_000_000, Completion: 1_000_000}, 4.00 + 20.00},
		{"claude-fable-5-2", Tokens{Prompt: 2_000_000, CacheHit: 1_000_000, CacheWrite5m: 1_000_000}, 0.20 + 10.00},
	} {
		cost, cur, ok := EquivCost("anthropic", tc.model, tc.t)
		if !ok || cur != "USD" || math.Abs(cost-tc.want) > 1e-12 {
			t.Errorf("%s %+v: %v %s %v, want %v", tc.model, tc.t, cost, cur, ok, tc.want)
		}
	}
}

// Every model of the embedded file has its three prices, read from the raw
// JSON (not through the checks under test).
func TestPublicPricesFileComplete(t *testing.T) {
	var raw map[string]struct {
		Models []map[string]json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(publicPricesJSON, &raw); err != nil {
		t.Fatal(err)
	}
	n := 0
	for family, s := range raw {
		for _, m := range s.Models {
			n++
			for _, k := range []string{"id", "input", "cached_input", "output"} {
				if v, ok := m[k]; !ok || string(v) == "null" {
					t.Errorf("%s %s: no %s", family, m["id"], k)
				}
			}
			if lc, ok := m["long_context"]; ok {
				var l map[string]json.RawMessage
				if json.Unmarshal(lc, &l) != nil {
					t.Fatalf("%s %s: long_context", family, m["id"])
				}
				for _, k := range []string{"threshold_tokens", "input", "cached_input", "output"} {
					if _, ok := l[k]; !ok {
						t.Errorf("%s %s: long_context without %s", family, m["id"], k)
					}
				}
			}
		}
	}
	if n != len(wantOpenAI)+len(wantAnthropic) {
		t.Errorf("%d models in the file", n)
	}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

// Amounts worked out by hand (USD per million tokens × tokens / 10^6).
func TestEquivCostAmounts(t *testing.T) {
	for _, tc := range []struct {
		model                   string
		prompt, hit, completion int64
		want                    float64
	}{
		// 150 000 uncached × 2.00 + 50 000 cached × 0.10 + 10 000 × 10.00
		{"gpt-6.2-sol", 200_000, 50_000, 10_000, 0.30 + 0.005 + 0.10},
		// at the threshold: still the standard prices
		{"gpt-6.2-sol", 272_000, 0, 0, 0.544},
		// one token above it: the long-context prices for the whole request
		{"gpt-6.2-sol", 272_001, 0, 0, 1.088004},
		// 200 000 × 4.00 + 100 000 × 0.20 + 20 000 × 15.00
		{"gpt-6.2-sol", 300_000, 100_000, 20_000, 0.80 + 0.02 + 0.30},
		// 400 000 × 10.00 + 1 000 × 45.00
		{"gpt-5.5", 400_000, 0, 1_000, 4.0 + 0.045},
		// no long-context price listed: one price at every length
		{"gpt-6-luna", 1_000_000, 0, 1_000, 0.10 + 0.0005},
		// 10 000 × 2.50 + 2 345 × 0.25 + 678 × 15.00
		{"gpt-5.4", 12_345, 2_345, 678, 0.025 + 0.00058625 + 0.01017},
		{"gpt-6-astra", 0, 0, 0, 0},
		// a cache hit count above the prompt's: no uncached part, the hits
		// as reported
		{"gpt-6-sol", 100, 150, 0, 150 * 0.20 / 1e6},
		// negative counts count as 0
		{"gpt-6-sol", -5, -1, -9, 0},
	} {
		cost, cur, ok := EquivCost("openai", tc.model, Tokens{Prompt: tc.prompt, CacheHit: tc.hit, Completion: tc.completion})
		if !ok || cur != "USD" || !near(cost, tc.want) || cost < 0 {
			t.Errorf("%s %d/%d/%d: %v %s %v, want %v", tc.model, tc.prompt, tc.hit, tc.completion, cost, cur, ok, tc.want)
		}
	}
}

// The model must match an id exactly: no prefix, alias or case folding.
func TestEquivCostUnknown(t *testing.T) {
	for _, fm := range [][2]string{
		{"openai", "gpt-6.2"}, {"openai", "gpt-6.2-sol-2026-11-01"}, {"openai", "GPT-6.2-SOL"}, {"openai", " gpt-6.2-sol"},
		{"openai", ""}, {"anthropic", "gpt-6.2-sol"}, {"anthropic", "opus"}, {"anthropic", "claude-opus-5"}, {"anthropic", "Claude-Opus-5-5"},
		{"openai", "claude-opus-5-5"}, {"deepseek", "gpt-6.2-sol"}, {"", "gpt-6.2-sol"},
	} {
		if cost, cur, ok := EquivCost(fm[0], fm[1], Tokens{Prompt: 1000, Completion: 1000}); ok || cost != 0 || cur != "" {
			t.Errorf("%q %q: %v %q %v", fm[0], fm[1], cost, cur, ok)
		}
	}
	var nilTable *PublicPrices
	if _, _, ok := nilTable.EquivCost("openai", "gpt-6.2-sol", Tokens{Prompt: 1, Completion: 1}); ok {
		t.Error("nil table")
	}
}

// Cache write prices (D20), on a table of the test's own (the built-in one
// has none): each kind at its own price, at the request's input price when
// the entry has none; the uncached input never below zero; the long-context
// prices chosen by Prompt alone.
func TestEquivCostCacheWrites(t *testing.T) {
	p, err := ParsePublicPrices([]byte(`{"anthropic":{"currency":"USD","unit":"per_1m_tokens","models":[
		{"id":"cw-both","input":3,"cached_input":0.3,"output":15,"cache_write_5m":3.75,"cache_write_1h":6,
		 "long_context":{"threshold_tokens":200000,"input":6,"cached_input":0.6,"output":22.5,"cache_write_5m":7.5}},
		{"id":"cw-none","input":2,"cached_input":0.2,"output":10}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		model string
		t     Tokens
		want  float64
	}{
		// 65 000 × 3 + 20 000 × 0.3 + 10 000 × 3.75 + 5 000 × 6 + 1 000 × 15
		"both kinds": {"cw-both", Tokens{Prompt: 100_000, CacheHit: 20_000, CacheWrite5m: 10_000, CacheWrite1h: 5_000, Completion: 1_000}, 0.2835},
		// long context: 100 000 × 6 + 100 000 × 0.6 + 50 000 × 7.5 + 50 000 × 6 (no 1h price there: its input price)
		"long context": {"cw-both", Tokens{Prompt: 300_000, CacheHit: 100_000, CacheWrite5m: 50_000, CacheWrite1h: 50_000}, 1.335},
		// at the threshold by Prompt: standard, however the prompt splits
		// (50 000 × 3 + 150 000 × 0.3)
		"at the threshold": {"cw-both", Tokens{Prompt: 200_000, CacheHit: 150_000}, 0.195},
		// no write prices: the writes at the input price, as if uncached
		"no write prices": {"cw-none", Tokens{Prompt: 100_000, CacheWrite5m: 30_000, CacheWrite1h: 10_000}, 0.2},
		// hits and writes above the prompt: no uncached input, the rest as
		// reported (8 000 × 0.3 + 5 000 × 3.75)
		"writes above the rest": {"cw-both", Tokens{Prompt: 10_000, CacheHit: 8_000, CacheWrite5m: 5_000}, 0.02115},
		// negative writes count as 0
		"negative writes": {"cw-both", Tokens{Prompt: 1_000, CacheWrite5m: -100, CacheWrite1h: -5}, 0.003},
		"all negative":    {"cw-both", Tokens{Prompt: -1, CacheHit: -1, Completion: -1, CacheWrite5m: -1, CacheWrite1h: -1}, 0},
	} {
		cost, cur, ok := p.EquivCost("anthropic", tc.model, tc.t)
		if !ok || cur != "USD" || !near(cost, tc.want) || cost < 0 {
			t.Errorf("%s: %v %s %v, want %v", name, cost, cur, ok, tc.want)
		}
	}
	// The section lists the optional prices; its copy is the caller's.
	s, _ := p.Section("anthropic")
	m := s.Models[0]
	if m.CacheWrite5m == nil || *m.CacheWrite5m != 3.75 || m.CacheWrite1h == nil || *m.CacheWrite1h != 6 ||
		m.LongContext.CacheWrite5m == nil || *m.LongContext.CacheWrite5m != 7.5 || m.LongContext.CacheWrite1h != nil ||
		s.Models[1].CacheWrite5m != nil || s.Models[1].CacheWrite1h != nil {
		t.Errorf("section %+v", s.Models)
	}
	*m.CacheWrite5m, *m.LongContext.CacheWrite5m = 999, 999
	if cost, _, _ := p.EquivCost("anthropic", "cw-both", Tokens{Prompt: 300_000, CacheWrite5m: 1_000_000}); !near(cost, 7.5) {
		t.Errorf("Section shares its prices: %v", cost)
	}
}

func TestPublicPricesOverride(t *testing.T) {
	base, err := BuiltinPublicPrices()
	if err != nil {
		t.Fatal(err)
	}
	o, err := ParsePublicPrices([]byte(`{
		"openai": {"as_of": "2026-12-01", "currency": "USD", "unit": "per_1m_tokens", "models": [
			{"id": "gpt-6.2-sol", "input": 3, "cached_input": 0.3, "output": 12},
			{"id": "gpt-custom", "input": 1, "cached_input": 0.5, "output": 2, "note": "mine"}]},
		"anthropic": {"source": "https://example.test/prices", "as_of": "2026-11-30", "currency": "EUR", "unit": "per_1m_tokens", "models": [
			{"id": "claude-test", "input": 1, "cached_input": 0.1, "output": 5}]},
		"other": {"currency": "CNY", "unit": "per_1m_tokens", "models": [{"id": "x", "input": 1, "cached_input": 1, "output": 1}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	p := base.WithOverride(o)
	// The user's entry wins, without the built-in long-context prices.
	if cost, cur, ok := p.EquivCost("openai", "gpt-6.2-sol", Tokens{Prompt: 300_000}); !ok || cur != "USD" || !near(cost, 0.9) {
		t.Errorf("override: %v %s %v", cost, cur, ok)
	}
	// The built-in entries the user did not touch stay.
	if cost, _, ok := p.EquivCost("openai", "gpt-6.1-sol", Tokens{Prompt: 1_000_000}); !ok || !near(cost, 2.0) {
		t.Errorf("kept: %v %v", cost, ok)
	}
	if cost, _, ok := p.EquivCost("openai", "gpt-custom", Tokens{Prompt: 1_000_000, CacheHit: 500_000, Completion: 1_000_000}); !ok || !near(cost, 0.5+0.25+2) {
		t.Errorf("added: %v %v", cost, ok)
	}
	if cost, cur, ok := p.EquivCost("anthropic", "claude-test", Tokens{Prompt: 1_000_000}); !ok || cur != "EUR" || !near(cost, 1) {
		t.Errorf("filled family: %v %s %v", cost, cur, ok)
	}
	if _, cur, ok := p.EquivCost("other", "x", Tokens{Prompt: 1}); !ok || cur != "CNY" {
		t.Errorf("new family: %s %v", cur, ok)
	}
	s, _ := p.Section("openai")
	if s.AsOf != "2026-12-01" || s.Source != "https://developers.openai.com/api/docs/pricing" || len(s.Models) != len(wantOpenAI)+1 {
		t.Errorf("merged section %+v", s)
	}
	if s.Models[1].ID != "gpt-6.2-sol" || !s.Models[1].Override || s.Models[1].LongContext != nil || s.Models[1].AsOf != "2026-12-01" ||
		s.Models[0].Override || s.Models[len(s.Models)-1].ID != "gpt-custom" || !s.Models[len(s.Models)-1].Override {
		t.Errorf("merged models %+v", s.Models[:2])
	}
	// Neither table changed.
	if cost, _, _ := base.EquivCost("openai", "gpt-6.2-sol", Tokens{Prompt: 300_000}); !near(cost, 1.2) {
		t.Errorf("built-in changed: %v", cost)
	}
	if _, _, ok := base.EquivCost("openai", "gpt-custom", Tokens{Prompt: 1, Completion: 1}); ok {
		t.Error("built-in gained the user's model")
	}
	if os, _ := o.Section("openai"); len(os.Models) != 2 || os.Models[0].Override {
		t.Errorf("override changed: %+v", os.Models)
	}
	if base.WithOverride(nil) != base {
		t.Error("nil override")
	}
	// A section copy is the caller's.
	s.Models[0].Input = 999
	s.Models[1].LongContext = &LongContextPrice{}
	if s2, _ := p.Section("openai"); s2.Models[0].Input == 999 {
		t.Error("Section shares its models")
	}
}

func TestParsePublicPricesErrors(t *testing.T) {
	sec := func(models string) string {
		return `{"openai":{"source":"https://x.test/p","as_of":"2026-11-23","currency":"USD","unit":"per_1m_tokens","models":[` + models + `]}}`
	}
	m := func(fields string) string { return sec(`{"id":"m",` + fields + `}`) }
	for name, tc := range map[string]struct {
		body, field string
	}{
		"not JSON":            {`{`, ""},
		"null":                {`null`, ""},
		"an array":            {`[]`, ""},
		"data after":          {`{} {}`, ""},
		"negative input":      {m(`"input":-1,"cached_input":0,"output":0`), "input"},
		"negative output":     {m(`"input":1,"cached_input":0,"output":-0.01`), "output"},
		"no cached_input":     {m(`"input":1,"output":1`), "cached_input"},
		"negative 5m write":   {m(`"input":1,"cached_input":0,"output":1,"cache_write_5m":-1`), "cache_write_5m"},
		"negative 1h write":   {m(`"input":1,"cached_input":0,"output":1,"cache_write_1h":-0.5`), "cache_write_1h"},
		"1h write a string":   {m(`"input":1,"cached_input":0,"output":1,"cache_write_1h":"2"`), ""},
		"long negative 5m":    {m(`"input":1,"cached_input":0,"output":1,"long_context":{"threshold_tokens":5,"input":1,"cached_input":0,"output":1,"cache_write_5m":-2}`), "long_context.cache_write_5m"},
		"long negative 1h":    {m(`"input":1,"cached_input":0,"output":1,"long_context":{"threshold_tokens":5,"input":1,"cached_input":0,"output":1,"cache_write_1h":-2}`), "long_context.cache_write_1h"},
		"null output":         {m(`"input":1,"cached_input":0,"output":null`), "output"},
		"price a string":      {m(`"input":"1","cached_input":0,"output":1`), ""},
		"unknown field":       {m(`"input":1,"cached_input":0,"output":1,"cached":1`), ""},
		"unknown section key": {`{"openai":{"currency":"USD","unit":"per_1m_tokens","models":[],"as_off":"2026-01-01"}}`, ""},
		"duplicate id":        {sec(`{"id":"m","input":1,"cached_input":0,"output":1},{"id":"m","input":2,"cached_input":0,"output":2}`), "id"},
		"empty id":            {sec(`{"id":"","input":1,"cached_input":0,"output":1}`), "id"},
		"id with a space":     {sec(`{"id":"gpt 6","input":1,"cached_input":0,"output":1}`), "id"},
		"long without limit":  {m(`"input":1,"cached_input":0,"output":1,"long_context":{"input":1,"cached_input":0,"output":1}`), "long_context.threshold_tokens"},
		"long zero limit":     {m(`"input":1,"cached_input":0,"output":1,"long_context":{"threshold_tokens":0,"input":1,"cached_input":0,"output":1}`), "long_context.threshold_tokens"},
		"long negative":       {m(`"input":1,"cached_input":0,"output":1,"long_context":{"threshold_tokens":5,"input":-1,"cached_input":0,"output":1}`), "long_context.input"},
		"long missing output": {m(`"input":1,"cached_input":0,"output":1,"long_context":{"threshold_tokens":5,"input":1,"cached_input":0}`), "long_context.output"},
		"bad as_of":           {`{"openai":{"as_of":"23.11.2026","models":[]}}`, "as_of"},
		"bad source":          {`{"openai":{"source":"javascript:alert(1)","models":[]}}`, "source"},
		"bad unit":            {`{"openai":{"currency":"USD","unit":"per_1k_tokens","models":[]}}`, "unit"},
		"bad currency":        {`{"openai":{"currency":"usd","models":[]}}`, "currency"},
		"models, no currency": {`{"openai":{"unit":"per_1m_tokens","models":[{"id":"m","input":1,"cached_input":0,"output":1}]}}`, "currency"},
		"models, no unit":     {`{"openai":{"currency":"USD","models":[{"id":"m","input":1,"cached_input":0,"output":1}]}}`, "currency"},
		"family upper-case":   {`{"OpenAI":{"models":[]}}`, "family"},
		"family empty":        {`{"":{"models":[]}}`, "family"},
	} {
		p, err := ParsePublicPrices([]byte(tc.body))
		var te *Error
		if p != nil || !errors.As(err, &te) || te.Code != CodeInvalidPublicPrices || tc.field != "" && te.Params["field"] != tc.field {
			t.Errorf("%s: %v %v", name, p, err)
		}
	}
	// Prices of 0 are prices; an empty table and an empty section are fine.
	for _, body := range []string{m(`"input":0,"cached_input":0,"output":0`), `{}`, `{"openai":{"models":[]}}`, `{"openai":{}}`,
		m(`"input":1,"cached_input":0,"output":1,"cache_write_5m":0,"cache_write_1h":null`)} {
		if _, err := ParsePublicPrices([]byte(body)); err != nil {
			t.Errorf("%s: %v", body, err)
		}
	}
}
