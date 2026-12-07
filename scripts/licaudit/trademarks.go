// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Logos of other companies (the provider settings show OpenAI's and
// DeepSeek's next to the options that reach their services).
//
// A logo is not software and is under no open-source license: it is its
// owner's trademark, used to identify the owner's service. It cannot be
// judged against the AGPL-3.0 table, and giving it a license or a version
// to pass the audit would be untrue. A web/vendor directory of such logos
// is therefore accepted by an allowlist entry of scope "trademark" (with a
// reason, no license) instead of being audited as front-end code, and every
// file in it must be registered in packaging/licenses/trademarks.json: a
// mark with its owner, what it identifies, its source, the owner's usage
// guidelines (or that none were found) and its sha256; a document written by
// the LectureFlow contributors (the provenance notes) with its license,
// judged like any other. Only image files can be marks, and a mark must not
// carry script, so the exception cannot let code in. The notices list the
// marks in their own section, with the statement that they are trademarks
// of their owners and not licensed under the AGPL.

// MarkEntry is one logo of another company.
type MarkEntry struct {
	Path       string   `json:"path"`
	Owner      string   `json:"owner"`
	Mark       string   `json:"mark"`       // what the file shows
	Identifies string   `json:"identifies"` // the service it stands for in LectureFlow
	Sources    []string `json:"sources"`
	// Guidelines: where the owner publishes how its marks may be used, or
	// that none were found.
	Guidelines string `json:"guidelines"`
	Retrieved  string `json:"retrieved"`
	// SHA256 of the file byte for byte (.gitattributes checks every file
	// out as committed), the sum of the file as provided.
	SHA256 string `json:"sha256"`
	Note   string `json:"note,omitempty"`
}

// trademarkTable is trademarks.json. It has no license or version field on
// purpose; unknown fields are violations.
type trademarkTable struct {
	Doc   string      `json:"_doc,omitempty"`
	Marks []MarkEntry `json:"marks"`
	Own   []OwnFile   `json:"own"`
}

// markExts are the file types a mark can have.
var markExts = map[string]bool{".png": true, ".svg": true}

// reMarkScript finds script in an SVG: a script or foreignObject element,
// an event handler attribute or a javascript: URL.
var reMarkScript = regexp.MustCompile(`(?i)<script|<foreignobject|\son[a-z]+\s*=|javascript:`)

// trademarkEntry returns the valid allowlist entry of scope trademark for
// the web/vendor directory dir, and its index.
func (al *allowlist) trademarkEntry(dir string) (int, *AllowEntry) {
	for i := range al.Entries {
		e := &al.Entries[i]
		if e.Scope == ScopeTrademark && e.valid() && strings.EqualFold(e.Name, dir) {
			return i, e
		}
	}
	return -1, nil
}

type markDir struct {
	rel   string // web/vendor/<name>
	entry *AllowEntry
}

