// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

// Review P2-SIWC, phase 2: the final fix (SIWC3) against the lead's rulings,
// on the same real sign-in stack and fakes as siwc_login_change_review_test.go
// (p2sEnv). "DEFECT" marks a check that fails only when the behaviour it
// names happens; "CONTROL" checks must pass.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"lectureflow/internal/chatgptauth"
	"lectureflow/internal/db"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
	"lectureflow/internal/settings"
)

// newGrant makes another sign-in (grant) of acct at the server and returns
// its live refresh token (as another client of the same account would hold).
func (f *p2sAuth) newGrant(acct p2sAccount) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	grant := f.n
	f.grantAcct[grant] = acct.name
	rt, _ := f.issueLocked(grant)
	return rt
}

// killAllBut makes every live refresh token but keep unknown to the server
// (rotated away elsewhere, or revoked in the account's settings).
func (f *p2sAuth) killAllBut(keep string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for rt := range f.live {
		if rt != keep {
			delete(f.live, rt)
		}
	}
}

// storeCredential writes a credential of acct holding refresh straight into
// the database, as chatgptauth stores one (another writer than the client).
func (e *p2sEnv) storeCredential(refresh string, acct p2sAccount) {
	e.t.Helper()
	scopes := strings.Fields(chatgptauth.Scope)
	slices.Sort(scopes)
	now := time.Now().UTC().Format(time.RFC3339)
	b, _ := json.Marshal(map[string]any{"v": 1, "refresh_token": refresh, "client_id": p2sIssued, "sub": acct.sub,
		"account_label": acct.email, "scopes": scopes, "signed_in_at": now, "issued_at": now})
	cs, ok := e.st.(db.OAuthCredentialStore)
	if !ok {
		e.t.Fatal("the store keeps no OAuth credentials")
	}
	if err := cs.PutOAuthCredential(e.ctx, db.OAuthCredential{ProviderID: e.p.ID, Track: db.OAuthTrackSIWC, Secret: b}); err != nil {
		e.t.Fatal(err)
	}
}

// p2sMarked reports whether err is a wait signal and whether it carries the
// mark ProviderWaitAlreadyNoted: a pool's NoteProviderWait refuses exactly
// the marked ones (the fromHold check the scheduler's run end makes too),
// given a provider id, which the wire always sets.
func p2sMarked(st db.Store, set *settings.Service, err error) (wait *sched.ProviderWaitError, marked bool) {
	w, ok := sched.AsProviderWait(err)
	if !ok {
		return nil, false
	}
	probe := sched.NewPoolWithSettings(st, set, sched.PoolOptions{})
	return w, w.ProviderID != "" && !probe.NoteProviderWait(err)
}

func p2sReason(w *sched.ProviderWaitError) string {
	if w == nil {
		return ""
	}
	return w.Reason
}

