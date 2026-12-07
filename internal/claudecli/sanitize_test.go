// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The real samples in testdata/real are recordings of the CLI's stdout,
// made by the lead (UPSTREAM.md, "Recording samples again"). Before they
// are committed they go through sanitizeSample, which replaces everything
// that identifies a machine, a person, an account or a session with fixed
// placeholders and keeps the structure (field names, order, types, the
// answers' text). TestRealSamplesAreSanitized checks that every committed
// sample is a fixed point of it.

type sampleRule struct {
	re   *regexp.Regexp
	repl string
}

// sampleRules replace whole values (JSON text as written by the CLI; a
// backslash of a Windows path is "\\" there).
var sampleRules = []sampleRule{
	{regexp.MustCompile(`"(cwd|original_cwd)":"[^"]*"`), `"$1":"C:\\Users\\user\\AppData\\Roaming\\LectureFlow\\data\\claudecli\\cwd"`},
	{regexp.MustCompile(`"messaging_socket_path":"[^"]*"`), `"messaging_socket_path":"\\\\.\\pipe\\LOCAL\\cc-msg-00000000000000000000000000000000"`},
	{regexp.MustCompile(`"memory_paths":\{[^}]*\}`), `"memory_paths":{"auto":""}`},
	{regexp.MustCompile(`"plugins":\[[^\]]*\]`), `"plugins":[{"name":"example-plugin","path":"builtin","source":"example-plugin@builtin"}]`},
	{regexp.MustCompile(`"plugin":"[^"]*"`), `"plugin":"example-plugin"`},
	{regexp.MustCompile(`"agents":\[[^\]]*\]`), `"agents":["general-purpose","Explore","Plan"]`},
	{regexp.MustCompile(`"timestamp":"[^"]*"`), `"timestamp":"2026-01-01T00:00:00.000Z"`},
	{regexp.MustCompile(`"written_at":"[^"]*"`), `"written_at":"2026-01-01T00:00:00.000Z"`},
	{regexp.MustCompile(`"credential_expires_at":"[^"]*"`), `"credential_expires_at":"2026-02-01T00:00:00.000Z"`},
	{regexp.MustCompile(`"utilization":-?\d+(?:\.\d+)?`), `"utilization":0`},
	{regexp.MustCompile(`"signature":"[^"]+"`), `"signature":"c2lnbmF0dXJlLXBsYWNlaG9sZGVy"`},
}

