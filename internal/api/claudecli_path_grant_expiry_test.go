// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/settings"
)

func TestClaudeCLISettingsDesktopUnsavedPickExpires(t *testing.T) {
	d := newCLIDesktop(t)
	start := time.Unix(7_000_000, 0)
	var elapsed atomic.Int64
	d.srv.grants.now = func() time.Time { return start.Add(time.Duration(elapsed.Load())) }

	saved := testCLIExe(t)
	d.grant(saved)
	status, _, body := d.put(map[string]any{"path": saved, "ignore_env": true})
	if status != http.StatusOK || d.granted(saved) {
		t.Fatalf("save original path: %d %s, grant remaining: %t", status, body, d.granted(saved))
	}

	picked := filepath.Join(t.TempDir(), "claude.exe")
	if err := os.WriteFile(picked, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	d.grant(picked)
	if !d.granted(picked) {
		t.Fatal("the new pick did not receive a grant")
	}
	elapsed.Store(int64(10 * time.Minute))
	status, _, body = d.put(map[string]any{"path": picked, "ignore_env": false})
	wantErr(t, "save expired pick", status, body, http.StatusForbidden, CodeClaudeCLIPathNotGranted)

	checkStored := func(wantIgnoreEnv string) {
		t.Helper()
		for key, want := range map[string]string{settings.KVClaudeCLIPath: saved, settings.KVClaudeCLIIgnoreEnv: wantIgnoreEnv} {
			value, ok, err := d.st.GetKV(t.Context(), key)
			if err != nil || !ok || value != want {
				t.Fatalf("stored %s = %q, present %t, err %v; want %q", key, value, ok, err, want)
			}
		}
	}
	checkStored("1")

	status, body = d.send("GET", "/api/settings/claude-cli", nil)
	var shown ClaudeCLISettings
	if status != http.StatusOK || json.Unmarshal(body, &shown) != nil || shown.Path != saved || !shown.IgnoreEnv {
		t.Fatalf("display saved settings: %d %s", status, body)
	}
	status, updated, body := d.put(map[string]any{"ignore_env": false})
	if status != http.StatusOK || updated.Path != saved || updated.IgnoreEnv {
		t.Fatalf("change only ignore_env: %d %s", status, body)
	}
	checkStored("0")
}
