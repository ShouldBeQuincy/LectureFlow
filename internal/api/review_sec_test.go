// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

// Independent review of the security line (B-02, B-04), 2026-12-07: the
// provider's address in every member of the diagnostics zip, and the
// interactive views after an export. Made-up values only.

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"lectureflow/internal/settings"
	"lectureflow/internal/subauth"
)

// A provider whose address carries a marker in every part, probed, tested
// and checked (all fail: nothing listens), then exported: no member of the
// diagnostics zip holds a marker — not the settings' address, not the error
// of the last model probe (app-settings.json), not the connection check
// (checks.json), not a logged request.
func TestReviewSecDiagnosticsAddressMarkersEverywhere(t *testing.T) {
	clearDiagnosticTestEnv(t)
	stubAppInfo(t)
	e := newEnv(t)
	e.srv.diag.waitStartup()
	// a port nothing listens on
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	const (
		mUser, mPass, mPath, mQuery, mSecond, mFrag = "fixtureuser0", "fixturepass0", "fixturepath0", "fixturequery0", "fixturesecond0", "fixturefrag0"
	)
	base := "http://a&" + mUser + ":" + mPass + "@127.0.0.1:" + strconv.Itoa(port) + "/" + mPath + "/v1?sig=" + mQuery + "&x=" + mSecond + "#" + mFrag
	name, typ := "Fixture endpoint", "openai"
	p, err := e.set.CreateProvider(context.Background(), settings.ProviderInput{Name: &name, Type: &typ, BaseURL: &base})
	if err != nil {
		t.Fatal(err)
	}
	var pm ProviderModels
	e.call("POST", "/api/providers/"+p.ID+"/models", nil, http.StatusOK, &pm)
	var pt ProviderTest
	e.call("POST", "/api/providers/"+p.ID+"/test", nil, http.StatusOK, &pt)
	// the environment checks of the diagnostics page test the providers the
	// roles use (checks.json)
	var sv Settings
	e.call("PUT", "/api/settings/roles/translate", RoleInput{ProviderID: p.ID, Model: "fixture-model"}, http.StatusOK, &sv)
	var sys System
	e.call("POST", "/api/system/recheck", nil, http.StatusOK, &sys)
	if !strings.Contains(pm.Error, mQuery) || !strings.Contains(pt.Error, mQuery) {
		t.Fatalf("the failed requests do not quote the address: %q, %q", pm.Error, pt.Error)
	}
	// a log line as a failed request would be logged: built here from the
	// real error text above (these requests log nothing themselves)
	logs := filepath.Join(e.cfg.DataDir, "logs")
	if err := os.MkdirAll(logs, 0o755); err != nil {
		t.Fatal(err)
	}
	line := "time=2026-12-07T10:00:00Z level=WARN msg=\"request failed\" err=" + strconv.Quote(pm.Error) + "\n"
	if err := os.WriteFile(filepath.Join(logs, "lectureflow.log"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}

	resp, body := e.do("POST", "/api/app/diagnostics", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("diagnostic export returned %d", resp.StatusCode)
	}
	files := unzipAll(t, body)
	for fn, contents := range files {
		for _, m := range []string{mUser, mPass, mPath, mQuery, mSecond, mFrag} {
			if i := strings.Index(contents, m); i >= 0 {
				from, to := max(0, i-120), min(len(contents), i+len(m)+40)
				t.Errorf("%s holds %q: …%s…", fn, m, contents[from:to])
			}
		}
	}
	// the errors stay, with the provider's origin
	origin := "http://127.0.0.1:" + strconv.Itoa(port)
	for _, fn := range []string{"app-settings.json", "checks.json", "logs/lectureflow.log"} {
		if !strings.Contains(files[fn], origin+`\"`) || !strings.Contains(files[fn], "dial tcp") {
			t.Errorf("%s lost the failed request: %s", fn, files[fn])
		}
	}
	// the interactive view is unchanged by the export
	var view Settings
	e.call("GET", "/api/settings", nil, http.StatusOK, &view)
	found := false
	for _, v := range view.Providers {
		if v.ID == p.ID {
			found = v.BaseURL == strings.TrimRight(base, "/")
		}
	}
	if !found {
		t.Errorf("the settings page no longer gets the full address after an export")
	}
}

// B-04: after an export, the interactive views still carry the sign-in
// binding and the account label (the export must not clear them in a view
// the page shares), and the export has neither, in any member.
func TestReviewSecDiagnosticsLeaveInteractiveAccountView(t *testing.T) {
	clearDiagnosticTestEnv(t)
	stubAppInfo(t)
	const marker, label = "reviewloginbinding0123456", "fixture-account@example.invalid"
	fake := newFakeSubs()
	e := newSubEnv(t, fake)
	e.srv.diag.waitStartup()
	official := e.chatgptProvider("Fixture login")
	compat := e.codexProvider("Fixture compat")
	fake.setAccount(subauth.Account{ProviderID: official.ID, State: subauth.AuthSignedIn, LoginBinding: marker + "a", Label: label})
	fake.setAccount(subauth.Account{ProviderID: compat.ID, State: subauth.AuthSignedIn, LoginBinding: marker + "b", Label: label})
	check := func(when string) {
		t.Helper()
		var view Settings
		e.call("GET", "/api/settings", nil, http.StatusOK, &view)
		var list []ProviderView
		e.call("GET", "/api/providers", nil, http.StatusOK, &list)
		for what, ps := range map[string][]ProviderView{"settings": view.Providers, "providers": list} {
			n := 0
			for _, p := range ps {
				if p.ID != official.ID && p.ID != compat.ID {
					continue
				}
				if p.Auth == nil || !strings.HasPrefix(p.Auth.LoginBinding, marker) || p.Auth.AccountLabel != label {
					t.Errorf("%s, %s: %s has auth %+v", when, what, p.Name, p.Auth)
				}
				n++
			}
			if n != 2 {
				t.Errorf("%s, %s: %d sign-in providers", when, what, n)
			}
		}
	}
	check("before the export")
	for i := 0; i < 2; i++ {
		resp, body := e.do("POST", "/api/app/diagnostics", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("diagnostic export returned %d", resp.StatusCode)
		}
		for fn, contents := range unzipAll(t, body) {
			for _, m := range []string{marker, "login_binding", label, "fixture-account"} {
				if strings.Contains(contents, m) {
					t.Errorf("%s holds %q", fn, m)
				}
			}
		}
		check("after export " + strconv.Itoa(i+1))
	}
}
