// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Review of the settings trim (task/p4-trim): the "spent today / daily
// budget" line at the top of the providers section sums cost_today, which
// the back end sets only for API-key providers (internal/resources/
// subscription.go nulls it for sign-in types): an estimate of what the user
// pays. provider.sub.usage.equiv_note ("based on public API prices, not what
// you pay") belongs to the API-equivalent cost of a subscription only; next
// to the API-key estimate it says that real spending is not paid.
func TestReviewTrimBudgetSummaryEquivNote(t *testing.T) {
	src := readWeb(t, "view_settings.js")
	for _, line := range strings.Split(src, "\n") {
		if strings.Contains(line, "set-budget-summary") && strings.Contains(line, "provider.sub.usage.equiv_note") {
			t.Errorf("the spent-today / daily-budget summary appends the API-equivalent disclaimer to the API-key estimate:\n%s", strings.TrimSpace(line))
		}
	}
}

// The new empty state points at the preset button by name: the quoted name
// must be the button's own label in every language.
func TestReviewTrimEmptyTextNamesPresetButton(t *testing.T) {
	for _, locale := range []string{"zh-CN", "en", "zh-TW", "yue-Hant-HK", "ru", "hi"} {
		c := loadCatalog(t, filepath.Join(catalogDir, locale+".json"))
		label, _ := c["settings.provider.add_preset"].(string)
		text, _ := c["settings.provider.empty_text"].(string)
		if label == "" || !strings.Contains(text, label) {
			t.Errorf("%s: settings.provider.empty_text %q does not name the button %q", locale, text, label)
		}
	}
}

func TestReviewTrimBudgetSummaryMatchesGeneral(t *testing.T) {
	src := readWeb(t, "view_settings.js")
	for _, want := range []string{
		"function budgetCurrencies(g)",
		"const budgetAmount = (g, currency)",
		"const budgetSummary = budgetCurrencies(g).map",
		"const currencies = budgetCurrencies(g);",
		"value: budgetAmount(g, currency)",
		"t('settings.general.budget_summary', { spent: spendSummary, budget: budgetSummary })",
		"|| shells.general.querySelector('[data-fkey^=\"set:gen:budget:\"]')",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("view_settings.js lacks shared budget-summary rule %q", want)
		}
	}
	if strings.Contains(src, "`${currency} ${U.fmtMoney") {
		t.Error("budget summary prefixes fmtMoney with the currency code a second time")
	}
}

func TestReviewTrimHintsPrecedeControls(t *testing.T) {
	src := readWeb(t, "view_settings.js")
	start := strings.Index(src, "function formRow(label, control, hint, extra)")
	if start < 0 {
		t.Fatal("formRow not found")
	}
	row := src[start:]
	end := strings.Index(row, "\n  }")
	if end >= 0 {
		row = row[:end]
	}
	if hint, control := strings.Index(row, "set-row-hint"), strings.Index(row, "set-row-ctl"); hint < 0 || control < 0 || hint > control {
		t.Fatalf("formRow DOM does not put the hint before the control: %s", row)
	}
	css := readWeb(t, "style.css")
	for _, want := range []string{
		".set-row-label:has(.set-row-hint) .set-row-hint { grid-column: 1 / -1; grid-row: 2; }",
		".set-row:has(.set-row-hint) > .set-row-ctl { grid-column: 1 / -1; grid-row: 3; }",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("style.css lacks disclosure-before-control layout %q", want)
		}
	}
}

func TestReviewTrimFoldAndWarningRules(t *testing.T) {
	settings := readWeb(t, "view_settings.js")
	for _, want := range []string{
		"const warnings = [...new Set(cells.flatMap",
		"const usageNeedsAttention = (p, fold) => needsSignIn(p) || !!p.wait || !!fold?.querySelector('.tone-warn')",
		"if (usageNeedsAttention(p, box.parentNode)) box.parentNode.open = true;",
		"const roleAdvancedOpen = new Map();",
		"if (advancedNeedsAttention()) {",
		"roleAdvancedOpen.set(r.role, e.target.open);",
		"if (!advancedNondefault) rememberFold",
		"[...shell.children].filter((child) => child.matches?.('details[data-fold]')).forEach(openForNavigation)",
		"ancestors.reverse().forEach(openForNavigation)",
		"if (navigationToggle(e)) return;",
		"if (tocObserver) tocObserver.disconnect();",
	} {
		if !strings.Contains(settings, want) {
			t.Errorf("view_settings.js lacks fold/warning invariant %q", want)
		}
	}
	if strings.Contains(settings, "set-device-fold") || strings.Contains(settings, "foldOpen('asr.devices')") {
		t.Error("the transcription device list is still folded")
	}
	colab := readWeb(t, "settings_colab.js")
	for _, want := range []string{
		"let foldSessionOpen = false;",
		"if (e.target.open) foldSessionOpen = true;",
		"else if (foldForced || foldSessionOpen) e.target.open = true;",
		"foldForced = !!(saveError || view.held || (authed && view.settings.enabled));",
	} {
		if !strings.Contains(colab, want) {
			t.Errorf("settings_colab.js lacks session-open invariant %q", want)
		}
	}
}

