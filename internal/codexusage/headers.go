// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexusage

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"lectureflow/internal/model"
)

// FromHeaders reads the usage limits an answer of the Codex-compatible
// responses endpoint reports in its headers (codex-subscription-protocol
// 2.8) as a passive model.PlanUsage (Passive: true; nothing was asked for
// it). ok is false when the headers report no window and no credits.
//
//	x-codex-primary-used-percent / -window-minutes / -reset-at    Windows["primary"]
//	x-codex-secondary-used-percent / -window-minutes / -reset-at  Windows["secondary"]
//	x-codex-limit-name                                            their Label
//	x-codex-<name>-primary-… / -secondary-… / -limit-name         Windows["codex_<name>"] and
//	                                                              Windows["codex_<name>.secondary"]
//	                                                              (the limit id: the prefix without
//	                                                              "x-", "-" as "_")
//	x-codex-credits-has-credits / -unlimited / -balance           Credits
//
// A window counts only when its used percent is there and is not 0, or its
// length or reset time is there (the open-source client's rule); its
// values are only the ones the headers give (WindowSeconds = minutes × 60;
// ResetsAt from Unix seconds), nothing is filled in. Credits need a
// has-credits value of true, false, 1 or 0. Only families whose prefix is
// x-codex are read: the main one, then at most maxHeaderFamilies - 1 others
// by name. Plan is "" (the
// headers do not name it), Overage "" (not known yet).
func FromHeaders(h http.Header, now time.Time) (model.PlanUsage, bool) {
	type fam struct {
		used, minutes, reset [2]string // [primary, secondary]; "" = absent
		name                 string
	}
	fams := map[string]*fam{}
	for k, v := range h {
		if len(v) == 0 {
			continue
		}
		key := strings.ToLower(k)
		for _, s := range headerSuffixes {
			prefix, ok := strings.CutSuffix(key, s.suffix)
			if !ok || !codexPrefix(prefix) {
				continue
			}
			f := fams[prefix]
			if f == nil {
				f = &fam{}
				fams[prefix] = f
			}
			val := strings.TrimSpace(v[0])
			switch s.field {
			case "used":
				f.used[s.which] = val
			case "minutes":
				f.minutes[s.which] = val
			case "reset":
				f.reset[s.which] = val
			case "name":
				f.name = cleanText(val, 100)
			}
			break
		}
	}
	u := model.PlanUsage{Available: true, Passive: true, ManageURL: ManageURL, FetchedAt: now, Overage: model.OverageUnknown}
	// The main family first, whatever else came; then the others by name,
	// cut at maxHeaderFamilies (never at the map's random order).
	prefixes := make([]string, 0, len(fams))
	for p := range fams {
		if p != "x-codex" {
			prefixes = append(prefixes, p)
		}
	}
	sort.Strings(prefixes)
	if _, ok := fams["x-codex"]; ok {
		prefixes = append([]string{"x-codex"}, prefixes...)
	}
	if len(prefixes) > maxHeaderFamilies {
		prefixes = prefixes[:maxHeaderFamilies]
	}
	for _, p := range prefixes {
		f := fams[p]
		ids := [2]string{"primary", "secondary"}
		if p != "x-codex" {
			id := strings.ReplaceAll(strings.TrimPrefix(p, "x-"), "-", "_")
			ids = [2]string{id, id + ".secondary"}
		}
		for i := 0; i < 2; i++ {
			if w, ok := headerWindow(ids[i], f.name, f.used[i], f.minutes[i], f.reset[i]); ok {
				u.Windows = append(u.Windows, w)
			}
		}
	}
	if has, ok := headerBool(h.Get("X-Codex-Credits-Has-Credits")); ok {
		c := &model.PlanCredits{HasCredits: has}
		unlimited, present := headerBool(h.Get("X-Codex-Credits-Unlimited"))
		c.Unlimited, c.UnlimitedOmitted = unlimited, !present
		c.Balance = balanceText(h.Get("X-Codex-Credits-Balance"))
		u.Credits = c
	}
	if len(u.Windows) == 0 && u.Credits == nil {
		return model.PlanUsage{}, false
	}
	return u, true
}

// maxHeaderFamilies bounds the limit families read from one answer.
const maxHeaderFamilies = 16

// headerSuffixes are the window headers of a family: prefix + suffix.
var headerSuffixes = []struct {
	suffix string
	field  string
	which  int
}{
	{"-primary-used-percent", "used", 0}, {"-primary-window-minutes", "minutes", 0}, {"-primary-reset-at", "reset", 0},
	{"-secondary-used-percent", "used", 1}, {"-secondary-window-minutes", "minutes", 1}, {"-secondary-reset-at", "reset", 1},
	{"-limit-name", "name", 0},
}

// codexPrefix: "x-codex", or "x-codex-" and a name of lower-case letters,
// digits and "-" (at most 64 bytes in all), not one of the other x-codex-*
// headers' words.
func codexPrefix(p string) bool {
	if p == "x-codex" {
		return true
	}
	name, ok := strings.CutPrefix(p, "x-codex-")
	if !ok || name == "" || len(p) > 64 || name == "credits" || strings.HasPrefix(name, "-") || strings.HasSuffix(name, "-") {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// headerWindow builds one window from its header values ("" = absent).
// The percentage must be a plain decimal (no sign, exponent, hex form, Inf
// or NaN) of at most maxPercent; a length or reset time out of range is
// none.
func headerWindow(id, label, used, minutes, reset string) (model.PlanWindow, bool) {
	w := model.PlanWindow{ID: id, Label: label}
	if plainDecimal.MatchString(used) {
		if pct, err := strconv.ParseFloat(used, 64); err == nil && pct <= maxPercent {
			w.UsedPercent = &pct
		}
	}
	if m, err := strconv.ParseInt(minutes, 10, 64); err == nil && m > 0 && m <= maxWindowSeconds/60 {
		w.WindowSeconds = m * 60
	}
	if s, err := strconv.ParseInt(reset, 10, 64); err == nil && s > 0 && s <= maxUnix {
		t := time.Unix(s, 0).UTC()
		w.ResetsAt = &t
	}
	if (w.UsedPercent == nil || *w.UsedPercent == 0) && w.WindowSeconds == 0 && w.ResetsAt == nil {
		return model.PlanWindow{}, false
	}
	return w, true
}

// headerBool reads true / false / 1 / 0 (any case).
func headerBool(s string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "1":
		return true, true
	case "false", "0":
		return false, true
	}
	return false, false
}
