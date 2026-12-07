// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Tests of the trademark exception (trademarks.go): logos of other
// companies under web/vendor. Offline fixtures only.

const testLogo = "<svg xmlns=\"http://www.w3.org/2000/svg\" viewBox=\"0 0 24 24\">\r\n<path d=\"M0 0h24v24H0z\"/>\r\n</svg>\r\n"

const marksReason = "Logos of other companies, trademarks of their owners; not software and not licensed."

// rawSum is the sha256 of a fixture file byte for byte (no CRLF folding).
func (r *repo) rawSum(rel string) string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.root, filepath.FromSlash(rel)))
	if err != nil {
		r.t.Fatal(err)
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// marksRepo writes web/vendor/marks with one logo and its notes, a licensed
// library next to it, the allowlist entry and a valid trademarks.json.
func marksRepo(t *testing.T) (*repo, MarkEntry, OwnFile) {
	r := newRepo(t)
	r.write("web/vendor/marks/acme/logo.svg", testLogo)
	r.write("web/vendor/marks/SOURCES.md", "Where the logos came from.\n")
	r.write("web/vendor/lib-a/LICENSE", fixture(t, "mit.txt"))
	r.write("web/vendor/lib-a/README.md", "# lib-a\n\n- **Version**: 1.4.2\n- [lib-a](https://github.com/example/lib-a)\n")
	r.writeJSON(allowlistFile, map[string]any{"entries": []AllowEntry{{Kind: KindVendor, Name: "marks", Scope: ScopeTrademark, Reason: marksReason}}})
	m := MarkEntry{
		Path: "web/vendor/marks/acme/logo.svg", Owner: "Acme Corp", Mark: "Acme logo, black", Identifies: "Acme's API",
		Sources: []string{"https://example.org/brand/logo.svg"}, Guidelines: "https://example.org/brand",
		Retrieved: "2026-11-23", SHA256: r.rawSum("web/vendor/marks/acme/logo.svg"), Note: "Unchanged.",
	}
	o := OwnFile{Path: "web/vendor/marks/SOURCES.md", License: "AGPL-3.0-or-later"}
	return r, m, o
}

func (r *repo) marks(ms []MarkEntry, own []OwnFile) {
	r.writeJSON(marksFile, map[string]any{"marks": ms, "own": own})
}

func TestTrademarkDirectoryPasses(t *testing.T) {
	r, m, o := marksRepo(t)
	r.marks([]MarkEntry{m}, []OwnFile{o})
	rep := audit(t, r.root, nil)
	if len(rep.Violations) != 0 || len(rep.Warnings) != 0 {
		t.Fatalf("violations %v warnings %v", rep.Violations, rep.Warnings)
	}
	var kinds []string
	for _, c := range rep.Components {
		kinds = append(kinds, c.Kind+" "+c.Name)
		if c.Kind == KindTrademark && (c.License != "" || c.Version != "" || c.Group != "web/vendor/marks" || c.Allowed != marksReason) {
			t.Errorf("mark component = %+v", c)
		}
	}
	if want := []string{"web-vendor lib-a", "trademark web/vendor/marks/acme/logo.svg"}; !reflect.DeepEqual(kinds, want) {
		t.Fatalf("components = %v, want %v (the marks directory is not front-end code)", kinds, want)
	}
	s := RenderNotices(rep)
	i12 := strings.Index(s, "## 12. Marks of other companies / 其他公司的标识")
	for _, want := range []string{
		"| web/vendor/marks/acme/logo.svg | Acme Corp | Acme logo, black | Acme's API | https://example.org/brand/logo.svg | https://example.org/brand | Obtained 2026-11-23. Unchanged. |",
		"Each is a trademark of its owner",
		"LectureFlow is not affiliated with, sponsored by or endorsed by these companies.",
		"are not licensed under LectureFlow's license",
		"LectureFlow 与这些公司没有隶属、赞助或认可关系",
		"`web/vendor/marks` is accepted as marks, not as licensed code, by its allowlist entry (scope trademark): " + marksReason,
	} {
		if j := strings.Index(s, want); j < 0 || j < i12 {
			t.Errorf("section 12 lacks %q", want)
		}
	}
	if i12 < 0 || i12 > strings.Index(s, "## Appendix A") {
		t.Errorf("section 12 missing or after Appendix A")
	}
	i2, i3 := strings.Index(s, "## 2. Front-end"), strings.Index(s, "## 3. Desktop")
	if strings.Contains(s[i2:i3], "| marks |") || strings.Contains(s[i2:i3], "logo.svg") {
		t.Errorf("the marks are listed as front-end code:\n%s", s[i2:i3])
	}
	if strings.Contains(s[i12:], "(unknown)") {
		t.Errorf("a mark shown with an unknown license")
	}
}

// Without the allowlist entry the directory is front-end code without a
// license, and registering its files does not change that.
func TestTrademarkNeedsAllowlistEntry(t *testing.T) {
	r, m, o := marksRepo(t)
	r.marks([]MarkEntry{m}, []OwnFile{o})
	r.writeJSON(allowlistFile, map[string]any{"entries": []AllowEntry{}})
	rep := audit(t, r.root, nil)
	var reasons []string
	for _, v := range violationsOf(rep, "marks") {
		reasons = append(reasons, v.Reason)
	}
	if len(reasons) != 2 || !strings.Contains(reasons[0], "no license file") || !strings.Contains(reasons[1], "version unknown") {
		t.Fatalf("marks directory = %v", reasons)
	}
	for _, name := range []string{m.Path, o.Path} {
		if vs := violationsOf(rep, name); len(vs) != 1 || !strings.Contains(vs[0].Reason, "accepts as marks") {
			t.Errorf("%s: %v", name, vs)
		}
	}
}

func TestTrademarkFailures(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*repo, *MarkEntry, *OwnFile)
		target string // violation name, default: the mark's path
		want   string
	}{
		{"no owner", func(_ *repo, m *MarkEntry, _ *OwnFile) { m.Owner = " " }, "", "owner missing"},
		{"no mark", func(_ *repo, m *MarkEntry, _ *OwnFile) { m.Mark = "" }, "", "mark (what the file shows) missing"},
		{"no identifies", func(_ *repo, m *MarkEntry, _ *OwnFile) { m.Identifies = "" }, "", "identifies"},
		{"no guidelines", func(_ *repo, m *MarkEntry, _ *OwnFile) { m.Guidelines = "" }, "", "guidelines"},
		{"no retrieved", func(_ *repo, m *MarkEntry, _ *OwnFile) { m.Retrieved = "" }, "", "retrieved"},
		{"no source", func(_ *repo, m *MarkEntry, _ *OwnFile) { m.Sources = []string{" "} }, "", "source missing"},
		{"source not a URL", func(_ *repo, m *MarkEntry, _ *OwnFile) { m.Sources = []string{"the brand page"} }, "", "not an http(s) URL"},
		{"no hash", func(_ *repo, m *MarkEntry, _ *OwnFile) { m.SHA256 = "" }, "", "sha256 missing"},
		{"changed file", func(r *repo, _ *MarkEntry, _ *OwnFile) {
			r.write("web/vendor/marks/acme/logo.svg", strings.ReplaceAll(testLogo, "24v24", "20v20"))
		}, "", "sha256 mismatch"},
		// Byte for byte: the sum with CRLF folded is not the file's sum.
		{"folded line endings", func(r *repo, m *MarkEntry, _ *OwnFile) {
			m.SHA256 = r.sum("web/vendor/marks/acme/logo.svg")
		}, "", "sha256 mismatch"},
		{"file missing", func(r *repo, _ *MarkEntry, _ *OwnFile) {
			os.Remove(filepath.Join(r.root, "web", "vendor", "marks", "acme", "logo.svg"))
		}, "", "file not found"},
		{"svg with a script", func(r *repo, m *MarkEntry, _ *OwnFile) {
			r.write(m.Path, "<svg><script>alert(1)</script></svg>")
			m.SHA256 = r.rawSum(m.Path)
		}, "", "carries script"},
		{"svg with an event handler", func(r *repo, m *MarkEntry, _ *OwnFile) {
			r.write(m.Path, "<svg onload=\"x()\"><path d=\"M0 0\"/></svg>")
			m.SHA256 = r.rawSum(m.Path)
		}, "", "carries script"},
		{"code registered as a mark", func(r *repo, m *MarkEntry, _ *OwnFile) {
			r.write("web/vendor/marks/acme/logo.js", "export const logo = 1;\n")
			m.Path, m.SHA256 = "web/vendor/marks/acme/logo.js", r.rawSum("web/vendor/marks/acme/logo.js")
		}, "web/vendor/marks/acme/logo.js", "only image files"},
		{"mark outside an accepted directory", func(r *repo, m *MarkEntry, _ *OwnFile) {
			r.write("web/vendor/lib-a/logo.svg", testLogo)
			m.Path = "web/vendor/lib-a/logo.svg"
		}, "web/vendor/lib-a/logo.svg", "accepts as marks"},
		{"unregistered file", func(r *repo, _ *MarkEntry, _ *OwnFile) {
			r.write("web/vendor/marks/acme/extra.js", "x()\n")
		}, "web/vendor/marks/acme/extra.js", "not registered"},
		{"own file with an incompatible license", func(_ *repo, _ *MarkEntry, o *OwnFile) { o.License = "CC-BY-NC-4.0" }, "web/vendor/marks/SOURCES.md", "non-commercial"},
		{"own file without a license", func(_ *repo, _ *MarkEntry, o *OwnFile) { o.License = "" }, "web/vendor/marks/SOURCES.md", "no license"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, m, o := marksRepo(t)
			tc.mutate(r, &m, &o)
			ms := []MarkEntry{m}
			if m.Path != "web/vendor/marks/acme/logo.svg" { // keep the real logo registered
				ms = append(ms, MarkEntry{Path: "web/vendor/marks/acme/logo.svg", Owner: "o", Mark: "m", Identifies: "i",
					Sources: []string{"https://example.org/x"}, Guidelines: "g", Retrieved: "r", SHA256: r.rawSum("web/vendor/marks/acme/logo.svg")})
			}
			r.marks(ms, []OwnFile{o})
			rep := audit(t, r.root, nil)
			target := tc.target
			if target == "" {
				target = m.Path
			}
			found := false
			for _, v := range violationsOf(rep, target) {
				found = found || (v.Kind == KindTrademark && strings.Contains(v.Reason, tc.want))
			}
			if !found {
				t.Fatalf("want a violation of %s containing %q, got %v", target, tc.want, rep.Violations)
			}
		})
	}
}

