// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

import (
	"strings"
	"testing"
)

// The third settings-trim review exercises the rendered views and their
// controls in testdata/settings_trim_behavior_test.mjs. In particular, these
// checks fail when an automatic-open condition, navigation opening, summary
// value or unsaved/error marker is removed while the source still contains
// the old implementation words.
func TestSettingsTrimBehavior(t *testing.T) {
	runR9Views(t, "settings_trim_behavior_test.mjs", "settings trim behavior checks: ok")
}

// R13/R14 are geometry contracts and therefore also have a real-browser
// check in testdata/settings_trim_layout_browser.mjs (kept out of go test).
// These assertions keep the essential CSS and runtime offset wiring from
// disappearing in environments where a browser is unavailable.
func TestSettingsTrimLayoutContracts(t *testing.T) {
	style := readWeb(t, "style.css")
	for _, want := range []string{
		".set-card { scroll-margin-top: var(--set-toc-offset, 64px);",
		"el.style.setProperty('--set-toc-offset', `${Math.ceil(toc.getBoundingClientRect().height + 24)}px`);",
		"const tocObserver = typeof ResizeObserver !== 'undefined' ? new ResizeObserver(tocOffset) : null;",
	} {
		src := style
		if strings.Contains(want, "tocOffset") || strings.Contains(want, "tocObserver") || strings.Contains(want, "el.style") {
			src = readWeb(t, "view_settings.js")
		}
		if !strings.Contains(src, want) {
			t.Errorf("settings layout lacks %q", want)
		}
	}

	provider := readWeb(t, "provider_sub.css")
	narrow := strings.Join(mediaBody(t, provider, "(max-width: 420px)"), "\n")
	for _, want := range []string{
		".pv-sub-usage { display: grid; grid-template-columns: minmax(0, 1fr); }",
		".pv-sub-usage .pu-cell { grid-template-columns: minmax(0, 1fr); }",
		".pv-sub-usage .pu-v { justify-self: start; justify-content: flex-start; text-align: left; }",
		".pv-sub .btn { max-width: 100%; height: auto; min-height: 28px; white-space: normal; overflow-wrap: anywhere; }",
	} {
		if !strings.Contains(narrow, want) {
			t.Errorf("narrow subscription layout lacks %q", want)
		}
	}
}
