// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package relocate

// Independent review of the security line (B-01), 2026-12-07: what the
// confirmation says about a provider whose address the import changes
// against what the application reads afterwards, the libraries a released
// LectureFlow can write, and the bytes the import leaves. Test values only.

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"lectureflow/internal/config"
	"lectureflow/internal/db"
	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/secrets"
	"lectureflow/internal/settings"
)

const secRawURL = "https://fixture:sample-only@llm.example.org/v1?sig=fixture-query"

// Copy the imported library to another installation and perform its startup
// credential sweep before reading, editing and deleting the providers.
func TestImportedProviderCredentialLifecycle(t *testing.T) {
	ctx := t.Context()
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	if err := secrets.SetKey(r3Local); err != nil {
		t.Fatal(err)
	}
	e := newImportEnv(t)
	editSource(t, e, `INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES
		('repair','Repair','openai','localhost:11434/fixture','','2026-01-01T00:00:00Z'),
		('remove','Remove','openai','https://fixture.invalid/path?sig=fixture','`+relocKeyA+`','2026-01-01T00:00:00Z')`)
	if shown := secImport(t, e, "Repair"); shown.URL != "" || shown.Credential != "discarded" {
		t.Fatalf("first preview: %+v", shown)
	}
	second := newImportEnv(t)
	second.src = t.TempDir()
	if err := os.CopyFS(second.src, os.DirFS(e.cur)); err != nil {
		t.Fatal(err)
	}
	if shown := secImport(t, second, "Remove"); shown.URL != "https://fixture.invalid/path" || shown.Credential != "discarded" {
		t.Fatalf("second preview: %+v", shown)
	}
	dest := filepath.Join(second.cur, DBName)
	st, svc := secSettings(t, &importEnv{src: second.cur}, nil)
	defer st.Close()
	result, err := st.(db.SecretSealer).SealStoredSecrets(ctx)
	if err != nil || result.Unreadable != 1 || providerKey(t, dest, "remove") != reenterCredential || providerKey(t, dest, "repair") != "" {
		t.Fatalf("startup sweep: %+v, %v", result, err)
	}
	if err := svc.Load(ctx); err != nil {
		t.Fatal(err)
	}
	var destinations []string
	client := llm.NewWithSettings(svc, nil, nil, t.TempDir(), &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		destinations = append(destinations, r.URL.String())
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"model":"fixture","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))}, nil
	})})
	for _, tc := range []struct {
		id, base, reason string
		unreadable       bool
	}{
		{"repair", "", settings.CodeSnapshotNoAPIKey, false},
		{"remove", "https://fixture.invalid/path", settings.CodeSnapshotKeyUnreadable, true},
	} {
		p, ok := svc.Provider(tc.id)
		if !ok || p.BaseURL != tc.base || p.APIKey != "" || svc.KeyUnreadable(tc.id) != tc.unreadable || svc.CredentialReady(ctx, p) {
			t.Fatalf("imported settings row %s does not match its preview", tc.id)
		}
		snap := model.LLMSnapshot{ProviderID: tc.id, Model: "fixture"}
		if ok, reason := svc.SnapshotUsableInfo(model.StageSummary, model.MarshalSnapshot(snap)); ok || reason == nil || reason.Code != tc.reason {
			t.Errorf("%s retry: ok=%t, reason=%v", tc.id, ok, reason)
		}
		_, err := client.Complete(llm.WithTarget(ctx, snap), model.RoleSummary, "s", "u", false)
		if codeOf(err) != llm.CodeNoAPIKey || len(destinations) != 0 {
			t.Errorf("%s completion: code=%q destinations=%v", tc.id, codeOf(err), destinations)
		}
	}
	local := "http://127.0.0.1:11434/v1"
	p, err := svc.UpdateProvider(ctx, "repair", settings.ProviderInput{BaseURL: &local})
	if err != nil || p.BaseURL != local || !svc.CredentialReady(ctx, p) {
		t.Fatalf("repairing the address in settings: %v", err)
	}
	snap := model.LLMSnapshot{ProviderID: p.ID, Model: "fixture"}
	if _, err := client.Complete(llm.WithTarget(ctx, snap), model.RoleSummary, "s", "u", false); err != nil || len(destinations) != 1 || destinations[0] != local+"/chat/completions" {
		t.Fatalf("request after repair: destinations=%v err=%v", destinations, err)
	}
	if _, err := svc.DeleteProvider(ctx, "remove"); err != nil {
		t.Fatal(err)
	}
	if _, ok := svc.Provider("remove"); ok || svc.KeyUnreadable("remove") {
		t.Fatal("deleted provider or re-entry state remains in settings")
	}
	unreadable, _, err := st.(db.SecretInspector).UnreadableSecrets(ctx)
	if err != nil || len(unreadable) != 0 {
		t.Fatalf("stored re-entry state after deletion: %v, %v", unreadable, err)
	}
}

