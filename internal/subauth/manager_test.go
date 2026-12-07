// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package subauth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"lectureflow/internal/chatgptauth"
	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/oauthkit"
	"lectureflow/internal/secrets"
)

// The shapes the LLM wire expects (internal/llm's SubscriptionAuth and
// needsUser, task W2), restated here: subauth does not import llm.
type subscriptionAuth interface {
	Token(ctx context.Context, providerID string) (string, error)
	Rejected(ctx context.Context, providerID, token string) (string, error)
}

var (
	_ subscriptionAuth                    = (*Manager)(nil)
	_ interface{ NeedsUser() bool }       = (*Error)(nil)
	_ interface{ Info() model.ErrorInfo } = (*Error)(nil)
)

const plan = model.ProviderChatGPTPlan

// A whole sign-in, the tokens, the stores it writes and the sign-out.
func TestSignInTokenAndSignOut(t *testing.T) {
	withKey(t, 7)
	e := newEnv(t, map[string]string{"p1": plan})
	ctx := ctxT(t)

	a, err := e.m.Account(ctx, "p1")
	e.note(a)
	if err != nil || a.State != AuthNone || a.SignedIn() {
		t.Fatalf("before: %v %v", a, err)
	}
	_, err = e.m.Token(ctx, "p1")
	if se := e.wantKind(err, KindNotSignedIn); !se.NeedsUser() || se.Info().Code != CodeErrNotSignedIn {
		t.Fatalf("not signed in: %v", se.Info())
	}

	if st := e.login("p1"); st.State != LoginDone || st.Err != nil || st.AuthURL != "" {
		t.Fatalf("sign-in ended %v", st)
	}
	eventually(t, "OnChange for p1", func() bool { return e.changesOf("p1") > 0 })
	eventually(t, "OnSignedIn for p1", func() bool { return e.signedInOf("p1") == 1 })
	a, err = e.m.Account(ctx, "p1")
	e.note(a)
	if err != nil || a.State != AuthSignedIn || a.Label != testEmail || !a.PlanUsage || a.Since.IsZero() || a.Warning != nil {
		t.Fatalf("after: %+v %v", a, err)
	}
	tok, err := e.m.Token(ctx, "p1")
	if err != nil || !strings.HasPrefix(tok, "tok_test_access") {
		t.Fatalf("Token %v", err)
	}
	tok2, err := e.m.Rejected(ctx, "p1", tok)
	if err != nil || tok2 == tok || !strings.HasPrefix(tok2, "tok_test_access") {
		t.Fatalf("Rejected %v", err)
	}

	// the stores: the credential sealed under its own track, the issued
	// client id sealed in kv, the host id plain in kv
	params := e.fa.lastAuthParams(t)
	if params.Get("client_id") != "dynamic_agent_client" || params.Get("agent_name_hint") != "LectureFlow" {
		t.Fatal("the first sign-in did not register")
	}
	if c, err := e.raw.(db.OAuthCredentialStore).GetOAuthCredential(ctx, "p1", db.OAuthTrackSIWC); err != nil || len(c.Secret) == 0 {
		t.Fatalf("credential %v", err)
	}
	if ids, err := e.raw.(db.OAuthSecretPlainInspector).UnsealedOAuthCredentials(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("credential stored in the clear: %v %v", ids, err)
	}
	if v, ok, err := e.raw.GetKV(ctx, KVSIWCClientID); err != nil || !ok || v != testIssued {
		t.Fatalf("client id kv %v %v", ok, err)
	}
	if _, kv, err := e.raw.(db.SecretPlainInspector).UnsealedSecrets(ctx); err != nil || slices.Contains(kv, KVSIWCClientID) {
		t.Fatalf("the client id is stored in the clear: %v %v", kv, err)
	}
	if v, ok, _ := e.raw.GetKV(ctx, KVHostID); !ok || v != params.Get("ext_agent_host_id") || !strings.HasPrefix(v, "urn:uuid:") {
		t.Fatal("host id kv")
	}

	res, err := e.m.Logout(ctx, "p1")
	e.note(res)
	if err != nil || !res.HadCredential || !res.Revoked || res.RevokeErr != nil {
		t.Fatalf("Logout %v %v", res, err)
	}
	if e.hasCredential("p1") {
		t.Fatal("the credential stayed")
	}
	if v, ok, _ := e.raw.GetKV(ctx, KVSIWCClientID); !ok || v != testIssued {
		t.Fatal("a sign-out must keep the registration")
	}
	if len(e.fa.revoked) != 1 {
		t.Fatalf("revoked %d tokens", len(e.fa.revoked))
	}
	a, _ = e.m.Account(ctx, "p1")
	e.note(a)
	if a.State != AuthNone {
		t.Fatalf("after the sign-out: %v", a)
	}
	_, err = e.m.Token(ctx, "p1")
	e.wantKind(err, KindNotSignedIn)
	if e.clients("p1") != 1 {
		t.Fatalf("%d clients made", e.clients("p1"))
	}
	// a sign-out, a cancelled and a failed sign-in do not count as signed in
	if _, err := e.m.StartLogin(ctx, "p1", oauthkit.PageText{}); err != nil {
		t.Fatal(err)
	}
	e.m.CancelLogin("p1")
	e.fa.set(func(f *fakeAuth) { f.omitPlan = true })
	if st := e.login("p1"); st.State != LoginFailed {
		t.Fatal(st)
	}
	time.Sleep(50 * time.Millisecond)
	if n := e.signedInOf("p1"); n != 1 {
		t.Fatalf("OnSignedIn called %d times", n)
	}
}

