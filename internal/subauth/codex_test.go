// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package subauth

// The experimental track (codex_compat, oai-step6 T6a) in the Manager: the
// risk notice gate, the account id, the independence of the two tracks on
// one Manager, the retirement rules (with GOMAXPROCS=1) and the error
// mapping.

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/oauthkit"
	"lectureflow/internal/secrets"
)

const codex = model.ProviderCodexCompat

// A whole sign-in of an experimental-track provider, its tokens, its
// account id, what it stores (its own track's row, no kv row) and the
// sign-out.
func TestCodexSignInTokenAccountIDAndSignOut(t *testing.T) {
	withKey(t, 31)
	e := newEnv(t, map[string]string{"x1": codex})
	ctx := ctxT(t)

	if a, err := e.m.Account(ctx, "x1"); err != nil || a.State != AuthNone {
		t.Fatalf("before: %v %v", a, err)
	}
	_, err := e.m.AccountID(ctx, "x1")
	if se := e.wantKind(err, KindNotSignedIn); !se.NeedsUser() {
		t.Fatal(se)
	}

	st := e.codexLogin("x1", nil)
	if st.State != LoginDone || st.Err != nil || st.ResetSuggested {
		t.Fatalf("sign-in ended %v", st)
	}
	eventually(t, "OnSignedIn for x1", func() bool { return e.signedInOf("x1") == 1 })
	q := e.cx.authParams[len(e.cx.authParams)-1]
	if r, _ := url.Parse(q.Get("redirect_uri")); r.Hostname() != "127.0.0.1" || r.Path != "/auth/callback" {
		t.Fatal("redirect URI")
	}
	a, err := e.m.Account(ctx, "x1")
	e.note(a)
	if err != nil || a.State != AuthSignedIn || a.Label != cxEmail || a.Plan != "plus" || a.PlanUsage || a.Since.IsZero() || a.Warning != nil {
		t.Fatalf("after: %v %v", a, err)
	}
	tok, err := e.m.Token(ctx, "x1")
	if err != nil || tok == "" {
		t.Fatalf("Token %v", err)
	}
	tok2, err := e.m.Rejected(ctx, "x1", tok)
	if err != nil || tok2 == tok {
		t.Fatalf("Rejected %v", err)
	}
	id, err := e.m.AccountID(ctx, "x1")
	if err != nil || id != cxAccount {
		t.Fatalf("AccountID: %v", err)
	}

	// the credential sealed under its own track; no kv row of either track
	if c, err := e.raw.(db.OAuthCredentialStore).GetOAuthCredential(ctx, "x1", db.OAuthTrackCodex); err != nil || len(c.Secret) == 0 {
		t.Fatalf("credential %v", err)
	}
	if _, err := e.raw.(db.OAuthCredentialStore).GetOAuthCredential(ctx, "x1", db.OAuthTrackSIWC); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("readable as the official track: %v", err)
	}
	if ids, err := e.raw.(db.OAuthSecretPlainInspector).UnsealedOAuthCredentials(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("credential stored in the clear: %v %v", ids, err)
	}
	for _, k := range []string{KVHostID, KVSIWCClientID} {
		if _, ok, _ := e.raw.GetKV(ctx, k); ok {
			t.Fatalf("the experimental track wrote the official track's %s", k)
		}
	}
	// nothing reached the official track's fake
	if e.fa.refreshCount() != 0 || len(e.fa.authParams) != 0 || e.clients("x1") != 0 {
		t.Fatal("the official track was used")
	}

	res, err := e.m.Logout(ctx, "x1")
	e.note(res)
	if err != nil || !res.HadCredential || !res.Revoked || res.RevokeErr != nil {
		t.Fatalf("Logout %v %v", res, err)
	}
	if e.hasCredential("x1") || len(e.cx.revokedTokens()) != 1 {
		t.Fatal("not cleared or not revoked")
	}
	if a, _ := e.m.Account(ctx, "x1"); a.State != AuthNone {
		t.Fatalf("after the sign-out: %v", a)
	}
	if e.codexClients("x1") != 1 || e.portsSet.Load() {
		t.Fatalf("%d clients; ports set by the Manager: %v", e.codexClients("x1"), e.portsSet.Load())
	}
}