// The table has no license or version field: adding one is a violation.
func TestTrademarkTableRejectsLicenseField(t *testing.T) {
	r, m, o := marksRepo(t)
	r.writeJSON(marksFile, map[string]any{
		"marks": []map[string]any{{
			"path": m.Path, "owner": m.Owner, "mark": m.Mark, "identifies": m.Identifies, "sources": m.Sources,
			"guidelines": m.Guidelines, "retrieved": m.Retrieved, "sha256": m.SHA256, "license": "MIT",
		}},
		"own": []OwnFile{o},
	})
	rep := audit(t, r.root, nil)
	vs := violationsOf(rep, marksFile)
	if len(vs) != 1 || !strings.Contains(vs[0].Reason, `"license"`) || len(rep.Violations) != 1 {
		t.Fatalf("violations = %v", rep.Violations)
	}
	if !strings.Contains(RenderNotices(rep), "| web/vendor/marks/acme/logo.svg | Acme Corp |") {
		t.Errorf("the rest of the table is not checked and listed")
	}
}

// An accepted directory without trademarks.json: every file fails.
func TestTrademarkDirectoryWithoutTable(t *testing.T) {
	r, _, _ := marksRepo(t)
	rep := audit(t, r.root, nil)
	bad := map[string]bool{}
	for _, v := range rep.Violations {
		bad[v.Kind+" "+v.Name] = true
	}
	if want := map[string]bool{"trademark web/vendor/marks/SOURCES.md": true, "trademark web/vendor/marks/acme/logo.svg": true}; !reflect.DeepEqual(bad, want) {
		t.Fatalf("violations = %v", rep.Violations)
	}
}