// The sched half of the first version, moved to the real wire (fixture
// change, see internal/sched/siwc_rehold_review_test.go): every wait the
// Responses wire returns — both dialects, every path that makes one — is
// marked as already noted (ruling 4), with the scheduler's own pool as the
// client's API pool, as the application wires it. Rulings 1 and 3 on the
// hold each path leaves are checked on the way.
func TestP2SIWCWireWaitsCarryNotedMark(t *testing.T) {
	check := func(t *testing.T, st db.Store, set *settings.Service, err error, reason, hold string) {
		t.Helper()
		w, marked := p2sMarked(st, set, err)
		t.Logf("returned: wait %t reason %q marked %t; provider hold %q", w != nil, p2sReason(w), marked, hold)
		if w == nil || w.Reason != reason {
			t.Fatalf("not the expected %s wait: %v", reason, err)
		}
		if !marked {
			t.Errorf("DEFECT P2-SIWC(ruling 4): the wire returned its %s wait unmarked; the scheduler registers it again at the run's end", reason)
		}
	}
	t.Run("siwc_admission_signed_out", func(t *testing.T) {
		e := newP2SEnvPool(t, 0, true)
		r := e.wait(e.goComplete(e.ctx))
		check(t, e.st, e.set, r.err, model.WaitProviderAuth, e.waitOf())
		if len(e.wire.all()) != 0 {
			t.Errorf("sent %s", p2sDescribe(e.wire.all()))
		}
	})
	t.Run("siwc_plan_limit_same_login", func(t *testing.T) {
		e := newP2SEnvPool(t, 0, true)
		e.signIn(p2sA)
		e.resp.Next(p2sPlanLimit)
		r := e.wait(e.goComplete(e.ctx))
		check(t, e.st, e.set, r.err, model.WaitPlanLimit, e.waitOf())
	})
	t.Run("siwc_refused_after_renewal_same_login", func(t *testing.T) {
		e := newP2SEnvPool(t, 0, true)
		e.signIn(p2sA)
		e.resp.Next(p2s401, p2s401)
		r := e.wait(e.goComplete(e.ctx))
		check(t, e.st, e.set, r.err, model.WaitProviderAuth, e.waitOf())
	})
	t.Run("siwc_renewal_rejected", func(t *testing.T) {
		e := newP2SEnvPool(t, 0, true)
		e.signIn(p2sA)
		e.auth.killAllBut("") // the refresh token is no longer accepted
		e.resp.Next(p2s401)
		r := e.wait(e.goComplete(e.ctx))
		check(t, e.st, e.set, r.err, model.WaitProviderAuth, e.waitOf())
		if e.waitOf() != model.WaitProviderAuth {
			t.Errorf("nobody can send for the provider, yet it does not wait for a sign-in (hold %q)", e.waitOf())
		}
	})
	for _, mode := range []struct {
		name string
		toB  bool
	}{{"siwc_login_changed_current_sign_in", true}, {"siwc_login_changed_nobody_signed_in", false}} {
		t.Run(mode.name, func(t *testing.T) {
			e := newP2SEnvPool(t, 0, true)
			e.signIn(p2sA)
			e.resp.Next(p2s500)
			g := newP2SGate()
			e.c.Sleep = func(ctx context.Context, _ time.Duration) error { return g.pass(ctx) }
			done := e.goComplete(e.ctx)
			g.await(t, "the backoff after A's failed attempt")
			e.signOut()
			if mode.toB {
				e.signIn(p2sB)
			}
			g.open()
			r := e.wait(done)
			check(t, e.st, e.set, r.err, model.WaitProviderAuth, e.waitOf())
			e.noPostWithB("(ruling 1)")
			if mode.toB && e.waitOf() != "" {
				t.Errorf("DEFECT P2-SIWC(ruling 1): B is signed in, yet the provider is held %q", e.waitOf())
			}
			if !mode.toB && e.waitOf() != model.WaitProviderAuth {
				t.Errorf("nobody is signed in, yet the provider does not wait for a sign-in (hold %q)", e.waitOf())
			}
		})
	}
	t.Run("codex_plan_limit_same_login", func(t *testing.T) {
		x := newP2SCodex(t)
		x.limit()
		ch := x.call()
		x.g.await(t, "the Codex request on the wire")
		x.g.open()
		check(t, x.st, x.set, <-ch, model.WaitPlanLimit, x.hold())
	})
	t.Run("codex_late_plan_limit_after_login_change", func(t *testing.T) {
		x := newP2SCodex(t)
		x.limit()
		ch := x.call()
		x.g.await(t, "the Codex request on the wire")
		x.auth.startNextLogin()
		x.g.open()
		check(t, x.st, x.set, <-ch, model.WaitProviderAuth, x.hold())
		if h := x.hold(); strings.HasPrefix(h, model.WaitPlanLimit) {
			t.Errorf("DEFECT P2-SIWC(ruling 3): the old login's usage limit holds the provider: %q", h)
		}
	})
	t.Run("codex_sign_in_needs_user", func(t *testing.T) {
		x := newP2SCodex(t)
		x.auth.fakeSubAuth.tokenErr = &subAuthErr{msg: "p2s: sign in again", user: true}
		x.g.open()
		check(t, x.st, x.set, <-x.call(), model.WaitProviderAuth, x.hold())
	})
}

// p2sCodex is a codex_compat provider in settings mode on the scheduler's
// real pool, with codex_test.go's fake sign-in and llmtest's Codex server;
// the first POST waits at g.
type p2sCodex struct {
	t    *testing.T
	c    *HTTPClient
	st   db.Store
	set  *settings.Service
	p    model.Provider
	auth *fakeCodexAuth
	cs   *llmtest.CodexServer
	g    *p2sGate
	pool *sched.Pool
}

