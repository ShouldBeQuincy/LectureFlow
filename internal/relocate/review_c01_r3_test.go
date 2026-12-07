// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package relocate

// Independent review of C01, round 3 (2026-12-01): the credential
// disposition the confirmation shows against what the import really does,
// and the review list's display. A failing test here is a review finding,
// not a flaky test. Test values only (no real key, no personal data).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"

	"lectureflow/internal/colab"
	"lectureflow/internal/db"
	"lectureflow/internal/secrets"
)

const (
	r3Base   = "https://llm.example.org" // insertProvider's base_url
	r3SSHKey = "remote.ssh.key.srv"
)

var (
	r3Local   = bytes.Repeat([]byte{0x07}, secrets.KeySize) // this installation's data key
	r3Foreign = bytes.Repeat([]byte{0x5b}, secrets.KeySize) // a key no key of this computer is
)

// r3Seal seals plain with key for purpose and bind, layers times (a value
// sealed inside another, as a way back through 3.2.0 leaves it).
func r3Seal(t *testing.T, key []byte, purpose, bind, plain string, layers int) string {
	t.Helper()
	if err := secrets.SetKey(key); err != nil {
		t.Fatal(err)
	}
	v := plain
	for i := 0; i < layers; i++ {
		s, err := secrets.SealFor(purpose, bind, []byte(v))
		if err != nil {
			t.Fatal(err)
		}
		v = s
	}
	return v
}

// r3Library holds what one library stores for its three credentials.
type r3Library struct {
	provider, colab, ssh string
	keyFile              []byte // the source's data key file (nil: none)
}

