// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexusage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"lectureflow/internal/model"
)

// Usage reads the account's usage (GET /wham/usage; codex-subscription-
// protocol 5.1) as model.PlanUsage. It relays what the service says and
// computes nothing:
//
//	plan_type                               Plan (a lower-case identifier; else "")
//	rate_limit.primary_window               Windows["primary"]
//	rate_limit.secondary_window             Windows["secondary"]
//	additional_rate_limits[i]               Windows[metered_feature] (its primary window) and
//	                                        Windows[metered_feature + ".secondary"]; Label = limit_name
//	  window.used_percent                   UsedPercent
//	  window.limit_window_seconds           WindowSeconds
//	  window.reset_at (Unix seconds)        ResetsAt
//	credits.has_credits / unlimited / balance  Credits
//
// A field that is absent, null or of another type stays empty (a nil
// pointer, WindowSeconds 0 = unknown, no Credits without a has_credits
// boolean) — never 0 for a value that was not given. ResetsAt is never
// computed from reset_after_seconds. A window object that is absent or null
// is no window; one with none of the three fields is no window either.
// Overage is always "" (OverageUnknown: whether the account spends paid
// overage is not known yet). Available is true, Passive false, ManageURL is
// ManageURL and FetchedAt the time of the answer.
//
// The request carries Authorization, the account id and the User-Agent —
// not the x-openai-codex-luna-reserve header (LectureFlow reads usage
// passively and never switches models by itself).
func (c *Client) Usage(ctx context.Context) (model.PlanUsage, error) {
	start := time.Now()
	r := request{op: OpUsage, method: http.MethodGet, url: usageURL, limit: maxUsageBody, timeout: usageTimeout}
	rp, err := c.do(ctx, r)
	if err != nil {
		return model.PlanUsage{}, err
	}
	u, err := parseUsage(rp.body, c.now())
	if err != nil {
		// Any 2xx whose body is not the usage (a 204 without one included).
		return model.PlanUsage{}, c.badAnswer(r, rp, err, start)
	}
	return u, nil
}

// maxAdditionalLimits bounds the additional limits read.
const maxAdditionalLimits = 16

// parseUsage maps a /wham/usage answer (see Usage). An answer that is not a
// JSON object is an error naming the problem, never the data.
func parseUsage(b []byte, now time.Time) (model.PlanUsage, error) {
	var top struct {
		PlanType   json.RawMessage `json:"plan_type"`
		RateLimit  json.RawMessage `json:"rate_limit"`
		Credits    json.RawMessage `json:"credits"`
		Additional json.RawMessage `json:"additional_rate_limits"`
	}
	if !object(b, &top) {
		return model.PlanUsage{}, errors.New("the usage is not a JSON object")
	}
	u := model.PlanUsage{Available: true, Plan: lowerIdent(rawString(top.PlanType), 64), ManageURL: ManageURL,
		FetchedAt: now, Overage: model.OverageUnknown}
	u.Windows = append(u.Windows, rateLimitWindows(top.RateLimit, "primary", "secondary", "")...)
	var items []json.RawMessage
	if isArray(top.Additional) && json.Unmarshal(top.Additional, &items) == nil {
		seen := map[string]bool{"primary": true, "secondary": true}
		n := 0
		for _, it := range items {
			if n == maxAdditionalLimits {
				break
			}
			var a struct {
				Name      json.RawMessage `json:"limit_name"`
				Feature   json.RawMessage `json:"metered_feature"`
				RateLimit json.RawMessage `json:"rate_limit"`
			}
			if !object(it, &a) {
				continue
			}
			id := lowerIdent(rawString(a.Feature), 64)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			n++
			u.Windows = append(u.Windows, rateLimitWindows(a.RateLimit, id, id+".secondary", cleanText(rawString(a.Name), 100))...)
		}
	}
	u.Credits = credits(top.Credits)
	return u, nil
}

