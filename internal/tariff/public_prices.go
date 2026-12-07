// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package tariff

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"sort"
	"sync"
	"time"
)

// Public API prices (OpenAI subscription, step 4; shared contract section
// 4): what the tokens a subscription provider used would cost at the
// vendor's public API prices — the "API-equivalent cost", never what the
// user pays. The table is embedded (public_prices.json), one section per
// provider family, each with the page it was copied from (source), the day
// it was read (as_of), its currency and unit (a price per million tokens).
// Nothing updates it over the network; a user's table of the same shape may
// override it (WithOverride).
//
// EquivCost (Tokens; shared decision D20): Prompt includes the cache hits
// and the cache writes (llm.Result's semantics), so the uncached input is
// Prompt − CacheHit − CacheWrite5m − CacheWrite1h (never below zero); cache
// hits are priced at cached_input, each kind of cache write at its own
// optional price (cache_write_5m, cache_write_1h) or, when the entry has
// none, at the request's input price. The model must match an entry's id
// exactly — no prefixes, aliases or case folding — or there is no cost (ok
// false: the UI shows "unavailable"); a Prompt longer than an entry's
// long_context.threshold_tokens is priced at its long-context prices. An
// entry without long_context has one price at every prompt length: the
// table gives no other.

//go:embed public_prices.json
var publicPricesJSON []byte

// PublicPriceUnit is the unit of every price of a table: per million tokens.
const PublicPriceUnit = "per_1m_tokens"

// CodeInvalidPublicPrices is the code of a price table that cannot be used
// (ParsePublicPrices); Params name the family, model and field at fault.
const CodeInvalidPublicPrices = "tariff.invalid_public_prices"

// LongContextPrice: the prices of a request whose prompt is longer than
// ThresholdTokens.
type LongContextPrice struct {
	ThresholdTokens int64
	Input           float64
	CachedInput     float64
	Output          float64
	// CacheWrite5m, CacheWrite1h: as in PublicPrice; nil = at Input.
	CacheWrite5m, CacheWrite1h *float64
}

// PublicPrice is one model's public price per million tokens.
type PublicPrice struct {
	ID          string
	Input       float64 // uncached input
	CachedInput float64 // input read from the cache
	Output      float64
	// CacheWrite5m, CacheWrite1h: input written to the cache for five
	// minutes / one hour; nil = not priced on its own: at Input.
	CacheWrite5m, CacheWrite1h *float64
	LongContext                *LongContextPrice // nil = one price at every prompt length
	Note                       string
	// Currency, Source, AsOf: of the table section the entry came from.
	Currency, Source, AsOf string
	// Override: the entry comes from the user's table (WithOverride).
	Override bool
}

// PublicPriceSection is one family's prices.
type PublicPriceSection struct {
	Family   string
	Source   string // the URL the prices were copied from; "" = not given
	AsOf     string // the day they were read, YYYY-MM-DD; "" = not given
	Currency string
	Unit     string
	Note     string
	Models   []PublicPrice
}

// PublicPrices is a validated price table. It is immutable and safe for
// concurrent use.
type PublicPrices struct {
	sections map[string]*publicSection
}

type publicSection struct {
	PublicPriceSection
	byID map[string]int // index into Models
}

var builtinPublicPrices = sync.OnceValues(func() (*PublicPrices, error) {
	p, err := ParsePublicPrices(publicPricesJSON)
	if err != nil {
		return nil, fmt.Errorf("tariff: the embedded public_prices.json: %w", err)
	}
	return p, nil
})

// BuiltinPublicPrices returns the embedded table. An error (a broken build)
// names the problem; call it at startup to fail clearly.
func BuiltinPublicPrices() (*PublicPrices, error) { return builtinPublicPrices() }

// Tokens are the token counts of one request (shared decision D20).
type Tokens struct {
	Prompt       int64 // includes cache hits and cache writes
	CacheHit     int64
	Completion   int64
	CacheWrite5m int64 // 0 when the service does not report it
	CacheWrite1h int64
}

// EquivCost is (*PublicPrices).EquivCost of the embedded table; ok false
// when the table is broken too.
func EquivCost(family, model string, t Tokens) (cost float64, currency string, ok bool) {
	p, err := BuiltinPublicPrices()
	if err != nil {
		return 0, "", false
	}
	return p.EquivCost(family, model, t)
}