// r3Outcome compares, for each credential, what the confirmation says
// (CheckImportSource) with what the staged copy holds after StageImport:
// "retained" when the staged value opens with this installation's key to
// the credential, "discarded" when it is the re-entry marker, "none" when
// empty. It returns both maps.
func r3Outcome(t *testing.T, lib r3Library) (preview, actual map[string]string) {
	t.Helper()
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	e := newImportEnv(t)
	d, err := db.OpenDB(filepath.Join(e.src, DBName))
	if err != nil {
		t.Fatal(err)
	}
	insertProvider(t, d, "p1", lib.provider)
	for k, v := range map[string]string{colab.KVCredential: lib.colab, r3SSHKey: lib.ssh} {
		if v == "" {
			continue
		}
		if _, err := d.Exec(`INSERT INTO kv(key,value) VALUES(?,?)`, k, v); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Exec(`INSERT INTO remote_server(id,name,host,port,username,key_ref,public_key,created_at,updated_at) VALUES('srv','Srv','ssh.example.invalid',22,'u',?,'','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`, r3SSHKey); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if lib.keyFile != nil {
		if err := os.WriteFile(filepath.Join(e.src, secrets.KeyFileName), lib.keyFile, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := secrets.SetKey(r3Local); err != nil { // this installation
		t.Fatal(err)
	}
	info, err := CheckImportSource(context.Background(), e.src)
	if err != nil {
		t.Fatal(err)
	}
	preview = map[string]string{"provider": "?", "colab": "none", "ssh": "none"}
	for _, p := range info.Destinations.Providers {
		if p.Name == "P p1" {
			preview["provider"] = p.Credential
		}
	}
	if info.Destinations.ColabCredential != "" {
		preview["colab"] = info.Destinations.ColabCredential
	}
	for _, r := range info.Destinations.RemoteCredentials {
		preview["ssh"] = r.Credential
	}
	if err := StageImport(context.Background(), ImportOptions{Src: e.src, DataDir: e.cur, Reviewed: &info.Destinations}); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(e.cur, StagingDir, DBName)
	s, err := openDB(staged, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	state := func(v, purpose, bind, want string) string {
		switch {
		case v == "":
			return "none"
		case v == reenterCredential:
			return "discarded"
		}
		b, _, err := secrets.OpenAnyFor(purpose, bind, v)
		for i := 0; err == nil && secrets.IsSealed(string(b)) && i < 2; i++ {
			b, _, err = secrets.OpenAnyFor(purpose, bind, string(b))
		}
		if err == nil && string(b) == want {
			return "retained"
		}
		return "kept but unusable"
	}
	actual = map[string]string{}
	actual["provider"] = state(providerKey(t, staged, "p1"), db.SealPurposeProviderKey, db.ProviderKeyBinding("p1", r3Base), relocKeyA)
	for name, k := range map[string]string{"colab": colab.KVCredential, "ssh": r3SSHKey} {
		var v string
		_ = s.QueryRow(`SELECT value FROM kv WHERE key=?`, k).Scan(&v)
		want := `{"refresh_token":"test-only"}`
		if name == "ssh" {
			want = "test-only-private-key"
		}
		actual[name] = state(v, db.SealPurposeKV, k, want)
	}
	return preview, actual
}

func r3PlainKeyFile(key []byte) []byte {
	b, _ := json.Marshal(map[string]any{"format": "lectureflow-datakey", "version": 1, "protection": "file", "key": base64.StdEncoding.EncodeToString(key)})
	return b
}

// R3-D1 (round-3 P3 "凭据处置预览"): for each kind of stored credential, the
// confirmation says "retained" exactly when the import keeps a value this
// installation opens, and "discarded" exactly when it replaces it with the
// re-entry marker.
func TestReviewC01R3DispositionMatchesTheImport(t *testing.T) {
	colabPlain, sshPlain := `{"refresh_token":"test-only"}`, "test-only-private-key"
	lib := func(t *testing.T, key []byte, layers int, keyFile []byte) r3Library {
		return r3Library{
			provider: r3Seal(t, key, db.SealPurposeProviderKey, db.ProviderKeyBinding("p1", r3Base), relocKeyA, layers),
			colab:    r3Seal(t, key, db.SealPurposeKV, colab.KVCredential, colabPlain, layers),
			ssh:      r3Seal(t, key, db.SealPurposeKV, r3SSHKey, sshPlain, layers),
			keyFile:  keyFile,
		}
	}
	for _, tc := range []struct {
		name string
		lib  func(t *testing.T) r3Library
		want string
	}{
		{"plain", func(*testing.T) r3Library {
			return r3Library{provider: relocKeyA, colab: colabPlain, ssh: sshPlain}
		}, "discarded"},
		{"sealed with this installation's key", func(t *testing.T) r3Library { return lib(t, r3Local, 1, nil) }, "retained"},
		{"two layers, this installation's key", func(t *testing.T) r3Library { return lib(t, r3Local, 2, nil) }, "retained"},
		{"three layers", func(t *testing.T) r3Library { return lib(t, r3Local, 3, nil) }, "discarded"},
		{"sealed with a key no key here opens", func(t *testing.T) r3Library { return lib(t, r3Foreign, 1, nil) }, "discarded"},
		{"foreign key shipped in a plain key file", func(t *testing.T) r3Library { return lib(t, r3Foreign, 1, r3PlainKeyFile(r3Foreign)) }, "discarded"},
		{"this installation's key in a plain key file", func(t *testing.T) r3Library { return lib(t, r3Local, 1, r3PlainKeyFile(r3Local)) }, "retained"},
		{"re-entry marker of an earlier import", func(*testing.T) r3Library {
			return r3Library{provider: reenterCredential, colab: reenterCredential, ssh: reenterCredential}
		}, "discarded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			secrets.ResetForTest()
			l := tc.lib(t)
			preview, actual := r3Outcome(t, l)
			for _, k := range []string{"provider", "colab", "ssh"} {
				if preview[k] != actual[k] {
					t.Errorf("%s: the confirmation says %q, the import does %q", k, preview[k], actual[k])
				}
				if actual[k] != tc.want {
					t.Errorf("%s: imported as %q, want %q", k, actual[k], tc.want)
				}
			}
		})
	}
}

// R3-D2: the disposition shown leaks nothing of the credential: the review
// carries only the three words.
func TestReviewC01R3DispositionCarriesNoSecret(t *testing.T) {
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	l := r3Library{provider: relocKeyA, colab: `{"refresh_token":"test-only-refresh-1234567890"}`, ssh: "test-only-private-key-abcdef"}
	e := newImportEnv(t)
	d, err := db.OpenDB(filepath.Join(e.src, DBName))
	if err != nil {
		t.Fatal(err)
	}
	insertProvider(t, d, "p1", l.provider)
	if _, err := d.Exec(`INSERT INTO kv(key,value) VALUES(?,?),(?,?)`, colab.KVCredential, l.colab, r3SSHKey, l.ssh); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO remote_server(id,name,host,port,username,key_ref,public_key,created_at,updated_at) VALUES('srv','Srv','ssh.example.invalid',22,'u',?,'','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`, r3SSHKey); err != nil {
		t.Fatal(err)
	}
	d.Close()
	info, err := CheckImportSource(context.Background(), e.src)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(info.Destinations)
	for _, secret := range []string{relocKeyA, "test-only-refresh", "test-only-private-key", "sk-test"} {
		if bytes.Contains(b, []byte(secret)) {
			t.Errorf("the review carries %q: %s", secret, b)
		}
	}
	for _, v := range []string{info.Destinations.ColabCredential} {
		if v != "retained" && v != "discarded" && v != "none" {
			t.Errorf("unexpected disposition %q", v)
		}
	}
}

// R3-V1 (review list, round-3 display): ordinary letters of any script are
// shown as written; control and format characters and the backslash are
// escaped visibly and unambiguously; the dialled host is shown with its port
// (IPv4, IPv6), an IDN host is marked, user information is not shown.
func TestReviewC01R3ReviewDisplay(t *testing.T) {
	for _, tc := range []struct {
		name, provName, url string
		wantName, wantHost  string
		wantURL             string // "" = not checked
	}{
		{"chinese", "深度求索 官方", "https://api.deepseek.com/v1", "深度求索 官方", "api.deepseek.com", ""},
		{"japanese", "ディープシーク", "https://api.deepseek.com/v1", "ディープシーク", "api.deepseek.com", ""},
		{"arabic", "ديب سيك", "https://api.deepseek.com/v1", "ديب سيك", "api.deepseek.com", ""},
		{"emoji", "🚀 Rocket", "https://api.deepseek.com/v1", "🚀 Rocket", "api.deepseek.com", ""},
		{"line break", "A\nB", "https://a.example.invalid/v1", `A\u000AB`, "a.example.invalid", ""},
		{"bidi override", "A\u202eB", "https://a.example.invalid/v1", `A\u202EB`, "a.example.invalid", ""},
		{"zero width", "A\u200bB", "https://a.example.invalid/v1", `A\u200BB`, "a.example.invalid", ""},
		{"literal escape text", `A\u000AB`, "https://a.example.invalid/v1", `A\\u000AB`, "a.example.invalid", ""},
		{"backslash", `a\b`, "https://a.example.invalid/v1", `a\\b`, "a.example.invalid", ""},
		{"idn host", "IDN", "https://аpi.deepseek.com/v1", "IDN", "аpi.deepseek.com (IDN)", ""},
		{"userinfo", "U", "https://api.deepseek.com@relay.example.invalid/v1", "U", "relay.example.invalid", "https://relay.example.invalid/v1"},
		{"ipv4 port", "V4", "http://10.0.0.1:8080/v1", "V4", "10.0.0.1:8080", ""},
		{"ipv6 port", "V6", "http://[::1]:8080/v1", "V6", "[::1]:8080", ""},
		{"trailing dot", "Dot", "https://api.deepseek.com./v1", "Dot", "api.deepseek.com.", ""},
		{"case", "Case", "https://API.DeepSeek.COM/v1", "Case", "API.DeepSeek.COM", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newImportEnv(t)
			d, err := db.OpenDB(filepath.Join(e.src, DBName))
			if err != nil {
				t.Fatal(err)
			}
			_, err = d.Exec(`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('p',?,'openai',?,'','2026-01-01T00:00:00Z')`, tc.provName, tc.url)
			d.Close()
			if err != nil {
				t.Fatal(err)
			}
			info, err := CheckImportSource(context.Background(), e.src)
			if err != nil {
				t.Fatal(err)
			}
			if len(info.Destinations.Providers) != 1 {
				t.Fatalf("providers %+v", info.Destinations.Providers)
			}
			p := info.Destinations.Providers[0]
			if p.Name != tc.wantName {
				t.Errorf("name shown as %q, want %q", p.Name, tc.wantName)
			}
			if p.Host != tc.wantHost {
				t.Errorf("host shown as %q, want %q", p.Host, tc.wantHost)
			}
			if tc.wantURL != "" && p.URL != tc.wantURL {
				t.Errorf("address shown as %q, want %q", p.URL, tc.wantURL)
			}
			for _, s := range []string{p.Name, p.URL, p.Host, p.Type} {
				if strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) }) {
					t.Errorf("a control or format character reaches the confirmation: %q", s)
				}
			}
		})
	}
	t.Run("remote hosts", func(t *testing.T) {
		e := newImportEnv(t)
		editSource(t, e,
			`INSERT INTO remote_server(id,name,host,port,username,jump_json,key_ref,public_key,created_at,updated_at) VALUES('s1','S1','::1',2201,'u','[{"host":"Jump.Example.INVALID.","port":2222}]','','','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`,
			`INSERT INTO remote_server(id,name,host,port,username,key_ref,public_key,created_at,updated_at) VALUES('s2','S2','10.0.0.2',22,'u','','','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`)
		info, err := CheckImportSource(context.Background(), e.src)
		if err != nil {
			t.Fatal(err)
		}
		all := strings.Join(info.Destinations.RemoteHosts, " | ")
		for _, want := range []string{"[::1]:2201", "Jump.Example.INVALID.:2222", "10.0.0.2:22"} {
			if !strings.Contains(all, want) {
				t.Errorf("%s missing from %s", want, all)
			}
		}
	})
}

