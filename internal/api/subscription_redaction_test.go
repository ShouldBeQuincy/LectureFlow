// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"log/slog"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/colab"
	"lectureflow/internal/fetch"
	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/oauthkit"
	"lectureflow/internal/subauth"
)

func TestDiagnosticsProductionLogValues(t *testing.T) {
	r := &redactor{}
	for _, codes := range [][]string{colab.ErrorCodes, fetch.ErrorCodes, llm.ErrorCodes, subauth.ErrorCodes} {
		for _, code := range codes {
			line := "level=WARN code=" + code
			if got := string(r.apply([]byte(line))); got != line {
				t.Errorf("log code: got %q, want %q", got, line)
			}
		}
	}
	for _, state := range []string{colab.LoginImporting, model.StatusCancelled, string(subauth.AuthSignedIn), string(oauthkit.StateExchanging)} {
		line := "level=INFO state=" + state
		if got := string(r.apply([]byte(line))); got != line {
			t.Errorf("log state: got %q, want %q", got, line)
		}
	}
}

func TestDiagnosticsOAuthValueContexts(t *testing.T) {
	// NewState encodes 32 random bytes using unpadded base64url. These
	// synthetic bytes encode as lowercase words separated by underscores.
	state := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x69, 0xb7, 0x3f}, 11)[:32])
	r := &redactor{}
	for _, tc := range []struct{ in, want string }{
		{"state=" + state, "state=" + state},
		{"?state=" + state + "&code=ok", "?state=<redacted>&code=<redacted>"},
		{"code_verifier=" + state, "code_verifier=<redacted>"},
		{"code=ok&state=" + state, "code=<redacted>&state=<redacted>"},
		{"state=idle&user_code=ok", "state=<redacted>&user_code=<redacted>"},
		{"device_code=x&code_verifier=y", "device_code=<redacted>&code_verifier=<redacted>"},
		{"exit code=1 state=idle", "exit code=1 state=idle"},
	} {
		if got := string(r.apply([]byte(tc.in))); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	log.Info("fixture", "login", oauthkit.LoginStatus{State: oauthkit.StateWaiting, AuthURL: "https://login.invalid/?state=" + state},
		"callback", &oauthkit.Callback{Code: "fixture_callback"}, "pkce", oauthkit.PKCE{Verifier: state})
	line := buf.String()
	if strings.Contains(line, state) || strings.Contains(line, "fixture_callback") || !strings.Contains(line, "login.state=waiting") {
		t.Fatalf("login log disclosed a credential or lost its application state: %q", line)
	}
}

// What the redactor of a server that knows no secret (no provider, no
// account: the worst case, nothing is an "exact secret") leaves of the
// shapes the subscription sign-ins put on the wire. Every value is made up.
func TestSubscriptionShapesInDiagnostics(t *testing.T) {
	clearDiagnosticTestEnv(t)
	r := (&Server{}).redactor(context.Background())
	const (
		access  = "synthetic-access-0123456789abcdefghijklmnopqrstuv"
		refresh = "synthetic-refresh-0123456789abcdefghijklmnopqrstuv"
		code    = "synthetic-code-0123456789abcdefghijklmnop"
		verif   = "synthetic-verifier-0123456789abcdefghijklmnopqrstuvwxyz012345"
		idtok   = "eyJhbGciOiJSUzI1NiJ9.eyJBVURJVEIiOiJpZC10b2tlbi1wYXlsb2FkIn0.QVVESVRCLXNpZ25hdHVyZS0wMTIzNDU2Nzg5"
	)
	for _, line := range []string{
		`level=WARN msg="token endpoint" body="{\"access_token\":\"` + access + `\",\"refresh_token\":\"` + refresh + `\"}"`,
		`{"access_token":"` + access + `","refresh_token":"` + refresh + `","id_token":"` + idtok + `"}`,
		`POST https://auth.openai.com/oauth/token grant_type=authorization_code&code=` + code + `&code_verifier=` + verif,
		`GET /auth/callback?code=` + code + `&state=synthetic-code-state-0123456789abcdef HTTP/1.1`,
		`grant_type=refresh_token&refresh_token=` + refresh + `&client_id=x`,
		`Authorization: Bearer ` + access,
		`authorization="Bearer ` + access + `"`,
		`{"tokens":{"access_token":"` + access + `","refresh_token":"` + refresh + `"}}`,
		`claude: {"oauthAccessToken":"` + access + `"}`,
		`ANTHROPIC_AUTH_TOKEN=` + access,
		`CLAUDE_CODE_OAUTH_TOKEN=` + access,
		`device code user_code=synthetic-code-WXYZ-1234 device_code=` + code,
	} {
		out := string(r.apply([]byte(line)))
		for _, v := range []string{access, refresh, code, verif, idtok} {
			if strings.Contains(out, v) {
				t.Errorf("a credential-shaped value stays:\n  in:  %s\n  out: %s", line, out)
				break
			}
		}
	}
}

