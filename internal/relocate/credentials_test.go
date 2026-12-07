// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package relocate

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"lectureflow/internal/colab"
	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/secrets"
)

// Test values only (never real keys).
const (
	relocKeyA = "sk-test-relocate-aaaa-1111"
	relocKeyB = "sk-test-relocate-bbbb-2222"
)

func insertProvider(t *testing.T, d *sql.DB, id, key string) {
	t.Helper()
	if _, err := d.Exec(`INSERT INTO provider (id, name, type, base_url, api_key, max_concurrency, rpm, balance_api, created_at)
		VALUES (?, ?, 'openai', 'https://llm.example.org', ?, 4, 60, 'none', '2026-10-27T00:00:00Z')`, id, "P "+id, key); err != nil {
		t.Fatal(err)
	}
}

func TestImportDropsPlainAndUnreadableWithoutSystemKey(t *testing.T) {
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	e := newImportEnv(t)
	d, err := db.OpenDB(filepath.Join(e.src, DBName))
	if err != nil {
		t.Fatal(err)
	}
	insertProvider(t, d, "plain", relocKeyA)
	insertProvider(t, d, "foreign", secrets.PrefixV2+"Zm9yZWlnbg")
	if _, err = d.Exec(`INSERT INTO kv(key,value) VALUES('colab.credential',?)`, `{"refresh_token":"test-only"}`); err != nil {
		t.Fatal(err)
	}
	if _, err = d.Exec(`INSERT INTO kv(key,value) VALUES('remote.ssh.key.test',?)`, "test-only-private-key"); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if err := StageImport(context.Background(), ImportOptions{Src: e.src, DataDir: e.cur}); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(e.cur, StagingDir, DBName)
	var pause string
	pauseDB, err := db.OpenDB(stage)
	if err != nil {
		t.Fatal(err)
	}
	if err := pauseDB.QueryRow(`SELECT value FROM kv WHERE key=?`, KVImportDispatchPaused).Scan(&pause); err != nil || pause != "1" {
		t.Fatalf("pause: %q %v", pause, err)
	}
	pauseDB.Close()
	for _, id := range []string{"plain", "foreign"} {
		if got := providerKey(t, stage, id); got != reenterCredential {
			t.Errorf("%s retained credential: %q", id, got)
		}
	}
	s, err := db.OpenDB(stage)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, key := range []string{"colab.credential", "remote.ssh.key.test"} {
		var v string
		if err := s.QueryRow(`SELECT value FROM kv WHERE key=?`, key).Scan(&v); err != nil || v != reenterCredential {
			t.Errorf("%s: %q %v", key, v, err)
		}
	}
}

func TestImportKeepsLocallyOpenableSealedKey(t *testing.T) {
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	if err := secrets.SetKey(bytes.Repeat([]byte{7}, 32)); err != nil {
		t.Fatal(err)
	}
	e := newImportEnv(t)
	sealed, err := secrets.SealFor(db.SealPurposeProviderKey, db.ProviderKeyBinding("local", "https://llm.example.org"), []byte(relocKeyA))
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.OpenDB(filepath.Join(e.src, DBName))
	if err != nil {
		t.Fatal(err)
	}
	insertProvider(t, d, "local", sealed)
	d.Close()
	if err := StageImport(context.Background(), ImportOptions{Src: e.src, DataDir: e.cur}); err != nil {
		t.Fatal(err)
	}
	got := providerKey(t, filepath.Join(e.cur, StagingDir, DBName), "local")
	plain, _, err := secrets.OpenAnyFor(db.SealPurposeProviderKey, db.ProviderKeyBinding("local", "https://llm.example.org"), got)
	if err != nil || string(plain) != relocKeyA {
		t.Fatalf("local key not preserved: %v", err)
	}
}