// No sign-in starts without a confirmed risk notice: none injected, or
// the injected check says no. Nothing listens, nothing is sent.
func TestCodexSignInNeedsTheRiskNotice(t *testing.T) {
	e := newEnv(t, map[string]string{"x1": codex, "p1": plan})
	ctx := ctxT(t)
	e.acked.Store(false)
	check := func(m *Manager) {
		t.Helper()
		st, err := m.StartLogin(ctx, "x1", oauthkit.PageText{})
		se := e.wantKind(err, KindNotAcked)
		if !se.NeedsUser() || se.ProviderType != codex || st.State != LoginIdle || st.AuthURL != "" {
			t.Fatalf("%v %+v", st, se)
		}
		checkInfo(t, se)
		if info := se.Info(); info.Code != CodeErrExperimentalNotAcked || info.Params["type"] != codex {
			t.Fatalf("info %v", info)
		}
	}
	check(e.m)
	if e.ackAsked.Load() == 0 {
		t.Fatal("the check was not asked")
	}
	// a Manager without the check refuses every experimental sign-in
	bare := New(Options{Store: e.st, Settings: dbProviders{st: e.raw}, Logger: slog.New(slog.NewJSONHandler(e.logs, nil)), Codex: e.codexHook})
	t.Cleanup(bare.Close)
	check(bare)
	if len(e.cx.requests()) != 0 || len(e.cx.authParams) != 0 {
		t.Fatal("a refused sign-in reached the server")
	}
	// the official track does not ask
	asked := e.ackAsked.Load()
	if st, err := e.m.StartLogin(ctx, "p1", oauthkit.PageText{}); err != nil || st.State != LoginWaiting {
		t.Fatalf("official: %v %v", st, err)
	}
	e.m.CancelLogin("p1")
	if e.ackAsked.Load() != asked {
		t.Fatal("the official track asked for the experimental risk notice")
	}
	// confirmed: it starts
	e.acked.Store(true)
	if st := e.codexLogin("x1", nil); st.State != LoginDone {
		t.Fatalf("after the confirmation: %v", st)
	}
}