// R102: one client per provider. Concurrent callers share one client (and
// so one refresh: a second client would send the rotated-away refresh
// token); every provider has its own.
func TestOneClientPerProvider(t *testing.T) {
	e := newEnv(t, map[string]string{"p1": plan, "p2": plan})
	ctx := ctxT(t)
	e.seedCredential("p1", seedRefresh)
	e.seedCredential("p2", seedRefresh2)
	const n = 16
	toks := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			toks[i], errs[i] = e.m.Token(ctx, "p1")
		}(i)
	}
	wg.Wait()
	for i := range toks {
		if errs[i] != nil || toks[i] == "" || toks[i] != toks[0] {
			e.note(errs[i])
			t.Fatalf("call %d: %v", i, errs[i])
		}
	}
	if e.clients("p1") != 1 || e.fa.refreshCount() != 1 {
		t.Fatalf("%d clients, %d refreshes", e.clients("p1"), e.fa.refreshCount())
	}
	tok2, err := e.m.Token(ctx, "p2")
	if err != nil || tok2 == toks[0] || e.clients("p2") != 1 {
		t.Fatalf("p2: %v (%d clients)", err, e.clients("p2"))
	}
	for i := 0; i < 3; i++ {
		_, _ = e.m.Account(ctx, "p1")
		_ = e.m.LoginStatus("p1")
		if _, err := e.m.Token(ctx, "p1"); err != nil {
			t.Fatal(err)
		}
	}
	e.m.mu.Lock()
	live := len(e.m.entries)
	e.m.mu.Unlock()
	if e.clients("p1") != 1 || live != 2 {
		t.Fatalf("%d clients of p1, %d live", e.clients("p1"), live)
	}
}

// One sign-in at a time across all providers.
func TestOneSignInAtATime(t *testing.T) {
	e := newEnv(t, map[string]string{"p1": plan, "p2": plan})
	ctx := ctxT(t)
	st, err := e.m.StartLogin(ctx, "p1", oauthkit.PageText{})
	e.note(st)
	if err != nil || st.State != LoginWaiting || st.AuthURL == "" || !st.Active() {
		t.Fatalf("p1: %v %v", st, err)
	}
	_, err = e.m.StartLogin(ctx, "p2", oauthkit.PageText{})
	se := e.wantKind(err, KindLoginRunning)
	if se.Running != "p1" || se.Code != CodeOtherProvider || se.NeedsUser() || se.Info().Params["running"] != "p1" {
		t.Fatalf("other provider: %+v %v", se, se.Info())
	}
	_, err = e.m.StartLogin(ctx, "p1", oauthkit.PageText{})
	if se := e.wantKind(err, KindLoginRunning); se.Running != "p1" || se.Code != "" {
		t.Fatalf("same provider: %+v", se)
	}
	if s := e.m.LoginStatus("p2"); s.State != LoginIdle {
		t.Fatalf("p2 status %v", s)
	}
	e.m.CancelLogin("p1")
	if s := e.m.LoginStatus("p1"); s.State != LoginCancelled || s.AuthURL != "" {
		t.Fatalf("p1 after cancel: %v", s)
	}
	st2, err := e.m.StartLogin(ctx, "p2", oauthkit.PageText{})
	if err != nil || st2.State != LoginWaiting {
		t.Fatalf("p2 after p1 was cancelled: %v %v", st2, err)
	}
	browserGet(t, e.fa.authorize(t, st2.AuthURL))
	if s := e.waitLogin("p2"); s.State != LoginDone {
		t.Fatalf("p2 sign-in %v", s)
	}
	if st, err := e.m.StartLogin(ctx, "p1", oauthkit.PageText{}); err != nil || st.State != LoginWaiting {
		t.Fatalf("p1 again: %v %v", st, err)
	}
	e.m.CancelLogin("p1")
}

// Forget takes the client out of service without a second client ever
// working on the same credential: a call that arrives while the old
// client still refreshes waits for it, then a new client reads the store
// (with the rotated refresh token) again.
func TestForgetWaitsForCallsInside(t *testing.T) {
	e := newEnv(t, map[string]string{"p1": plan})
	ctx := ctxT(t)
	e.seedCredential("p1", seedRefresh)
	gate, entered := make(chan struct{}), make(chan struct{})
	e.fa.set(func(f *fakeAuth) { f.gate, f.entered = gate, entered })
	type result struct {
		tok string
		err error
	}
	first, second := make(chan result, 1), make(chan result, 1)
	go func() {
		tok, err := e.m.Token(ctx, "p1")
		first <- result{tok, err}
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the refresh did not start")
	}
	e.m.Forget("p1")
	go func() {
		tok, err := e.m.Token(ctx, "p1")
		second <- result{tok, err}
	}()
	time.Sleep(150 * time.Millisecond)
	select {
	case r := <-second:
		e.note(r.err)
		t.Fatalf("a call went through while the old client was still refreshing: %v", r.err)
	default:
	}
	if e.clients("p1") != 1 {
		t.Fatalf("%d clients while the old one still works", e.clients("p1"))
	}
	e.fa.set(func(f *fakeAuth) { f.gate = nil })
	close(gate)
	r1, r2 := <-first, <-second
	e.note(r1.err)
	e.note(r2.err)
	if r1.err != nil || r2.err != nil || r1.tok == "" || r2.tok == "" || r1.tok == r2.tok {
		t.Fatalf("first %v, second %v", r1.err, r2.err)
	}
	if e.clients("p1") != 2 || e.fa.refreshCount() != 2 {
		t.Fatalf("%d clients, %d refreshes", e.clients("p1"), e.fa.refreshCount())
	}
	// Forget of a provider without a client, twice: nothing
	e.m.Forget("p1")
	e.m.Forget("p1")
	e.m.Forget("nope")
}