func TestTrademarkAllowlistScope(t *testing.T) {
	r, m, o := marksRepo(t)
	r.marks([]MarkEntry{m}, []OwnFile{o})
	r.write("web/vendor/lib-b/index.js", "x()\n") // no license, no version
	r.writeJSON(npmLockFile, map[string]any{"lockfileVersion": 3, "packages": map[string]map[string]any{
		"node_modules/nc": {"version": "1.0.0", "license": "CC-BY-NC-4.0"},
	}})
	r.writeJSON(allowlistFile, map[string]any{"entries": []AllowEntry{
		{Kind: KindVendor, Name: "marks", Scope: ScopeTrademark, Reason: marksReason},
		{Kind: KindNPM, Name: "nc", Scope: ScopeTrademark, Reason: marksReason},                                     // wrong kind
		{Kind: KindVendor, Name: "lib-b", Scope: ScopeTrademark, Reason: marksReason, License: "MIT"},               // names a license
		{Kind: KindVendor, Name: "lib-a", Version: "1.4.2", Scope: ScopeTrademark, Reason: marksReason},             // a version
		{Kind: KindVendor, Name: "lib-c", Scope: ScopeTrademark, Reason: marksReason, File: "LICENSE"},              // a file
		{Kind: KindVendor, Name: "gone", Scope: ScopeTrademark, Reason: "no such directory, so it matches nothing"}, // stale
	}})
	rep := audit(t, r.root, nil)
	bad := map[string]int{}
	for _, v := range rep.Violations {
		bad[v.Kind+" "+v.Name]++
	}
	want := map[string]int{
		"allowlist npm nc": 1, "npm nc": 1, // a trademark entry never accepts a package
		"allowlist web-vendor lib-b": 1, "web-vendor lib-b": 2, // invalid, so lib-b is audited as code: no license, no version
		"allowlist web-vendor lib-a": 1, // invalid; lib-a itself is MIT and passes as code
		"allowlist web-vendor lib-c": 1,
	}
	if !reflect.DeepEqual(bad, want) {
		t.Fatalf("violations = %v", rep.Violations)
	}
	if !strings.Contains(strings.Join(rep.Warnings, "\n"), "web-vendor gone") {
		t.Errorf("stale trademark entry not reported: %v", rep.Warnings)
	}
}

// The real repository: the marks of web/vendor/brand stay registered, and
// no Anthropic or Claude mark is among them.
func TestRepositoryMarksRegistered(t *testing.T) {
	root := filepath.Join("..", "..")
	var rep Report
	al, err := loadAllowlist(root, &rep)
	if err != nil {
		t.Fatal(err)
	}
	if err := auditTrademarks(Options{Root: root}, &rep, al); err != nil {
		t.Fatal(err)
	}
	for _, v := range rep.Violations {
		t.Errorf("violation: %s", v)
	}
	n := 0
	for _, c := range rep.Components {
		if c.Kind != KindTrademark {
			continue
		}
		n++
		if c.Group != "web/vendor/brand" || c.Mark == nil || c.License != "" {
			t.Errorf("mark %+v", c)
		}
		if low := strings.ToLower(c.Name + " " + c.Mark.Owner); strings.Contains(low, "anthropic") || strings.Contains(low, "claude") {
			t.Errorf("an Anthropic or Claude mark is registered: %s", c.Name)
		}
	}
	if n == 0 {
		t.Error("no marks registered for web/vendor/brand")
	}
}