// rateLimitWindows reads a rate limit object's two windows under the ids
// given, with label.
func rateLimitWindows(raw json.RawMessage, primaryID, secondaryID, label string) []model.PlanWindow {
	var rl struct {
		Primary   json.RawMessage `json:"primary_window"`
		Secondary json.RawMessage `json:"secondary_window"`
	}
	if !object(raw, &rl) {
		return nil
	}
	var out []model.PlanWindow
	if w, ok := window(rl.Primary, primaryID, label); ok {
		out = append(out, w)
	}
	if w, ok := window(rl.Secondary, secondaryID, label); ok {
		out = append(out, w)
	}
	return out
}

// window reads one window object; ok is false when it is absent, null, not
// an object, or has none of its three fields.
func window(raw json.RawMessage, id, label string) (model.PlanWindow, bool) {
	var w struct {
		Used    json.RawMessage `json:"used_percent"`
		Seconds json.RawMessage `json:"limit_window_seconds"`
		ResetAt json.RawMessage `json:"reset_at"`
	}
	if !object(raw, &w) {
		return model.PlanWindow{}, false
	}
	pw := model.PlanWindow{ID: id, Label: label}
	given := false
	if f, ok := percent(w.Used); ok {
		pw.UsedPercent, given = &f, true
	}
	if n, ok := wholeNumber(w.Seconds); ok && n > 0 && n <= maxWindowSeconds {
		pw.WindowSeconds, given = n, true
	}
	if t, ok := unixTime(w.ResetAt); ok {
		pw.ResetsAt, given = &t, true
	}
	return pw, given
}

// credits reads the credits object; nil without a has_credits boolean.
func credits(raw json.RawMessage) *model.PlanCredits {
	var c struct {
		Has       json.RawMessage `json:"has_credits"`
		Unlimited json.RawMessage `json:"unlimited"`
		Balance   json.RawMessage `json:"balance"`
	}
	if !object(raw, &c) {
		return nil
	}
	has, ok := boolean(c.Has)
	if !ok {
		return nil
	}
	pc := &model.PlanCredits{HasCredits: has}
	pc.Unlimited, _ = boolean(c.Unlimited)
	pc.Balance = balance(c.Balance)
	return pc
}

// ---------- lenient JSON ----------

// object decodes raw into v when raw is a JSON object.
func object(raw []byte, v any) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && raw[0] == '{' && json.Unmarshal(raw, v) == nil
}

func isArray(raw []byte) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && raw[0] == '['
}