// EquivCost returns what one request's tokens cost at the public prices of
// family's entry with exactly the id model, in that entry's currency; ok
// false when there is no such entry. t.Prompt includes the cache hits and
// writes; the uncached input is Prompt − CacheHit − CacheWrite5m −
// CacheWrite1h, at least 0 (hits and writes above that are charged as
// reported). A negative count counts as 0. Whether the long-context prices
// apply depends on Prompt only.
func (p *PublicPrices) EquivCost(family, model string, t Tokens) (cost float64, currency string, ok bool) {
	if p == nil {
		return 0, "", false
	}
	sec := p.sections[family]
	if sec == nil {
		return 0, "", false
	}
	i, found := sec.byID[model]
	if !found {
		return 0, "", false
	}
	e := sec.Models[i]
	prompt, hit, out := max(t.Prompt, 0), max(t.CacheHit, 0), max(t.Completion, 0)
	w5, w1 := max(t.CacheWrite5m, 0), max(t.CacheWrite1h, 0)
	in, cached, output, p5, p1 := e.Input, e.CachedInput, e.Output, e.CacheWrite5m, e.CacheWrite1h
	if lc := e.LongContext; lc != nil && prompt > lc.ThresholdTokens {
		in, cached, output, p5, p1 = lc.Input, lc.CachedInput, lc.Output, lc.CacheWrite5m, lc.CacheWrite1h
	}
	write5, write1 := priceOr(p5, in), priceOr(p1, in)
	uncached := max(prompt-hit-w5-w1, 0)
	cost = (float64(uncached)*in + float64(hit)*cached + float64(w5)*write5 + float64(w1)*write1 + float64(out)*output) / 1e6
	return cost, e.Currency, true
}

// priceOr returns *p, or def when p is nil (not priced on its own).
func priceOr(p *float64, def float64) float64 {
	if p == nil {
		return def
	}
	return *p
}

