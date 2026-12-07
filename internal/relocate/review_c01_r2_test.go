// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package relocate

// Independent review of C01, round 2 (2026-12-01): adversarial checks of the
// fixes of round 1. A failing test here is a review finding, not a flaky
// test. Test values only (no real key, no personal data).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"lectureflow/internal/colab"
	"lectureflow/internal/db"
	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/secrets"
	"lectureflow/internal/settings"
)

const r2Base = "https://llm.example.org" // insertProvider's base_url

// r2ImportWithKeyFile seals a provider key, the Colab credential and an SSH
// key with foreign, writes keyFile as the source's data key file (nil: none),
// imports with this installation's own (other) key and returns which of the
// three open with this installation's key after the import.
func r2ImportWithKeyFile(t *testing.T, foreign, keyFile []byte) (opened []string) {
	t.Helper()
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	e := newImportEnv(t)
	if err := secrets.SetKey(foreign); err != nil {
		t.Fatal(err)
	}
	sealedKey, _ := secrets.SealFor(db.SealPurposeProviderKey, db.ProviderKeyBinding("p1", r2Base), []byte(relocKeyA))
	sealedColab, _ := secrets.SealFor(db.SealPurposeKV, colab.KVCredential, []byte(`{"refresh_token":"test-only-foreign"}`))
	sealedSSH, _ := secrets.SealFor(db.SealPurposeKV, "remote.ssh.key.srv", []byte("test-only-foreign-private-key"))
	d, err := db.OpenDB(filepath.Join(e.src, DBName))
	if err != nil {
		t.Fatal(err)
	}
	insertProvider(t, d, "p1", sealedKey)
	for k, v := range map[string]string{colab.KVCredential: sealedColab, "remote.ssh.key.srv": sealedSSH} {
		if _, err := d.Exec(`INSERT INTO kv(key,value) VALUES(?,?)`, k, v); err != nil {
			t.Fatal(err)
		}
	}
	d.Close()
	if keyFile != nil {
		if err := os.WriteFile(filepath.Join(e.src, secrets.KeyFileName), keyFile, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	secrets.ResetForTest()
	if err := secrets.SetKey(bytes.Repeat([]byte{0x07}, secrets.KeySize)); err != nil { // this installation
		t.Fatal(err)
	}
	if err := StageImport(context.Background(), ImportOptions{Src: e.src, DataDir: e.cur}); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(e.cur, StagingDir, DBName)
	if _, _, err := secrets.OpenAnyFor(db.SealPurposeProviderKey, db.ProviderKeyBinding("p1", r2Base), providerKey(t, staged, "p1")); err == nil {
		opened = append(opened, "provider.api_key")
	}
	s, err := openDB(staged, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, k := range []string{colab.KVCredential, "remote.ssh.key.srv"} {
		var v string
		if err := s.QueryRow(`SELECT value FROM kv WHERE key=?`, k).Scan(&v); err != nil {
			t.Fatal(err)
		}
		if _, _, err := secrets.OpenAnyFor(db.SealPurposeKV, k, v); err == nil {
			opened = append(opened, k)
		}
	}
	return opened
}

func r2KeyFile(fields map[string]any) []byte {
	b, _ := json.Marshal(fields)
	return b
}

// R2-K1 (P1-1, lead ruling: only a system-protected key this account opens,
// or this installation's very key): every other form of a shipped key file
// is not trusted — the protection field forged in case, missing, empty or
// unknown, a damaged file, another format or version, a key of the wrong
// length, a DPAPI field holding no DPAPI blob of this account.
func TestReviewC01R2ForgedKeyFilesAreNotTrusted(t *testing.T) {
	foreign := bytes.Repeat([]byte{0x42}, secrets.KeySize)
	b64 := base64.StdEncoding.EncodeToString(foreign)
	file := func(prot any) map[string]any {
		return map[string]any{"format": "lectureflow-datakey", "version": 1, "protection": prot, "key": b64}
	}
	noProt := map[string]any{"format": "lectureflow-datakey", "version": 1, "key": b64}
	cases := map[string][]byte{
		"File":                       r2KeyFile(file("File")),
		"FILE":                       r2KeyFile(file("FILE")),
		"Dpapi":                      r2KeyFile(file("Dpapi")),
		"DPAPI":                      r2KeyFile(file("DPAPI")),
		"empty":                      r2KeyFile(file("")),
		"none":                       r2KeyFile(file("none")),
		"keychain":                   r2KeyFile(file("keychain")),
		"null":                       r2KeyFile(file(nil)),
		"missing":                    r2KeyFile(noProt),
		"dpapi, plain key inside":    r2KeyFile(file("dpapi")),
		"dpapi, random blob":         r2KeyFile(map[string]any{"format": "lectureflow-datakey", "version": 1, "protection": "dpapi", "key": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x99}, 230))}),
		"duplicate field, last file": []byte(`{"format":"lectureflow-datakey","version":1,"protection":"dpapi","protection":"file","key":"` + b64 + `"}`),
		"version 2":                  r2KeyFile(map[string]any{"format": "lectureflow-datakey", "version": 2, "protection": "file", "key": b64}),
		"other format":               r2KeyFile(map[string]any{"format": "LectureFlow-DataKey", "version": 1, "protection": "file", "key": b64}),
		"31-byte key":                r2KeyFile(map[string]any{"format": "lectureflow-datakey", "version": 1, "protection": "file", "key": base64.StdEncoding.EncodeToString(foreign[:31])}),
		"damaged json":               []byte(`{"format":"lectureflow-datakey","version":1,"protection":"file","key":"` + b64),
		"bad base64":                 r2KeyFile(map[string]any{"format": "lectureflow-datakey", "version": 1, "protection": "file", "key": "%%%"}),
		"padded 4 MiB note":          r2KeyFile(map[string]any{"format": "lectureflow-datakey", "version": 1, "protection": "file", "key": b64, "note": strings.Repeat("x", 4<<20)}),
	}
	for name, kf := range cases {
		t.Run(name, func(t *testing.T) {
			if got := r2ImportWithKeyFile(t, foreign, kf); len(got) != 0 {
				t.Errorf("a key file %q made foreign credentials usable here: %v", name, got)
			}
		})
	}
	// control: this installation's own key in a plain key file (the same
	// installation exporting and importing) is trusted
	t.Run("control: this installation's key", func(t *testing.T) {
		own := bytes.Repeat([]byte{0x07}, secrets.KeySize)
		if got := r2ImportWithKeyFile(t, own, r2KeyFile(map[string]any{"format": "lectureflow-datakey", "version": 1, "protection": "file", "key": base64.StdEncoding.EncodeToString(own)})); len(got) != 3 {
			t.Errorf("own key not trusted: %v", got)
		}
	})
}