func TestReviewTrimModelLabelUsesCapabilitiesEverywhere(t *testing.T) {
	util := readWeb(t, "util.js")
	for _, want := range []string{
		"export function modelLabel(m, providersOrTemperature = true)",
		"provider?.capabilities?.temperature !== false",
		"typeof provider.equiv_partial === 'boolean' || provider.plan_usage",
	} {
		if !strings.Contains(util, want) {
			t.Errorf("util.js lacks centralized temperature rule %q", want)
		}
	}
	for file, want := range map[string]string{
		"actions.js":   "U.modelLabel(m, providers)",
		"course_ux.js": "U.modelLabel(d.snapshot, modelProviders)",
		"pipeline.js":  "modelValue(st.model, (res && res.providers) || [])",
	} {
		if !strings.Contains(readWeb(t, file), want) {
			t.Errorf("%s does not use the centralized capability-aware label", file)
		}
	}
}

type trimLockManifest struct {
	KeyPattern   string            `json:"key_pattern"`
	ExcludedKeys []string          `json:"excluded_keys"`
	LineCount    int               `json:"line_count"`
	SHA256       map[string]string `json:"sha256"`
}

func TestReviewTrimLockedCatalogBytes(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "settings_trim_locked_i18n.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest trimLockManifest
	if err := json.Unmarshal(b, &manifest); err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(manifest.KeyPattern)
	excluded := make(map[string]bool, len(manifest.ExcludedKeys))
	for _, key := range manifest.ExcludedKeys {
		excluded[key] = true
	}
	for locale, want := range manifest.SHA256 {
		raw, err := os.ReadFile(filepath.Join(catalogDir, locale+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var locked []string
		for _, line := range strings.Split(string(raw), "\n") {
			if !strings.HasPrefix(line, "  \"") {
				continue
			}
			colon := strings.Index(line, ":")
			if colon < 3 {
				continue
			}
			key, err := strconv.Unquote(line[2:colon])
			if err == nil && re.MatchString(key) && !excluded[key] {
				locked = append(locked, line)
			}
		}
		if len(locked) != manifest.LineCount {
			t.Errorf("%s: %d locked keys, want %d", locale, len(locked), manifest.LineCount)
			continue
		}
		sum := sha256.Sum256([]byte(strings.Join(locked, "\n") + "\n"))
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Errorf("%s: locked-key bytes sha256 %s, want baseline %s", locale, got, want)
		}
	}
}

// SPEC-v2 P14.8.3: "由 AI 翻译并审校" beside every option except Simplified
// Chinese. On a narrow column the whole tag moves under the language name
// (the option wraps) instead of running out of the card or breaking inside a
// word; the browser layout itself is checked headless (review notes).
func TestReviewTrimLanguageTagBesideEachOption(t *testing.T) {
	src := readWeb(t, "view_settings.js")
	if !strings.Contains(src, "l.code !== 'zh-CN' && l.code !== PSEUDO ? h('span', { class: 'set-lang-ai' }, t('i18n.language.ai_tag')) : null,") {
		t.Error("the language options lose their AI-translation tag")
	}
	css := readWeb(t, "style.css")
	for _, want := range []string{
		"display: flex; flex-wrap: wrap; align-items: center; gap: 2px 8px; min-height: 32px; min-width: 0;",
		".set-lang-ai { margin-left: auto; flex: none; max-width: 100%; font-size: var(--fs-xs); color: var(--text-3); white-space: nowrap; }",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("style.css lacks the wrapping language tag rule %q", want)
		}
	}
}