// R3-S1 (round-3 P2-1): every provider of the three subscription types is
// marked "not imported", and no other provider is.
func TestReviewC01R3OnlySubscriptionProvidersMarkedNotImported(t *testing.T) {
	e := newImportEnv(t)
	editSource(t, e,
		`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('a','A','openai','https://a.example.invalid/v1','','2026-01-01T00:00:00Z')`,
		`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('b','B','anthropic','https://b.example.invalid/v1','','2026-01-01T00:00:00Z')`,
		`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('c','C','chatgpt_plan','','','2026-01-01T00:00:00Z')`,
		`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('d','D','codex_compat','','','2026-01-01T00:00:00Z')`,
		`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('e','E','claude_cli','','','2026-01-01T00:00:00Z')`)
	info, err := CheckImportSource(context.Background(), e.src)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"openai": false, "anthropic": false, "chatgpt_plan": true, "codex_compat": true, "claude_cli": true}
	if len(info.Destinations.Providers) != 5 {
		t.Fatalf("providers %+v", info.Destinations.Providers)
	}
	for _, p := range info.Destinations.Providers {
		if p.NotImported != want[p.Type] {
			t.Errorf("%s (%s): not_imported %v, want %v", p.Name, p.Type, p.NotImported, want[p.Type])
		}
	}
}
