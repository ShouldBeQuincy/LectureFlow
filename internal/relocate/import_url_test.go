// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package relocate

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestForeignURLCredential(t *testing.T) {
	e := newImportEnv(t)
	editSource(t, e, `INSERT INTO provider(id,name,type,base_url,api_key,created_at)
		VALUES('fixture','Fixture','openai','https://fixture:sample-only@example.invalid/v1?sig=fixture-query#fixture-fragment','','2026-01-01T00:00:00Z')`)
	ctx := context.Background()
	info, err := CheckImportSource(ctx, e.src)
	if err != nil {
		t.Fatal(err)
	}
	p := info.Destinations.Providers[0]
	if p.URL != "https://example.invalid/v1" || p.Credential != "discarded" {
		t.Fatal("review did not show the expected credential-free destination")
	}
	if err := StageImport(ctx, ImportOptions{Src: e.src, DataDir: e.cur, Reviewed: &info.Destinations}); err != nil {
		t.Fatal(err)
	}
	if err := ApplyStaged(ctx, e.cur); err != nil {
		t.Fatal(err)
	}
	d, err := openDB(filepath.Join(e.cur, DBName), true)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var raw string
	if err := d.QueryRow("SELECT base_url FROM provider WHERE id='fixture'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal("invalid imported destination")
	}
	content, err := os.ReadFile(filepath.Join(e.cur, DBName))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"sample-only", "fixture-query", "fixture-fragment"} {
		if bytes.Contains(content, []byte(secret)) {
			t.Fatal("discarded URL data remains in the database file")
		}
	}
	if u.User != nil || raw != p.URL {
		t.Error("stored URL differs from the credential-free preview")
	}
}

func TestDiscardedKeyBytesAbsent(t *testing.T) {
	e := newImportEnv(t)
	ctx := context.Background()
	const marker = "synthetic-fixture-discarded-key-only"
	editSource(t, e, `INSERT INTO provider(id,name,type,base_url,api_key,created_at)
		VALUES('fixture','Fixture','openai','https://example.invalid/v1','`+marker+`','2026-01-01T00:00:00Z')`)
	if err := StageImport(ctx, ImportOptions{Src: e.src, DataDir: e.cur}); err != nil {
		t.Fatal(err)
	}
	if err := ApplyStaged(ctx, e.cur); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(e.cur, DBName)
	if providerKey(t, path, "fixture") != reenterCredential {
		t.Fatal("import did not replace the fixture key")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(content, []byte(marker)) {
		t.Error("discarded fixture key remains in the active database file")
	}
}

func TestImportProviderURLParts(t *testing.T) {
	const base = "https://[::1]:8443/tenant%2Fone/v1"
	for _, tc := range []struct {
		raw      string
		stripped bool
	}{
		{base, false}, {base + "?signature=fixture", true}, {base + "#fixture", true},
		{"https://fixture@[::1]:8443/tenant%2Fone/v1", true},
	} {
		u, stripped := importProviderURL(tc.raw)
		if u == nil || u.String() != base || stripped != tc.stripped {
			t.Errorf("importProviderURL(%q) = %q, %t", tc.raw, u, stripped)
		}
	}
	// what the settings accept is kept; what is no address is not taken
	if u, changed := importProviderURL("http://:8080/v1"); u == nil || changed {
		t.Errorf("an address without a host name: %v, %t", u, changed)
	}
	for _, raw := range []string{"https://fixture@%zz", "localhost:11434/v1", "fixture:pass@host.invalid/v1", "ftp://host.invalid/", " https://host.invalid"} {
		if u, changed := importProviderURL(raw); u != nil || !changed {
			t.Errorf("importProviderURL(%q) = %v, %t", raw, u, changed)
		}
	}
}

func TestImportRejectsMalformedEndpoint(t *testing.T) {
	for _, stmt := range []string{
		`INSERT INTO remote_server(id,name,host,username,key_ref,public_key,created_at,updated_at) VALUES('s','S','fixture@host.invalid','u','','','','')`,
		`INSERT INTO remote_server(id,name,host,username,key_ref,public_key,created_at,updated_at,jump_json) VALUES('s','S','host.invalid','u','','','','','[{"host":"jump.invalid?fixture"}]')`,
	} {
		e := newImportEnv(t)
		editSource(t, e, stmt)
		if _, err := CheckImportSource(t.Context(), e.src); err == nil || strings.Contains(err.Error(), "fixture") {
			t.Fatal("expected refusal without disclosing the invalid address")
		}
	}
}

func TestImportReviewsRemoteHostsWithoutProviderTable(t *testing.T) {
	e := newImportEnv(t)
	editSource(t, e, `DROP TABLE provider`,
		`INSERT INTO remote_server(id,name,host,username,key_ref,public_key,created_at,updated_at) VALUES('s','S','fixture@host.invalid','u','','','','')`)
	if _, err := CheckImportSource(t.Context(), e.src); err == nil {
		t.Fatal("missing provider table bypassed remote host review")
	}
}
