// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package chatgptauth

import (
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/oauthkit"
)

// Client signs one provider in and out and hands out its access tokens.
// Safe for concurrent use.
type Client struct {
	cfg       Config
	ends      Endpoints
	origin    string // db.BaseURLOrigin of ends.Issuer: the only origin reached
	userAgent string
	appName   string
	log       *slog.Logger
	now       func() time.Time
	sleep     func(context.Context, time.Duration) error
	hc        *http.Client
	machine   interface {
		Active() bool
		Start(oauthkit.Flow) (oauthkit.LoginStatus, error)
		Status() oauthkit.LoginStatus
		Cancel(time.Duration) oauthkit.LoginStatus
		Wait(context.Context) (oauthkit.LoginStatus, error)
		Close()
	}
	red     redactor
	flights oauthkit.Group[string]

	discMu sync.Mutex
	disc   *discoveryDoc
	discAt time.Time

	keysMu sync.Mutex
	keys   map[string]*rsa.PublicKey
	keysAt time.Time

	hostMu sync.Mutex
	hostID string

	// opMu serialises what changes the credential: a refresh, a sign-in's
	// commit, a sign-out. It is held across their requests, so a sign-out
	// revokes the token a refresh just rotated, never the one before.
	opMu sync.Mutex
	// closed is set by Close (first thing). Whatever takes opMu checks it
	// right after and ends with KindCancelled / "closed" before any request
	// or store access; the request loops check it before every further
	// attempt; nothing reads the store for the first time once it is set.
	closed atomic.Bool

	// mu guards the in-memory state below.
	mu          sync.Mutex
	login       chan struct{} // closed when this in-memory sign-in ends
	gen         uint64        // moves on whenever loaded / cred change
	loaded      bool          // cred reflects the store
	cred        *secret       // nil = signed out
	access      string        // in memory only
	win         window        // when access may be handed out
	pending     *rotation     // a rotated credential not saved yet
	warnStore   error         // *Error while pending could not be saved
	warnProto   error         // *Error about the last token answer (no expires_in)
	nextSaveTry time.Time
	coolUntil   time.Time // after a failed refresh (temporary, or no usable access token): no request before this
	coolErr     error
	// lastReauth: why the credential was cleared after the server rejected
	// the refresh token (KindReauth); nil once signed in or out again, and
	// after DropCache (Account.Reauth).
	lastReauth error
}

// rotation is a refresh answer whose new refresh token could not be saved:
// it is enabled only once saved.
type rotation struct {
	cred   *secret
	access string
	win    window
}

// window is when an access token may be handed out without a refresh.
type window struct {
	exp       time.Time // its end: expires_in, or fallbackLifetime
	refreshAt time.Time // proactive refresh from here on: refreshSkew (at most half the lifetime) before exp
	notBefore time.Time // earliest_refresh_at: no proactive refresh before it, whatever exp says (zero = none)
}

// newWindow is the window of an answer sent at sent with lifetime. A token
// that ends before earliest_refresh_at is still handed out until then: the
// API's 401 and Invalidate (which ignores notBefore) catch its end.
func newWindow(sent time.Time, lifetime time.Duration, tr *tokenResponse, now time.Time) window {
	exp := sent.Add(lifetime)
	w := window{exp: exp, refreshAt: exp.Add(-min(refreshSkew, lifetime/2))}
	if e, ok := tr.earliestRefresh(now); ok {
		w.notBefore = e
	}
	return w
}

// handOut: the token may be handed out at now without a refresh.
func (w window) handOut(now time.Time) bool {
	return now.Before(w.refreshAt) && now.Before(w.exp) || now.Before(w.notBefore)
}

