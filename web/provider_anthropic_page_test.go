// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package web

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaudeCLINoticeNormalClick(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for the first-notice click checks")
	}
	if out, err := runNode(t, node, "claude_notice_click_test.mjs"); err != nil {
		t.Fatalf("first-notice click: %v\n%s", err, out)
	}
}

// ccli-step4: the settings page with Claude Code CLI providers
// (testdata/provider_anthropic_page_test.mjs), and the wiring it relies on.
func TestClaudeCLISettingsPage(t *testing.T) {
	for file, wants := range map[string][]string{
		"view_settings.js": {
			"from './provider_anthropic.js';",
			"const anthropic = anthropicFamily({ isNew, types: ptypes });",
			"const cliFields = cliProviderFields({ isNew, submit, overageField });",
			"cliFields.sync(capsOfType(type));",
			"if (isNew) cliFields.created(body.type);",
			"const cat = settingsCatalog(prov);",
			"cliRoleHelp(caps, r.role, cliHelpOpen)",
		},
		"provider_anthropic.js": {
			"registerTypeOption('claude_cli',",
			"registerAuthBlock('cli_login', cliAuthBlock);",
			"`/api/providers/${encodeURIComponent(p.id)}/cli/recheck`",
			"typeof window.lectureflow?.pickFiles === 'function'",
		},
		"index.html": {`<link rel="stylesheet" href="provider_anthropic.css">`},
	} {
		src := readWeb(t, file)
		for _, want := range wants {
			if !strings.Contains(src, want) {
				t.Errorf("%s lacks %q", file, want)
			}
		}
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for the Claude CLI settings page checks")
	}
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	url := "file:///" + strings.TrimPrefix(filepath.ToSlash(dir), "/") + "/"
	for _, scenario := range []string{"settings-and-create", "discard-unconfirmed-draft"} {
		t.Run(scenario, func(t *testing.T) {
			out, err := runNode(t, node, "provider_anthropic_page_test.mjs", url, scenario)
			if err != nil || !strings.Contains(string(out), "claude cli settings page checks: ok") {
				t.Fatalf("provider_anthropic_page_test.mjs: %v\n%s", err, out)
			}
		})
	}
}
