// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package relocate

// When SQLite cannot compact the database after rewriting an address,
// the import fails and leaves nothing to apply on the next start.

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"lectureflow/internal/secrets"
)

func TestReviewSecScrubFailureFailsTheImport(t *testing.T) {
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	e := newImportEnv(t)
	editSource(t, e, `INSERT INTO provider(id,name,type,base_url,api_key,created_at)
		VALUES('p1','P p1','openai','`+secRawURL+`','','2026-01-01T00:00:00Z')`)
	ctx := context.Background()
	info, err := CheckImportSource(ctx, e.src)
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(e.cur, StagingDir, DBName)
	// Another connection reads the staged copy from the moment it exists
	// and keeps its read transaction open: the WAL cannot be truncated.
	var reader *sql.DB
	var tx *sql.Tx
	release := func() {
		if tx != nil {
			tx.Rollback()
			tx = nil
		}
		if reader != nil {
			reader.Close()
			reader = nil
		}
	}
	defer release()
	progress := func(p Progress) {
		if p.Phase != PhaseVerifying || reader != nil {
			return
		}
		r, err := openDB(staged, true)
		if err != nil {
			t.Errorf("reader: %v", err)
			return
		}
		reader = r
		if tx, err = r.Begin(); err != nil {
			t.Errorf("reader: %v", err)
			return
		}
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM provider`).Scan(&n); err != nil {
			t.Errorf("reader: %v", err)
		}
	}
	err = StageImport(ctx, ImportOptions{Src: e.src, DataDir: e.cur, Reviewed: &info.Destinations, Progress: progress})
	t.Logf("StageImport: %v (code %s)", err, codeOf(err))
	if codeOf(err) != CodeCopyFailed {
		t.Fatalf("compaction failure: %v, want %s", err, CodeCopyFailed)
	}
	if _, statErr := os.Stat(filepath.Join(e.cur, StagingDir, ReadyMarker)); statErr == nil {
		t.Error("a READY marker was written")
	}
	release()
	if err := ApplyStaged(ctx, e.cur); err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(filepath.Join(e.cur, StagingDir)); statErr == nil {
		t.Error("the staging area is still there after the next start")
	}
	// the current library is the one from before
	d, err := openDB(filepath.Join(e.cur, DBName), true)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM provider WHERE id='p1'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("the current library holds the imported provider: %d, %v", n, err)
	}
}