// New makes a Client. It does no I/O. Endpoints must be https on the
// issuer's origin (http only on a loopback host, for tests).
func New(cfg Config) (*Client, error) {
	if cfg.Credentials == nil || cfg.HostID == nil || cfg.ClientID == nil {
		return nil, errors.New("chatgptauth: Credentials, HostID and ClientID are required")
	}
	ends := cfg.Endpoints
	if ends == (Endpoints{}) {
		ends = DefaultEndpoints()
	}
	origin := db.BaseURLOrigin(ends.Issuer)
	for _, s := range []string{ends.Issuer, ends.Authorize, ends.Token, ends.Discovery} {
		u, err := url.Parse(s)
		if err != nil || !u.IsAbs() || u.User != nil || db.BaseURLOrigin(s) != origin {
			return nil, errors.New("chatgptauth: every endpoint must be an absolute URL on the issuer's origin")
		}
		if !strings.EqualFold(u.Scheme, "https") && !(strings.EqualFold(u.Scheme, "http") && loopbackHost(u.Hostname())) {
			return nil, errors.New("chatgptauth: endpoints must use https")
		}
	}
	c := &Client{
		cfg:       cfg,
		ends:      ends,
		origin:    origin,
		userAgent: cfg.UserAgent,
		appName:   cfg.AppName,
		log:       cfg.Logger,
		now:       cfg.Now,
		sleep:     cfg.Sleep,
	}
	if c.userAgent == "" {
		c.userAgent = "LectureFlow"
	}
	if c.appName == "" {
		c.appName = DefaultAppName
	}
	if c.log == nil {
		c.log = slog.Default()
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.sleep == nil {
		c.sleep = sleepCtx
	}
	c.hc = c.newHTTPClient(cfg.Transport)
	c.machine = oauthkit.NewMachine(oauthkit.MachineOptions{
		Now: c.now,
		OnChange: func(st oauthkit.LoginStatus) {
			if cfg.OnLoginChange != nil {
				cfg.OnLoginChange(wrapStatus(st))
			}
		},
	})
	return c, nil
}

// loopbackHost: localhost or a loopback IP literal.
func loopbackHost(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// closeWait bounds Close's wait for the operation in progress (one request
// at most: the loops stop before their next attempt).
const closeWait = requestTimeout + 15*time.Second

// errClosed is what the operations of a closed client return.
func errClosed() *Error {
	return &Error{Kind: KindCancelled, Code: "closed", msg: "the client is closed"}
}

// Close takes the client out of use (the provider was deleted, or the
// application quits): a sign-in in progress is cancelled (waiting up to
// 10 s for it), and the operation that holds opMu (a refresh, a sign-in's
// commit, a sign-out) is waited for, up to closeWait; its loop sends no
// further attempt. Once Close has begun no new refresh, commit, sign-out,
// sign-in or revocation starts and nothing reads the store for the first
// time: they end with KindCancelled (code "closed") without a request. So
// when Close returns, no request of this client is still to be sent (a
// request already on its way may still be answered within closeWait, and
// its rotated refresh token is saved before Close returns). A refresh
// token a sign-in got and Close kept from being committed is not revoked
// (no request after Close). Account, LoginStatus and DropCache keep
// working from memory. Close is idempotent.
func (c *Client) Close() {
	c.closed.Store(true)
	c.mu.Lock()
	c.endLoginLocked()
	c.mu.Unlock()
	c.machine.Close()
	done := make(chan struct{})
	go func() {
		c.opMu.Lock() // only waiting for the holder to finish
		c.opMu.Unlock()
		close(done)
	}()
	t := time.NewTimer(closeWait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		c.log.Warn("chatgptauth: closed while an operation was still waiting for an answer; it sends nothing further")
	}
}

// changed reports a change of the account. The callback runs in a
// goroutine of its own: it is raised while the client holds its locks
// (inside a refresh, a sign-out), and a callback that calls back into the
// client (Account, AccessToken) must not wait for them. It carries no data,
// so its order does not matter.
func (c *Client) changed() {
	if c.cfg.OnChange != nil {
		go c.cfg.OnChange()
	}
}

// ---- account ----

// Account describes the signed-in account. Label is the email (or name)
// from the ID token: shown in the settings, never logged (String,
// LogValue).
type Account struct {
	Login     <-chan struct{} `json:"-"` // local sign-in lifetime of this snapshot
	SignedIn  bool
	Label     string
	Since     time.Time // when the user signed in
	Scopes    []string  // granted, sorted
	PlanUsage bool      // PlanScope granted
	// Warning, when set, is an *Error to show:
	//   - KindStorage / CodeRotatedUnsaved: a rotated refresh token could not
	//     be saved; the app keeps working until the current access token
	//     ends, then the user must sign in again unless saving succeeds
	//     meanwhile;
	//   - KindProtocol / "no_expires_in": the last token answer had no
	//     usable lifetime; the documented 3600 s are assumed.
	Warning error
	// Reauth (SignedIn false only): the *Error of KindReauth for which the
	// local credential was cleared (the server rejected the refresh token),
	// so the page says "sign in again" rather than "signed out" also when
	// the caller that met the rejection had given up. Nil after a sign-in,
	// a sign-out and DropCache.
	Reauth error
}

// String never shows the label.
func (a Account) String() string {
	if !a.SignedIn {
		return "chatgpt account: signed out"
	}
	return fmt.Sprintf("chatgpt account: signed in since %s, plan usage %v", a.Since.Format(time.RFC3339), a.PlanUsage)
}

// GoString is String (also for %#v).
func (a Account) GoString() string { return a.String() }

// LogValue keeps the label out of logs.
func (a Account) LogValue() slog.Value {
	return slog.GroupValue(slog.Bool("signed_in", a.SignedIn), slog.Bool("plan_usage", a.PlanUsage), slog.Bool("warning", a.Warning != nil))
}

// Account is the signed-in account as last known (SignedIn false when there
// is none). It never waits for a refresh or a sign-out in progress; only
// the first call reads the store (honouring ctx). Errors: KindStorage (the
// store failed), KindReauth (the stored credential is not usable: sign in
// again), KindCancelled.
func (c *Client) Account(ctx context.Context) (Account, error) {
	if _, err := c.ensureLoaded(ctx); err != nil && KindOf(err) != KindNotSignedIn {
		return Account{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cred := c.cred
	if c.pending != nil {
		cred = c.pending.cred
	}
	if cred == nil {
		return Account{Reauth: c.lastReauth}, nil
	}
	warn := c.warnStore
	if warn == nil {
		warn = c.warnProto
	}
	return Account{
		Login: c.login, SignedIn: true, Label: cred.AccountLabel, Since: cred.SignedInAt, Scopes: slices.Clone(cred.Scopes),
		PlanUsage: cred.hasPlanScope(), Warning: warn,
	}, nil
}

// DropCache forgets the in-memory credential and access token, so the next
// call reads the store again (the caller changed or removed the credential
// behind the client's back, e.g. the provider was deleted).
func (c *Client) DropCache() {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	c.mu.Lock()
	c.resetLocked()
	c.loaded = false
	c.mu.Unlock()
}

func (c *Client) endLoginLocked() {
	if c.login != nil {
		close(c.login)
		c.login = nil
	}
}

// resetLocked clears the in-memory state (c.mu held); the caller sets
// loaded.
func (c *Client) resetLocked() {
	c.endLoginLocked()
	c.cred, c.access, c.win = nil, "", window{}
	c.pending, c.warnStore, c.warnProto, c.nextSaveTry = nil, nil, nil, time.Time{}
	c.coolUntil, c.coolErr = time.Time{}, nil
	c.lastReauth = nil
	c.gen++
}

// setCredLocked makes cred the loaded credential (c.mu held).
func (c *Client) setCredLocked(cred *secret) {
	if cred != nil && c.login == nil && !c.closed.Load() {
		c.login = make(chan struct{})
	}
	c.loaded, c.cred = true, cred
	c.gen++
}

// ensureLoaded returns the credential, reading the store the first time.
// It does not take c.opMu (Account must not wait for a refresh): a read
// that raced with a change of the state yields to that change. Errors:
// KindNotSignedIn, KindStorage, KindReauth (the stored value is not a
// usable credential; not cached, so it is read again next time),
// KindCancelled.
func (c *Client) ensureLoaded(ctx context.Context) (*secret, error) {
	c.mu.Lock()
	if c.loaded {
		cred := c.cred
		c.mu.Unlock()
		return credOrNotSignedIn(cred)
	}
	gen := c.gen
	c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, classify(err)
	}
	if c.closed.Load() {
		return nil, errClosed()
	}
	b, err := c.cfg.Credentials.Load(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, classify(ctx.Err())
		}
		return nil, c.storageErr("load_failed", "the stored credential could not be read", err)
	}
	var cred *secret
	if len(b) > 0 {
		var perr error
		if cred, perr = parseSecret(b); perr != nil {
			c.log.Warn("chatgptauth: the stored credential is not usable; sign in again", "reason", perr.Error())
			return nil, &Error{Kind: KindReauth, Code: CodeCredentialInvalid, msg: "the stored credential is not usable; sign in again"}
		}
		c.red.add(cred.RefreshToken, cred.ClientID, cred.Subject, cred.AccountLabel)
	}
	c.mu.Lock()
	switch {
	case !c.loaded && c.gen == gen:
		c.setCredLocked(cred)
	case c.loaded:
		cred = c.cred // changed meanwhile: the newer state wins
	}
	c.mu.Unlock()
	return credOrNotSignedIn(cred)
}

func credOrNotSignedIn(cred *secret) (*secret, error) {
	if cred == nil {
		return nil, newErr(KindNotSignedIn, "", "not signed in")
	}
	return cred, nil
}

// storageErr is a KindStorage error; the store's text is scrubbed, and the
// store's error is kept only for errors.Is (see scrubbedErr).
func (c *Client) storageErr(code, msg string, err error) *Error {
	text := c.red.scrub(err.Error())
	return &Error{Kind: KindStorage, Code: code, msg: msg, detail: text, err: &scrubbedErr{text: text, cause: err}}
}

// rotatedUnsaved is the KindStorage / CodeRotatedUnsaved error for a save
// error of save (its scrubbed text as the detail).
func rotatedUnsaved(msg string, saveErr error) *Error {
	e := &Error{Kind: KindStorage, Code: CodeRotatedUnsaved, msg: msg, err: saveErr}
	var se *Error
	if errors.As(saveErr, &se) {
		e.detail = se.detail
	}
	return e
}

// save stores cred (c.opMu held).
func (c *Client) save(ctx context.Context, cred *secret) error {
	b, err := cred.marshal()
	if err != nil {
		return c.storageErr("encode_failed", "the credential could not be encoded", err)
	}
	if err := c.cfg.Credentials.Save(context.WithoutCancel(ctx), b); err != nil {
		return c.storageErr("save_failed", "the credential could not be saved", err)
	}
	return nil
}

// liveCredential is the credential in use (the held rotation's when there
// is one; nil when signed out or the stored one is unusable); known is
// false when the store could not be read.
func (c *Client) liveCredential(ctx context.Context) (cur *secret, known bool) {
	if _, err := c.ensureLoaded(ctx); err != nil {
		switch KindOf(err) {
		case KindNotSignedIn, KindReauth:
			return nil, true
		}
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending != nil {
		return c.pending.cred, true
	}
	return c.cred, true
}

// ---- access tokens ----

// usableLocked: the access token may be handed out now (c.mu held).
func (c *Client) usableLocked(now time.Time) bool {
	return c.access != "" && c.win.handOut(now)
}

// stillHolds: tok is still the current access token and has not ended. A
// failed refresh falls back to the token it started with only then: a 401
// may have rejected it meanwhile (Invalidate cleared it), and time passed.
func (c *Client) stillHolds(tok string) bool {
	if tok == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.access == tok && c.now().Before(c.win.exp)
}

// cool starts the cooldown with err (c.mu not held).
func (c *Client) cool(err error) {
	c.mu.Lock()
	c.coolUntil, c.coolErr = c.now().Add(failureCooldown), err
	c.mu.Unlock()
}

// AccessToken is a valid access token, refreshed first when it is close
// to its end (refreshSkew), never before earliest_refresh_at. Concurrent
// callers share one refresh. When a refresh fails (temporarily, or with an
// answer that has no usable access token) while the current token is
// still valid, the current token is returned; for failureCooldown after
// such a failure no new refresh is sent (the failure is returned again).
// Errors: KindNotSignedIn, KindReauth (sign in again), KindConfig,
// KindTemporary, KindStorage (CodeRotatedUnsaved once the old token ended;
// CodeStoreUnreadable), KindProtocol, KindCancelled.
func (c *Client) AccessToken(ctx context.Context) (string, error) {
	now := c.now()
	c.mu.Lock()
	if c.pending == nil && c.usableLocked(now) {
		tok := c.access
		c.mu.Unlock()
		return tok, nil
	}
	if c.pending != nil && now.Before(c.nextSaveTry) && c.access != "" && now.Before(c.win.exp) {
		tok := c.access // the old token until it ends (see Account.Warning)
		c.mu.Unlock()
		return tok, nil
	}
	c.mu.Unlock()
	if err := c.mayStart(ctx); err != nil {
		return "", err
	}
	tok, err := c.flights.Do(ctx, func(ctx context.Context) (string, error) { return c.refreshFlow(ctx, "") })
	return tok, classify(err)
}

// mayStart: a refresh may take off for this caller (its ctx is alive and
// the client is not closed). A caller that gave up starts nothing: the
// refresh runs detached from its ctx (oauthkit.Group), so a dead caller
// must not leave one behind.
func (c *Client) mayStart(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return classify(err)
	}
	if c.closed.Load() {
		return errClosed()
	}
	return nil
}

// Invalidate is for a 401 from the API with the access token rejected: it
// refreshes once (shared with concurrent callers; also before
// earliest_refresh_at) and returns the new token. When the current token
// is already another one (a concurrent caller refreshed), that one is
// returned without a new refresh. The caller retries its request once with
// the result.
func (c *Client) Invalidate(ctx context.Context, rejected string) (string, error) {
	for i := 0; i < 2; i++ {
		c.mu.Lock()
		if rejected != "" && c.access == rejected {
			c.access = "" // never handed out again
		}
		if c.pending == nil && c.access != "" && c.usableLocked(c.now()) {
			tok := c.access
			c.mu.Unlock()
			return tok, nil
		}
		c.mu.Unlock()
		if err := c.mayStart(ctx); err != nil {
			return "", err
		}
		tok, err := c.flights.Do(ctx, func(ctx context.Context) (string, error) { return c.refreshFlow(ctx, rejected) })
		if err != nil || tok != rejected {
			return tok, classify(err)
		}
		// Joined a run that started before the rejection and returned the
		// rejected token: refresh once more.
	}
	return "", &Error{Kind: KindProtocol, Code: "token_rejected", msg: "the refreshed access token is the rejected one"}
}

// refreshFlow is one run of the refresh (inside c.flights; c.opMu taken).
// rejected: the token a 401 rejected ("" from AccessToken).
func (c *Client) refreshFlow(ctx context.Context, rejected string) (string, error) {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	if c.closed.Load() {
		return "", errClosed() // Close began: no request, no store access
	}
	cred, err := c.ensureLoaded(ctx)
	if err != nil {
		return "", err
	}
	now := c.now()

	c.mu.Lock()
	if rejected != "" && c.access == rejected {
		c.access = ""
	}
	// Another run may have refreshed meanwhile.
	if c.pending == nil && c.usableLocked(now) {
		tok := c.access
		c.mu.Unlock()
		return tok, nil
	}
	pending := c.pending
	oldAccess := c.access // the fallback while still valid (stillHolds)
	coolUntil, coolErr := c.coolUntil, c.coolErr
	c.mu.Unlock()

	if pending != nil {
		// The refresh token on disk was rotated away: never send it again.
		// First save the rotated credential the last refresh got.
		if err := c.save(ctx, pending.cred); err != nil {
			c.mu.Lock()
			c.nextSaveTry = c.now().Add(saveRetryInterval)
			c.mu.Unlock()
			if c.stillHolds(oldAccess) {
				return oldAccess, nil
			}
			return "", rotatedUnsaved("the renewed credential could not be saved; sign in again", err)
		}
		c.mu.Lock()
		c.setCredLocked(pending.cred)
		c.access, c.win = pending.access, pending.win
		c.pending, c.warnStore = nil, nil
		usable := c.usableLocked(c.now())
		tok := c.access
		c.mu.Unlock()
		c.log.Info("chatgptauth: the renewed credential was saved")
		c.changed()
		if usable && tok != rejected {
			return tok, nil
		}
		cred = pending.cred
		oldAccess = ""
	}

	if coolErr != nil && now.Before(coolUntil) {
		if c.stillHolds(oldAccess) {
			return oldAccess, nil
		}
		return "", coolErr
	}

	var tr *tokenResponse
	var sent time.Time
	for attempt := 0; ; attempt++ {
		if attempt > 0 && c.closed.Load() {
			// Close began while the store was read again (reconcileRejected):
			// the adopted credential is not refreshed, and stays as stored.
			return "", errClosed()
		}
		sent = c.now()
		tr, err = c.refresh(ctx, cred)
		if KindOf(err) != KindReauth {
			break
		}
		newer, rerr := c.reconcileRejected(ctx, cred, err)
		if newer == nil {
			return "", rerr
		}
		oldAccess = "" // the adopted credential's access token is not known
		if attempt >= 1 {
			return "", &Error{Kind: KindTemporary, Code: "credential_changed", msg: "the stored credential changed during the refresh; try again"}
		}
		cred = newer
	}
	if err != nil {
		if KindOf(err) == KindTemporary {
			c.cool(err)
			if c.stillHolds(oldAccess) {
				c.log.Warn("chatgptauth: token refresh failed; the current access token is used until it ends", "err", err)
				return oldAccess, nil
			}
		}
		c.log.Warn("chatgptauth: token refresh failed", "err", err)
		return "", err
	}
	return c.applyRefresh(ctx, cred, tr, sent, rejected, oldAccess)
}

// applyRefresh takes a 200 refresh answer in. A new refresh token is saved
// before anything else is checked: once the server rotated, the old one is
// dead, so an answer with no usable access token or lifetime must not lose
// the new one. Saved first, enabled after: when saving fails the rotation
// is held (pending) and the old state kept. An answer without a usable
// access token starts the cooldown, so calls do not rotate one after the
// other.
func (c *Client) applyRefresh(ctx context.Context, cred *secret, tr *tokenResponse, sent time.Time, rejected, oldAccess string) (string, error) {
	c.red.add(tr.AccessToken, tr.RefreshToken)
	lifetime, lifeOK := tr.lifetime()
	var protoWarn error
	if !lifeOK {
		lifetime = fallbackLifetime
		protoWarn = &Error{Kind: KindProtocol, Code: "no_expires_in", msg: "the token endpoint's answer has no usable expires_in; the documented 3600 s are assumed"}
		c.log.Warn("chatgptauth: the refresh answer has no usable expires_in; the documented 3600 s are assumed", "err", protoWarn)
	}
	win := newWindow(sent, lifetime, tr, c.now())
	accessErr := tr.accessProblem()
	access := tr.AccessToken
	if accessErr != nil {
		access = ""
	}

	if tr.RefreshToken != "" && tr.RefreshToken != cred.RefreshToken {
		next := cred.clone()
		next.RefreshToken, next.IssuedAt = tr.RefreshToken, sent
		if err := c.save(ctx, next); err != nil {
			werr := rotatedUnsaved("the renewed credential could not be saved", err)
			c.mu.Lock()
			c.pending = &rotation{cred: next, access: access, win: win}
			c.warnStore, c.warnProto = werr, protoWarn
			c.nextSaveTry = c.now().Add(saveRetryInterval)
			c.mu.Unlock()
			c.log.Warn("chatgptauth: the rotated refresh token could not be saved; the old access token is used until it ends", "err", werr)
			c.changed()
			if rejected == "" && c.stillHolds(oldAccess) {
				return oldAccess, nil
			}
			return "", werr
		}
		c.mu.Lock()
		c.setCredLocked(next)
		c.mu.Unlock()
	}

	c.mu.Lock()
	hadWarn := c.warnProto != nil
	c.warnProto = protoWarn
	if accessErr == nil {
		c.access, c.win = access, win
		c.coolUntil, c.coolErr = time.Time{}, nil
	} else {
		c.coolUntil, c.coolErr = c.now().Add(failureCooldown), accessErr
	}
	c.mu.Unlock()
	if hadWarn != (protoWarn != nil) {
		c.changed()
	}
	if accessErr != nil {
		c.log.Warn("chatgptauth: the refresh answer has no usable access token", "err", accessErr)
		if rejected == "" && c.stillHolds(oldAccess) {
			return oldAccess, nil
		}
		return "", accessErr
	}
	return access, nil
}

// refresh sends the refresh request (RFC 6749 §6: the issued client_id,
// the refresh token and the resource; no scope). Within this one call it
// retries 5xx, 429 and connections that were never made (refreshAttempts
// in all); a failure after the request may have reached the server is not
// retried here. The next call then sends the same refresh token again —
// the only way forward; if the server had rotated it meanwhile, that ends
// in a KindReauth error.
func (c *Client) refresh(ctx context.Context, cred *secret) (*tokenResponse, error) {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {cred.ClientID},
		"refresh_token": {cred.RefreshToken},
		"resource":      {Resource},
	}
	var last error
	for attempt := 1; attempt <= refreshAttempts; attempt++ {
		if attempt > 1 {
			if err := c.sleep(ctx, backoff(attempt-1)); err != nil {
				return nil, classify(err)
			}
			if c.closed.Load() {
				return nil, errClosed() // no further attempt once Close began
			}
		}
		a, err := c.postForm(ctx, c.ends.Token, form, maxTokenBody)
		if err != nil {
			last = err
			if CodeOf(err) == "connection_refused" {
				continue
			}
			return nil, err
		}
		tr, err := tokenAnswer(a, true)
		if err == nil {
			return tr, nil
		}
		last = err
		if KindOf(err) != KindTemporary {
			return nil, err
		}
	}
	return nil, last
}

// reconcileRejected runs when the server no longer accepts cred's refresh
// token (c.opMu held). Before anything is cleared the store is read again:
// another client on the same store (another process, or this one before a
// DropCache) may have rotated the token and saved a newer credential, which
// is then adopted and returned instead (nil error). Otherwise it returns
// the error to report:
//   - the store still holds the rejected refresh token, or nothing: it is
//     cleared and why (KindReauth) is returned;
//   - the store cannot be read: nothing is cleared, KindStorage /
//     CodeStoreUnreadable (read again next time);
//   - the store holds something this version cannot use: it is left as it
//     is (like ensureLoaded does), KindReauth / CodeCredentialInvalid.
//
// The registration and the host id always stay.
func (c *Client) reconcileRejected(ctx context.Context, cred *secret, why error) (*secret, error) {
	b, err := c.cfg.Credentials.Load(context.WithoutCancel(ctx))
	if err != nil {
		serr := c.storageErr(CodeStoreUnreadable, "the refresh token was rejected and the stored credential could not be read again; nothing was cleared", err)
		c.log.Warn("chatgptauth: the refresh token was rejected and the store could not be read again; nothing cleared", "err", serr)
		c.forgetLocked()
		return nil, serr
	}
	var stored *secret
	if len(b) > 0 {
		var perr error
		if stored, perr = parseSecret(b); perr != nil {
			c.log.Warn("chatgptauth: the refresh token was rejected and the store holds a credential this version cannot use; left as it is", "reason", perr.Error())
			c.forgetLocked()
			return nil, &Error{Kind: KindReauth, Code: CodeCredentialInvalid, msg: "the stored credential is not usable; sign in again"}
		}
	}
	if stored != nil && stored.RefreshToken != cred.RefreshToken {
		c.red.add(stored.RefreshToken, stored.ClientID, stored.Subject, stored.AccountLabel)
		c.mu.Lock()
		c.resetLocked()
		c.setCredLocked(stored)
		c.mu.Unlock()
		c.log.Info("chatgptauth: the store holds a newer credential than the rejected one; it is used instead")
		return stored, nil
	}
	if len(b) > 0 {
		if err := c.cfg.Credentials.Clear(context.WithoutCancel(ctx)); err != nil {
			c.log.Warn("chatgptauth: clearing the rejected credential failed", "err", c.storageErr("clear_failed", "the credential could not be cleared", err))
		}
	}
	c.mu.Lock()
	c.resetLocked()
	c.loaded = true
	c.lastReauth = why // before changed(): Account tells it from now on
	c.mu.Unlock()
	c.log.Info("chatgptauth: the refresh token was rejected; local credential cleared", "err", why)
	c.changed()
	return nil, why
}

// forgetLocked drops the in-memory state so the store is read again next
// time (c.opMu held, c.mu not).
func (c *Client) forgetLocked() {
	c.mu.Lock()
	c.resetLocked()
	c.loaded = false
	c.mu.Unlock()
	c.changed()
}

// wrapStatus gives the status an *Error.
func wrapStatus(st oauthkit.LoginStatus) LoginStatus {
	st.Err = classify(st.Err)
	return st
}
