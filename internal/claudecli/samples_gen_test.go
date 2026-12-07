// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

//go:build claudecli_samples

package claudecli

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGenerateRealSamples writes sanitized copies of recorded CLI streams
// into testdata/real (UPSTREAM.md, "Recording samples again"). It runs no
// CLI; it only reads the recordings named in the file LFCLAUDE_SAMPLE_PAIRS,
// one per line: "<name in testdata/real>\t<path of the recording>".
//
//	go test -tags claudecli_samples -run TestGenerateRealSamples -count=1 ./internal/claudecli/
func TestGenerateRealSamples(t *testing.T) {
	list := os.Getenv("LFCLAUDE_SAMPLE_PAIRS")
	if list == "" {
		t.Fatal("LFCLAUDE_SAMPLE_PAIRS names no file")
	}
	f, err := os.Open(list)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.MkdirAll(filepath.Join("testdata", "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, src, ok := strings.Cut(line, "\t")
		if !ok || filepath.Base(name) != name || !strings.HasSuffix(name, ".jsonl") {
			t.Fatalf("bad line %q", line)
		}
		b, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		// A recording saved through PowerShell carries a BOM and CRLF line
		// ends; the CLI writes neither.
		b = []byte(strings.ReplaceAll(strings.TrimPrefix(string(b), "\xef\xbb\xbf"), "\r\n", "\n"))
		if err := os.WriteFile(filepath.Join("testdata", "real", name), sanitizeSample(b), 0o644); err != nil {
			t.Fatal(err)
		}
		n++
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %d sample(s)", n)
}