// Review R112 M1: once the confirmation no longer counts (the notice's
// text version went up, data from elsewhere was imported) while the
// provider and its credential stay, no token and no account id: the
// client is not asked and nothing is sent. Account, LoginStatus,
// CancelLogin and Logout still work; with the confirmation back the
// provider works again.
func TestCodexRequestsNeedTheRiskNotice(t *testing.T) {
	e := newEnv(t, map[string]string{"x1": codex, "p1": plan})
	ctx := ctxT(t)
	if st := e.codexLogin("x1", nil); st.State != LoginDone {
		t.Fatalf("sign-in %v", st)
	}
	tok, err := e.m.Token(ctx, "x1")
	if err != nil {
		t.Fatal(err)
	}
	e.seedCredential("p1", seedRefresh)

	e.acked.Store(false)
	sent := len(e.cx.requests())
	calls := map[string]func() error{
		"Token":     func() error { _, err := e.m.Token(ctx, "x1"); return err },
		"Rejected":  func() error { _, err := e.m.Rejected(ctx, "x1", tok); return err },
		"AccountID": func() error { _, err := e.m.AccountID(ctx, "x1"); return err },
	}
	for name, call := range calls {
		se := e.wantKind(call(), KindNotAcked)
		if !se.NeedsUser() || se.ProviderType != codex || se.ProviderID != "x1" || se.Info().Code != CodeErrExperimentalNotAcked {
			t.Fatalf("%s: %+v", name, se)
		}
		checkInfo(t, se)
	}
	if n := len(e.cx.requests()); n != sent {
		t.Fatalf("%d requests while the confirmation does not count", n-sent)
	}
	// the official track does not depend on it
	if _, err := e.m.Token(ctx, "p1"); err != nil {
		t.Fatalf("official track: %v", err)
	}
	// the state stays visible
	if a, err := e.m.Account(ctx, "x1"); err != nil || a.State != AuthSignedIn {
		t.Fatalf("Account %v %v", a, err)
	}
	if s := e.m.LoginStatus("x1"); s.State != LoginDone {
		t.Fatalf("LoginStatus %v", s)
	}
	e.m.CancelLogin("x1")

	// confirmed again: it works again
	e.acked.Store(true)
	if _, err := e.m.Token(ctx, "x1"); err != nil {
		t.Fatalf("Token after the confirmation: %v", err)
	}
	if id, err := e.m.AccountID(ctx, "x1"); err != nil || id != cxAccount {
		t.Fatalf("AccountID after the confirmation: %v", err)
	}

	// and the user can always sign out
	e.acked.Store(false)
	res, err := e.m.Logout(ctx, "x1")
	e.note(res)
	if err != nil || !res.HadCredential || !res.Revoked || e.hasCredential("x1") {
		t.Fatalf("Logout without the confirmation: %v %v", res, err)
	}
	// a provider whose client was never made is refused before one is
	e.seedCodexCredential("x1", cxSeed2)
	e.m.Forget("x1")
	eventually(t, "x1 forgotten", func() bool {
		e.m.mu.Lock()
		defer e.m.mu.Unlock()
		return e.m.entries["x1"] == nil && e.m.retiring["x1"] == nil
	})
	made := e.codexClients("x1")
	_, err = e.m.Token(ctx, "x1")
	e.wantKind(err, KindNotAcked)
	if e.codexClients("x1") != made {
		t.Fatal("a client was made for a refused call")
	}
}

// A timed-out sign-in tells how many callbacks it ignored (both tracks).
func TestTimeoutCountsIgnoredCallbacks(t *testing.T) {
	e := newEnv(t, map[string]string{"x1": codex, "p1": plan})
	e.loginTimeout.Store(int64(400 * time.Millisecond))
	st, err := e.m.StartLogin(ctxT(t), "x1", oauthkit.PageText{})
	if err != nil {
		t.Fatal(err)
	}
	e.note(st)
	cb := e.cx.authorize(t, st.AuthURL, nil)
	for i := 0; i < 3; i++ {
		browserGet(t, strings.Replace(cb, "state=", "state=stale_tab_test", 1))
	}
	end := e.waitLogin("x1")
	if end.State != LoginFailed || end.Err == nil || end.Err.Kind != KindTimeout || end.ResetSuggested {
		t.Fatalf("%v", end)
	}
	if info := end.Err.Info(); info.Code != CodeErrTimeoutIgnored || info.Params["ignored"] != 3 || end.Err.NeedsUser() {
		t.Fatalf("info %v", info)
	}
	checkInfo(t, end.Err)
	if strings.Count(e.logs.String(), "without this sign-in's state was ignored") != 3 {
		t.Fatal("ignored callbacks not logged")
	}
	// nothing ignored (the usual case: the user did not finish): the plain
	// code with its old params (the official track here)
	if _, err := e.m.StartLogin(ctxT(t), "p1", oauthkit.PageText{}); err != nil {
		t.Fatal(err)
	}
	end = e.waitLogin("p1")
	if end.Err == nil || end.Err.Kind != KindTimeout || end.Err.NeedsUser() {
		t.Fatalf("official: %v", end)
	}
	if info := end.Err.Info(); info.Code != CodeErrTimeout || len(info.Params) != 1 || info.Params["provider"] != "p1" {
		t.Fatalf("official info %v", info)
	}
	checkInfo(t, end.Err)
}

