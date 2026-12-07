// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"lectureflow/internal/config"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
)

// newEnvWith replaces every configured provider with llmtest's explicit
// loopback URL and synthetic key. Also isolate the diagnostic secret list.
func clearDiagnosticTestEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"DEEPSEEK_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"} {
		t.Setenv(name, "")
	}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		k := strings.ToUpper(name)
		if strings.HasSuffix(k, "_API_KEY") || strings.HasSuffix(k, "_TOKEN") || strings.HasSuffix(k, "_SECRET") {
			t.Setenv(name, "")
		}
	}
}

func TestDiagnosticsOmitProviderURLSignature(t *testing.T) {
	clearDiagnosticTestEnv(t)
	stubAppInfo(t)
	e := newEnv(t)
	e.srv.diag.waitStartup()
	const marker = "sample-only-signature"
	name, typ := "Fixture endpoint", "openai"
	base := "http://127.0.0.1:9/private-path?sig=" + marker
	_, err := e.set.CreateProvider(context.Background(), settings.ProviderInput{Name: &name, Type: &typ, BaseURL: &base})
	if err != nil {
		t.Fatal(err)
	}
	resp, body := e.do("POST", "/api/app/diagnostics", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("diagnostic export returned %d", resp.StatusCode)
	}
	files := unzipAll(t, body)
	if _, ok := files["app-settings.json"]; !ok {
		t.Fatal("missing app-settings.json in diagnostic ZIP")
	}
	var snapshot struct{ Settings Settings }
	if err := json.Unmarshal([]byte(files["app-settings.json"]), &snapshot); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, p := range snapshot.Settings.Providers {
		if p.Name == name {
			found = p.BaseURL == "http://127.0.0.1:9"
		}
	}
	if !found {
		t.Fatal("missing expected provider origin")
	}
	var interactive Settings
	e.call("GET", "/api/settings", nil, http.StatusOK, &interactive)
	found = false
	for _, p := range interactive.Providers {
		if p.Name == name {
			found = p.BaseURL == base
		}
	}
	if !found {
		t.Fatal("missing full address in interactive settings")
	}
	for filename, contents := range files {
		if strings.Contains(contents, marker) {
			t.Errorf("%s retained the synthetic URL signature", filename)
		}
	}
}

func TestDiagnosticsOmitLoginBinding(t *testing.T) {
	clearDiagnosticTestEnv(t)
	stubAppInfo(t)
	const marker = "testloginbinding234567abcd"
	fake := newFakeSubs()
	e := newSubEnv(t, fake)
	e.srv.diag.waitStartup()
	provider := e.chatgptProvider("Fixture login")
	fake.setAccount(subauth.Account{ProviderID: provider.ID, State: subauth.AuthSignedIn, LoginBinding: marker})
	compat := e.codexProvider("Fixture compat")
	fake.setAccount(subauth.Account{ProviderID: compat.ID, State: subauth.AuthSignedIn, LoginBinding: marker + "compat"})
	var view Settings
	e.call("GET", "/api/settings", nil, http.StatusOK, &view)
	want := map[string]string{provider.ID: marker, compat.ID: marker + "compat"}
	for _, p := range view.Providers {
		if binding, ok := want[p.ID]; ok && p.Auth != nil && p.Auth.LoginBinding == binding {
			delete(want, p.ID)
		}
	}
	if len(want) != 0 {
		t.Fatal("interactive OAuth views must include their own login binding")
	}
	resp, body := e.do("POST", "/api/app/diagnostics", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("diagnostic export returned %d", resp.StatusCode)
	}
	files := unzipAll(t, body)
	if !strings.Contains(files["app-settings.json"], "Fixture login") {
		t.Fatal("missing fixture provider in diagnostic export")
	}
	if !strings.Contains(files["app-settings.json"], "Fixture compat") || strings.Contains(files["app-settings.json"], "login_binding") || strings.Contains(files["app-settings.json"], marker) {
		t.Error("app-settings.json retained the local sign-in binding")
	}
}

func TestDiagnosticsLegacyAddressFields(t *testing.T) {
	clearDiagnosticTestEnv(t)
	e := newEnv(t)
	e.srv.diag.waitStartup()
	e.srv.set = nil
	e.cfg.ComponentsManifestURL = "https://fixture:pass@mirror.invalid:8443/manifest?signature=fixture#fragment"
	e.cfg.LLM.Providers = map[string]config.Provider{
		"valid":   {BaseURL: "http://[::1]:1234/path"},
		"invalid": {BaseURL: "https://%zz/fixture"},
	}
	cfg := e.srv.diagnosticConfig().(map[string]any)
	if cfg["components_manifest_url"] != "https://mirror.invalid:8443" {
		t.Fatal("manifest origin missing")
	}
	providers := cfg["llm"].(map[string]any)["providers"].(map[string]any)
	if providers["valid"].(map[string]any)["base_url"] != "http://[::1]:1234" {
		t.Fatal("valid provider origin missing")
	}
	if _, ok := providers["invalid"].(map[string]any)["base_url"]; ok {
		t.Fatal("invalid address was exported")
	}
}