// secImport previews, stages and applies e.src and returns the preview's
// provider row named name.
func secImport(t *testing.T, e *importEnv, name string) ImportProvider {
	t.Helper()
	ctx := context.Background()
	info, err := CheckImportSource(ctx, e.src)
	if err != nil {
		t.Fatal(err)
	}
	var shown ImportProvider
	for _, p := range info.Destinations.Providers {
		if p.Name == name {
			shown = p
		}
	}
	if err := StageImport(ctx, ImportOptions{Src: e.src, DataDir: e.cur, Reviewed: &info.Destinations}); err != nil {
		t.Fatal(err)
	}
	if err := ApplyStaged(ctx, e.cur); err != nil {
		t.Fatal(err)
	}
	return shown
}

// secSettings opens the settings service on the source library as a
// released version does, with no provider in config.toml and no key in the
// environment (the test never reads a real one).
func secSettings(t *testing.T, e *importEnv, providers map[string]config.Provider) (db.Store, *settings.Service) {
	t.Helper()
	for _, name := range []string{"DEEPSEEK_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"} {
		t.Setenv(name, "")
	}
	st, err := db.Open(filepath.Join(e.src, DBName))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.LLM.Providers = providers
	svc, err := settings.Open(context.Background(), st, cfg)
	if err != nil {
		st.Close()
		t.Fatal(err)
	}
	return st, svc
}

