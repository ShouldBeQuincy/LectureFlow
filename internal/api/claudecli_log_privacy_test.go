// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestCLIServiceAndDiagnosticLogPrivacy(t *testing.T) {
	// Build the diagnostics text filter with no machine or account data.
	// The server's redactor constructor also collects configured secrets.
	savedDomains := localSystemDomains
	localSystemDomains = func() []string { return nil }
	t.Cleanup(func() { localSystemDomains = savedDomains })
	filter := &redactor{accounts: newAccountRedactor(nil, nil)}
	exportText := func(line string) string {
		return string(filter.applyAs([]byte(line), diagFileIsJSON("logs/server.log")))
	}

	t.Run("path refusal", func(t *testing.T) {
		const path = "/lf-fixture/offline-tools/claude.exe"
		warnings := logCapture(t)
		s := &Server{desktop: &DesktopOptions{}}
		// A file URI is refused lexically. No file grant or file access.
		err := s.claudeCLIPathCheck(t.Context(), "file://"+path)
		checkCLIValidationError(t, err, http.StatusBadRequest, CodeClaudeCLIPathInvalid)
		for _, sink := range []struct{ name, line string }{{"service", warnings.String()}, {"diagnostics", exportText(warnings.String())}} {
			if !strings.Contains(sink.line, "refused the chosen CLI path") {
				t.Errorf("%s lost the refusal event", sink.name)
			}
			if strings.Contains(sink.line, path) {
				t.Errorf("%s contains the complete synthetic path", sink.name)
			}
		}
	})

	t.Run("service warning has a fixed reason", func(t *testing.T) {
		const body = "LF_FIXTURE_STDERR_BODY"
		const install = "C:/lf-fixture/offline-tools/claude.exe"
		warnings := logCapture(t)
		now := time.Unix(100, 0)
		picked := abs("lf-fixture", "picked", "claude.exe")
		s := &Server{desktop: &DesktopOptions{Token: testToken}, grants: testGrants(&now),
			evalSymlinks: func(string) (string, error) { return "", errors.New("stderr: " + body + " " + install) },
		}
		registerCLIPick(t, s, picked)
		checkCLIValidationError(t, s.claudeCLIPathCheck(t.Context(), picked), http.StatusBadRequest, CodeClaudeCLIPathInvalid)
		for _, line := range []string{warnings.String(), exportText(warnings.String())} {
			if !strings.Contains(line, "refused the chosen CLI path") || !strings.Contains(line, "why=") {
				t.Error("lost the refusal metadata")
			}
			for _, marker := range []string{body, install, picked} {
				if strings.Contains(line, marker) {
					t.Error("a synthetic private input reached the warning")
				}
			}
		}
	})

	t.Run("old refusal format in diagnostics", func(t *testing.T) {
		const marker = "LF_FIXTURE_FULL_PICK"
		var warning bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&warning, nil))
		logger.Warn("claude cli settings: refused the chosen CLI path", "path", "/fixture/"+marker, "why", "resolve /fixture/"+marker)
		logger.Info("unrelated diagnostic", "status", "available")
		text := exportText(warning.String())
		if strings.Contains(text, marker) || !strings.Contains(text, "refused the chosen CLI path") || !strings.Contains(text, "status=available") {
			t.Error("diagnostics did not isolate the old path attributes from other event metadata")
		}
	})

	t.Run("stderr in a service warning", func(t *testing.T) {
		const body = "LF_FIXTURE_STDERR_BODY"
		const installPath = "C:/lf-fixture/offline-tools/claude.exe"
		const markedValue = "LF_FIXTURE_FIELD_VALUE"
		const homePath = "C:/Users/lf-fixture-person/tools/claude.exe"
		var warning bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&warning, nil))
		logger.Warn("llm attempt failed", "provider", `fixture "one" error=label`, "result", "cli_crashed", "error",
			"the CLI exited without a result; stderr: "+body+" "+installPath+" token="+markedValue+" "+homePath)
		logger.Warn("llm call failed", "call", "fixture-final", "error", `Claude Code CLI: stderr: quoted "`+body+"\"\n"+installPath)
		logger.Warn("llm attempt failed", "result", "http_error", "error", "known unrelated diagnostic")
		logger.Info("another event", "note", "stderr: unrelated metadata")
		line := exportText(warning.String())
		if !strings.Contains(line, "call=fixture-final") || !strings.Contains(line, "known unrelated diagnostic") || !strings.Contains(line, "stderr: unrelated metadata") {
			t.Error("unrelated diagnostics or final event metadata were removed")
		}
		t.Run("recognized patterns and metadata", func(t *testing.T) {
			if !strings.Contains(line, "llm attempt failed") || !strings.Contains(line, "result=cli_crashed") {
				t.Error("diagnostic event metadata is missing")
			}
			if strings.Contains(line, markedValue) || strings.Contains(line, homePath) {
				t.Error("a recognized field value or home path survived diagnostic redaction")
			}
		})
		if strings.Contains(line, body) {
			t.Error("diagnostic text contains the synthetic stderr body")
		}
		if strings.Contains(line, installPath) {
			t.Error("diagnostic text contains the complete synthetic install path")
		}
	})
}
