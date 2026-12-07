// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package relocate

// Independent review of C01 (2026-12-01): the import's review list, the
// persistent dispatch pause and the foreign account credentials. Each test
// states one requirement of the user's decision (a)/(b) and the
// subscription rule of CLAUDE.md; a failing test here is a review finding,
// not a flaky test. Test values only (no real key, no personal data).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"lectureflow/internal/colab"
	"lectureflow/internal/db"
	"lectureflow/internal/fetch"
	"lectureflow/internal/model"
	"lectureflow/internal/secrets"
	"lectureflow/internal/settings"
)

// writePlainKeyFile writes key as dir's data key file the way a Mac or a
// non-Windows install writes one ("protection":"file": the key itself,
// readable on any computer).
func writePlainKeyFile(t *testing.T, dir string, key []byte) {
	t.Helper()
	b, err := json.Marshal(map[string]any{"format": "lectureflow-datakey", "version": 1, "protection": "file",
		"key": base64.StdEncoding.EncodeToString(key)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, secrets.KeyFileName), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// R-B1 (decision b): a library that ships its own data key in a plain key
// file brings credentials no key of this computer opens; they are foreign
// and must be asked for again, like plain ones. They must not be opened
// with the shipped key and sealed again with this installation's key.
func TestReviewC01ForeignPlainKeyFileIsNotThisMachinesKey(t *testing.T) {
	ctx := context.Background()
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	e := newImportEnv(t)
	const base = "https://llm.example.org" // insertProvider's
	foreign := bytes.Repeat([]byte{0x42}, secrets.KeySize)
	if err := secrets.SetKey(foreign); err != nil {
		t.Fatal(err)
	}
	sealedKey, err := secrets.SealFor(db.SealPurposeProviderKey, db.ProviderKeyBinding("p1", base), []byte(relocKeyA))
	if err != nil {
		t.Fatal(err)
	}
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
	writePlainKeyFile(t, e.src, foreign)
	// this installation has its own, other key
	secrets.ResetForTest()
	if err := secrets.SetKey(bytes.Repeat([]byte{0x07}, secrets.KeySize)); err != nil {
		t.Fatal(err)
	}
	if k, err := secrets.PeekKeyFile(e.src); err != nil || !bytes.Equal(k, foreign) {
		t.Fatalf("precondition: the shipped key file is readable on this computer: %v", err)
	}
	if err := StageImport(ctx, ImportOptions{Src: e.src, DataDir: e.cur}); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(e.cur, StagingDir, DBName)
	if b, _, err := secrets.OpenAnyFor(db.SealPurposeProviderKey, db.ProviderKeyBinding("p1", base), providerKey(t, staged, "p1")); err == nil {
		t.Errorf("foreign provider key accepted and sealed again with this installation's key (opens to %q)", b)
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
		if b, _, err := secrets.OpenAnyFor(db.SealPurposeKV, k, v); err == nil {
			t.Errorf("foreign %s accepted and sealed again with this installation's key (opens to %q)", k, b)
		}
	}
}

// R-S1 (subscription rule; decision of 2026-12-01 item 4): an imported
// claude_cli provider must never become usable by itself. The import clears
// the roles, but queued jobs keep the snapshot that names the provider: once
// the user presses "开始", they run on the Claude Code CLI signed in on this
// computer (the user's own subscription) without the user ever choosing it.
func TestReviewC01ImportedClaudeCLINotUsableThroughJobSnapshots(t *testing.T) {
	ctx := context.Background()
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	e := newImportEnv(t)
	snap := `{"provider_id":"cli","provider_name":"CLI","model":"sonnet","params":{"temperature":0.3},"prompt_version":2}`
	editSource(t, e,
		`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('cli','CLI','claude_cli','','','2026-01-01T00:00:00Z')`,
		`INSERT INTO role_setting(role,provider_id,model) VALUES('summary','cli','sonnet')`,
		`INSERT INTO job(id,scope,scope_id,stage,status,created_at,config_snapshot) VALUES('J1','lecture','L1','summary','pending','2026-01-01T00:00:00Z',`+sqlQuote(snap)+`)`)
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
	// the Claude Code CLI of this computer is installed and signed in
	set.SetCredentialChecker(model.AuthCLILogin, func(context.Context, model.Provider) bool { return true })
	j, err := st.GetJob(ctx, "J1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := set.RoleTarget(model.RoleOfStage(model.StageSummary)); err == nil {
		t.Errorf("control: the summary role still names the imported claude_cli provider")
	}
	if ok, _ := set.SnapshotUsableInfo(model.StageSummary, j.ConfigSnapshot); ok {
		t.Errorf("imported job %s (status %s) still runs on the imported claude_cli provider once dispatch starts: snapshot %s", j.ID, j.Status, j.ConfigSnapshot)
	}
}

// R-A1 (decision a): every host the library makes LectureFlow connect to is
// listed before the import; a remote server reached through a jump host
// connects to the jump host first.
func TestReviewC01ReviewListsJumpHosts(t *testing.T) {
	e := newImportEnv(t)
	editSource(t, e, `INSERT INTO remote_server(id,name,host,port,username,jump_json,key_ref,public_key,created_at,updated_at) VALUES('srv','Srv','gpu.example.invalid',22,'u','[{"host":"jump.example.invalid","port":2222,"username":"j","host_key":""}]','remote.ssh.key.srv','','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`)
	info, err := CheckImportSource(context.Background(), e.src)
	if err != nil {
		t.Fatal(err)
	}
	if all := strings.Join(info.Destinations.RemoteHosts, " "); !strings.Contains(all, "jump.example.invalid") {
		t.Errorf("the review list leaves out the jump host the server is reached through: %q", info.Destinations.RemoteHosts)
	}
}

// R-A2 (decision a, review list): values of the library are shown as they
// are and recognisable: no line break, other control character or format
// (bidi) character reaches the confirmation, where the lines are joined
// with "\n" and shown with white-space: pre-line (web/style.css .dlg-msg).
func TestReviewC01ReviewValuesCannotForgeLines(t *testing.T) {
	e := newImportEnv(t)
	editSource(t, e,
		`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('p1','Local'||char(10)||'Colab account: None'||char(10)||'Remote servers: None','openai','http://127.0.0.1:8080/v1','','2026-01-01T00:00:00Z')`,
		`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('p2','Mirror','openai','https://'||char(8238)||'moc.kees-peed.ipa','','2026-01-01T00:00:00Z')`,
		`INSERT INTO remote_server(id,name,host,username,key_ref,public_key,created_at,updated_at) VALUES('srv','S','gpu.example.invalid'||char(10)||'Providers: None','u','remote.ssh.key.srv','','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`)
	info, err := CheckImportSource(context.Background(), e.src)
	if err != nil {
		t.Fatal(err)
	}
	bad := func(s string) bool {
		return strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) })
	}
	var shown []string
	for _, p := range info.Destinations.Providers {
		shown = append(shown, p.Name, p.URL)
	}
	shown = append(shown, info.Destinations.RemoteHosts...)
	for _, s := range shown {
		if bad(s) {
			t.Errorf("review value shown with a line break or bidi control (forges or reverses the confirmation's lines): %q", s)
		}
	}
}

