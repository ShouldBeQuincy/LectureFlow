// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

import (
	"regexp"
	"strings"
	"testing"
)

// oai-step5 (R114): OpenAI's "Continue with ChatGPT" button stays white
// with dark text on the light and the dark theme, at rest, under the
// pointer and while it waits with the keyboard focus. The rules of
// style.css and provider_sub.css (loaded in that order) that can reach the
// button are weighed as the cascade does (importance, specificity, order),
// so a later or stronger rule for .btn in the dark theme would be caught,
// not only a missing line.
func TestChatGPTButtonWhiteOnBothThemes(t *testing.T) {
	// (rules for .btn inside other parts of the page — .pv-actions .btn,
	// .page-actions > .btn … — set no colour and never hold this button)
	rules := append(btnCSSRules(readWeb(t, "style.css")), btnCSSRules(readWeb(t, "provider_sub.css"))...)
	for i := range rules {
		rules[i].order = i // provider_sub.css is loaded after style.css
	}
	btn := btnCSSEl{tag: "button", classes: map[string]bool{"btn": true, "btn-sm": true, "oai-continue": true}, attrs: map[string]string{"type": "button"}}
	busy := btnCSSEl{tag: "button", classes: btn.classes, attrs: map[string]string{"type": "button", "aria-disabled": "true"}}
	for _, dark := range []bool{false, true} {
		for _, c := range []struct {
			name  string
			el    btnCSSEl
			state map[string]bool
			bg    string
		}{
			{"at rest", btn, nil, "#ffffff"},
			{"hovered", btn, map[string]bool{"hover": true}, "#f2f3f5"},
			{"busy with the keyboard focus", busy, map[string]bool{"focus-visible": true}, "#ffffff"},
		} {
			theme := "light"
			if dark {
				theme = "dark"
			}
			bg, bgSel := btnCSSWinner(rules, c.el, c.state, dark, "background", "background-color")
			if bg != c.bg {
				t.Errorf("%s theme, %s: background %q (from %q), want %s", theme, c.name, bg, bgSel, c.bg)
			}
			col, colSel := btnCSSWinner(rules, c.el, c.state, dark, "color")
			if col != "#0d0d0d" {
				t.Errorf("%s theme, %s: color %q (from %q), want #0d0d0d", theme, c.name, col, colSel)
			}
		}
	}
	// the mark keeps its proportions (no stretching rule)
	for _, r := range rules {
		for _, sel := range r.selectors {
			if strings.Contains(sel, "oai-continue-mark") {
				for prop := range r.decls {
					if prop == "object-fit" || prop == "transform" {
						t.Errorf("%s sets %s on the ChatGPT mark", sel, prop)
					}
				}
			}
		}
	}
}

type btnCSSRule struct {
	media     string
	selectors []string
	decls     map[string]btnCSSDecl
	order     int
}

type btnCSSDecl struct {
	value     string
	important bool
}

type btnCSSEl struct {
	tag     string
	classes map[string]bool
	attrs   map[string]string
}

var btnCSSComment = regexp.MustCompile(`(?s)/\*.*?\*/`)

// btnCSSRules reads the rules of a style sheet: top level and inside @media
// (one level), each with its media condition.
func btnCSSRules(src string) []btnCSSRule {
	src = btnCSSComment.ReplaceAllString(src, "")
	var out []btnCSSRule
	var walk func(s, media string)
	walk = func(s, media string) {
		for {
			s = strings.TrimSpace(s)
			open := strings.Index(s, "{")
			if open < 0 {
				return
			}
			head := strings.TrimSpace(s[:open])
			depth, end := 0, -1
			for i := open; i < len(s); i++ {
				if s[i] == '{' {
					depth++
				} else if s[i] == '}' {
					depth--
					if depth == 0 {
						end = i
						break
					}
				}
			}
			if end < 0 {
				return
			}
			body := s[open+1 : end]
			s = s[end+1:]
			if strings.HasPrefix(head, "@media") {
				walk(body, strings.TrimSpace(strings.TrimPrefix(head, "@media")))
				continue
			}
			if strings.HasPrefix(head, "@") {
				continue // keyframes, font faces
			}
			r := btnCSSRule{media: media, decls: map[string]btnCSSDecl{}, order: len(out)}
			for _, sel := range strings.Split(head, ",") {
				r.selectors = append(r.selectors, strings.Join(strings.Fields(sel), " "))
			}
			for _, d := range strings.Split(body, ";") {
				k, v, ok := strings.Cut(d, ":")
				if !ok {
					continue
				}
				v = strings.TrimSpace(v)
				imp := strings.HasSuffix(v, "!important")
				v = strings.TrimSpace(strings.TrimSuffix(v, "!important"))
				r.decls[strings.TrimSpace(k)] = btnCSSDecl{value: strings.ToLower(v), important: imp}
			}
			out = append(out, r)
		}
	}
	walk(src, "")
	return out
}

