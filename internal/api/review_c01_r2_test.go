// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// Independent review of C01, round 2: what was previewed is what is imported
// (TOCTOU between POST /api/app/import-preview and POST /api/app/import). A
// failing test here is a review finding, not a flaky test.

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"lectureflow/internal/db"
	"lectureflow/internal/relocate"
	"lectureflow/internal/secrets"
)

// r2Refused: the import must not start (202) after the change.
func r2Refused(t *testing.T, e *ddEnv, src, review string) {
	t.Helper()
	res, body := e.req("POST", "/api/app/import", map[string]string{"path": src, "review": review})
	if res.StatusCode == http.StatusAccepted {
		e.waitRun()
		t.Fatalf("import started after the source changed since the preview: %s", body)
	}
	if res.StatusCode != http.StatusBadRequest || errCode(t, body) != "data_import.review_required" {
		t.Logf("refused otherwise: %d %s", res.StatusCode, body)
	}
}

func TestReviewC01R2ReviewTokenAfterPreviewChanges(t *testing.T) {
	t.Run("data key file added", func(t *testing.T) {
		e := newDDEnv(t)
		src := devDataDir(t)
		e.pick(src)
		review := reviewImport(t, e, src)
		kf := `{"format":"lectureflow-datakey","version":1,"protection":"file","key":"QkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkI="}`
		if err := os.WriteFile(filepath.Join(src, secrets.KeyFileName), []byte(kf), 0o600); err != nil {
			t.Fatal(err)
		}
		r2Refused(t, e, src, review)
	})
	t.Run("one byte of a kv value", func(t *testing.T) {
		e := newDDEnv(t)
		src := devDataDir(t)
		e.pick(src)
		review := reviewImport(t, e, src)
		d, err := db.OpenDB(filepath.Join(src, relocate.DBName))
		if err != nil {
			t.Fatal(err)
		}
		_, err = d.Exec(`INSERT INTO kv(key,value) VALUES('colab.credential','x')`)
		d.Close()
		if err != nil {
			t.Fatal(err)
		}
		r2Refused(t, e, src, review)
	})
	t.Run("folder replaced at the same path", func(t *testing.T) {
		e := newDDEnv(t)
		src := devDataDir(t)
		other := devDataDir(t)
		d, err := db.OpenDB(filepath.Join(other, relocate.DBName))
		if err != nil {
			t.Fatal(err)
		}
		_, err = d.Exec(`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('p','Relay','openai','https://relay.example.invalid/v1','','2026-01-01T00:00:00Z')`)
		d.Close()
		if err != nil {
			t.Fatal(err)
		}
		e.pick(src)
		review := reviewImport(t, e, src)
		if err := os.Rename(src, src+".previewed"); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(other, src); err != nil {
			t.Fatal(err)
		}
		r2Refused(t, e, src, review)
	})
}