func newP2SCodex(t *testing.T) *p2sCodex {
	t.Helper()
	setVersion(t, codexVersion)
	st, err := db.Open(filepath.Join(t.TempDir(), "p2s-codex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.SetKV(t.Context(), model.KVSettingsImported, "1"); err != nil {
		t.Fatal(err)
	}
	set, err := settings.Open(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	set.Config().DataDir = t.TempDir()
	typ := model.ProviderCodexCompat
	if err := set.AckExperimental(t.Context(), typ, settings.ExperimentalTextVersion); err != nil {
		t.Fatal(err)
	}
	name := "Codex (P2-SIWC review)"
	p, err := set.CreateProvider(t.Context(), settings.ProviderInput{Name: &name, Type: &typ})
	if err != nil {
		t.Fatal(err)
	}
	x := &p2sCodex{t: t, st: st, set: set, p: p, cs: llmtest.NewCodex(t), g: newP2SGate()}
	var posts atomic.Int32
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && posts.Add(1) == 1 {
			if err := x.g.pass(req.Context()); err != nil {
				return nil, err
			}
		}
		return x.cs.Transport().RoundTrip(req)
	})
	x.pool = sched.NewPoolWithSettings(st, set, sched.PoolOptions{})
	x.c = NewWithSettings(set, x.pool, nil, "", &http.Client{Transport: tr})
	x.c.Backoff = nil
	x.auth = &fakeCodexAuth{fakeSubAuth: &fakeSubAuth{token: subTokA, renewed: subTokB}, account: codexAcct}
	x.c.SetSubscriptionAuth(x.auth)
	t.Cleanup(func() { x.c.SetSubscriptionAuth(nil) })
	return x
}

func (x *p2sCodex) limit() {
	x.cs.Next(llmtest.ResponsesAnswer{Mode: llmtest.ResponsesHTTPError, Status: http.StatusTooManyRequests,
		Body: fmt.Sprintf(`{"error":{"type":"usage_limit_reached","message":"p2s","resets_at":%d}}`, time.Now().Add(72*time.Hour).Unix())})
}

func (x *p2sCodex) call() <-chan error {
	ch := make(chan error, 1)
	go func() {
		_, err := x.c.Complete(WithTarget(x.t.Context(), model.LLMSnapshot{ProviderID: x.p.ID, Model: subModel}), "summary", "SYSTEM", "USER", false)
		ch <- err
	}()
	return ch
}

func (x *p2sCodex) hold() string {
	if w, ok := x.pool.ProviderWaits()[x.p.ID]; ok {
		return w.WaitingFor()
	}
	return ""
}

// Adversarial: an answer of A's request that the service completed and
// billed but that is not a success (truncated, refused) arrives after B
// signed in. Its spent tokens belong in the provider's local record (the
// wire's contract: every answer, or any stream that began, counts); nothing
// is sent again under B. Control: the same answer without a switch.
func TestP2SIWCAdvLateBilledAnswerOfAKeepsItsUsage(t *testing.T) {
	for _, tc := range []struct {
		name string
		ans  llmtest.ResponsesAnswer
		toB  bool
	}{
		{"control_truncated_same_login", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete}, false},
		{"truncated_after_switch_to_B", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete}, true},
		{"refused_after_switch_to_B", llmtest.ResponsesAnswer{Mode: llmtest.ResponsesIncomplete, Reason: "content_filter"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newP2SEnv(t, 0)
			e.signIn(p2sA)
			e.resp.Next(tc.ans)
			h := e.wire.hold(1)
			done := e.goComplete(e.ctx)
			h.await(t, "A's request on the wire")
			if tc.toB {
				e.switchToB(true)
			}
			h.open()
			r := e.wait(done)
			e.log(r)
			recs := e.rec.all()
			t.Logf("usage records: %d", len(recs))
			e.noPostWithB("(adv billed)")
			if len(recs) != 1 || recs[0].ProviderID != e.p.ID || recs[0].UsageMissing {
				t.Errorf("DEFECT P2-SIWC(adv billed): the tokens A's %s answer spent are not in the provider's local record (%d records)", tc.name, len(recs))
			}
		})
	}
}

