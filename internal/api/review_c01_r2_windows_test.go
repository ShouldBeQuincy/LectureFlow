// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

//go:build windows

package api

// Independent review of C01, round 2: a directory junction re-pointed between
// the preview and the import. A failing test here is a review finding.

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/relocate"
)

func r2Junction(t *testing.T, link, target string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v %s", err, out)
	}
}

func TestReviewC01R2ReviewTokenJunctionRepointed(t *testing.T) {
	e := newDDEnv(t)
	a := devDataDir(t)
	b := devDataDir(t)
	d, err := db.OpenDB(filepath.Join(b, relocate.DBName))
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.Exec(`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('p','Relay','openai','https://relay.example.invalid/v1','','2026-01-01T00:00:00Z')`)
	d.Close()
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "library")
	r2Junction(t, link, a)
	e.pick(link)
	res, body := e.req("POST", "/api/app/import-preview", map[string]string{"path": link})
	if res.StatusCode != http.StatusOK {
		t.Logf("a junction is refused at the preview (safe): %d %s", res.StatusCode, body)
		return
	}
	var v struct {
		Review string `json:"review"`
	}
	if err := json.Unmarshal(body, &v); err != nil || v.Review == "" {
		t.Fatalf("preview: %s", body)
	}
	if err := os.Remove(link); err != nil { // the junction only
		t.Fatal(err)
	}
	r2Junction(t, link, b)
	r2Refused(t, e, link, v.Review)
}
