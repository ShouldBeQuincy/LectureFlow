// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package relocate

import (
	"context"
	"path/filepath"
	"testing"
)

// ccli-step3: the Claude Code CLI's two kv settings (settings.KVClaudeCLIPath,
// settings.KVClaudeCLIIgnoreEnv; written out here, relocate does not import
// settings) belong to this installation.
var claudeCLIKVKeys = []string{"claude_cli.path", "claude_cli.ignore_env"}

func TestClaudeCLIKVKeysAreTheInstallations(t *testing.T) {
	for _, k := range claudeCLIKVKeys {
		if !installKV(k) || importedKV(k) {
			t.Errorf("%s: installation %v, imported %v; want installation only", k, installKV(k), importedKV(k))
		}
	}
}

// An import keeps this installation's CLI path and switch, and never takes
// the imported database's (another machine's path), also when this
// installation has none.
func TestImportKeepsTheClaudeCLISettings(t *testing.T) {
	for _, withCurrent := range []bool{true, false} {
		ctx := context.Background()
		e := newImportEnv(t)
		cur := map[string]string{"claude_cli.path": `C:\Tools\this-machine\claude.exe`, "claude_cli.ignore_env": "0"}
		if withCurrent {
			cd, err := openDB(filepath.Join(e.cur, DBName), false)
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range cur {
				if _, err := cd.Exec("INSERT INTO kv (key, value) VALUES (?, ?)", k, v); err != nil {
					t.Fatal(err)
				}
			}
			cd.Close()
		}
		editSource(t, e,
			`INSERT INTO kv (key, value) VALUES ('claude_cli.path', '/home/other/.local/bin/claude')`,
			`INSERT INTO kv (key, value) VALUES ('claude_cli.ignore_env', '1')`)
		if err := StageImport(ctx, ImportOptions{Src: e.src, DataDir: e.cur}); err != nil {
			t.Fatal(err)
		}
		if err := ApplyStaged(ctx, e.cur); err != nil {
			t.Fatal(err)
		}
		d, err := openDB(filepath.Join(e.cur, DBName), true)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range claudeCLIKVKeys {
			var v string
			err := d.QueryRow("SELECT value FROM kv WHERE key = ?", k).Scan(&v)
			switch {
			case withCurrent && (err != nil || v != cur[k]):
				t.Errorf("%s = %q (%v), want this installation's %q", k, v, err, cur[k])
			case !withCurrent && err == nil:
				t.Errorf("%s = %q taken from the imported database", k, v)
			}
		}
		d.Close()
	}
}