// Adversarial (ruling 1, "the login ended for an internal reason"): the
// database holds a newer credential of the same account than the client
// (another grant of A); the client's refresh token is no longer accepted and
// its access token has ended, so the admitted call's refresh adopts the
// stored one (chatgptauth reconcileRejected: a new local sign-in of the same
// account). The call must not be sent, must not strand the provider, and
// the next call must go on under A.
func TestP2SIWCAdvNewerStoredSameAccount(t *testing.T) {
	e := newP2SEnvPool(t, 0, true)
	e.signIn(p2sA)
	newer := e.auth.newGrant(p2sA)
	e.storeCredential(newer, p2sA)
	e.auth.killAllBut(newer)
	e.offset.Store(int64(2 * time.Hour))
	r := e.wait(e.goComplete(e.ctx))
	w, marked := p2sMarked(e.st, e.set, r.err)
	t.Logf("first call: failed %t; wait %q marked %t; hold %q; requests %s", r.err != nil, p2sReason(w), marked, e.waitOf(), p2sDescribe(e.wire.all()))
	if r.err != nil && e.waitOf() != "" {
		t.Errorf("DEFECT P2-SIWC(adv newer): the same account's newer stored sign-in left the provider held %q", e.waitOf())
	}
	if r.err != nil && w == nil {
		t.Errorf("DEFECT P2-SIWC(adv newer): the call failed with something that is not a requeue signal: %v", r.err)
	}
	r2 := e.wait(e.goComplete(e.ctx))
	ps := e.posts()
	t.Logf("second call: err %v; requests %s", r2.err, p2sDescribe(e.wire.all()))
	if r2.err != nil || len(ps) == 0 || ps[len(ps)-1].acct != p2sA.name {
		t.Errorf("DEFECT P2-SIWC(adv newer): the provider did not go on under the same account: err %v", r2.err)
	}
}

// Ruling 1, "nothing renewed under the new sign-in": a call admitted under A
// that asks for a token after B signed in must not refresh B's credential
// (B's access token has ended here, so any token read for B would renew it
// at auth.openai.com). Added after the mutation run showed that the checks
// before the token read (subauth SIWCRequestToken and siwcSession.read) can
// each be removed, and both together, without any test noticing.
func TestP2SIWCAdvNoRenewalOfBForACallOfA(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rejected string
	}{{"token_read", ""}, {"renewal_after_401", "tok_test_p2s_access_A_rejected"}} {
		t.Run("manager_api_"+tc.name, func(t *testing.T) {
			e := newP2SEnv(t, 0)
			e.signIn(p2sA)
			marker, err := e.m.SIWCLoginMarker(e.ctx, e.p.ID)
			if err != nil {
				t.Fatal(err)
			}
			e.switchToB(true)
			e.offset.Store(int64(2 * time.Hour)) // B's access token has ended
			before := e.auth.refreshCount()
			_, err = e.m.SIWCRequestToken(e.ctx, e.p.ID, marker, tc.rejected)
			t.Logf("read for A's marker after B: err %v; refreshes %d → %d", err, before, e.auth.refreshCount())
			if err == nil {
				t.Errorf("DEFECT P2-SIWC(ruling 1): a token was handed out for A's ended sign-in")
			}
			if e.auth.refreshCount() != before {
				t.Errorf("DEFECT P2-SIWC(ruling 1): A's call renewed B's sign-in")
			}
		})
	}
	t.Run("wire_call_queued_across_the_switch", func(t *testing.T) {
		e := newP2SEnv(t, 0)
		e.signIn(p2sA)
		g := e.pool.gate(1)
		done := e.goComplete(e.ctx)
		g.await(t, "the admitted request at its API pool slot")
		e.switchToB(true)
		e.offset.Store(int64(2 * time.Hour)) // B's access token has ended
		before := e.auth.refreshCount()
		g.open()
		r := e.wait(done)
		e.log(r)
		e.noPostWithB("(no renewal)")
		if e.auth.refreshCount() != before {
			t.Errorf("DEFECT P2-SIWC(ruling 1): the call admitted under A renewed B's sign-in (%d refreshes)", e.auth.refreshCount()-before)
		}
	})
}

// p2sCodexNoLogin is codex_test.go's fake sign-in with nobody signed in: the
// admission itself fails with an error only the user can resolve.
type p2sCodexNoLogin struct{ *fakeCodexAuth }

func (p2sCodexNoLogin) CodexLoginMarker(context.Context, string) (<-chan struct{}, error) {
	return nil, &subAuthErr{msg: "p2s: not signed in", user: true}
}

// Ruling 4 for the Codex admission's own wait (added after the mutation run:
// returning it unmarked survived every test).
func TestP2SIWCCodexAdmissionWaitCarriesNotedMark(t *testing.T) {
	x := newP2SCodex(t)
	x.c.SetSubscriptionAuth(p2sCodexNoLogin{x.auth})
	x.g.open()
	err := <-x.call()
	w, marked := p2sMarked(x.st, x.set, err)
	t.Logf("returned: wait %t reason %q marked %t; provider hold %q", w != nil, p2sReason(w), marked, x.hold())
	if w == nil || w.Reason != model.WaitProviderAuth {
		t.Fatalf("not a provider_auth wait: %v", err)
	}
	if !marked {
		t.Errorf("DEFECT P2-SIWC(ruling 4): the Codex admission returned its provider_auth wait unmarked")
	}
}