func providerKey(t *testing.T, path, id string) string {
	t.Helper()
	d, err := openDB(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var v string
	if err := d.QueryRow(`SELECT api_key FROM provider WHERE id = ?`, id).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// sec2-app L5: the database an import replaced, kept in backups/, keeps no
// provider key (nor the Colab credential) — not even in free pages or the
// WAL; its provider rows stay.
func TestApplyStagedScrubsProviderKeys(t *testing.T) {
	secrets.ResetForTest() // plain keys, as before cred-enc: the scan can see them
	ctx := context.Background()
	e := newImportEnv(t)
	d, err := db.OpenDB(filepath.Join(e.cur, DBName))
	if err != nil {
		t.Fatal(err)
	}
	insertProvider(t, d, "p1", relocKeyB)
	if _, err := d.Exec(`UPDATE provider SET api_key = ? WHERE id = 'p1'`, relocKeyA); err != nil { // an older copy too
		t.Fatal(err)
	}
	d.Close()
	if !slices.Contains(secretKVKeys, colab.KVCredential) {
		t.Fatalf("secretKVKeys %v", secretKVKeys)
	}
	if err := StageImport(ctx, ImportOptions{Src: e.src, DataDir: e.cur}); err != nil {
		t.Fatal(err)
	}
	if err := ApplyStaged(ctx, e.cur); err != nil {
		t.Fatal(err)
	}
	baks, _ := filepath.Glob(filepath.Join(e.cur, "backups", "lectureflow-before-import-*.db"))
	if len(baks) != 1 {
		t.Fatalf("backups %v", baks)
	}
	if got := rawHolds(t, baks[0], relocKeyA, relocKeyB); len(got) > 0 {
		t.Errorf("the backup still holds %v", got)
	}
	if v := providerKey(t, baks[0], "p1"); v != "" {
		t.Errorf("backup provider key %q", v)
	}
}

// A move leaves no provider key in the old directory's database.
func TestScrubOldDataDirClearsProviderKeys(t *testing.T) {
	secrets.ResetForTest()
	ctx := context.Background()
	e := newMoveEnv(t)
	insertProvider(t, e.fx.db, "p1", relocKeyA)
	if err := MoveDataDir(ctx, e.opts()); err != nil {
		t.Fatal(err)
	}
	e.fx.db.Close()
	oldDB := filepath.Join(e.src, DBName)
	if got := rawHolds(t, oldDB, relocKeyA); len(got) == 0 {
		t.Fatal("control: the old database does not hold the key before the scrub")
	}
	if err := ScrubOldDataDir(ctx, e.src, e.dst); err != nil {
		t.Fatal(err)
	}
	if got := rawHolds(t, oldDB, relocKeyA); len(got) > 0 {
		t.Errorf("the old directory still holds %v", got)
	}
	if v := providerKey(t, filepath.Join(e.dst, DBName), "p1"); v != relocKeyA {
		t.Errorf("the new database lost the key: %q", v)
	}
}

// The data key file moves with the data: a move copies it, so the moved
// database's sealed values still open.
func TestMoveCarriesDataKey(t *testing.T) {
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	ctx := context.Background()
	e := newMoveEnv(t)
	if _, err := secrets.Setup(e.src, nil); err != nil {
		t.Fatal(err)
	}
	sealed, err := secrets.Seal([]byte(relocKeyA))
	if err != nil {
		t.Fatal(err)
	}
	insertProvider(t, e.fx.db, "p1", sealed)
	if err := MoveDataDir(ctx, e.opts()); err != nil {
		t.Fatal(err)
	}
	secrets.ResetForTest()
	if st, err := secrets.Setup(e.dst, nil); err != nil || st.Created || st.Replaced != "" {
		t.Fatalf("the moved key file: %+v %v", st, err)
	}
	if b, _, err := secrets.OpenAny(providerKey(t, filepath.Join(e.dst, DBName), "p1")); err != nil || string(b) != relocKeyA {
		t.Fatalf("the moved value does not open: %v", err)
	}
}

// An import seals the imported credentials with this installation's key:
// Plain values are discarded. Sealed values from a system-protected source
// key (or the current installation's identical key) are retained in both
// 3.2.0's unbound and the later bound format; all others need re-entry.
func TestStageImportResealsCredentials(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(secrets.ResetForTest)
	const base = "https://llm.example.org" // insertProvider's
	for _, tc := range []struct {
		name    string
		srcKey  bool // the source has its own key file
		keepKey bool // ... and it stays readable (same account)
		bound   bool // ... and its values are bound (enc:v2:), else 3.2.0's enc:v1:
	}{{"plain", false, false, false}, {"same account", true, true, false}, {"same account, bound", true, true, true},
		{"other computer", true, false, false}, {"other computer, bound", true, false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			secrets.ResetForTest()
			e := newImportEnv(t)
			d, err := db.OpenDB(filepath.Join(e.src, DBName))
			if err != nil {
				t.Fatal(err)
			}
			cred := fmt.Sprintf(`{"refresh_token":%q}`, "1//test-refresh-reseal-77")
			stored, storedCred := relocKeyA, cred
			// kept: the source's sealed values are retained. Only a key the
			// system protects for this account is authority for that
			// (secrets.PeekTrustedImportKey): Windows' DPAPI. Where the key
			// is a plain file, as on macOS and Linux without the desktop
			// shell, the same account's values need re-entry like another
			// computer's.
			kept := false
			if tc.srcKey {
				srcKey, err := secrets.Setup(e.src, nil)
				if err != nil {
					t.Fatal(err)
				}
				kept = tc.keepKey && srcKey.Protection != secrets.ProtectionFile
				if runtime.GOOS == "windows" && srcKey.Protection != secrets.ProtectionDPAPI {
					t.Fatalf("the source's key is not protected by DPAPI: %+v", srcKey)
				}
				if tc.bound {
					stored, _ = secrets.SealFor(db.SealPurposeProviderKey, db.ProviderKeyBinding("p1", base), []byte(relocKeyA))
					storedCred, _ = secrets.SealFor(db.SealPurposeKV, colab.KVCredential, []byte(cred))
				} else {
					stored, _ = secrets.Seal([]byte(relocKeyA))
					storedCred, _ = secrets.Seal([]byte(cred))
				}
				if !tc.keepKey {
					os.Remove(filepath.Join(e.src, secrets.KeyFileName))
				}
			}
			insertProvider(t, d, "p1", stored)
			if _, err := d.Exec(`INSERT INTO kv (key, value) VALUES (?, ?)`, colab.KVCredential, storedCred); err != nil {
				t.Fatal(err)
			}
			d.Close()

			secrets.ResetForTest()
			if _, err := secrets.Setup(e.cur, nil); err != nil { // this installation
				t.Fatal(err)
			}
			if err := StageImport(ctx, ImportOptions{Src: e.src, DataDir: e.cur}); err != nil {
				t.Fatal(err)
			}
			staged := filepath.Join(e.cur, StagingDir, DBName)
			got := providerKey(t, staged, "p1")
			if kept {
				if b, cur, err := secrets.OpenAnyFor(db.SealPurposeProviderKey, db.ProviderKeyBinding("p1", base), got); err != nil || !cur || string(b) != relocKeyA {
					t.Fatalf("staged key not sealed (bound) with this installation's key: %v %v", cur, err)
				}
				for _, sfx := range []string{"", "-wal", "-journal"} {
					if b, err := os.ReadFile(staged + sfx); err == nil && bytes.Contains(b, []byte(relocKeyA)) {
						t.Errorf("the plain key is in the staged %s", filepath.Base(staged+sfx))
					}
				}
			} else if got == stored || got == "" || got == relocKeyA {
				t.Fatalf("untrusted key was not replaced by a re-entry marker")
			}
			if err := ApplyStaged(ctx, e.cur); err != nil {
				t.Fatal(err)
			}
			st, err := db.Open(filepath.Join(e.cur, DBName))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			p, err := st.GetProvider(ctx, "p1")
			if err != nil {
				t.Fatal(err)
			}
			v, ok, _ := st.GetKV(ctx, colab.KVCredential)
			if kept {
				if p.APIKey != relocKeyA || !ok || v != cred {
					t.Fatalf("imported credentials: %q %v %q", p.APIKey, ok, v)
				}
			} else {
				ids, kv, err := st.(db.SecretInspector).UnreadableSecrets(ctx)
				if p.APIKey != "" || ok || err != nil || strings.Join(ids, ",") != "p1" || strings.Join(kv, ",") != colab.KVCredential {
					t.Fatalf("unreadable import: %q %v %v %v %v", p.APIKey, ok, ids, kv, err)
				}
			}
			if paused, ok, _ := st.GetKV(ctx, "import.dispatch_paused"); !ok || paused != "1" {
				t.Fatalf("import did not persist dispatch pause: %q %v", paused, ok)
			}
			if o, _, _ := st.GetKV(ctx, model.KVOnboardingState); !strings.Contains(o, "welcome") {
				t.Errorf("onboarding not carried: %q", o)
			}
		})
	}
}

// makeOldBackup writes, as 3.1 left it, a database an import replaced:
// the Colab credential removed, a provider key in the clear.
func makeOldBackup(t *testing.T, dataDir, name, key string) string {
	t.Helper()
	dir := filepath.Join(dataDir, "backups")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	d, err := db.OpenDB(path)
	if err != nil {
		t.Fatal(err)
	}
	insertProvider(t, d, "p1", relocKeyB)
	if _, err := d.Exec(`UPDATE provider SET api_key = ? WHERE id = 'p1'`, key); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// sec3 L1: the databases earlier imports replaced lose their provider keys;
// other backups (the lead's stage copies, say) are left alone.
func TestScrubImportBackups(t *testing.T) {
	secrets.ResetForTest()
	ctx := context.Background()
	dir := t.TempDir()
	if n, err := ScrubImportBackups(ctx, dir); err != nil || n != 0 {
		t.Fatalf("no backups/: %d %v", n, err)
	}
	a := makeOldBackup(t, dir, "lectureflow-before-import-20261001-120000.db", relocKeyA)
	b := makeOldBackup(t, dir, "lectureflow-before-import-20261002-120000.db", relocKeyA)
	other := makeOldBackup(t, dir, "lectureflow-stage-v3.db", relocKeyA)
	if got := rawHolds(t, a, relocKeyA, relocKeyB); len(got) == 0 {
		t.Fatal("control: the backup does not hold the key")
	}
	n, err := ScrubImportBackups(ctx, dir)
	if err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	for _, p := range []string{a, b} {
		if got := rawHolds(t, p, relocKeyA, relocKeyB); len(got) > 0 {
			t.Errorf("%s still holds %v", filepath.Base(p), got)
		}
		if v := providerKey(t, p, "p1"); v != "" {
			t.Errorf("%s: key %q", filepath.Base(p), v)
		}
	}
	if v := providerKey(t, other, "p1"); v != relocKeyA {
		t.Errorf("another backup was changed: %q", v)
	}
	// again: nothing to find, nothing fails
	if n, err := ScrubImportBackups(ctx, dir); err != nil || n != 2 {
		t.Fatalf("second run: %d %v", n, err)
	}
}

// A move: the old directory's backups/ is scrubbed with its database.
func TestScrubOldDataDirScrubsBackups(t *testing.T) {
	secrets.ResetForTest()
	ctx := context.Background()
	e := newMoveEnv(t)
	bak := makeOldBackup(t, e.src, "lectureflow-before-import-20261001-120000.db", relocKeyA)
	if err := MoveDataDir(ctx, e.opts()); err != nil {
		t.Fatal(err)
	}
	e.fx.db.Close()
	if !exists(filepath.Join(e.dst, "backups", filepath.Base(bak))) {
		t.Fatal("the move did not take backups/ along")
	}
	if err := ScrubOldDataDir(ctx, e.src, e.dst); err != nil {
		t.Fatal(err)
	}
	if got := rawHolds(t, bak, relocKeyA); len(got) > 0 {
		t.Errorf("the old backup still holds %v", got)
	}
	// without the old database, its backups are still scrubbed
	os.Remove(filepath.Join(e.src, DBName))
	bak2 := makeOldBackup(t, e.src, "lectureflow-before-import-20261003-120000.db", relocKeyA)
	if err := ScrubOldDataDir(ctx, e.src, e.dst); err != nil {
		t.Fatal(err)
	}
	if got := rawHolds(t, bak2, relocKeyA); len(got) > 0 {
		t.Errorf("the second backup still holds %v", got)
	}
}

func TestReviewC01SameInstallationPlainKeyKeepsCredentials(t *testing.T) {
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	e := newImportEnv(t)
	key := bytes.Repeat([]byte{0x27}, secrets.KeySize)
	if err := secrets.SetKey(key); err != nil {
		t.Fatal(err)
	}
	writePlainKeyFile(t, e.src, key)
	const base = "https://llm.example.org"
	sealed, err := secrets.SealFor(db.SealPurposeProviderKey, db.ProviderKeyBinding("same", base), []byte(relocKeyA))
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.OpenDB(filepath.Join(e.src, DBName))
	if err != nil {
		t.Fatal(err)
	}
	insertProvider(t, d, "same", sealed)
	d.Close()
	if err := StageImport(context.Background(), ImportOptions{Src: e.src, DataDir: e.cur}); err != nil {
		t.Fatal(err)
	}
	got := providerKey(t, filepath.Join(e.cur, StagingDir, DBName), "same")
	plain, _, err := secrets.OpenAnyFor(db.SealPurposeProviderKey, db.ProviderKeyBinding("same", base), got)
	if err != nil || string(plain) != relocKeyA {
		t.Fatalf("same installation credential lost: %v", err)
	}
}

func TestReviewC01NestedSealsMatchReaderDepth(t *testing.T) {
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	if err := secrets.SetKey(bytes.Repeat([]byte{0x35}, secrets.KeySize)); err != nil {
		t.Fatal(err)
	}
	e := newImportEnv(t)
	const base = "https://llm.example.org"
	bind := db.ProviderKeyBinding("deep", base)
	inner, err := secrets.SealFor(db.SealPurposeProviderKey, bind, []byte(relocKeyA))
	if err != nil {
		t.Fatal(err)
	}
	second, err := secrets.SealFor(db.SealPurposeProviderKey, bind, []byte(inner))
	if err != nil {
		t.Fatal(err)
	}
	third, err := secrets.SealFor(db.SealPurposeProviderKey, bind, []byte(second))
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.OpenDB(filepath.Join(e.src, DBName))
	if err != nil {
		t.Fatal(err)
	}
	insertProvider(t, d, "deep", third)
	d.Close()
	if err := StageImport(context.Background(), ImportOptions{Src: e.src, DataDir: e.cur}); err != nil {
		t.Fatal(err)
	}
	if got := providerKey(t, filepath.Join(e.cur, StagingDir, DBName), "deep"); got != reenterCredential {
		t.Fatalf("three layers retained although the reader only opens two: %q", got)
	}
}

func TestImportTwoNestedSealsRemainUsable(t *testing.T) {
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	if err := secrets.SetKey(bytes.Repeat([]byte{0x39}, secrets.KeySize)); err != nil {
		t.Fatal(err)
	}
	e := newImportEnv(t)
	bind := db.ProviderKeyBinding("two", "https://llm.example.org")
	inner, err := secrets.SealFor(db.SealPurposeProviderKey, bind, []byte(relocKeyA))
	if err != nil {
		t.Fatal(err)
	}
	outer, err := secrets.SealFor(db.SealPurposeProviderKey, bind, []byte(inner))
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.OpenDB(filepath.Join(e.src, DBName))
	if err != nil {
		t.Fatal(err)
	}
	insertProvider(t, d, "two", outer)
	d.Close()
	if err := StageImport(context.Background(), ImportOptions{Src: e.src, DataDir: e.cur}); err != nil {
		t.Fatal(err)
	}
	got := providerKey(t, filepath.Join(e.cur, StagingDir, DBName), "two")
	if got == reenterCredential {
		t.Fatal("two valid layers were discarded")
	}
	first, _, err := secrets.OpenAnyFor(db.SealPurposeProviderKey, bind, got)
	if err != nil {
		t.Fatal(err)
	}
	if secrets.IsSealed(string(first)) {
		second, _, err := secrets.OpenAnyFor(db.SealPurposeProviderKey, bind, string(first))
		if err != nil {
			t.Fatal(err)
		}
		first = second
	}
	if string(first) != relocKeyA {
		t.Fatalf("two-layer value changed: %q", first)
	}
}

func TestImportPreviewPredictsCredentialDisposition(t *testing.T) {
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	e := newImportEnv(t)
	local := bytes.Repeat([]byte{0x31}, secrets.KeySize)
	foreign := bytes.Repeat([]byte{0x41}, secrets.KeySize)
	if err := secrets.SetKey(local); err != nil {
		t.Fatal(err)
	}
	kept, err := secrets.SealFor(db.SealPurposeProviderKey, db.ProviderKeyBinding("kept", "https://llm.example.org"), []byte(relocKeyA))
	if err != nil {
		t.Fatal(err)
	}
	if err := secrets.SetKey(foreign); err != nil {
		t.Fatal(err)
	}
	lost, err := secrets.SealFor(db.SealPurposeProviderKey, db.ProviderKeyBinding("lost", "https://llm.example.org"), []byte(relocKeyB))
	if err != nil {
		t.Fatal(err)
	}
	ssh, err := secrets.SealFor(db.SealPurposeKV, "remote.ssh.key.srv", []byte("test-only-private-key"))
	if err != nil {
		t.Fatal(err)
	}
	if err := secrets.SetKey(local); err != nil {
		t.Fatal(err)
	}
	d, err := db.OpenDB(filepath.Join(e.src, DBName))
	if err != nil {
		t.Fatal(err)
	}
	insertProvider(t, d, "kept", kept)
	insertProvider(t, d, "lost", lost)
	insertProvider(t, d, "plain", relocKeyA)
	if _, err := d.Exec(`INSERT INTO kv(key,value) VALUES('colab.credential','test-only-authorization'),('remote.ssh.key.srv',?)`, ssh); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO remote_server(id,name,host,port,username,key_ref,public_key,created_at,updated_at) VALUES('srv','Srv','ssh.example.invalid',22,'u','remote.ssh.key.srv','','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	info, err := CheckImportSource(context.Background(), e.src)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, p := range info.Destinations.Providers {
		got[p.Name[2:]] = p.Credential
	}
	// insertProvider uses the display name "P <id>".
	for name, want := range map[string]string{"kept": "retained", "lost": "discarded", "plain": "discarded"} {
		if got[name] != want {
			t.Errorf("%s: preview says %q, want %q", name, got[name], want)
		}
	}
	if info.Destinations.ColabCredential != "discarded" {
		t.Errorf("Colab: %q", info.Destinations.ColabCredential)
	}
	if len(info.Destinations.RemoteCredentials) != 1 || info.Destinations.RemoteCredentials[0].Credential != "discarded" {
		t.Errorf("SSH: %+v", info.Destinations.RemoteCredentials)
	}
	if err := StageImport(context.Background(), ImportOptions{Src: e.src, DataDir: e.cur, Reviewed: &info.Destinations}); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(e.cur, StagingDir, DBName)
	if got := providerKey(t, staged, "lost"); got != reenterCredential {
		t.Errorf("lost key imported: %q", got)
	}
	if got := providerKey(t, staged, "plain"); got != reenterCredential {
		t.Errorf("plain key imported: %q", got)
	}
	if got := providerKey(t, staged, "kept"); got == reenterCredential {
		t.Error("kept key discarded")
	}
}