// A stage using a loopback provider. Return the request's actual error to
// the scheduler, which records the failed transition and writes "job failed".
type failedProviderStage struct {
	fakeStage
	base   string
	client *http.Client
}

func (stage *failedProviderStage) Run(ctx context.Context, _ string, _ func(float64)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, stage.base, nil)
	if err != nil {
		return sched.Permanent(err)
	}
	resp, err := stage.client.Do(req)
	if resp != nil {
		resp.Body.Close()
	}
	return sched.Permanent(err)
}

func TestFailedJobLogInDiagnostics(t *testing.T) {
	clearDiagnosticTestEnv(t)
	stubAppInfo(t)
	endpoint := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	defer endpoint.Close()
	const suffix = "/fixture-job-path?state=fixture-job-query#fixture-job-fragment"
	stage := &failedProviderStage{fakeStage: fakeStage{name: model.StagePrep}, client: endpoint.Client(), base: endpoint.URL + suffix}
	e := newEnvWith(t, envConfig{sched: fastScan(stage)})
	e.srv.diag.waitStartup()
	name, typ := "Fixture failure", "openai"
	p, err := e.set.CreateProvider(t.Context(), settings.ProviderInput{Name: &name, Type: &typ, BaseURL: &stage.base})
	if err != nil || p.BaseURL != stage.base {
		t.Fatalf("fixture provider: %v", err)
	}
	dir := filepath.Join(e.cfg.DataDir, "logs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "lectureflow.log")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(file, nil)))
	defer slog.SetDefault(previous)
	if err := e.sc.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	stop := sync.OnceFunc(e.sc.Stop)
	defer stop()
	l := e.lecture(e.course("Fixture course").ID, "Fixture lecture")
	e.waitStage(l.ID, model.StagePrep, model.StatusFailed)
	job, err := e.st.GetCurrentJob(t.Context(), model.ScopeLecture, l.ID, model.StagePrep)
	if err != nil {
		t.Fatal(err)
	}
	// Stop waits for the log write following the committed failed status.
	stop()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), stage.base) || !strings.Contains(string(raw), "job failed") || !strings.Contains(string(raw), job.ID) {
		t.Fatal("scheduler did not write the job failure and original request URL")
	}
	resp, body := e.do("POST", "/api/app/diagnostics", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("diagnostics status %d", resp.StatusCode)
	}
	files := unzipAll(t, body)
	line := files["logs/lectureflow.log"]
	for _, want := range []string{"job failed", job.ID, endpoint.URL, "EOF"} {
		if !strings.Contains(line, want) {
			t.Errorf("exported failure lacks %q", want)
		}
	}
	for name, content := range files {
		for _, marker := range []string{"fixture-job-path", "fixture-job-query", "fixture-job-fragment"} {
			if strings.Contains(content, marker) {
				t.Errorf("%s retained %s", name, marker)
			}
		}
	}
}

func TestDiagnosticProviderAndCredentialRulesCompose(t *testing.T) {
	clearDiagnosticTestEnv(t)
	const label = "Fixture.Login@example.invalid"
	fake := newFakeSubs()
	e := newSubEnv(t, fake)
	e.srv.diag.waitStartup()
	login := e.chatgptProvider("Fixture session")
	fake.setAccount(subauth.Account{ProviderID: login.ID, State: subauth.AuthSignedIn, Label: label})
	name, typ, base := "Fixture URL", "openai", "https://provider.example.invalid/v1"
	if _, err := e.set.CreateProvider(t.Context(), settings.ProviderInput{Name: &name, Type: &typ, BaseURL: &base}); err != nil {
		t.Fatal(err)
	}
	scrubURL := e.srv.diagnosticProviderText()
	red := e.srv.redactor(t.Context())
	for _, tc := range []struct{ in, want string }{
		{`err="https:\/\/provider.example.invalid\/private?code=x\u0026z=y#frag" body="{\"password\":\"fixture private\"}" exit code=1`, `err="https://provider.example.invalid" body="{\"password\":\"<redacted>\"}" exit code=1`},
		{`https://provider.example.invalid/a%zz?code=x account FIXTURE.LOGIN@EXAMPLE.INVALID`, `https://provider.example.invalid account <redacted>`},
		{`{"error":"https:\/\/provid\u0065r.example.invalid\/path\u2028private?state=hidden","status":407}`, `{"error":"https://provider.example.invalid","status":407}`},
		{`https://fixture:FIXTURE.LOGIN@EXAMPLE.INVALID@other.invalid/path?state=fixture-other&keep=yes`, `https://<redacted>@other.invalid/path?state=<redacted>&keep=yes`},
		{`https://fixture:<redacted>@provider.example.invalid/private?sig=fixture`, `https://provider.example.invalid`},
		{`https://fixture:<redacted>@other.invalid/path?keep=yes`, `https://<redacted>@other.invalid/path?keep=yes`},
	} {
		got := string(red.apply(scrubURL([]byte(tc.in))))
		if got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
		if twice := string(red.apply(scrubURL([]byte(got)))); twice != got {
			t.Errorf("second pass changed %q to %q", got, twice)
		}
	}
}
