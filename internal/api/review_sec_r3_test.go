// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// Independent review of the security line, rounds 2 and 3 (2026-12-07): the
// application's own log attributes in the diagnostics text, and the rows an
// import leaves for re-entry on the paths that send requests. Made-up
// values only.

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"lectureflow/internal/db"
)

// The application writes its error codes and states as the attributes
// "code" and "state" of its log lines (slog's text handler: code=…,
// state=…). They are what a diagnostics export is read for and are no
// sign-in value: the export keeps them, and still takes a sign-in's code or
// state out, in a query, a form or as a long opaque value.
func TestReviewSecR3DiagnosticsKeepLogCodesAndStates(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}))
	log.Warn("colab: startup", "code", "colab.runtime_unavailable", "err", "no runtime")
	log.Warn("downloads: task stopped", "task", "t1", "state", "failed", "code", "fetch.http_403", "detail", "x")
	log.Warn("claude cli: not ready", "provider", "p1", "state", "signed_out", "code", "llm.cli_signed_out")
	log.Info("ssh server: not ready", "device", "d1", "state", "key_changed", "code", "remote.offline", "class", "network")
	log.Info("subscription account", "provider", "p1", "state", "signing_in")
	log.Info("device self-test ended", "device", "gpu0", "state", "available")
	log.Warn("worker exited", "code", 3221225477)
	log.Warn("request failed", "code", "ECONNREFUSED")
	r := &redactor{}
	for _, line := range append(strings.Split(strings.TrimSpace(buf.String()), "\n"),
		"exit code=0xC0000005",
		"state=translating -> state=completed",
		"exit code=1 state=running code=500",
	) {
		if got := string(r.apply([]byte(line))); got != line {
			t.Errorf("a log line of the application lost its code or state:\n  in:  %s\n  out: %s", line, got)
		}
	}
	// the same lines as the application's log file, in the exported zip
	clearDiagnosticTestEnv(t)
	stubAppInfo(t)
	e := newEnv(t)
	e.srv.diag.waitStartup()
	logs := filepath.Join(e.cfg.DataDir, "logs")
	if err := os.MkdirAll(logs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logs, "lectureflow.log"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, body := e.do("POST", "/api/app/diagnostics", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("diagnostic export returned %d", resp.StatusCode)
	}
	exported := unzipAll(t, body)["logs/lectureflow.log"]
	for _, want := range []string{"code=colab.runtime_unavailable", "state=failed code=fetch.http_403", "state=signed_out code=llm.cli_signed_out",
		"state=key_changed code=remote.offline", "state=signing_in", "state=available", "code=3221225477", "code=ECONNREFUSED"} {
		if !strings.Contains(exported, want) {
			t.Errorf("the exported log lacks %q:\n%s", want, exported)
		}
	}
	// what a sign-in puts there is still taken out
	const opaque = "fixtureOpaque0123456789abcdefXYZ"
	for _, tc := range []struct{ in, want string }{
		{"code=" + opaque + " state=" + opaque, "code=<redacted> state=<redacted>"},
		{"code=4/0Afixture-_x", "code=<redacted>"},
		{"state=a1b2c3d4e5f60718", "state=<redacted>"},
		{"state=Zm9vYmFyYmF6", "state=<redacted>"},
		{"state=qwertyuiopasdfghjklzxcvbnmqwerty", "state=<redacted>"},
		{"code=colab.runtime_unavailable&code_verifier=" + opaque, "code=<redacted>&code_verifier=<redacted>"},
		{"GET /cb?code=short&state=idle HTTP/1.1", "GET /cb?code=<redacted>&state=<redacted> HTTP/1.1"},
	} {
		if got := string(r.apply([]byte(tc.in))); got != tc.want {
			t.Errorf("redact(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// An empty secret field stays empty in the export (as before these rules):
// "<redacted>" there would say a value is set.
func TestReviewSecR3EmptySecretFieldsStayEmpty(t *testing.T) {
	r := &redactor{}
	for _, tc := range []struct{ in, want string }{
		{`{"api_key": "", "password":"", "token": "", "n": 1}`, `{"api_key": "", "password":"", "token": "", "n": 1}`},
		{"{\"token\": \"\",\n\"next\": \"keep\"}", "{\"token\": \"\",\n\"next\": \"keep\"}"},
		{`body="{\"password\":\"\",\"ok\":1}"`, `body="{\"password\":\"\",\"ok\":1}"`},
		{`{"api_key": "x", "password":"a b"}`, `{"api_key": "<redacted>", "password":"<redacted>"}`},
		{`body="{\"password\":\"x\",\"ok\":1}"`, `body="{\"password\":\"<redacted>\",\"ok\":1}"`},
	} {
		if got := string(r.applyAs([]byte(tc.in), true)); got != tc.want {
			t.Errorf("redact(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// A provider row an import left for re-entry (api_key holds the marker) and
// one whose address the import emptied, on the paths of the settings page
// that send requests (the model probe, the connection test, the environment
// check): the marker never leaves, as a key or anywhere else in a request,
// and the row without an address fails before any request.
func TestReviewSecR3ReentryRowsOnRequestPaths(t *testing.T) {
	clearDiagnosticTestEnv(t)
	stubAppInfo(t)
	var mu sync.Mutex
	var seen []string
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var b strings.Builder
		b.WriteString(r.Method + " " + r.URL.String() + "\n")
		r.Header.Write(&b)
		b.Write(body)
		mu.Lock()
		seen = append(seen, b.String())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/models") {
			io.WriteString(w, `{"data":[{"id":"fixture-model"}]}`)
			return
		}
		io.WriteString(w, `{"model":"fixture-model","choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer endpoint.Close()
	e := newEnv(t)
	e.srv.diag.waitStartup()
	d, err := db.OpenDB(filepath.Join(e.dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	const marker = "enc:v2:reenter" // relocate.reenterCredential
	if _, err := d.Exec(`INSERT INTO provider(id,name,type,base_url,api_key,max_concurrency,rpm,balance_api,created_at) VALUES
		('reenter','Fixture reenter','openai',?,?,4,60,'none','2026-01-01T00:00:00Z'),
		('noaddr','Fixture no address','openai','',?,4,60,'none','2026-01-01T00:00:00Z')`, endpoint.URL+"/v1", marker, marker); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if err := e.set.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	var view Settings
	e.call("GET", "/api/settings", nil, http.StatusOK, &view)
	rows := 0
	for _, p := range view.Providers {
		if p.ID == "reenter" || p.ID == "noaddr" {
			rows++
			if p.KeyHint != "" {
				t.Errorf("%s: the settings page shows a key hint %q", p.ID, p.KeyHint)
			}
		}
	}
	if rows != 2 {
		t.Fatalf("the settings page lists %d of the two rows", rows)
	}
	requests := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
	for _, id := range []string{"noaddr", "reenter"} {
		var pm ProviderModels
		e.call("POST", "/api/providers/"+id+"/models", nil, http.StatusOK, &pm)
		var pt ProviderTest
		e.call("POST", "/api/providers/"+id+"/test", nil, http.StatusOK, &pt)
		var sv Settings
		e.call("PUT", "/api/settings/roles/translate", RoleInput{ProviderID: id, Model: "fixture-model"}, http.StatusOK, &sv)
		var sys System
		e.call("POST", "/api/system/recheck", nil, http.StatusOK, &sys)
		// the row without an address has nowhere to send to: both fail here
		if id == "noaddr" && (!strings.Contains(pm.Error, "unsupported protocol scheme") || pt.OK || pt.ErrorInfo == nil || pt.ErrorInfo.Code != "llm.probe.no_api_key") {
			t.Errorf("the row without an address: probe error %q, test ok=%t, %+v", pm.Error, pt.OK, pt.ErrorInfo)
		}
	}
	// the export waits for the environment check; it has no marker either
	resp, body := e.do("POST", "/api/app/diagnostics", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("diagnostic export returned %d", resp.StatusCode)
	}
	for fn, contents := range unzipAll(t, body) {
		if strings.Contains(contents, marker) {
			t.Errorf("%s holds the re-entry marker", fn)
		}
	}
	sent := requests()
	if len(sent) < 2 {
		t.Fatalf("the probe and the test of the re-entry row sent %d requests (a local address needs no key)", len(sent))
	}
	for _, req := range sent {
		// every request is the re-entry row's (its address has the path)
		if !strings.Contains(req, " /v1/") {
			t.Errorf("a request that is not the re-entry row's:\n%s", req)
		}
		if strings.Contains(req, "enc:") || strings.Contains(req, "reenter") || strings.Contains(strings.ToLower(req), "authorization:") {
			t.Errorf("a request carries the re-entry marker or an Authorization header:\n%s", req)
		}
	}
}