// The key of a provider whose address the import changed: the confirmation
// says "discarded", and the application (db.Store.GetProvider, the path of
// every request) then has no key and lists the provider for re-entry, also
// when the key would open here (sealed with this installation's key; the
// address's origin, to which the key is bound, stays the same).
func TestReviewSecRewrittenURLKeyDisposition(t *testing.T) {
	for _, tc := range []struct {
		name    string
		keyFile bool // the source carries this installation's key in a plain key file
	}{
		{"sealed with this installation's key", false},
		{"this installation's key in the source's key file", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			secrets.ResetForTest()
			t.Cleanup(secrets.ResetForTest)
			e := newImportEnv(t)
			sealed := r3Seal(t, r3Local, db.SealPurposeProviderKey, db.ProviderKeyBinding("p1", secRawURL), relocKeyA, 1)
			d, err := db.OpenDB(filepath.Join(e.src, DBName))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.Exec(`INSERT INTO provider (id, name, type, base_url, api_key, max_concurrency, rpm, balance_api, created_at)
				VALUES ('p1', 'P p1', 'openai', ?, ?, 4, 60, 'none', '2026-10-27T00:00:00Z')`, secRawURL, sealed); err != nil {
				t.Fatal(err)
			}
			d.Close()
			if tc.keyFile {
				if err := os.WriteFile(filepath.Join(e.src, secrets.KeyFileName), r3PlainKeyFile(r3Local), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := secrets.SetKey(r3Local); err != nil {
				t.Fatal(err)
			}
			shown := secImport(t, e, "P p1")
			if shown.Credential != "discarded" || shown.URL != "https://llm.example.org/v1" {
				t.Fatalf("the confirmation shows %q, %q for a rewritten address", shown.URL, shown.Credential)
			}
			st, err := db.Open(filepath.Join(e.cur, DBName))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			p, err := st.GetProvider(context.Background(), "p1")
			if err != nil {
				t.Fatal(err)
			}
			unreadable, _, err := st.(db.SecretInspector).UnreadableSecrets(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if p.BaseURL != shown.URL {
				t.Errorf("stored address %q, confirmed %q", p.BaseURL, shown.URL)
			}
			if p.APIKey != "" {
				t.Errorf("the confirmation says the credential is discarded, but the imported provider still opens its key and can use it")
			}
			if len(unreadable) != 1 || unreadable[0] != "p1" {
				t.Errorf("the confirmation says the credential has to be entered again, but the provider is not listed for re-entry: %v", unreadable)
			}
		})
	}
}

// A provider without a separate key gets no re-entry marker for a changed
// address: there is no key to enter again, and the marker of a provider
// that needs none (a local service) could not be cleared.
func TestReviewSecRewrittenURLWithoutKey(t *testing.T) {
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	e := newImportEnv(t)
	editSource(t, e, `INSERT INTO provider(id,name,type,base_url,api_key,created_at)
		VALUES('p1','P p1','openai','`+secRawURL+`','','2026-01-01T00:00:00Z')`)
	shown := secImport(t, e, "P p1")
	if got := providerKey(t, filepath.Join(e.cur, DBName), "p1"); shown.Credential != "discarded" || got != "" {
		t.Errorf("confirmation %q, stored api_key %q", shown.Credential, got)
	}
}

// Libraries a released LectureFlow writes are imported, not refused: the
// first start of a development version stored config.toml's base_url as it
// was (settings.ImportLegacy validates nothing), and the settings page
// accepts an address without a host name.
func TestReviewSecWrittenLibrariesStillImport(t *testing.T) {
	t.Run("config.toml provider without a scheme", func(t *testing.T) {
		secrets.ResetForTest()
		t.Cleanup(secrets.ResetForTest)
		e := newImportEnv(t)
		editSource(t, e, `DELETE FROM provider`, `DELETE FROM kv WHERE key IN ('settings.imported_v1','settings.asr')`)
		st, _ := secSettings(t, e, map[string]config.Provider{"local": {BaseURL: "localhost:11434/review-marker", Local: true, MaxConcurrency: 1, RequestsPerMinute: 60}})
		p, err := st.GetProvider(context.Background(), "local")
		st.Close()
		if err != nil || p.BaseURL != "localhost:11434/review-marker" {
			t.Fatalf("the first start stored %q, %v", p.BaseURL, err)
		}
		shown := secImport(t, e, "local")
		if shown.URL != "" || shown.Host != "" || shown.Credential != "discarded" {
			t.Errorf("the confirmation shows %+v", shown)
		}
		d, err := openDB(filepath.Join(e.cur, DBName), true)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		var base, key string
		if err := d.QueryRow(`SELECT base_url, api_key FROM provider WHERE id='local'`).Scan(&base, &key); err != nil || base != "" || key != "" {
			t.Errorf("imported as %q, %q, %v", base, key, err)
		}
		if b, err := os.ReadFile(filepath.Join(e.cur, DBName)); err != nil || bytes.Contains(b, []byte("review-marker")) {
			t.Errorf("the address that was not taken is still in the database file (%v)", err)
		}
	})
	t.Run("what is no address, with a key", func(t *testing.T) {
		secrets.ResetForTest()
		t.Cleanup(secrets.ResetForTest)
		e := newImportEnv(t)
		editSource(t, e, `INSERT INTO provider(id,name,type,base_url,api_key,created_at)
			VALUES('p1','P p1','openai','https://reviewuser:reviewpass@%zz/v1','`+relocKeyA+`','2026-01-01T00:00:00Z')`)
		shown := secImport(t, e, "P p1")
		if shown.URL != "" || shown.Credential != "discarded" {
			t.Errorf("the confirmation shows %+v", shown)
		}
		if got := providerKey(t, filepath.Join(e.cur, DBName), "p1"); got != reenterCredential {
			t.Errorf("stored api_key %q", got)
		}
		if b, err := os.ReadFile(filepath.Join(e.cur, DBName)); err != nil || bytes.Contains(b, []byte("reviewpass")) || bytes.Contains(b, []byte(relocKeyA)) {
			t.Errorf("the address or the key that was not taken is still in the database file (%v)", err)
		}
	})
	// what the settings service accepts, the import takes
	for _, tc := range []struct{ base, want, credential string }{
		{"http://:8080/v1", "http://:8080/v1", "none"},
		{"https://api.example.org/v1", "https://api.example.org/v1", "none"},
		{"HTTPS://API.Example.org/v1", "https://API.Example.org/v1", "none"},
		{"http://[fe80::1%25eth0]:11434/v1", "http://[fe80::1%25eth0]:11434/v1", "none"},
		{"http://localhost:11434", "http://localhost:11434", "none"},
		{"http://127.0.0.1:1234/v1/", "http://127.0.0.1:1234/v1", "none"},
		{"https://example.org/openai/deployments/x?api-version=2024-02-01", "https://example.org/openai/deployments/x", "discarded"},
		{"https://fixture@example.org/v1", "https://example.org/v1", "discarded"},
		{"https://example.org/v1#frag", "https://example.org/v1", "discarded"},
	} {
		t.Run("settings accepts "+tc.base, func(t *testing.T) {
			secrets.ResetForTest()
			t.Cleanup(secrets.ResetForTest)
			e := newImportEnv(t)
			st, svc := secSettings(t, e, nil)
			name, typ := "Fixture", "openai"
			_, err := svc.CreateProvider(context.Background(), settings.ProviderInput{Name: &name, Type: &typ, BaseURL: &tc.base})
			st.Close()
			if err != nil {
				t.Fatalf("the settings service refuses it: %v", err)
			}
			shown := secImport(t, e, "Fixture")
			if shown.URL != tc.want || shown.Credential != tc.credential {
				t.Errorf("the confirmation shows %q, %q; want %q, %q", shown.URL, shown.Credential, tc.want, tc.credential)
			}
		})
	}
}

// The parts of the address the import removed are in no file of the data
// directory afterwards (the database, a WAL, the staging area, the backup
// of the replaced database), percent-encoded or not. The row sits among
// others, so without the compaction (db.ScrubKV) its old content stays in
// the page's free space.
func TestReviewSecRewrittenURLBytesEverywhere(t *testing.T) {
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	e := newImportEnv(t)
	var stmts []string
	for i := 0; i < 40; i++ {
		id := "f" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		stmts = append(stmts, `INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('`+id+`','Filler `+id+`','openai','https://filler.example.org/`+strings.Repeat("x", 200)+`','','2026-01-01T00:00:00Z')`)
	}
	stmts = append(stmts, `INSERT INTO provider(id,name,type,base_url,api_key,created_at)
		VALUES('p1','P p1','openai','https://fixtureuser:sample%2Donly%40pw@llm.example.org/v1?sig=fixture-query&x=%66ixture-escaped#fixture-fragment','','2026-01-01T00:00:00Z')`)
	editSource(t, e, stmts...)
	secImport(t, e, "P p1")
	markers := []string{"fixtureuser", "sample%2Donly", "sample-only", "fixture-query", "ixture-escaped", "fixture-fragment"}
	files := 0
	err := filepath.WalkDir(e.cur, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		files++
		for _, m := range markers {
			wide := make([]byte, 0, 2*len(m))
			for _, u := range utf16.Encode([]rune(m)) {
				wide = append(wide, byte(u), byte(u>>8))
			}
			if bytes.Contains(b, []byte(m)) || bytes.Contains(b, wide) {
				t.Errorf("%s still holds %q", strings.TrimPrefix(p, e.cur), m)
			}
		}
		return nil
	})
	if err != nil || files == 0 {
		t.Fatalf("%d files searched: %v", files, err)
	}
}