// copyPrice returns a copy of p (nil stays nil).
func copyPrice(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// Section returns family's section (a copy); false when the table has none.
func (p *PublicPrices) Section(family string) (PublicPriceSection, bool) {
	if p == nil {
		return PublicPriceSection{}, false
	}
	sec := p.sections[family]
	if sec == nil {
		return PublicPriceSection{}, false
	}
	out := sec.PublicPriceSection
	out.Models = make([]PublicPrice, len(sec.Models))
	for i, m := range sec.Models {
		m.CacheWrite5m, m.CacheWrite1h = copyPrice(m.CacheWrite5m), copyPrice(m.CacheWrite1h)
		if m.LongContext != nil {
			lc := *m.LongContext
			lc.CacheWrite5m, lc.CacheWrite1h = copyPrice(lc.CacheWrite5m), copyPrice(lc.CacheWrite1h)
			m.LongContext = &lc
		}
		out.Models[i] = m
	}
	return out, true
}

// Families returns the table's families, sorted.
func (p *PublicPrices) Families() []string {
	if p == nil {
		return nil
	}
	out := make([]string, 0, len(p.sections))
	for f := range p.sections {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// WithOverride returns p with the user's table o laid over it, family by
// family: an entry of o replaces p's entry with the same id (in its place)
// and an entry p lacks is added (after p's); p's other entries stay. The
// replacement is whole: an entry of o without long_context (or without a
// cache write price) drops p's long-context prices (or that price) for the
// model; nothing is merged field by field. A
// section's source, as_of, currency and note are o's where o gives them;
// every entry keeps the currency, source and as_of of the table it came from
// (Override set for o's). Neither table is changed; o nil returns p.
func (p *PublicPrices) WithOverride(o *PublicPrices) *PublicPrices {
	if o == nil || p == nil {
		if p == nil {
			return o
		}
		return p
	}
	out := &PublicPrices{sections: map[string]*publicSection{}}
	for f := range p.sections {
		s, _ := p.Section(f)
		out.sections[f] = indexSection(s)
	}
	for f := range o.sections {
		os, _ := o.Section(f)
		cur, ok := out.sections[f]
		if !ok {
			for i := range os.Models {
				os.Models[i].Override = true
			}
			out.sections[f] = indexSection(os)
			continue
		}
		merged := cur.PublicPriceSection // a copy of p's section already
		merged.Source = orDefault(os.Source, merged.Source)
		merged.AsOf = orDefault(os.AsOf, merged.AsOf)
		merged.Currency = orDefault(os.Currency, merged.Currency)
		merged.Note = orDefault(os.Note, merged.Note)
		merged.Unit = orDefault(os.Unit, merged.Unit)
		for _, m := range os.Models {
			m.Override = true
			if i, found := cur.byID[m.ID]; found {
				merged.Models[i] = m
			} else {
				merged.Models = append(merged.Models, m)
			}
		}
		out.sections[f] = indexSection(merged)
	}
	return out
}

// orDefault returns s, or def when s is "".
func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func indexSection(s PublicPriceSection) *publicSection {
	ps := &publicSection{PublicPriceSection: s, byID: make(map[string]int, len(s.Models))}
	for i, m := range s.Models {
		ps.byID[m.ID] = i
	}
	return ps
}

// ---------- parsing ----------

// The JSON shapes; pointers tell a missing price from a price of 0.
type (
	publicLongJSON struct {
		ThresholdTokens *int64   `json:"threshold_tokens"`
		Input           *float64 `json:"input"`
		CachedInput     *float64 `json:"cached_input"`
		Output          *float64 `json:"output"`
		CacheWrite5m    *float64 `json:"cache_write_5m"`
		CacheWrite1h    *float64 `json:"cache_write_1h"`
	}
	publicModelJSON struct {
		ID           string          `json:"id"`
		Input        *float64        `json:"input"`
		CachedInput  *float64        `json:"cached_input"`
		Output       *float64        `json:"output"`
		CacheWrite5m *float64        `json:"cache_write_5m"`
		CacheWrite1h *float64        `json:"cache_write_1h"`
		LongContext  *publicLongJSON `json:"long_context"`
		Note         string          `json:"note"`
	}
	publicSectionJSON struct {
		Source   string            `json:"source"`
		AsOf     string            `json:"as_of"`
		Currency string            `json:"currency"`
		Unit     string            `json:"unit"`
		Note     string            `json:"note"`
		Models   []publicModelJSON `json:"models"`
	}
)

func publicErr(family, model, field, msg string) *Error {
	return &Error{Code: CodeInvalidPublicPrices, Params: map[string]any{"family": family, "model": model, "field": field},
		Msg: "public prices: " + msg}
}

// ParsePublicPrices reads and checks a price table (the embedded one or a
// user's): a JSON object of families (lower-case names) whose sections have
// a source ("" or an http(s) URL), an as_of ("" or YYYY-MM-DD), and — when
// they list models — a currency (three capital letters) and the unit
// PublicPriceUnit. Every model has a unique id (printable ASCII, no spaces)
// and all three prices, finite and not negative; a long_context has a
// positive threshold_tokens and its three prices too. The cache write prices
// (cache_write_5m, cache_write_1h) are optional in both, and finite and not
// negative when given. Unknown fields are errors (a misspelt optional field
// would be dropped silently otherwise).
func ParsePublicPrices(b []byte) (*PublicPrices, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var raw map[string]publicSectionJSON
	if err := dec.Decode(&raw); err != nil {
		return nil, publicErr("", "", "", "not a price table: "+err.Error())
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, publicErr("", "", "", "data after the table")
	}
	if raw == nil {
		return nil, publicErr("", "", "", "not a price table: null")
	}
	p := &PublicPrices{sections: map[string]*publicSection{}}
	for family, rs := range raw {
		sec, err := checkSection(family, rs)
		if err != nil {
			return nil, err
		}
		p.sections[family] = sec
	}
	return p, nil
}

func checkSection(family string, rs publicSectionJSON) (*publicSection, error) {
	if !lowerName(family, 32) {
		return nil, publicErr(family, "", "family", "a family name must be lower-case letters, digits, _ or -")
	}
	if rs.Source != "" {
		u, err := url.Parse(rs.Source)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return nil, publicErr(family, "", "source", "source is not an http(s) URL")
		}
	}
	if rs.AsOf != "" {
		if _, err := time.Parse(time.DateOnly, rs.AsOf); err != nil {
			return nil, publicErr(family, "", "as_of", "as_of is not a date (YYYY-MM-DD)")
		}
	}
	if rs.Currency != "" && !currencyCode(rs.Currency) {
		return nil, publicErr(family, "", "currency", "currency is not a three-letter code")
	}
	if rs.Unit != "" && rs.Unit != PublicPriceUnit {
		return nil, publicErr(family, "", "unit", "unit must be "+PublicPriceUnit)
	}
	if len(rs.Models) > 0 && (rs.Currency == "" || rs.Unit == "") {
		return nil, publicErr(family, "", "currency", "a section with models needs its currency and unit")
	}
	s := PublicPriceSection{Family: family, Source: rs.Source, AsOf: rs.AsOf, Currency: rs.Currency, Unit: rs.Unit, Note: rs.Note,
		Models: make([]PublicPrice, 0, len(rs.Models))}
	seen := map[string]bool{}
	for _, m := range rs.Models {
		if !modelID(m.ID) {
			return nil, publicErr(family, m.ID, "id", "a model id must be 1 to 128 bytes of printable ASCII without spaces")
		}
		if seen[m.ID] {
			return nil, publicErr(family, m.ID, "id", "model "+m.ID+" is listed twice")
		}
		seen[m.ID] = true
		e := PublicPrice{ID: m.ID, Note: m.Note, Currency: rs.Currency, Source: rs.Source, AsOf: rs.AsOf}
		var err error
		if e.Input, err = price(family, m.ID, "input", m.Input); err != nil {
			return nil, err
		}
		if e.CachedInput, err = price(family, m.ID, "cached_input", m.CachedInput); err != nil {
			return nil, err
		}
		if e.Output, err = price(family, m.ID, "output", m.Output); err != nil {
			return nil, err
		}
		if e.CacheWrite5m, err = optionalPrice(family, m.ID, "cache_write_5m", m.CacheWrite5m); err != nil {
			return nil, err
		}
		if e.CacheWrite1h, err = optionalPrice(family, m.ID, "cache_write_1h", m.CacheWrite1h); err != nil {
			return nil, err
		}
		if lc := m.LongContext; lc != nil {
			if lc.ThresholdTokens == nil || *lc.ThresholdTokens <= 0 {
				return nil, publicErr(family, m.ID, "long_context.threshold_tokens", "long_context needs a positive threshold_tokens")
			}
			l := &LongContextPrice{ThresholdTokens: *lc.ThresholdTokens}
			if l.Input, err = price(family, m.ID, "long_context.input", lc.Input); err != nil {
				return nil, err
			}
			if l.CachedInput, err = price(family, m.ID, "long_context.cached_input", lc.CachedInput); err != nil {
				return nil, err
			}
			if l.Output, err = price(family, m.ID, "long_context.output", lc.Output); err != nil {
				return nil, err
			}
			if l.CacheWrite5m, err = optionalPrice(family, m.ID, "long_context.cache_write_5m", lc.CacheWrite5m); err != nil {
				return nil, err
			}
			if l.CacheWrite1h, err = optionalPrice(family, m.ID, "long_context.cache_write_1h", lc.CacheWrite1h); err != nil {
				return nil, err
			}
			e.LongContext = l
		}
		s.Models = append(s.Models, e)
	}
	return indexSection(s), nil
}

func price(family, model, field string, v *float64) (float64, error) {
	if v == nil {
		return 0, publicErr(family, model, field, "model "+model+" has no "+field+" price")
	}
	if math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 {
		return 0, publicErr(family, model, field, "the "+field+" price of model "+model+" is negative or not a number")
	}
	return *v, nil
}

// optionalPrice checks a price that may be absent (nil stays nil).
func optionalPrice(family, model, field string, v *float64) (*float64, error) {
	if v == nil {
		return nil, nil
	}
	p, err := price(family, model, field, v)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func lowerName(s string, limit int) bool {
	if s == "" || len(s) > limit {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func currencyCode(s string) bool {
	if len(s) != 3 {
		return false
	}
	for i := 0; i < 3; i++ {
		if s[i] < 'A' || s[i] > 'Z' {
			return false
		}
	}
	return true
}

func modelID(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c <= ' ' || c >= 0x7f {
			return false
		}
	}
	return true
}