// btnCSSMediaApplies: a dark color scheme only on the dark theme, a light one
// only on the light; any other condition (a width) is taken to apply.
func btnCSSMediaApplies(media string, dark bool) bool {
	switch {
	case strings.Contains(media, "prefers-color-scheme: dark"):
		return dark
	case strings.Contains(media, "prefers-color-scheme: light"):
		return !dark
	}
	return true
}

var btnCSSPart = regexp.MustCompile(`^(?:([a-z][a-z0-9-]*)|\.([\w-]+)|\[([\w-]+)(?:="([^"]*)")?\]|:not\(([^()]*)\)|::?([\w-]+)(\([^()]*\))?)`)

// btnCSSMatch: whether a compound selector (no combinator) matches el in
// state; its specificity [ids, classes, elements].
func btnCSSMatch(compound string, el btnCSSEl, state map[string]bool, root bool, dark bool) (bool, [3]int) {
	var spec [3]int
	s := compound
	for s != "" {
		m := btnCSSPart.FindStringSubmatchIndex(s)
		if m == nil {
			return false, spec
		}
		g := func(i int) string {
			if m[2*i] < 0 {
				return ""
			}
			return s[m[2*i]:m[2*i+1]]
		}
		switch {
		case g(1) != "":
			spec[2]++
			if root || g(1) != el.tag {
				return false, spec
			}
		case g(2) != "":
			spec[1]++
			if root || !el.classes[g(2)] {
				return false, spec
			}
		case g(3) != "":
			spec[1]++
			name, val := g(3), g(4)
			if root {
				theme := "light"
				if dark {
					theme = "dark"
				}
				if name != "data-theme" || (m[8] >= 0 && val != theme) {
					return false, spec
				}
			} else if v, ok := el.attrs[name]; !ok || (m[8] >= 0 && v != val) {
				return false, spec
			}
		case g(5) != "" || strings.HasPrefix(s, ":not("):
			inner := g(5)
			ok, sp := btnCSSMatch(inner, el, state, root, dark)
			spec[0] += sp[0]
			spec[1] += sp[1]
			spec[2] += sp[2]
			// :not(:disabled) holds for an enabled button; :not([data-theme="light"]) on the dark theme
			if inner == ":disabled" {
				ok = false
			}
			if ok {
				return false, spec
			}
		case g(6) != "":
			name := g(6)
			if strings.HasPrefix(s[m[0]:], "::") {
				return false, spec // a pseudo-element: not the button itself
			}
			spec[1]++
			switch name {
			case "root":
				if !root {
					return false, spec
				}
			case "hover", "focus-visible", "active", "focus":
				if root || !state[name] && !(name == "focus" && state["focus-visible"]) {
					return false, spec
				}
			case "disabled", "checked":
				return false, spec
			default:
				return false, spec
			}
		}
		s = s[m[1]:]
	}
	return true, spec
}

// btnCSSWinner: the value of props the cascade gives el (importance, then
// specificity, then order), and the selector it comes from.
func btnCSSWinner(rules []btnCSSRule, el btnCSSEl, state map[string]bool, dark bool, props ...string) (string, string) {
	best, bestSel := "", ""
	bestKey := [5]int{-1}
	for _, r := range rules {
		if !btnCSSMediaApplies(r.media, dark) {
			continue
		}
		for _, sel := range r.selectors {
			parts := strings.Split(sel, " ")
			target := parts[len(parts)-1]
			var spec [3]int
			ok := true
			// ancestors: only :root with the theme
			for _, a := range parts[:len(parts)-1] {
				m, sp := btnCSSMatch(a, el, state, true, dark)
				if !m {
					ok = false
					break
				}
				for i := range spec {
					spec[i] += sp[i]
				}
			}
			if !ok {
				continue
			}
			m, sp := btnCSSMatch(target, el, state, false, dark)
			if !m {
				continue
			}
			for i := range spec {
				spec[i] += sp[i]
			}
			for _, p := range props {
				d, has := r.decls[p]
				if !has {
					continue
				}
				imp := 0
				if d.important {
					imp = 1
				}
				key := [5]int{imp, spec[0], spec[1], spec[2], r.order}
				if btnCSSKeyLess(bestKey, key) {
					bestKey, best, bestSel = key, d.value, sel
				}
			}
		}
	}
	return best, bestSel
}

func btnCSSKeyLess(a, b [5]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return true // the later rule of equal weight wins
}
