// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type endlessBody struct{ read int }

func (b *endlessBody) Read(p []byte) (int, error) {
	if b.read >= 2<<20 {
		return 0, errors.New("unbounded body read")
	}
	n := copy(p, bytes.Repeat([]byte("x"), len(p)))
	b.read += n
	return n, nil
}

func TestLaunchBoundsEndlessBody(t *testing.T) {
	e := newEnv(t)
	l := e.draft(e.course("endless-body").ID, "launch")
	body := &endlessBody{}
	req := httptest.NewRequest(http.MethodPost, "/api/lectures/"+l.ID+"/launch", body)
	req.SetPathValue("id", l.ID)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { e.srv.launchLecture(w, req); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("launch did not answer promptly")
	}
	if w.Code != http.StatusOK || body.read > 1<<20 {
		t.Fatalf("status %d, read %d bytes", w.Code, body.read)
	}
}

func TestLaunchWithConnectionCloseAndBody(t *testing.T) {
	e := newEnv(t)
	l := e.draft(e.course("close-body").ID, "launch")
	req, err := http.NewRequest(http.MethodPost, e.ts.URL+"/api/lectures/"+l.ID+"/launch", strings.NewReader(strings.Repeat("x", 128<<10)))
	if err != nil {
		t.Fatal(err)
	}
	req.Close = true
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if _, err := io.Copy(io.Discard, res.Body); err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("launch status %d", res.StatusCode)
	}
}