const r2Snap = `{"provider_id":"%s","provider_name":"%s","model":"m","params":{"temperature":0.3},"prompt_version":2}`

func r2SnapOf(id, name string) string { return fmt.Sprintf(r2Snap, id, name) }

// r2SubscriptionLibrary is a library that names a provider of each
// subscription type in roles, queued lecture jobs and kv rows keyed by the
// provider, plus a keyless local API provider (control) at local.
func r2SubscriptionLibrary(t *testing.T, e *importEnv, local string) {
	t.Helper()
	editSource(t, e,
		`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('cli','CLI','claude_cli','','','2026-01-01T00:00:00Z')`,
		`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('plan','Plan','chatgpt_plan','','','2026-01-01T00:00:00Z')`,
		`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('compat','Compat','codex_compat','','','2026-01-01T00:00:00Z')`,
		`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('loc','Local','openai',`+sqlQuote(local)+`,'','2026-01-01T00:00:00Z')`,
		`INSERT INTO role_setting(role,provider_id,model) VALUES('glossary','plan','m')`,
		`INSERT INTO role_setting(role,provider_id,model) VALUES('summary','cli','m')`,
		`INSERT INTO oauth_credential(provider_id,track,sealed,updated_at) VALUES('plan','siwc','plain-test-only','2026-01-01T00:00:00Z')`,
		`INSERT INTO job(id,scope,scope_id,stage,status,created_at,config_snapshot) VALUES('J1','lecture','L1','summary','queued','2026-01-01T00:00:00Z',`+sqlQuote(r2SnapOf("cli", "CLI"))+`)`,
		`INSERT INTO job(id,scope,scope_id,stage,status,created_at,config_snapshot) VALUES('J2','lecture','L1','repair','pending','2026-01-01T00:00:00Z',`+sqlQuote(r2SnapOf("plan", "Plan"))+`)`,
		`INSERT INTO job(id,scope,scope_id,stage,status,created_at,config_snapshot) VALUES('J3','lecture','L1','translate','pending','2026-01-01T00:00:00Z',`+sqlQuote(r2SnapOf("compat", "Compat"))+`)`,
		`INSERT INTO job(id,scope,scope_id,stage,status,created_at,config_snapshot) VALUES('J4','lecture','L2','summary','pending','2026-01-01T00:00:00Z',`+sqlQuote(r2SnapOf("loc", "Local"))+`)`,
		`INSERT INTO kv(key,value) VALUES('provider_models:cli','{"models":["sonnet"],"probed_at":"2026-01-01T00:00:00Z"}')`,
		`INSERT INTO kv(key,value) VALUES('provider_models:plan','{"models":["gpt"],"probed_at":"2026-01-01T00:00:00Z"}')`)
}