// Forget cancels a sign-in in progress, and the next call reads the store
// again (a credential deleted behind the Manager's back is gone).
func TestForgetDropsState(t *testing.T) {
	e := newEnv(t, map[string]string{"p1": plan})
	ctx := ctxT(t)
	e.seedCredential("p1", seedRefresh)
	if a, _ := e.m.Account(ctx, "p1"); a.State != AuthSignedIn {
		t.Fatalf("seeded: %v", a)
	}
	st, err := e.m.StartLogin(ctx, "p1", oauthkit.PageText{})
	if err != nil || st.State != LoginWaiting {
		t.Fatalf("StartLogin %v %v", st, err)
	}
	cb := e.fa.authorize(t, st.AuthURL)
	if err := e.raw.(db.OAuthCredentialStore).DeleteOAuthCredential(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	if a, _ := e.m.Account(ctx, "p1"); a.State != AuthSignedIn {
		t.Fatalf("cached: %v", a)
	}
	e.m.Forget("p1")
	if a, _ := e.m.Account(ctx, "p1"); a.State != AuthNone {
		t.Fatalf("after Forget: %v", a)
	}
	if s := e.m.LoginStatus("p1"); s.State != LoginIdle {
		t.Fatalf("the new client has no sign-in: %v", s)
	}
	// the old sign-in's listener is closed: the browser cannot finish it
	cl := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 3 * time.Second}
	if resp, err := cl.Get(cb); err == nil {
		resp.Body.Close()
		t.Fatal("the cancelled sign-in still listens")
	}
	if e.hasCredential("p1") {
		t.Fatal("the cancelled sign-in signed in")
	}
}