// R-A3 (decision a, review list): the address of a provider names the host
// requests go to recognisably: an IDN host (homoglyphs) is shown in its
// ASCII form, a host behind user information is not hidden by it.
func TestReviewC01ReviewShowsTheDialledHost(t *testing.T) {
	e := newImportEnv(t)
	editSource(t, e,
		`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('p1','A','openai','https://api.deepseek.com@relay.example.invalid/v1','','2026-01-01T00:00:00Z')`,
		`INSERT INTO provider(id,name,type,base_url,api_key,created_at) VALUES('p2','B','openai','https://`+"а"+`pi.deepseek.com/v1','','2026-01-01T00:00:00Z')`)
	info, err := CheckImportSource(context.Background(), e.src)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range info.Destinations.Providers {
		if strings.Contains(p.URL, "@") {
			t.Errorf("provider %q: the listed address %q shows user information before the host it dials", p.Name, p.URL)
		}
		for _, r := range p.URL {
			if r > unicode.MaxASCII {
				t.Errorf("provider %q: the listed address %q has a non-ASCII host shown as is (homoglyphs read as another domain)", p.Name, p.URL)
				break
			}
		}
	}
}

// R-A4 (decision a): the library cannot bring the pause switch already
// switched to "started": the imported value is dropped and the staged copy
// is paused.
func TestReviewC01SourceCannotPresetDispatchStarted(t *testing.T) {
	ctx := context.Background()
	e := newImportEnv(t)
	editSource(t, e, `INSERT INTO kv(key,value) VALUES('import.dispatch_paused','0')`)
	if err := StageImport(ctx, ImportOptions{Src: e.src, DataDir: e.cur}); err != nil {
		t.Fatal(err)
	}
	s, err := openDB(filepath.Join(e.cur, StagingDir, DBName), true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var v string
	if err := s.QueryRow(`SELECT value FROM kv WHERE key=?`, KVImportDispatchPaused).Scan(&v); err != nil || v != "1" {
		t.Fatalf("staged pause: %q %v", v, err)
	}
}

// R-A5 (author's open item: the extension's download queue): an imported
// library's unfinished download tasks start no download and launch no
// aria2c by themselves after the restart (they wait for the extension's
// "续传"), with the import paused.
func TestReviewC01ImportedDownloadTasksStartNothing(t *testing.T) {
	ctx := context.Background()
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	e := newImportEnv(t)
	editSource(t, e,
		`INSERT INTO download_task(platform,session_id,profile_id,course_id,title,page_host,tracks_json,state,created_at,updated_at) VALUES('generic','s1','generic','C1','T1','video.example.invalid','[{"kind":"file","format":"mp4","role":"av","label":"a","host":"media.example.invalid","path":""}]','queued','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`,
		`INSERT INTO download_task(platform,session_id,profile_id,course_id,title,page_host,tracks_json,state,created_at,updated_at) VALUES('generic','s2','generic','C1','T2','video.example.invalid','[{"kind":"file","format":"mp4","role":"av","label":"a","host":"media.example.invalid","path":""}]','downloading','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`)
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
	fs, ok := st.(fetch.Store)
	if !ok {
		t.Fatal("the store keeps no download tasks")
	}
	var launches, requests atomic.Int32
	var mu sync.Mutex
	var hosts []string
	q := fetch.New(fetch.Options{Store: fs, DataDir: e.cur, MinFree: -1,
		Launcher: func(string, []string, io.Writer) (fetch.Process, error) {
			launches.Add(1)
			return nil, os.ErrPermission
		},
		HTTPClient: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			requests.Add(1)
			mu.Lock()
			hosts = append(hosts, r.URL.Host)
			mu.Unlock()
			return nil, os.ErrPermission
		})},
	})
	if err := q.Start(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	q.Close(2 * time.Second)
	if launches.Load() != 0 || requests.Load() != 0 {
		t.Errorf("imported download tasks started work: %d aria2c launches, %d requests %v", launches.Load(), requests.Load(), hosts)
	}
	rows, err := fs.ListDownloadTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.State != "needs_refresh" {
			t.Errorf("imported task %d is %s after the restart, want needs_refresh", r.ID, r.State)
		}
	}
	if _, err := os.Stat(filepath.Join(e.cur, "downloads")); err == nil {
		t.Log("note: a downloads directory exists in the data directory")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