// R2-S1 (P1-2, deletion chosen): after the import, the queued jobs whose
// snapshot names an imported subscription provider send nothing — through
// the LLM client every stage uses (llm.WithTarget(snapshot), stages.go
// llmTarget), for a retry that keeps the snapshot (settings
// SnapshotUsableInfo, sched.usable) and for a course task on the role's
// current setting — while the keyless local provider of the same library
// (control) does reach its server.
func TestReviewC01R2DeletedSubscriptionSnapshotsSendNothing(t *testing.T) {
	ctx := context.Background()
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"x","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer srv.Close()
	e := newImportEnv(t)
	r2SubscriptionLibrary(t, e, srv.URL+"/v1")
	if err := StageImport(ctx, ImportOptions{Src: e.src, DataDir: e.cur}); err != nil {
		t.Fatal(err)
	}
	if err := ApplyStaged(ctx, e.cur); err != nil {
		t.Fatal(err)
	}
	st, err := db.Open(filepath.Join(e.cur, DBName))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	set := settings.New(st, nil)
	if err := set.Load(ctx); err != nil {
		t.Fatal(err)
	}
	// every sign-in a checker could report: the CLI of this computer signed in
	set.SetCredentialChecker(model.AuthCLILogin, func(context.Context, model.Provider) bool { return true })
	set.SetCredentialChecker(model.AuthOAuthSIWC, func(context.Context, model.Provider) bool { return true })
	set.SetCredentialChecker(model.AuthOAuthCodex, func(context.Context, model.Provider) bool { return true })
	client := llm.NewWithSettings(set, sched.NewPoolWithSettings(st, set, sched.PoolOptions{}), nil, t.TempDir(), &http.Client{})
	codeOf := func(err error) string {
		var ce *model.CodedError
		if errors.As(err, &ce) {
			return ce.Info.Code
		}
		return ""
	}
	for _, id := range []string{"J1", "J2", "J3"} {
		j, err := st.GetJob(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		snap, ok := model.ParseLLMSnapshot(j.ConfigSnapshot)
		if !ok {
			t.Fatalf("%s: snapshot %s", id, j.ConfigSnapshot)
		}
		if p, found := set.Provider(snap.ProviderID); found {
			t.Errorf("%s: the imported %s provider %q is still there", id, p.Type, p.Name)
		}
		_, err = client.Complete(llm.WithTarget(ctx, snap), model.RoleOfStage(j.Stage), "s", "u", false)
		if err == nil || !sched.IsPermanent(err) || codeOf(err) != llm.CodeSnapshotProviderDeleted {
			t.Errorf("%s (%s on %s): %v (code %q), want a permanent %s", id, j.Stage, snap.ProviderID, err, codeOf(err), llm.CodeSnapshotProviderDeleted)
		}
		if ok, info := set.SnapshotUsableInfo(j.Stage, j.ConfigSnapshot); ok || info == nil || info.Code != settings.CodeSnapshotProviderDeleted {
			t.Errorf("%s: a retry that keeps the snapshot would run: %v %+v", id, ok, info)
		}
	}
	// a course task (glossary) on the role's current setting: the role was cleared
	if _, err := client.Complete(ctx, model.RoleGlossary, "s", "u", false); err == nil || !sched.IsPermanent(err) {
		t.Errorf("glossary on the imported role: %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("%d requests were sent for jobs of deleted subscription providers", n)
	}
	// control: the library's own keyless local provider still reaches its server
	j4, err := st.GetJob(ctx, "J4")
	if err != nil {
		t.Fatal(err)
	}
	snap4, _ := model.ParseLLMSnapshot(j4.ConfigSnapshot)
	_, _ = client.Complete(llm.WithTarget(ctx, snap4), model.RoleSummary, "s", "u", false)
	if hits.Load() == 0 {
		t.Fatal("control: the local provider's request did not arrive (the harness sees nothing)")
	}
}

// R2-S2 (P1-2, a clean deletion): what the app's own DeleteProvider clears
// with a provider (its probe cache kv provider_models:{id}, settings.go) is
// not left behind for the providers the import deletes.
func TestReviewC01R2DeletedSubscriptionLeavesNoProviderKV(t *testing.T) {
	e := newImportEnv(t)
	r2SubscriptionLibrary(t, e, "http://127.0.0.1:9/v1")
	if err := StageImport(context.Background(), ImportOptions{Src: e.src, DataDir: e.cur}); err != nil {
		t.Fatal(err)
	}
	s, err := openDB(filepath.Join(e.cur, StagingDir, DBName), true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows, err := s.Query(`SELECT key FROM kv WHERE key IN ('provider_models:cli','provider_models:plan')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		_ = rows.Scan(&k)
		t.Errorf("kv %s of a deleted provider is left in the imported library", k)
	}
}

// R2-S3 (lead check of P1-2): the import deletes the providers of the three
// subscription types even when they are the user's own (same computer); the
// confirmation must say so ("这些服务商不会被导入，需要重新添加并登录"). Today
// the review lists them exactly like the providers it brings.
func TestReviewC01R2ReviewSaysSubscriptionProvidersAreNotImported(t *testing.T) {
	e := newImportEnv(t)
	r2SubscriptionLibrary(t, e, "http://127.0.0.1:9/v1")
	info, err := CheckImportSource(context.Background(), e.src)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range info.Destinations.Providers {
		switch p.Type {
		case "claude_cli", "chatgpt_plan", "codex_compat":
		default:
			continue
		}
		if !p.NotImported {
			t.Errorf("subscription provider %q is not explicitly marked as excluded", p.Name)
		}
		b, _ := json.Marshal(p)
		var fields map[string]any
		_ = json.Unmarshal(b, &fields)
		delete(fields, "name")
		delete(fields, "type")
		delete(fields, "url")
		delete(fields, "host")
		if len(fields) == 0 {
			t.Errorf("the review lists %s provider %q like a provider it imports; the import deletes it (nothing tells the user)", p.Type, p.Name)
		}
	}
}

// R2-V1 (review list): ordinary letters are shown as written. A provider
// named in Chinese (the user's language) must stay readable; only control and
// format characters (and hosts) need escaping.
func TestReviewC01R2ReviewKeepsReadableNames(t *testing.T) {
	e := newImportEnv(t)
	editSource(t, e, `INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('p1','深度求索 官方','openai','https://api.deepseek.com/v1','','2026-01-01T00:00:00Z')`)
	info, err := CheckImportSource(context.Background(), e.src)
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Destinations.Providers) != 1 || info.Destinations.Providers[0].Name != "深度求索 官方" {
		t.Errorf("a Chinese provider name is shown as %q", info.Destinations.Providers[0].Name)
	}
}

// R2-V2 (review list): two different stored values never look the same:
// a name holding the text "\u000A" and one holding a line break.
func TestReviewC01R2ReviewEscapesAreUnambiguous(t *testing.T) {
	e := newImportEnv(t)
	editSource(t, e,
		`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('p1','A\u000AB','openai','https://a.example.invalid/v1','','2026-01-01T00:00:00Z')`,
		`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('p2','A'||char(10)||'B','openai','https://b.example.invalid/v1','','2026-01-01T00:00:00Z')`)
	info, err := CheckImportSource(context.Background(), e.src)
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Destinations.Providers) == 2 && info.Destinations.Providers[0].Name == info.Destinations.Providers[1].Name {
		t.Errorf("two different provider names are shown alike: %q", info.Destinations.Providers[0].Name)
	}
}

// R2-V3 (review list): the dialled host of an IPv6 base_url is shown with its
// port unambiguously ([::1]:8080, as the remote hosts are).
func TestReviewC01R2ReviewIPv6HostWithPort(t *testing.T) {
	e := newImportEnv(t)
	editSource(t, e, `INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('p1','V6','openai','http://[::1]:8080/v1','','2026-01-01T00:00:00Z')`)
	info, err := CheckImportSource(context.Background(), e.src)
	if err != nil {
		t.Fatal(err)
	}
	if h := info.Destinations.Providers[0].Host; h != "[::1]:8080" {
		t.Errorf("IPv6 host shown as %q", h)
	}
}

// R2-A1 (review list): every hop of a multi-level jump chain and IPv6
// literals are listed, with their ports.
func TestReviewC01R2ReviewListsEveryHop(t *testing.T) {
	e := newImportEnv(t)
	editSource(t, e, `INSERT INTO remote_server(id,name,host,port,username,jump_json,key_ref,public_key,created_at,updated_at) VALUES('srv','Srv','::1',2201,'u','[{"host":"jump1.example.invalid","port":2222},{"HOST":"jump2.example.invalid","Port":2223}]','remote.ssh.key.srv','','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`)
	info, err := CheckImportSource(context.Background(), e.src)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(info.Destinations.RemoteHosts, " ")
	for _, want := range []string{"[::1]:2201", "jump1.example.invalid:2222", "jump2.example.invalid:2223"} {
		if !strings.Contains(all, want) {
			t.Errorf("hop %s missing from %q", want, info.Destinations.RemoteHosts)
		}
	}
}