// auditTrademarks checks the web/vendor directories that the allowlist
// accepts as marks against trademarks.json (auditVendor skips them).
func auditTrademarks(opt Options, r *Report, al *allowlist) error {
	var dirs []markDir
	ents, err := os.ReadDir(filepath.Join(opt.Root, vendorDir))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		if i, te := al.trademarkEntry(e.Name()); te != nil {
			al.used[i] = true
			dirs = append(dirs, markDir{rel: vendorDir + "/" + e.Name(), entry: te})
		}
	}

	var tt trademarkTable
	b, err := os.ReadFile(filepath.Join(opt.Root, marksFile))
	haveTable := err == nil
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if !haveTable && len(dirs) == 0 {
		r.Skipped = append(r.Skipped, marksFile+" (not present, no "+vendorDir+" directory accepted as marks)")
		return nil
	}
	if haveTable {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&tt); err != nil {
			// Not valid JSON: an error. Valid but with a field the table
			// does not have (a license, a version, a misspelt name): a
			// violation, and the rest is still checked.
			tt = trademarkTable{}
			if err2 := json.Unmarshal(b, &tt); err2 != nil {
				return fmt.Errorf("%s: %w", marksFile, err2)
			}
			r.fail(KindTrademark, marksFile, "", "", err.Error()+" (a mark is not licensed software: the table has no license or version field)")
		}
	}

	inDir := func(p string) *markDir {
		for i := range dirs {
			if strings.HasPrefix(p, dirs[i].rel+"/") {
				return &dirs[i]
			}
		}
		return nil
	}
	notAccepted := "not inside a " + vendorDir + " directory that " + allowlistFile + " accepts as marks (scope trademark)"
	listed := map[string]bool{}

	for i := range tt.Marks {
		m := tt.Marks[i]
		name := filepath.ToSlash(strings.TrimSpace(m.Path))
		var reasons []string
		if name == "" {
			name = fmt.Sprintf("%s mark %d", marksFile, i+1)
			reasons = append(reasons, "path missing")
		} else {
			if listed[name] {
				reasons = append(reasons, "listed twice in "+marksFile)
			}
			listed[name] = true
		}
		d := inDir(name)
		if m.Path != "" {
			if d == nil {
				reasons = append(reasons, notAccepted)
			}
			if !markExts[strings.ToLower(path.Ext(name))] {
				reasons = append(reasons, "only image files (.png, .svg) can be registered as marks")
			}
		}
		for _, f := range []struct{ v, what string }{
			{m.Owner, "owner"}, {m.Mark, "mark (what the file shows)"}, {m.Identifies, "identifies (the service it stands for)"},
			{m.Guidelines, "guidelines (where the owner publishes its usage guidelines, or that none were found)"},
			{m.Retrieved, "retrieved (when the file was obtained)"},
		} {
			if strings.TrimSpace(f.v) == "" {
				reasons = append(reasons, f.what+" missing")
			}
		}
		var src []string
		for _, s := range m.Sources {
			if s = strings.TrimSpace(s); s != "" {
				if !isURL(s) {
					reasons = append(reasons, fmt.Sprintf("source %q is not an http(s) URL", s))
				}
				src = append(src, s)
			}
		}
		if len(src) == 0 {
			reasons = append(reasons, "source missing")
		}
		if m.Path != "" {
			fb, err := os.ReadFile(filepath.Join(opt.Root, filepath.FromSlash(name)))
			sum := sha256.Sum256(fb)
			actual := hex.EncodeToString(sum[:])
			switch {
			case err != nil:
				reasons = append(reasons, "file not found in the repository")
			case m.SHA256 == "":
				reasons = append(reasons, "sha256 missing (actual "+actual+")")
			case !strings.EqualFold(m.SHA256, actual):
				reasons = append(reasons, "sha256 mismatch: the file is no longer the one provided (actual "+actual+")")
			}
			if err == nil && strings.EqualFold(path.Ext(name), ".svg") && reMarkScript.Match(fb) {
				reasons = append(reasons, "the SVG carries script (script element, event handler or javascript: URL): code is not accepted as a mark")
			}
		}
		for _, rs := range reasons {
			r.fail(KindTrademark, name, "", "", rs)
		}
		mm := m
		c := Component{Kind: KindTrademark, Name: name, Source: strings.Join(src, " "), Note: m.Note, Mark: &mm}
		if d != nil {
			c.Group, c.Allowed = d.rel, d.entry.Reason
		}
		r.Components = append(r.Components, c)
	}

	for i, o := range tt.Own {
		name := filepath.ToSlash(strings.TrimSpace(o.Path))
		if name == "" {
			r.fail(KindTrademark, fmt.Sprintf("%s own entry %d", marksFile, i+1), "", o.License, "path missing")
			continue
		}
		if listed[name] {
			r.fail(KindTrademark, name, "", o.License, "listed twice in "+marksFile)
		}
		listed[name] = true
		if inDir(name) == nil {
			r.fail(KindTrademark, name, "", o.License, notAccepted)
		}
		if _, err := os.Stat(filepath.Join(opt.Root, filepath.FromSlash(name))); err != nil {
			r.fail(KindTrademark, name, "", o.License, "file not found in the repository")
		}
		if ok, rs := Evaluate(o.License); !ok {
			for _, s := range rs {
				r.fail(KindTrademark, name, "", o.License, s)
			}
		}
	}

	// Every file of an accepted directory must be registered.
	var unlisted []string
	for _, d := range dirs {
		err := filepath.WalkDir(filepath.Join(opt.Root, filepath.FromSlash(d.rel)), func(p string, de fs.DirEntry, err error) error {
			if err != nil || de.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(opt.Root, p)
			if rel = filepath.ToSlash(rel); !listed[rel] {
				unlisted = append(unlisted, rel)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	sort.Strings(unlisted)
	for _, u := range unlisted {
		r.fail(KindTrademark, u, "", "", "in a "+vendorDir+" directory accepted as marks, but not registered in "+marksFile+" (a mark with its owner and source, or an own document with its license)")
	}
	return nil
}