func TestAccountEmailInAnotherCase(t *testing.T) {
	clearDiagnosticTestEnv(t)
	const label = "Sam.Student@mail.example.invalid"
	fake := newFakeSubs()
	e := newSubEnv(t, fake)
	e.srv.diag.waitStartup()
	p := e.chatgptProvider("Fixture account")
	fake.setAccount(subauth.Account{ProviderID: p.ID, Label: label, State: subauth.AuthSignedIn})
	r := e.srv.redactor(t.Context())
	// control: the label as stored is taken out
	if out := string(r.apply([]byte("signed in as " + label + " (plan plus)"))); strings.Contains(out, "Sam.Student") {
		t.Fatalf("control: the label as stored stays: %s", out)
	}
	for _, line := range []string{
		"signed in as " + strings.ToLower(label) + " (plan plus)",
		"upstream said: no workspace for " + strings.ToUpper(label),
		"WARN usage answer: account sam.student@mail.example.invalid has no plan",
	} {
		out := string(r.apply([]byte(line)))
		if strings.Contains(strings.ToLower(out), "sam.student") {
			t.Errorf("the account's address in another case stays in the diagnostics text:\n  in:  %s\n  out: %s", line, out)
		}
	}
}

func TestDiagnosticsCredentialValueBoundaries(t *testing.T) {
	r := &redactor{}
	for _, tc := range []struct{ in, want string }{
		{`body="{\"api_key\":\"fixture words, x&y\",\"ok\":1}"`, `body="{\"api_key\":\"<redacted>\",\"ok\":1}"`},
		{`body="{\"password\":\"first\\\"second\\\\third\",\"ok\":1}"`, `body="{\"password\":\"<redacted>\",\"ok\":1}"`},
		{`body="{\"password\":\"first\u2028second\",\"ok\":1}"`, `body="{\"password\":\"<redacted>\",\"ok\":1}"`},
		{`\"api_key\": "part one, part two"`, `\"api_key\": "<redacted>"`},
		{`{"password":"first\"second, third","ok":1}`, `{"password":"<redacted>","ok":1}`},
		{`code=Ab3dEf9h state=iJ7lmn0p`, `code=<redacted> state=<redacted>`},
		// what the application logs under these names stays (review, round 3)
		{`code=abcdefgh state=ijklmnop`, `code=abcdefgh state=ijklmnop`},
		{`code=abcdefgh&state=ijklmnop`, `code=<redacted>&state=<redacted>`},
		{`?code=x&state=y&keep=z`, `?code=<redacted>&state=<redacted>&keep=z`},
		{`'user_code=WXYZ-1234' "device_code=a" code_verifier=b`, `'user_code=<redacted>' "device_code=<redacted>" code_verifier=<redacted>`},
		{`error code=500; exit code=1; status code: 404`, `error code=500; exit code=1; status code: 404`},
		{`status_code=12345678 postcode=12345678 code=1234567 state=idle`, `status_code=12345678 postcode=12345678 code=1234567 state=idle`},
	} {
		if got := string(r.apply([]byte(tc.in))); got != tc.want {
			t.Errorf("redact(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDiagnosticsEmailFoldsOnlyASCIILetters(t *testing.T) {
	const email = "K.Sam-é@example.invalid"
	const key = "FixtureCaseSensitiveKey"
	r := &redactor{secrets: []string{email, key}, emails: map[string]bool{email: true}}
	in := "非ASCII K.SAM-é@EXAMPLE.INVALID k.sam-é@example.invalid K.sam-é@example.invalid K.Sam-É@example.invalid unrelated@example.invalid " + key + " " + strings.ToLower(key)
	want := "非ASCII <redacted> <redacted> K.sam-é@example.invalid K.Sam-É@example.invalid unrelated@example.invalid <redacted> " + strings.ToLower(key)
	if got := string(r.apply([]byte(in))); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestDiagnosticsCredentialRedactionLongInput(t *testing.T) {
	// A long escaped string with no closing delimiter, followed by many
	// ordinary parameters and a sensitive one at the end of the next line.
	input := `{\"password\":\"` + strings.Repeat(`a\\\"`, 32768) + "\n" +
		strings.Repeat(" exit code=1", 16384) + "&state=fixture-at-end"
	start := time.Now()
	out := string((&redactor{}).apply([]byte(input)))
	elapsed := time.Since(start)
	t.Logf("%d bytes in %v", len(input), elapsed)
	if elapsed > 8*time.Second || !strings.HasPrefix(out, `{\"password\":\"<redacted>`+"\n") ||
		strings.Count(out, " exit code=1") != 16383 || !strings.HasSuffix(out, " exit code=<redacted>&state=<redacted>") {
		t.Fatal("long input exceeded the time limit or lost the final parameter boundary")
	}
}
