// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package fetch

// Independent review of C01, round 2: the download queue's local
// continuation while an imported library is paused (the author's open item).
// A failing test here is a review finding, not a flaky test.

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

type pauseReadErrorStore struct{ Store }

func (pauseReadErrorStore) GetKV(ctx context.Context, key string) (string, bool, error) {
	if key == "import.dispatch_paused" {
		return "", false, errors.New("test-only pause read failure")
	}
	return "", false, nil
}

func TestImportPauseReadErrorStopsDownloadQueue(t *testing.T) {
	dir := t.TempDir()
	st, err := db.Open(filepath.Join(dir, "lectureflow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	q := New(Options{Store: pauseReadErrorStore{st.(Store)}, DataDir: dir, MinFree: -1})
	if err := q.Start(context.Background()); err == nil || err.Error() != "test-only pause read failure" {
		t.Fatalf("pause read error: %v", err)
	}
}

func TestReviewC01R2PausedImportDoesNotContinueDownloads(t *testing.T) {
	for _, paused := range []string{"1", "0"} {
		t.Run("paused="+paused, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			st, err := db.Open(filepath.Join(dir, "lectureflow.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if err := st.CreateCourse(ctx, model.Course{ID: "C1", Name: "C"}); err != nil {
				t.Fatal(err)
			}
			fs := st.(Store)
			now := time.Now().UTC().Format(time.RFC3339)
			id, err := fs.InsertDownloadTask(ctx, db.DownloadTask{Platform: "generic", SessionID: "s1", ProfileID: "generic", CourseID: "C1", Title: "T",
				TracksJSON: `[{"kind":"file","format":"mp4","role":"av","label":"a","host":"media.example.invalid","path":""}]`, State: "importing",
				BytesTotal: -1, CreatedAt: now, UpdatedAt: now})
			if err != nil {
				t.Fatal(err)
			}
			// the task's file is complete on disk (what a local continuation imports)
			media := filepath.Join(dir, "downloads", strconv.FormatInt(id, 10), "media.mp4")
			if err := os.MkdirAll(filepath.Dir(media), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(media, []byte("test-only media"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := st.SetKV(ctx, "import.dispatch_paused", paused); err != nil {
				t.Fatal(err)
			}
			var imports, launches atomic.Int32
			q := New(Options{Store: fs, DataDir: dir, MinFree: -1,
				Launcher: func(string, []string, io.Writer) (Process, error) {
					launches.Add(1)
					return nil, errors.New("review: no aria2c")
				},
				Import: func(context.Context, ImportRequest) (ImportResult, error) {
					imports.Add(1)
					return ImportResult{}, errors.New("review: no import")
				},
			})
			if err := q.Start(ctx); err != nil {
				t.Fatal(err)
			}
			defer q.Close(2 * time.Second)
			moved := func() bool {
				rec, err := fs.GetDownloadTask(ctx, id)
				return imports.Load() > 0 || (err == nil && rec.State != "needs_refresh")
			}
			if paused == "1" {
				time.Sleep(400 * time.Millisecond)
				if moved() || launches.Load() > 0 {
					t.Errorf("paused: the imported download went on locally (imports %d, launches %d)", imports.Load(), launches.Load())
				}
				return
			}
			for deadline := time.Now().Add(3 * time.Second); !moved(); time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("control: not paused, the complete download did not go on (the harness sees nothing)")
				}
			}
		})
	}
}