// One Manager, one provider per track: separate clients, servers, rows;
// the single sign-in rule spans both; one track's operations never touch
// the other's provider.
func TestTracksOnOneManagerAreIndependent(t *testing.T) {
	withKey(t, 32)
	e := newEnv(t, map[string]string{"p1": plan, "x1": codex, "x2": codex})
	ctx := ctxT(t)
	e.seedCredential("p1", seedRefresh)
	e.seedCodexCredential("x1", cxSeed)
	// a row of the official track under an experimental-track provider
	// (its type changed behind the app's back): "none", kept
	if err := e.raw.(db.OAuthCredentialStore).PutOAuthCredential(ctx,
		db.OAuthCredential{ProviderID: "x2", Track: db.OAuthTrackSIWC, Secret: stored(seedRefresh2)}); err != nil {
		t.Fatal(err)
	}

	tp, err := e.m.Token(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := e.m.Token(ctx, "x1")
	if err != nil || tx == tp {
		t.Fatalf("x1: %v", err)
	}
	if e.fa.refreshCount() != 1 || e.cx.refreshCount() != 1 || e.clients("p1") != 1 || e.codexClients("x1") != 1 ||
		e.clients("x1") != 0 || e.codexClients("p1") != 0 {
		t.Fatal("a track used the other's server or client")
	}
	if a, err := e.m.Account(ctx, "x2"); err != nil || a.State != AuthNone {
		t.Fatalf("x2 reads the other track's row: %v %v", a, err)
	}
	if res, err := e.m.Logout(ctx, "x2"); err != nil || res.HadCredential || !e.hasCredential("x2") {
		t.Fatalf("x2 sign-out touched the other track's row: %v %v", res, err)
	}
	if st, err := e.m.StartLogin(ctx, "x2", oauthkit.PageText{}); err != nil || st.State != LoginWaiting {
		t.Fatalf("x2 sign-in: %v %v", st, err)
	}

	// one sign-in at a time, across the tracks
	_, err = e.m.StartLogin(ctx, "p1", oauthkit.PageText{})
	if se := e.wantKind(err, KindLoginRunning); se.Running != "x2" {
		t.Fatalf("%+v", se)
	}
	e.m.CancelLogin("x2")

	// each track's own operations only
	_, err = e.m.AccountID(ctx, "p1")
	if se := e.wantKind(err, KindNotSupported); se.Code != CodeNoAccountID || se.NeedsUser() || se.Info().Code != CodeErrNotSupported {
		t.Fatalf("%+v", se)
	}
	err = e.m.ResetRegistration(ctx, "x1")
	if se := e.wantKind(err, KindNotSupported); se.Code != CodeNoRegistration || se.ProviderType != codex || se.Info().Params["type"] != codex {
		t.Fatalf("%+v", se)
	}
	checkInfo(t, toError("x1", err))
	if err := e.m.ResetRegistration(ctx, "p1"); err != nil {
		t.Fatal(err)
	}

	// signing one out leaves the other signed in and untouched
	if _, err := e.m.Logout(ctx, "x1"); err != nil {
		t.Fatal(err)
	}
	if len(e.fa.revoked) != 0 || len(e.cx.revokedTokens()) != 1 {
		t.Fatal("the sign-out reached the other track")
	}
	if a, _ := e.m.Account(ctx, "p1"); a.State != AuthSignedIn {
		t.Fatalf("p1 after x1's sign-out: %v", a)
	}
	if _, err := e.m.Token(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Logout(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	if len(e.cx.revokedTokens()) != 1 || !e.hasCredential("x2") {
		t.Fatal("p1's sign-out reached the experimental track")
	}
}

type creditProviderSettings struct{ p model.Provider }

func (s creditProviderSettings) Provider(id string) (model.Provider, bool) { return s.p, s.p.ID == id }

func TestCreditLoginDuringClientRetirement(t *testing.T) {
	const id = "credit-test"
	m := New(Options{Settings: creditProviderSettings{model.Provider{ID: id, Type: codex}}, ExperimentalAcked: func(string) bool { return true }})
	t.Cleanup(m.Close)
	m.retiring[id] = &entry{done: make(chan struct{})}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if login, err := m.CodexLoginMarker(ctx, id); login != nil || !errors.Is(err, codexauth.ErrLoginChanged) {
		t.Fatalf("a confirmation waited for a successor: %v", err)
	}
	if s, err := m.CodexRequestCredentials(ctx, id, t.Context().Done(), "test-refused"); s.Login != nil || !errors.Is(err, codexauth.ErrLoginChanged) {
		t.Fatalf("a renewal waited for a successor: %v", err)
	}
}

// The official track's retirement rules hold for the experimental track:
// a retired client never refreshes beside its successor, also with
// GOMAXPROCS=1.
func TestCodexRetiredClient(t *testing.T) {
	newM := func(e *env, armed *atomic.Bool, hook func(m *Manager)) (*Manager, *atomic.Int32) {
		target, _ := url.Parse(e.cx.srv.URL)
		made := new(atomic.Int32)
		var m *Manager
		m = New(Options{
			Store: e.st, Settings: dbProviders{st: e.raw},
			Logger:            slog.New(slog.NewJSONHandler(e.logs, nil)),
			ExperimentalAcked: func(string) bool { return true },
			Now: func() time.Time {
				if armed.CompareAndSwap(true, false) {
					hook(m)
				}
				return time.Now()
			},
			Codex: func(id string, cfg *codexauth.Config) {
				made.Add(1)
				cfg.Transport = &mapTransport{target: target, base: &http.Transport{Proxy: nil}}
				cfg.Sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
				cfg.CallbackPorts = []int{0}
			},
		})
		t.Cleanup(m.Close)
		return m, made
	}
	for _, procs := range []int{1, 0} {
		for i := 0; i < 10; i++ {
			// the caller is already dead when the provider is forgotten
			func() {
				if procs > 0 {
					defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(procs))
				}
				e := newEnv(t, map[string]string{"x1": codex})
				e.seedCodexCredential("x1", cxSeed)
				var armed atomic.Bool
				m, made := newM(e, &armed, func(m *Manager) {
					m.Forget("x1")
					time.Sleep(20 * time.Millisecond)
				})
				dead, cancel := context.WithCancel(context.Background())
				cancel()
				armed.Store(true)
				if _, err := m.Token(dead, "x1"); KindOf(err) != KindCancelled {
					t.Fatalf("first call: %v", err)
				}
				runtime.Gosched()
				tok, err := m.Token(ctxT(t), "x1")
				e.note(err)
				if err != nil || tok == "" {
					t.Fatalf("procs=%d: second call: %v", procs, err)
				}
				e.cx.mu.Lock()
				refreshes, rejected, most := e.cx.refreshes, e.cx.rejected, e.cx.maxInflight
				e.cx.mu.Unlock()
				if made.Load() != 2 || refreshes != 1 || rejected != 0 || most > 1 {
					t.Fatalf("procs=%d: %d clients, %d refreshes (%d rejected, %d at once)", procs, made.Load(), refreshes, rejected, most)
				}
			}()
			// the caller gives up while its refresh takes off
			func() {
				if procs > 0 {
					defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(procs))
				}
				e := newEnv(t, map[string]string{"x1": codex})
				e.seedCodexCredential("x1", cxSeed)
				e.cx.set(func(f *fakeCodex) { f.refreshDelay = 20 * time.Millisecond })
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var armed atomic.Bool
				m, made := newM(e, &armed, func(m *Manager) {
					m.Forget("x1")
					go cancel()
				})
				armed.Store(true)
				_, err := m.Token(ctx, "x1")
				e.note(err)
				runtime.Gosched()
				tok, err2 := m.Token(ctxT(t), "x1")
				e.note(err2)
				if err2 != nil || tok == "" {
					t.Fatalf("procs=%d: second call: %v (first: %v)", procs, err2, err)
				}
				e.cx.mu.Lock()
				rejected, most := e.cx.rejected, e.cx.maxInflight
				e.cx.mu.Unlock()
				if rejected != 0 || most > 1 || made.Load() != 2 {
					t.Fatalf("procs=%d: %d clients, %d rejected refresh tokens, %d refreshes at once", procs, made.Load(), rejected, most)
				}
			}()
		}
	}
}

// A refresh token the server rejected: "expired" with the reason, the row
// cleared; the same for AccountID.
func TestCodexRejectedRefreshToken(t *testing.T) {
	e := newEnv(t, map[string]string{"x1": codex})
	ctx := ctxT(t)
	e.seedCodexCredential("x1", cxSeedStale)
	_, err := e.m.Token(ctx, "x1")
	if se := e.wantKind(err, KindReauth); se.Code != "invalid_grant" || !se.NeedsUser() || se.Info().Code != CodeErrReauth {
		t.Fatalf("%+v", se)
	}
	if e.hasCredential("x1") {
		t.Fatal("the rejected credential must be cleared")
	}
	a, err := e.m.Account(ctx, "x1")
	e.note(a)
	if err != nil || a.State != AuthExpired || a.Err == nil || a.Err.Kind != KindReauth {
		t.Fatalf("%v %v", a, err)
	}
	_, err = e.m.AccountID(ctx, "x1")
	e.wantKind(err, KindReauth)
}

// Failed sign-ins of the experimental track: never "register again"; the
// distinct codes of a refused client and of an account it cannot use.
func TestCodexFailedSignIns(t *testing.T) {
	e := newEnv(t, map[string]string{"x1": codex})
	st := e.codexLogin("x1", url.Values{"error": {"invalid_client"}})
	if st.State != LoginFailed || st.Err == nil || st.Err.Kind != KindConfig || !st.Err.NeedsUser() || st.ResetSuggested ||
		st.Err.Info().Code != CodeErrCodexClientRejected || st.Err.Info().Params["reason"] != "invalid_client" {
		t.Fatalf("refused client: %v", st)
	}
	checkInfo(t, st.Err)
	st = e.codexLogin("x1", url.Values{"error": {"access_denied"}, "error_description": {"missing_codex_entitlement"}})
	if st.State != LoginFailed || st.Err == nil || st.Err.Kind != KindNotEntitled || !st.Err.NeedsUser() ||
		st.Err.Info().Code != CodeErrCodexNotEntitled {
		t.Fatalf("not entitled: %v", st)
	}
	checkInfo(t, st.Err)
	st = e.codexLogin("x1", url.Values{"error": {"access_denied"}})
	if st.State != LoginFailed || st.Err == nil || st.Err.Kind != KindDenied || st.Err.Info().Code != CodeErrDenied {
		t.Fatalf("denied: %v", st)
	}
	e.cx.set(func(f *fakeCodex) { f.exchangeErr = "invalid_client" })
	st = e.codexLogin("x1", nil)
	if st.State != LoginFailed || st.Err.Kind != KindConfig || st.ResetSuggested {
		t.Fatalf("exchange refused: %v", st)
	}
	e.cx.set(func(f *fakeCodex) { f.exchangeErr = "" })
	e.loginTimeout.Store(int64(200 * time.Millisecond))
	e.m.Forget("x1")
	if _, err := e.m.StartLogin(ctxT(t), "x1", oauthkit.PageText{}); err != nil {
		t.Fatal(err)
	}
	if st := e.waitLogin("x1"); st.State != LoginFailed || st.Err.Kind != KindTimeout || st.ResetSuggested {
		t.Fatalf("timeout: %v", st)
	}
	if e.hasCredential("x1") {
		t.Fatal("a failed sign-in stored a credential")
	}
}

// The Manager's User-Agent reaches the experimental track's requests; one
// that names "codex" makes no client.
func TestCodexUserAgent(t *testing.T) {
	e := newEnv(t, map[string]string{"x1": codex})
	acked := func(string) bool { return true }
	m := New(Options{Store: e.st, Settings: dbProviders{st: e.raw}, Logger: slog.New(slog.NewJSONHandler(e.logs, nil)),
		UserAgent: "LectureFlow/9.9.9 (windows)", Codex: e.codexHook, ExperimentalAcked: acked})
	t.Cleanup(m.Close)
	e.seedCodexCredential("x1", cxSeed)
	if _, err := m.Token(ctxT(t), "x1"); err != nil {
		t.Fatal(err)
	}
	reqs := e.cx.requests()
	if len(reqs) != 1 || reqs[0].ua != "LectureFlow/9.9.9 (windows)" || reqs[0].originator != "lectureflow" {
		t.Fatalf("requests %+v", reqs)
	}
	bad := New(Options{Store: e.st, Settings: dbProviders{st: e.raw}, Logger: slog.New(slog.NewJSONHandler(e.logs, nil)),
		UserAgent: "codex_cli_rs/0.1", Codex: e.codexHook, ExperimentalAcked: acked})
	t.Cleanup(bad.Close)
	_, err := bad.Token(ctxT(t), "x1")
	if se := e.wantKind(err, KindUnavailable); se.Code != CodeClientSetup {
		t.Fatalf("%+v", se)
	}
}

// Every codexauth kind maps to the kind of the same name; the distinct
// codes of the experimental track; NeedsUser and Info as for the official
// track; the store mapping is the same.
func TestCodexErrorMapping(t *testing.T) {
	if codexauth.CodeRotatedUnsaved != codeRotatedUnsaved || codexauth.CodeClosed != codeClientClosed {
		t.Fatal("the two login packages name a shared code differently")
	}
	cases := []struct {
		in    codexauth.Kind
		want  Kind
		needs bool
	}{
		{codexauth.KindReauth, KindReauth, true}, {codexauth.KindNotSignedIn, KindNotSignedIn, true},
		{codexauth.KindConfig, KindConfig, true}, {codexauth.KindNotEntitled, KindNotEntitled, true},
		{codexauth.KindStorage, KindStorage, false}, {codexauth.KindTemporary, KindTemporary, false},
		{codexauth.KindProtocol, KindProtocol, false}, {codexauth.KindDenied, KindDenied, false},
		{codexauth.KindStateMismatch, KindStateMismatch, false}, {codexauth.KindTimeout, KindTimeout, false},
		{codexauth.KindIDToken, KindIDToken, false}, {codexauth.KindCancelled, KindCancelled, false},
		{codexauth.KindLoginRunning, KindLoginRunning, false}, {codexauth.KindPortUnavailable, KindPortUnavailable, false},
	}
	if len(cases) != len(codexKindOf) {
		t.Fatalf("%d cases for %d kinds", len(cases), len(codexKindOf))
	}
	for _, c := range cases {
		src := &codexauth.Error{Kind: c.in, Code: "some_code", Status: 400}
		e := toError("x1", src)
		if e.Kind != c.want || e.NeedsUser() != c.needs || e.Code != "some_code" || e.Status != 400 || errors.Unwrap(e) != error(src) {
			t.Errorf("%s: %+v needs=%v", c.in, e, e.NeedsUser())
		}
		checkInfo(t, e)
	}
	for _, c := range []struct {
		err  *codexauth.Error
		code string
	}{
		{&codexauth.Error{Kind: codexauth.KindConfig, Code: "invalid_client"}, CodeErrCodexClientRejected},
		{&codexauth.Error{Kind: codexauth.KindPortUnavailable}, CodeErrCodexPortsBusy},
		{&codexauth.Error{Kind: codexauth.KindNotEntitled, Code: codexauth.CodeNotEntitled}, CodeErrCodexNotEntitled},
		{&codexauth.Error{Kind: codexauth.KindNotEntitled, Code: codexauth.CodeFedRAMP}, CodeErrCodexAccountUnsupported},
		{&codexauth.Error{Kind: codexauth.KindStorage, Code: codexauth.CodeRotatedUnsaved}, CodeErrRotatedUnsaved},
		{&codexauth.Error{Kind: codexauth.KindProtocol, Code: "no_expires_in"}, CodeErrNoExpiresIn},
		{&codexauth.Error{Kind: codexauth.KindIDToken, Code: "no_account_id"}, CodeErrIDToken},
		{&codexauth.Error{Kind: codexauth.KindReauth, Code: "unauthorized"}, CodeErrReauth},
	} {
		e := toError("x1", c.err)
		if got := e.Info().Code; got != c.code {
			t.Errorf("%s/%s: %s, want %s", c.err.Kind, c.err.Code, got, c.code)
		}
		checkInfo(t, e)
	}
	// the official track's config and port errors keep their own codes
	if c := toError("p1", newAuthErr("config", "invalid_client", 0)).Info().Code; c != CodeErrConfig {
		t.Error(c)
	}
	if c := toError("p1", newAuthErr("port_unavailable", "", 0)).Info().Code; c != CodeErrPortUnavailable {
		t.Error(c)
	}
	if !(&Error{Kind: KindStorage, Code: codexauth.CodeRotatedUnsaved}).NeedsUser() {
		t.Error("rotated unsaved")
	}
	// a closed experimental client is "closed" to withClient
	if !clientClosed(toError("x1", &codexauth.Error{Kind: codexauth.KindCancelled, Code: codexauth.CodeClosed})) ||
		clientClosed(&codexauth.Error{Kind: codexauth.KindCancelled}) {
		t.Error("clientClosed")
	}
	// a store failure: by whether this run has a data key, as for the
	// official track
	secrets.ResetForTest()
	noKey := toError("x1", errors.Join(&codexauth.Error{Kind: codexauth.KindStorage, Code: "load_failed"}, secrets.ErrUndecryptable))
	if noKey.Kind != KindStorage || noKey.Code != CodeDataKeyUnavailable {
		t.Errorf("no data key: %+v", noKey)
	}
	withKey(t, 33)
	und := toError("x1", errors.Join(&codexauth.Error{Kind: codexauth.KindStorage, Code: "load_failed"}, secrets.ErrUndecryptable))
	if und.Kind != KindReauth || und.Code != CodeUndecryptable {
		t.Errorf("undecryptable: %+v", und)
	}
	other := toError("x1", errors.Join(&codexauth.Error{Kind: codexauth.KindStorage, Code: "save_failed"}, errOtherTrack))
	if other.Code != CodeOtherTrack || !other.NeedsUser() {
		t.Errorf("other track: %+v", other)
	}
	secrets.ResetForTest()
	// an unknown kind is a protocol failure
	if e := toError("x1", &codexauth.Error{Kind: "brand_new"}); e.Kind != KindProtocol {
		t.Errorf("unknown kind: %+v", e)
	}
	// the Manager's own kinds of this step
	for _, k := range []Kind{KindNotAcked, KindNotSupported} {
		checkInfo(t, &Error{Kind: k, ProviderID: "x1", ProviderType: codex})
	}
	// texts carry the provider id and the fixed text, nothing else
	e := toError("x1", &codexauth.Error{Kind: codexauth.KindConfig, Code: "invalid_client"})
	if !strings.HasPrefix(e.Error(), `subauth: provider "x1": codexauth: `) {
		t.Errorf("%q", e.Error())
	}
	for _, c := range []string{CodeErrExperimentalNotAcked, CodeErrNotSupported, CodeErrCodexClientRejected, CodeErrCodexNotEntitled,
		CodeErrCodexAccountUnsupported, CodeErrCodexPortsBusy} {
		if !slices.Contains(ErrorCodes, c) || slices.Contains(ErrorWarnings, c) {
			t.Errorf("%s not listed as an error", c)
		}
	}
}
