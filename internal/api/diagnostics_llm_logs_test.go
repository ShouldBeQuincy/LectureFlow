// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// V11 selects service logs for diagnostics and leaves job debug logs local.
func TestDiagnosticsOmitsLocalLLMLogs(t *testing.T) {
	const serviceMarker = "service-format-sample"
	const jobMarker = "job-format-sample"
	s := &Server{dataDir: t.TempDir()}
	logs := filepath.Join(s.dataDir, "logs")
	if err := os.MkdirAll(filepath.Join(logs, "llm"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logs, "service.log"), []byte(serviceMarker), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logs, "llm", "nojob.jsonl"), []byte(jobMarker), 0o600); err != nil {
		t.Fatal(err)
	}
	var sawService bool
	err := s.diagLogs(func(name string, data []byte) error {
		if name == "logs/service.log" && string(data) == serviceMarker {
			sawService = true
		}
		if strings.HasPrefix(name, "logs/llm/") || bytes.Contains(data, []byte(jobMarker)) {
			t.Error("the diagnostic selection included the local LLM log")
		}
		return nil
	})
	if err != nil || !sawService {
		t.Fatal("the diagnostic selection did not deliver the service log")
	}
}