// sampleIDs are replaced by numbered placeholders, numbered in the order of
// their first appearance in the file (so a sanitized file stays as it is).
var sampleIDs = []struct {
	re     *regexp.Regexp
	format string
}{
	{regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`), "00000000-0000-4000-8000-%012d"},
	{regexp.MustCompile(`\bmsg_[A-Za-z0-9]{10,}`), "msg_PLACEHOLDER%02d"},
	{regexp.MustCompile(`\breq_[A-Za-z0-9]{10,}`), "req_PLACEHOLDER%02d"},
	{regexp.MustCompile(`\btoolu_[A-Za-z0-9]{10,}`), "toolu_PLACEHOLDER%02d"},
}

// reResetsAt finds the Unix times of rate limit resets.
var reResetsAt = regexp.MustCompile(`"resetsAt":(\d+)`)

func sanitizeSample(in []byte) []byte {
	s := string(in)
	for _, r := range sampleRules {
		s = r.re.ReplaceAllString(s, r.repl)
	}
	for _, id := range sampleIDs {
		seen := map[string]string{}
		s = id.re.ReplaceAllStringFunc(s, func(m string) string {
			if v, ok := seen[m]; ok {
				return v
			}
			v := fmt.Sprintf(id.format, len(seen)+1)
			seen[m] = v
			return v
		})
	}
	// Reset times: placeholders in the order of first appearance, 500,000 s
	// apart (the windows' order is kept).
	times := map[string]string{}
	s = reResetsAt.ReplaceAllStringFunc(s, func(m string) string {
		v := reResetsAt.FindStringSubmatch(m)[1]
		if p, ok := times[v]; ok {
			return `"resetsAt":` + p
		}
		p := fmt.Sprint(1800000000 + 500000*len(times))
		times[v] = p
		return `"resetsAt":` + p
	})
	return []byte(s)
}

// identifying finds what must not be in a committed sample: a Windows or
// Unix home other than the placeholder user, account fields, a key.
var identifying = []*regexp.Regexp{
	regexp.MustCompile(`(?i)C:\\\\Users\\\\(?:[^u\\]|u[^s\\]|us[^e\\]|use[^r\\]|user[^\\])`),
	regexp.MustCompile(`/(?:Users|home)/(?:[^u/]|u[^s/]|us[^e/]|use[^r/]|user[^/])`),
	regexp.MustCompile(`"(?:email|orgId|orgName|organization_uuid|account_uuid)"`),
	regexp.MustCompile(`\bsk-ant-`),
	regexp.MustCompile(`scratchpad`),
}

func TestRealSamplesAreSanitized(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "real", "*.jsonl"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no real samples (err %v)", err)
	}
	fixtures, err := filepath.Glob(filepath.Join("testdata", "fixtures", "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(fixtures) == 0 {
		t.Fatal("no sanitized fixtures")
	}
	files = append(files, fixtures...)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if got := sanitizeSample(b); !bytes.Equal(got, b) {
			t.Errorf("%s is not sanitized: run the sample generator (UPSTREAM.md)", f)
		}
		for _, re := range identifying {
			if loc := re.FindIndex(b); loc != nil {
				t.Errorf("%s: identifying text at byte %d (%s)", f, loc[0], re)
			}
		}
		for i, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
			if !strings.HasPrefix(line, "{") {
				t.Errorf("%s line %d is not a JSON object", f, i+1)
			}
		}
	}
}

func TestSanitizeSampleReplacesIdentifiers(t *testing.T) {
	in := `{"type":"system","subtype":"init","cwd":"C:\\Users\\someone\\x","session_id":"0123abcd-0123-4abc-8def-0123456789ab",` +
		`"messaging_socket_path":"\\\\.\\pipe\\LOCAL\\cc-msg-abc","plugins":[{"name":"mine","path":"C:\\Users\\someone\\p"}],` +
		`"agents":["mine"],"uuid":"fedcba98-0123-4abc-8def-0123456789ab"}` + "\n" +
		`{"type":"assistant","message":{"id":"msg_01ABCDEFGHIJKLMN","content":[{"type":"thinking","signature":"QUJD"}]},` +
		`"request_id":"req_01ABCDEFGHIJKLMN","session_id":"0123abcd-0123-4abc-8def-0123456789ab","timestamp":"2030-05-05T01:02:03.000Z"}` + "\n" +
		`{"type":"rate_limit_event","rate_limit_info":{"resetsAt":1795486800,"unifiedWindows":{"a":{"resetsAt":1795626000,"utilization":0.73},"b":{"resetsAt":1795486800}}}}` + "\n" +
		`{"type":"result","written_at":"2030-05-05T01:02:03.000Z","credential_expires_at":"2030-06-06T01:02:03.000Z"}` + "\n"
	out := string(sanitizeSample([]byte(in)))
	for _, bad := range []string{"someone", "0123abcd", "fedcba98", "cc-msg-abc", "msg_01ABC", "req_01ABC", "QUJD", "2030-05-05", "2030-06-06", "1795486800", "1795626000", "0.73", `"mine"`} {
		if strings.Contains(out, bad) {
			t.Errorf("sanitized sample still holds %q:\n%s", bad, out)
		}
	}
	for _, want := range []string{
		`"session_id":"00000000-0000-4000-8000-000000000001"`, `"uuid":"00000000-0000-4000-8000-000000000002"`,
		`"resetsAt":1800000000,"unifiedWindows":{"a":{"resetsAt":1800500000,"utilization":0},"b":{"resetsAt":1800000000}}`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("sanitized sample lacks %s:\n%s", want, out)
		}
	}
	if again := string(sanitizeSample([]byte(out))); again != out {
		t.Errorf("sanitizing is not idempotent:\n%s\n%s", out, again)
	}
}