// rawString is raw as a string; "" when it is not one.
func rawString(raw json.RawMessage) string {
	var s string
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// number reads a finite JSON number; absent, null and other types are none.
func number(raw json.RawMessage) (float64, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || !(raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9') {
		return 0, false
	}
	f, err := strconv.ParseFloat(string(raw), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// Generous bounds of the values relayed: past them a value is taken as not
// given (a broken or hostile answer), never cut to the bound.
const (
	// maxPercent: a used percentage above 100 is kept (it is what the
	// service said; a limit can be overrun), but not above ten times that.
	maxPercent = 1000
	// maxWindowSeconds: ten years; real windows are hours, a week, a month.
	maxWindowSeconds = 10 * 366 * 24 * 3600
	// maxBalance: a credit balance of more than 10^12 (in whatever unit) is
	// not one.
	maxBalance = 1e12
)

// plainDecimal is a number as a header gives it: digits, an optional
// fraction; no sign, exponent, hex form, Inf or NaN.
var plainDecimal = regexp.MustCompile(`^[0-9]{1,15}(\.[0-9]{1,15})?$`)

// percent reads a used percentage: a finite number from 0 to maxPercent
// (above 100 is kept: it is what the service said).
func percent(raw json.RawMessage) (float64, bool) {
	f, ok := number(raw)
	if !ok || f < 0 || f > maxPercent {
		return 0, false
	}
	return f, true
}

// wholeNumber reads a non-negative integer (2.0 counts, 2.5 does not).
func wholeNumber(raw json.RawMessage) (int64, bool) {
	f, ok := number(raw)
	if !ok || f < 0 || f != math.Trunc(f) || f > math.MaxInt32*float64(1<<20) {
		return 0, false
	}
	return int64(f), true
}

// maxUnix: a time past this (year 9999) is not one.
const maxUnix = 253402300799

// unixTime reads Unix seconds; 0 and negative are no time.
func unixTime(raw json.RawMessage) (time.Time, bool) {
	n, ok := wholeNumber(raw)
	if !ok || n <= 0 || n > maxUnix {
		return time.Time{}, false
	}
	return time.Unix(n, 0).UTC(), true
}

// boolean reads a JSON boolean.
func boolean(raw json.RawMessage) (bool, bool) {
	switch string(bytes.TrimSpace(raw)) {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

// balance reads the credit balance as the service formats it (a string; a
// number is printed as sent); "" when it is neither (balanceText).
func balance(raw json.RawMessage) string {
	s := rawString(raw)
	if s == "" {
		if f, ok := number(raw); ok && math.Abs(f) <= maxBalance {
			s = string(bytes.TrimSpace(raw))
		}
	}
	return balanceText(s)
}

// balanceText keeps a balance as the service wrote it when it is plain
// text of at most 64 bytes; a plain decimal (an optional "-" first) must be
// within maxBalance, and any other form of a number (an exponent, a hex
// form, Inf, NaN) is not kept. "" = not given.
func balanceText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 64 || !validHeaderValue(s) {
		return ""
	}
	if plainDecimal.MatchString(strings.TrimPrefix(s, "-")) {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.Abs(f) > maxBalance {
			return ""
		}
		return s
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		return "" // a number in another form (exponent, hex, Inf, NaN, out of range)
	}
	if l := strings.ToLower(strings.TrimLeft(s, "+-")); strings.HasPrefix(l, "0x") {
		return "" // a hex number ParseFloat does not take without an exponent
	}
	return s
}

// lowerIdent keeps s when it is 1..limit bytes of lower-case ASCII letters,
// digits, "_", "-" and "."; else "".
func lowerIdent(s string, limit int) string {
	if s == "" || len(s) > limit {
		return ""
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return ""
		}
	}
	return s
}

// cleanText drops control and format characters and cuts s at limit runes;
// invalid UTF-8 gives "".
func cleanText(s string, limit int) string {
	if !utf8.ValidString(s) {
		return ""
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if n == limit {
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

// errorCode reads the error code of an error answer ({"error": {"code" |
// "type"}}, {"error": "<code>"}, {"code": …}, {"detail": {"code"}}),
// cleaned: a lower-case identifier of at most 64 bytes, else "other"; ""
// when there is none.
func errorCode(b []byte) string {
	var top struct {
		Error  json.RawMessage `json:"error"`
		Detail json.RawMessage `json:"detail"`
		Code   json.RawMessage `json:"code"`
	}
	if !object(b, &top) {
		return ""
	}
	var e struct {
		Code json.RawMessage `json:"code"`
		Type json.RawMessage `json:"type"`
	}
	code := ""
	if object(top.Error, &e) || object(top.Detail, &e) {
		code = rawString(e.Code)
		if code == "" {
			code = rawString(e.Type)
		}
	}
	if code == "" {
		code = rawString(top.Code)
	}
	if code == "" {
		return ""
	}
	if c := lowerIdent(code, 64); c != "" {
		return c
	}
	return "other"
}

// sortCredits orders credits by expiry, the soonest first; those that do
// not expire last; otherwise as the service listed them.
func sortCredits(cs []ResetCredit) {
	sort.SliceStable(cs, func(i, j int) bool {
		a, b := cs[i].ExpiresAt, cs[j].ExpiresAt
		switch {
		case a == nil:
			return false
		case b == nil:
			return true
		}
		return a.Before(*b)
	})
}