// Prune (settings' OnChange) forgets the providers that are gone or changed
// their track.
func TestPrune(t *testing.T) {
	e := newEnv(t, map[string]string{"p1": plan, "p2": plan})
	ctx := ctxT(t)
	e.seedCredential("p1", seedRefresh)
	if _, err := e.m.Token(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	if a, _ := e.m.Account(ctx, "p2"); a.State != AuthNone {
		t.Fatal(a)
	}
	e.m.Prune() // nothing changed
	live := func() []string {
		e.m.mu.Lock()
		defer e.m.mu.Unlock()
		var ids []string
		for id := range e.m.entries {
			ids = append(ids, id)
		}
		for id := range e.m.retiring {
			ids = append(ids, "retiring:"+id)
		}
		slices.Sort(ids)
		return ids
	}
	if got := strings.Join(live(), ","); got != "p1,p2" {
		t.Fatalf("live %s", got)
	}
	if err := e.raw.DeleteProvider(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	e.m.Prune()
	eventually(t, "p1 dropped", func() bool { return strings.Join(live(), ",") == "p2" })
	_, err := e.m.Token(ctx, "p1")
	e.wantKind(err, KindUnknownProvider)

	p2, err := e.raw.GetProvider(ctx, "p2")
	if err != nil {
		t.Fatal(err)
	}
	p2.Type = model.ProviderCodexCompat
	if err := e.raw.UpdateProvider(ctx, p2); err != nil {
		t.Fatal(err)
	}
	e.m.Prune()
	eventually(t, "p2 dropped", func() bool { return len(live()) == 0 })
	// now an experimental-track provider: its own client, its own (empty)
	// credential row
	_, err = e.m.Token(ctx, "p2")
	e.wantKind(err, KindNotSignedIn)
	e.m.mu.Lock()
	track := e.m.entries["p2"].track
	e.m.mu.Unlock()
	if track != model.TrackCodex || e.codexClients("p2") != 1 || e.clients("p2") != 1 {
		t.Fatalf("p2: track %q, %d codex clients, %d official clients", track, e.codexClients("p2"), e.clients("p2"))
	}
}

// A provider whose type changed is noticed by the next call too (without
// Prune): the old client stops before anything else happens.
func TestTypeChangeWithoutPrune(t *testing.T) {
	e := newEnv(t, map[string]string{"p1": plan})
	ctx := ctxT(t)
	if a, _ := e.m.Account(ctx, "p1"); a.State != AuthNone {
		t.Fatal(a)
	}
	p, _ := e.raw.GetProvider(ctx, "p1")
	p.Type = model.ProviderOpenAI
	p.BaseURL, p.APIKey = "https://llm.example.invalid", "sk-test-not-a-real-key"
	if err := e.raw.UpdateProvider(ctx, p); err != nil {
		t.Fatal(err)
	}
	_, err := e.m.Token(ctx, "p1")
	e.wantKind(err, KindNoSignIn)
	e.m.mu.Lock()
	_, live := e.m.entries["p1"]
	e.m.mu.Unlock()
	if live {
		t.Fatal("the official-track client of a provider that is no longer one stayed")
	}
	p.Type, p.BaseURL, p.APIKey = plan, "", ""
	if err := e.raw.UpdateProvider(ctx, p); err != nil {
		t.Fatal(err)
	}
	if a, err := e.m.Account(ctx, "p1"); err != nil || a.State != AuthNone {
		t.Fatalf("%v %v", a, err)
	}
	if e.clients("p1") != 2 {
		t.Fatalf("%d clients made", e.clients("p1"))
	}
	// a deleted provider's client goes at the next call too
	if err := e.raw.DeleteProvider(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	_, err = e.m.Account(ctx, "p1")
	e.wantKind(err, KindUnknownProvider)
	e.m.mu.Lock()
	_, live = e.m.entries["p1"]
	e.m.mu.Unlock()
	if live {
		t.Fatal("the deleted provider's client stayed")
	}
}

// Close stops every client (a sign-in in progress is cancelled and its
// listener closed), refuses further calls and calls OnChange no more.
func TestClose(t *testing.T) {
	e := newEnv(t, map[string]string{"p1": plan})
	ctx := ctxT(t)
	st, err := e.m.StartLogin(ctx, "p1", oauthkit.PageText{})
	if err != nil || st.State != LoginWaiting {
		t.Fatalf("StartLogin %v %v", st, err)
	}
	cb := e.fa.authorize(t, st.AuthURL)
	eventually(t, "the waiting state reported", func() bool { return e.changesOf("p1") > 0 })
	e.m.Close()
	n := e.changesOf("p1")
	cl := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 3 * time.Second}
	if resp, err := cl.Get(cb); err == nil {
		resp.Body.Close()
		t.Fatal("the sign-in still listens after Close")
	}
	_, err = e.m.Token(ctx, "p1")
	if se := e.wantKind(err, KindClosed); se.NeedsUser() {
		t.Fatal("closed must not wait for the user")
	}
	_, err = e.m.StartLogin(ctx, "p1", oauthkit.PageText{})
	e.wantKind(err, KindClosed)
	a, err := e.m.Account(ctx, "p1")
	e.wantKind(err, KindClosed)
	if a.State != AuthError {
		t.Fatalf("account %v", a)
	}
	if s := e.m.LoginStatus("p1"); s.State != LoginIdle {
		t.Fatalf("status %v", s)
	}
	time.Sleep(100 * time.Millisecond)
	if e.changesOf("p1") != n {
		t.Fatal("OnChange after Close")
	}
	e.m.Close() // again: nothing
	if e.hasCredential("p1") {
		t.Fatal("signed in after Close")
	}
}

// Types without a sign-in track and unknown providers: clear errors, no
// client, no panic. (The experimental track has its own tests:
// codex_test.go.)
func TestProvidersWithoutSignIn(t *testing.T) {
	types := map[string]string{"o": model.ProviderOpenAI, "a": model.ProviderAnthropic, "c": model.ProviderClaudeCLI}
	e := newEnv(t, types)
	ctx := ctxT(t)
	want := map[string]Kind{"o": KindNoSignIn, "a": KindNoSignIn, "c": KindNoSignIn}
	for id, kind := range want {
		check := func(what string, err error) {
			t.Helper()
			se := e.wantKind(err, kind)
			// R107 S2: a sign-in cannot fix these: nothing waits for one
			if se.NeedsUser() || se.ProviderType != types[id] || se.ProviderID != id {
				t.Errorf("%s %s: %+v", id, what, se)
			}
			info := se.Info()
			if info.Params["type"] != types[id] || info.Params["provider"] != id {
				t.Errorf("%s %s: info %v", id, what, info)
			}
		}
		_, err := e.m.Token(ctx, id)
		check("Token", err)
		_, err = e.m.Rejected(ctx, id, "tok_test_x_rejected")
		check("Rejected", err)
		st, err := e.m.StartLogin(ctx, id, oauthkit.PageText{})
		check("StartLogin", err)
		if st.State != LoginIdle {
			t.Errorf("%s: %v", id, st)
		}
		_, err = e.m.Logout(ctx, id)
		check("Logout", err)
		a, err := e.m.Account(ctx, id)
		check("Account", err)
		if a.State != AuthError || a.Err == nil || a.Err.Kind != kind {
			t.Errorf("%s: account %v", id, a)
		}
		check("ResetRegistration", e.m.ResetRegistration(ctx, id))
		_, err = e.m.AccountID(ctx, id)
		check("AccountID", err)
		if s := e.m.LoginStatus(id); s.State != LoginIdle {
			t.Errorf("%s: status %v", id, s)
		}
		e.m.CancelLogin(id)
		e.m.Forget(id)
		if e.clients(id) != 0 || e.codexClients(id) != 0 {
			t.Errorf("%s: a client was made", id)
		}
	}
	_, err := e.m.Token(ctx, "nope")
	if se := e.wantKind(err, KindUnknownProvider); se.NeedsUser() || se.Info().Code != CodeErrUnknownProvider {
		t.Fatalf("%+v", se)
	}
	// a Manager without settings or store does not panic either
	bare := New(Options{})
	defer bare.Close()
	if _, err := bare.Token(ctx, "p1"); KindOf(err) != KindUnknownProvider {
		t.Fatalf("bare: %v", err)
	}
	noStore := New(Options{Settings: dbProviders{st: e.raw}})
	defer noStore.Close()
	if err := e.raw.InsertProvider(ctx, model.Provider{ID: "p9", Name: "P9", Type: plan, MaxConcurrency: 1, RPM: 1, BalanceAPI: model.BalanceNone}); err != nil {
		t.Fatal(err)
	}
	_, err = noStore.Token(ctx, "p9")
	if se := e.wantKind(err, KindStorage); se.Code != CodeNoCredentialStore || !se.NeedsUser() {
		t.Fatalf("%+v", se)
	}
}

// The credential adapter: none, round trip, the other track, unreadable,
// and store failures.
func TestCredentialStoreAdapter(t *testing.T) {
	withKey(t, 9)
	e := newEnv(t, map[string]string{"p1": plan})
	ctx := ctxT(t)
	cs := e.raw.(db.OAuthCredentialStore)
	s := &credStore{st: cs, id: "p1", track: db.OAuthTrackSIWC}
	if b, err := s.Load(ctx); b != nil || err != nil {
		t.Fatalf("none: %q %v", b, err)
	}
	if err := s.Clear(ctx); err != nil {
		t.Fatalf("clearing nothing (db.ErrNotFound) is success: %v", err)
	}
	if err := s.Save(ctx, stored(seedRefresh)); err != nil {
		t.Fatal(err)
	}
	if b, err := s.Load(ctx); err != nil || !strings.Contains(string(b), seedRefresh) {
		t.Fatalf("round trip: %v", err)
	}
	if err := s.Clear(ctx); err != nil || e.hasCredential("p1") {
		t.Fatalf("Clear %v", err)
	}

	// a row of the other track reads as none and is never deleted by it
	if err := cs.PutOAuthCredential(ctx, db.OAuthCredential{ProviderID: "p1", Track: db.OAuthTrackCodex, Secret: stored(seedRefresh2)}); err != nil {
		t.Fatal(err)
	}
	if b, err := s.Load(ctx); b != nil || err != nil {
		t.Fatalf("other track: %q %v", b, err)
	}
	if err := s.Clear(ctx); err != nil || !e.hasCredential("p1") {
		t.Fatalf("the other track's row was deleted (%v)", err)
	}
	if a, err := e.m.Account(ctx, "p1"); err != nil || a.State != AuthNone {
		t.Fatalf("other track account: %v %v", a, err)
	}
	if res, err := e.m.Logout(ctx, "p1"); err != nil || res.HadCredential || !e.hasCredential("p1") {
		t.Fatalf("other track sign-out: %v %v", res, err)
	}
	// ... and not overwritten (R107: db.PutOAuthCredential would replace it)
	if err := s.Save(ctx, stored(seedRefresh)); !errors.Is(err, errOtherTrack) {
		t.Fatalf("Save over the other track: %v", err)
	}
	if _, err := cs.GetOAuthCredential(ctx, "p1", db.OAuthTrackCodex); err != nil {
		t.Fatalf("the other track's row was overwritten: %v", err)
	}
	if se := toError("p1", newStorageErr(errOtherTrack)); se.Code != CodeOtherTrack || !se.NeedsUser() {
		t.Fatalf("other track error %+v", se)
	}
	if err := cs.DeleteOAuthCredential(ctx, "p1"); err != nil {
		t.Fatal(err)
	}

	// sealed with another installation's key: the store's error as it is;
	// Save replaces it and Clear deletes it
	if err := s.Save(ctx, stored(seedRefresh)); err != nil {
		t.Fatal(err)
	}
	withKey(t, 15)
	if err := s.Save(ctx, stored(seedRefresh2)); err != nil {
		t.Fatalf("Save over another installation's credential: %v", err)
	}
	withKey(t, 9)
	if err := s.Save(ctx, stored(seedRefresh)); err != nil {
		t.Fatal(err)
	}
	withKey(t, 10)
	b, err := s.Load(ctx)
	if b != nil || !errors.Is(err, secrets.ErrUndecryptable) {
		t.Fatalf("unreadable: %q %v", b, err)
	}
	if err := s.Clear(ctx); err != nil || e.hasCredential("p1") {
		t.Fatalf("Clear of an unreadable credential: %v", err)
	}

	// store failures pass through
	boom := errors.New("database is locked")
	fs := &faultStore{Store: e.raw, inner: cs, getErr: boom}
	s2 := &credStore{st: fs, id: "p1", track: db.OAuthTrackSIWC}
	if _, err := s2.Load(ctx); !errors.Is(err, boom) {
		t.Fatalf("Load %v", err)
	}
	if err := s2.Clear(ctx); !errors.Is(err, boom) || fs.deletes != 0 {
		t.Fatalf("Clear %v (%d deletes)", err, fs.deletes)
	}
}

// What the account shows follows chatgptauth's rule: a store that cannot
// be read is AuthError (kept, not signed out); a credential this
// installation cannot decrypt is "sign in again"; a rejected refresh token
// is "sign in again" until the next sign-in or sign-out.
func TestAccountStates(t *testing.T) {
	t.Run("store unreadable", func(t *testing.T) {
		e := newEnv(t, map[string]string{"p1": plan})
		ctx := ctxT(t)
		e.seedCredential("p1", seedRefresh)
		e.st.set(func(s *faultStore) { s.getErr = errors.New("database is locked") })
		a, err := e.m.Account(ctx, "p1")
		e.note(a)
		// R107 S1: a one-off read failure is retried by the wire, not waited on
		if err != nil || a.State != AuthError || a.Err == nil || a.Err.Kind != KindStorage || a.Err.NeedsUser() || a.Err.Info().Code != CodeErrStorage {
			t.Fatalf("%v %v", a, err)
		}
		_, err = e.m.Token(ctx, "p1")
		if se := e.wantKind(err, KindStorage); se.NeedsUser() || se.Code != "load_failed" {
			t.Fatal(se)
		}
		if !e.hasCredential("p1") {
			t.Fatal("nothing may be cleared")
		}
		e.st.set(func(s *faultStore) { s.getErr = nil })
		if a, err := e.m.Account(ctx, "p1"); err != nil || a.State != AuthSignedIn {
			t.Fatalf("readable again: %v %v", a, err)
		}
	})
	t.Run("undecryptable", func(t *testing.T) {
		withKey(t, 11)
		e := newEnv(t, map[string]string{"p1": plan})
		ctx := ctxT(t)
		e.seedCredential("p1", seedRefresh)
		withKey(t, 12)
		a, err := e.m.Account(ctx, "p1")
		e.note(a)
		if err != nil || a.State != AuthExpired || a.Err == nil || a.Err.Kind != KindReauth || a.Err.Code != CodeUndecryptable ||
			a.Err.Info().Code != CodeErrUndecryptable {
			t.Fatalf("%v %v", a, err)
		}
		_, err = e.m.Token(ctx, "p1")
		if se := e.wantKind(err, KindReauth); !se.NeedsUser() || !errors.Is(err, secrets.ErrUndecryptable) {
			t.Fatalf("%+v", se)
		}
		if st := e.login("p1"); st.State != LoginDone {
			t.Fatalf("a new sign-in replaces it: %v", st)
		}
		if a, err := e.m.Account(ctx, "p1"); err != nil || a.State != AuthSignedIn {
			t.Fatalf("after the new sign-in: %v %v", a, err)
		}
		if _, err := e.m.Token(ctx, "p1"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("refresh token rejected", func(t *testing.T) {
		e := newEnv(t, map[string]string{"p1": plan})
		ctx := ctxT(t)
		e.seedCredential("p1", unknownRefres) // the server does not know it
		_, err := e.m.Token(ctx, "p1")
		if se := e.wantKind(err, KindReauth); se.Code != "invalid_grant" || !se.NeedsUser() || se.Info().Code != CodeErrReauth {
			t.Fatalf("%+v %v", se, se.Info())
		}
		if e.hasCredential("p1") {
			t.Fatal("the rejected credential must be cleared")
		}
		a, err := e.m.Account(ctx, "p1")
		e.note(a)
		if err != nil || a.State != AuthExpired || a.Err == nil || a.Err.Kind != KindReauth {
			t.Fatalf("%v %v", a, err)
		}
		_, err = e.m.Token(ctx, "p1")
		e.wantKind(err, KindReauth)
		if st := e.login("p1"); st.State != LoginDone {
			t.Fatal(st)
		}
		if a, _ := e.m.Account(ctx, "p1"); a.State != AuthSignedIn {
			t.Fatal(a)
		}
		if _, err := e.m.Logout(ctx, "p1"); err != nil {
			t.Fatal(err)
		}
		if a, _ := e.m.Account(ctx, "p1"); a.State != AuthNone {
			t.Fatalf("after the sign-out: %v", a)
		}
	})
	t.Run("rotated credential not saved", func(t *testing.T) {
		e := newEnv(t, map[string]string{"p1": plan})
		ctx := ctxT(t)
		e.seedCredential("p1", seedRefresh)
		e.st.set(func(s *faultStore) { s.putErr = errors.New("disk full") })
		_, err := e.m.Token(ctx, "p1")
		if se := e.wantKind(err, KindStorage); se.Code != "rotated_credential_unsaved" || !se.NeedsUser() || se.Info().Code != CodeErrRotatedUnsaved {
			t.Fatalf("%+v", se)
		}
		a, err := e.m.Account(ctx, "p1")
		e.note(a)
		if err != nil || a.State != AuthSignedIn || a.Warning == nil || a.Warning.Info().Code != CodeErrRotatedUnsaved {
			t.Fatalf("still signed in, with the warning: %v %v", a, err)
		}
		e.st.set(func(s *faultStore) { s.putErr = nil })
		if _, err := e.m.Token(ctx, "p1"); err != nil {
			t.Fatalf("saved on the next call: %v", err)
		}
		if a, _ := e.m.Account(ctx, "p1"); a.State != AuthSignedIn || a.Warning != nil {
			t.Fatalf("warning cleared: %v", a)
		}
	})
	t.Run("plan scope missing", func(t *testing.T) {
		e := newEnv(t, map[string]string{"p1": plan})
		e.fa.set(func(f *fakeAuth) { f.omitPlan = true })
		st := e.login("p1")
		if st.State != LoginFailed || st.Err == nil || st.Err.Kind != KindMissingPlanScope || !st.Err.NeedsUser() || st.ResetSuggested {
			t.Fatalf("%v", st)
		}
		if e.hasCredential("p1") {
			t.Fatal("stored without the plan scope")
		}
	})
}

// The installation's registration and host id: shared by every
// chatgpt_plan provider; when the client id is cleared (a backup's rules,
// ResetRegistration) or unreadable here, the next sign-in registers again
// with the same host id.
func TestRegistration(t *testing.T) {
	withKey(t, 13)
	e := newEnv(t, map[string]string{"p1": plan, "p2": plan})
	ctx := ctxT(t)
	if st := e.login("p1"); st.State != LoginDone {
		t.Fatal(st)
	}
	host := e.fa.lastAuthParams(t).Get("ext_agent_host_id")
	start := func(id string) (clientID, hostID string) {
		t.Helper()
		st, err := e.m.StartLogin(ctx, id, oauthkit.PageText{})
		if err != nil || st.State != LoginWaiting {
			t.Fatalf("StartLogin %s: %v %v", id, st, err)
		}
		e.fa.authorize(t, st.AuthURL)
		e.m.CancelLogin(id)
		q := e.fa.lastAuthParams(t)
		return q.Get("client_id"), q.Get("ext_agent_host_id")
	}
	if cid, h := start("p2"); cid != testIssued || h != host {
		t.Fatalf("p2 reuses the registration: %s %v", cid, h == host)
	}
	if err := e.raw.(secretKV).SetSecretKV(ctx, KVSIWCClientID, ""); err != nil {
		t.Fatal(err)
	}
	if cid, h := start("p2"); cid != "dynamic_agent_client" || h != host {
		t.Fatalf("cleared: %s %v", cid, h == host)
	}
	if st := e.login("p2"); st.State != LoginDone {
		t.Fatal(st)
	}
	if v, ok, _ := e.raw.GetKV(ctx, KVSIWCClientID); !ok || v != testIssued {
		t.Fatal("registered again")
	}
	withKey(t, 14) // another installation's key: the client id reads as absent
	if cid, _ := start("p1"); cid != "dynamic_agent_client" {
		t.Fatalf("unreadable: %s", cid)
	}
	withKey(t, 13)
	if err := e.m.ResetRegistration(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := e.raw.GetKV(ctx, KVSIWCClientID); ok {
		t.Fatal("ResetRegistration left the row")
	}
	if a, _ := e.m.Account(ctx, "p2"); a.State != AuthSignedIn {
		t.Fatal("the other provider's credential keeps working")
	}
	if _, err := e.m.Token(ctx, "p2"); err != nil {
		t.Fatal(err)
	}
}

// "Register again" is suggested when a stale registration explains the
// failure: the server rejected the client, or the sign-in timed out while
// a registration was in use (not without one).
func TestResetSuggested(t *testing.T) {
	e := newEnv(t, map[string]string{"p1": plan, "p2": plan})
	ctx := ctxT(t)
	e.loginTimeout.Store(int64(300 * time.Millisecond))
	st, err := e.m.StartLogin(ctx, "p1", oauthkit.PageText{})
	if err != nil {
		t.Fatal(err)
	}
	e.note(st)
	if st := e.waitLogin("p1"); st.State != LoginFailed || st.Err.Kind != KindTimeout || st.ResetSuggested {
		t.Fatalf("timeout without a registration: %v", st)
	}
	e.loginTimeout.Store(0)
	e.m.Forget("p1")
	if st := e.login("p1"); st.State != LoginDone {
		t.Fatal(st)
	}
	e.fa.set(func(f *fakeAuth) { f.exchangeErr = "invalid_client" })
	st = e.login("p2")
	if st.State != LoginFailed || st.Err.Kind != KindConfig || !st.Err.NeedsUser() || !st.ResetSuggested || st.Err.Info().Code != CodeErrConfig {
		t.Fatalf("rejected client: %v", st)
	}
	e.fa.set(func(f *fakeAuth) { f.exchangeErr = "" })
	e.loginTimeout.Store(int64(300 * time.Millisecond))
	e.m.Forget("p2")
	if _, err := e.m.StartLogin(ctx, "p2", oauthkit.PageText{}); err != nil {
		t.Fatal(err)
	}
	if st := e.waitLogin("p2"); st.State != LoginFailed || st.Err.Kind != KindTimeout || !st.ResetSuggested {
		t.Fatalf("timeout with a registration: %v", st)
	}
}

// Every kind of chatgptauth maps to the kind of the same name; NeedsUser
// as the brief says; Info gives a listed code with exactly its params; no
// text of an unknown error is kept.
func TestErrorMapping(t *testing.T) {
	cases := []struct {
		in    string
		want  Kind
		needs bool
	}{
		{"reauth", KindReauth, true}, {"not_signed_in", KindNotSignedIn, true}, {"config", KindConfig, true},
		{"missing_plan_scope", KindMissingPlanScope, true}, {"storage", KindStorage, false}, // "some_code": one-off (TestNeedsUserTable)
		{"temporary", KindTemporary, false}, {"protocol", KindProtocol, false}, {"denied", KindDenied, false},
		{"state_mismatch", KindStateMismatch, false}, {"timeout", KindTimeout, false}, {"id_token", KindIDToken, false},
		{"cancelled", KindCancelled, false}, {"login_running", KindLoginRunning, false},
		{"port_unavailable", KindPortUnavailable, false},
	}
	if len(cases) != len(kindOf) {
		t.Fatalf("%d cases for %d kinds", len(cases), len(kindOf))
	}
	for _, c := range cases {
		src := newAuthErr(c.in, "some_code", 400)
		e := toError("p1", src)
		if e.Kind != c.want || e.NeedsUser() != c.needs || e.Code != "some_code" || e.Status != 400 || e.ProviderID != "p1" {
			t.Errorf("%s: %+v needs=%v", c.in, e, e.NeedsUser())
		}
		if !errors.Is(e, &Error{Kind: c.want}) || errors.Unwrap(e) != error(src) || KindOf(e) != c.want {
			t.Errorf("%s: Is / Unwrap / KindOf", c.in)
		}
		checkInfo(t, e)
		if !strings.Contains(e.Error(), `"p1"`) {
			t.Errorf("%s: %q", c.in, e.Error())
		}
	}
	// the distinct codes
	if c := toError("p1", newAuthErr("storage", "rotated_credential_unsaved", 0)).Info().Code; c != CodeErrRotatedUnsaved {
		t.Error(c)
	}
	if c := toError("p1", newAuthErr("protocol", "no_expires_in", 0)).Info().Code; c != CodeErrNoExpiresIn {
		t.Error(c)
	}
	// a sealed credential that does not open: by whether this run has a
	// data key (R107 M2)
	secrets.ResetForTest()
	noKey := toError("p1", newStorageErr(secrets.ErrUndecryptable))
	if noKey.Kind != KindStorage || noKey.Code != CodeDataKeyUnavailable || !noKey.NeedsUser() || noKey.Info().Code != CodeErrDataKeyUnavailable ||
		!strings.Contains(noKey.Error(), CodeDataKeyUnavailable) {
		t.Errorf("no data key: %+v %q", noKey, noKey.Error())
	}
	checkInfo(t, noKey)
	withKey(t, 16)
	und := toError("p1", newStorageErr(secrets.ErrUndecryptable))
	if und.Kind != KindReauth || und.Code != CodeUndecryptable || !und.NeedsUser() || und.Info().Code != CodeErrUndecryptable {
		t.Errorf("undecryptable: %+v", und)
	}
	checkInfo(t, und)
	secrets.ResetForTest()
	// an unknown kind, an error of another package
	if e := toError("p1", newAuthErr("brand_new", "", 0)); e.Kind != KindProtocol {
		t.Errorf("unknown kind: %+v", e)
	}
	leaky := errors.New("boom tok_test_should_not_leak_1234")
	if e := toError("p1", leaky); e.Kind != KindProtocol || strings.Contains(e.Error(), "tok_test") || errors.Unwrap(e) != nil {
		t.Errorf("foreign error kept its text: %q", e.Error())
	}
	if toError("p1", nil) != nil || wrapErr("p1", nil) != nil {
		t.Error("nil")
	}
	// an *Error passes as it is
	own := &Error{Kind: KindClosed, ProviderID: "p2"}
	if toError("p1", own) != own {
		t.Error("an *Error was wrapped")
	}
	// this package's kinds
	for _, k := range []Kind{KindUnavailable, KindNoSignIn, KindUnknownProvider, KindClosed} {
		checkInfo(t, &Error{Kind: k, ProviderID: "p1", ProviderType: "t"})
	}
	// the catalog: every kind has a listed code, every code its params
	for k, code := range kindCodes {
		if !slices.Contains(ErrorCodes, code) {
			t.Errorf("%s: %s not in ErrorCodes", k, code)
		}
	}
	for _, c := range ErrorCodes {
		if _, ok := ErrorParams[c]; !ok || !strings.HasPrefix(c, "subauth.") {
			t.Errorf("%s: no params", c)
		}
	}
	for _, w := range ErrorWarnings {
		if !slices.Contains(ErrorCodes, w) {
			t.Errorf("warning %s not listed", w)
		}
	}
	if len(ErrorParams) != len(ErrorCodes) {
		t.Errorf("%d params for %d codes", len(ErrorParams), len(ErrorCodes))
	}
}

func newAuthErr(kind, code string, status int) *chatgptauth.Error {
	return &chatgptauth.Error{Kind: chatgptauth.Kind(kind), Code: code, Status: status}
}

// newStorageErr is a store failure of chatgptauth with cause in its chain
// (as chatgptauth's scrubbedErr keeps it for errors.Is).
func newStorageErr(cause error) error {
	return errors.Join(newAuthErr("storage", "save_failed", 0), cause)
}

// R107 S1 / S2: NeedsUser by kind and code, pinned. True only where the
// user has to act and trying again cannot help; a one-off store failure is
// retried, and a provider no sign-in can fix does not wait for one.
func TestNeedsUserTable(t *testing.T) {
	type row struct {
		kind  Kind
		code  string
		needs bool
	}
	rows := []row{
		{KindNotSignedIn, "", true},
		{KindReauth, "invalid_grant", true},
		{KindReauth, "credential_invalid", true},
		{KindReauth, CodeUndecryptable, true},
		{KindConfig, "invalid_client", true},
		{KindMissingPlanScope, "", true},
		{KindStorage, "rotated_credential_unsaved", true},
		{KindStorage, CodeNoCredentialStore, true},
		{KindStorage, CodeDataKeyUnavailable, true},
		{KindStorage, CodeOtherTrack, true},
		{KindStorage, "load_failed", false},
		{KindStorage, "store_unreadable", false},
		{KindStorage, "save_failed", false},
		{KindStorage, "clear_failed", false},
		{KindStorage, "encode_failed", false},
		{KindStorage, "host_id_load_failed", false},
		{KindStorage, "host_id_save_failed", false},
		{KindStorage, "client_id_clear_failed", false},
		{KindTemporary, "timeout", false},
		{KindProtocol, "no_access_token", false},
		{KindDenied, "access_denied", false},
		{KindStateMismatch, "", false},
		{KindTimeout, "", false},
		{KindIDToken, "bad_signature", false},
		{KindCancelled, "closed", false},
		{KindLoginRunning, CodeOtherProvider, false},
		{KindPortUnavailable, "", false},
		{KindNotEntitled, "missing_codex_entitlement", true},
		{KindNotEntitled, "fedramp_account", true},
		{KindNotAcked, "", true},
		{KindNotSupported, CodeNoRegistration, false},
		{KindNotSupported, CodeNoAccountID, false},
		{KindUnavailable, "", false},
		{KindUnavailable, CodeClientSetup, false},
		{KindNoSignIn, "", false},
		{KindUnknownProvider, "", false},
		{KindClosed, "", false},
	}
	seen := map[Kind]bool{}
	for _, r := range rows {
		seen[r.kind] = true
		if got := (&Error{Kind: r.kind, Code: r.code}).NeedsUser(); got != r.needs {
			t.Errorf("%s/%s: NeedsUser %v, want %v", r.kind, r.code, got, r.needs)
		}
	}
	for k := range kindCodes {
		if !seen[k] {
			t.Errorf("kind %s has no row", k)
		}
	}
	// every code that makes a storage error need the user is in the table
	for c := range storageNeedsUser {
		found := false
		for _, r := range rows {
			found = found || r.kind == KindStorage && r.code == c && r.needs
		}
		if !found {
			t.Errorf("storage code %s has no row", c)
		}
	}
}

func checkInfo(t *testing.T, e *Error) {
	t.Helper()
	info := e.Info()
	if !slices.Contains(ErrorCodes, info.Code) {
		t.Errorf("%s: code %s not listed", e.Kind, info.Code)
	}
	var keys []string
	for k := range info.Params {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	want := slices.Clone(ErrorParams[info.Code])
	slices.Sort(want)
	if !slices.Equal(keys, want) {
		t.Errorf("%s: params %v, want %v", info.Code, keys, want)
	}
}
