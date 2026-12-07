// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexauth

import (
	"context"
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

// Client signs one provider in and out and hands out its access tokens and
// account id. Safe for concurrent use.
type Client struct {
	cfg       Config
	ends      Endpoints
	origin    string // db.BaseURLOrigin of ends.Issuer: the only origin reached
	userAgent string
	ports     []int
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
	gen         uint64          // moves on whenever loaded / cred change
	loaded      bool            // cred reflects the store
	login       context.Context // one lifetime per sign-in, including a credential loaded from storage
	endLogin    context.CancelFunc
	cred        *secret   // nil = signed out
	access      string    // in memory only
	win         window    // when access may be handed out
	pending     *rotation // a rotated credential not saved yet
	warnStore   error     // *Error while pending could not be saved
	warnProto   error     // *Error about the last token answer (no lifetime)
	nextSaveTry time.Time
	coolUntil   time.Time // after a failed refresh (temporary, or no usable access token): no request before this
	coolErr     error
	// lastReauth: why the credential was cleared after the server rejected
	// the refresh token (KindReauth); nil once signed in or out again, and
	// after DropCache (Account.Reauth).
	lastReauth error
}

// LoginHealth retains only the need for user action. No identity, answer,
// credential or fingerprint is retained, and nothing is persisted.
type LoginHealth struct{ requiresLogin atomic.Bool }

const codeRefreshIdentityChanged = "refresh_identity_changed"

func identityReauth() *Error {
	return newErr(KindReauth, codeRefreshIdentityChanged, "the sign-in changed; sign in again")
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
	exp       time.Time // its end
	refreshAt time.Time // proactive refresh from here on: refreshSkew (at most half the lifetime) before exp
}

// newWindow is the window of an answer sent at sent with lifetime.
func newWindow(sent time.Time, lifetime time.Duration) window {
	exp := sent.Add(lifetime)
	return window{exp: exp, refreshAt: exp.Add(-min(refreshSkew, lifetime/2))}
}

// handOut: the token may be handed out at now without a refresh.
func (w window) handOut(now time.Time) bool {
	return now.Before(w.refreshAt) && now.Before(w.exp)
}

// New makes a Client. It does no I/O. Endpoints must be https on the
// issuer's origin (http only on a loopback host, for tests).
func New(cfg Config) (*Client, error) {
	if cfg.Credentials == nil {
		return nil, errors.New("codexauth: Credentials is required")
	}
	ends := cfg.Endpoints
	if ends == (Endpoints{}) {
		ends = DefaultEndpoints()
	}
	origin := db.BaseURLOrigin(ends.Issuer)
	for _, s := range []string{ends.Issuer, ends.Authorize, ends.Token, ends.Revoke} {
		u, err := url.Parse(s)
		if err != nil || !u.IsAbs() || u.User != nil || origin == "" || db.BaseURLOrigin(s) != origin {
			return nil, errors.New("codexauth: every endpoint must be an absolute URL on the issuer's origin")
		}
		if !strings.EqualFold(u.Scheme, "https") && !(strings.EqualFold(u.Scheme, "http") && loopbackHost(u.Hostname())) {
			return nil, errors.New("codexauth: endpoints must use https")
		}
	}
	ua := cfg.UserAgent
	if ua == "" {
		ua = DefaultUserAgent
	}
	if strings.Contains(strings.ToLower(ua), "codex") || len(ua) > 256 || !printableASCII(ua) {
		return nil, errors.New("codexauth: the User-Agent must be LectureFlow's own (printable ASCII, no \"codex\")")
	}
	ports := slices.Clone(cfg.CallbackPorts)
	if len(ports) == 0 {
		ports = RegisteredPorts()
	}
	if cfg.LoginHealth == nil {
		cfg.LoginHealth = new(LoginHealth)
	}
	c := &Client{
		cfg:       cfg,
		ends:      ends,
		origin:    origin,
		userAgent: ua,
		ports:     ports,
		log:       cfg.Logger,
		now:       cfg.Now,
		sleep:     cfg.Sleep,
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
	c.red.add(ClientID)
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

// printableASCII: every byte is 0x20–0x7e.
func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// closeWait bounds Close's wait for the operation in progress (one request
// at most: the loops stop before their next attempt).
const closeWait = refreshTimeout + 15*time.Second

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
// (no request after Close). Account, AccountID (from memory), LoginStatus
// and DropCache keep working. Close is idempotent.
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
		c.log.Warn("codexauth: closed while an operation was still waiting for an answer; it sends nothing further")
	}
}

// changed reports a change of the account. The callback runs in a
// goroutine of its own: it is raised while the client holds its locks
// (inside a refresh, a sign-out), and a callback that calls back into the
// client must not wait for them. It carries no data, so its order does not
// matter.
func (c *Client) changed() {
	if c.cfg.OnChange != nil {
		go c.cfg.OnChange()
	}
}

// ---- account ----

// Account describes the signed-in account. Label (the ID token's email)
// and AccountID are shown or used, never logged (String, GoString,
// LogValue leave them out).
type Account struct {
	Login    <-chan struct{} `json:"-"` // local sign-in lifetime of this snapshot
	SignedIn bool
	Label    string
	Since    time.Time // when the user signed in
	// AccountID is the ID token's chatgpt_account_id: the requests'
	// chatgpt-account-id header. Sensitive.
	AccountID string
	// Plan is the ID token's chatgpt_plan_type (plus, pro, team, …), ""
	// when the token named none.
	Plan string
	// Warning, when set, is an *Error to show:
	//   - KindStorage / CodeRotatedUnsaved: a rotated refresh token could not
	//     be saved; the app keeps working until the current access token
	//     ends, then the user must sign in again unless saving succeeds
	//     meanwhile;
	//   - KindProtocol / "no_expires_in": the last token answer gave no
	//     usable lifetime (no exp in the access token, no expires_in); one
	//     hour is assumed.
	Warning error
	// Reauth (SignedIn false only): the *Error of KindReauth for which the
	// local credential was cleared (the server rejected the refresh token),
	// so the page says "sign in again" rather than "signed out" also when
	// the caller that met the rejection had given up. Nil after a sign-in,
	// a sign-out and DropCache.
	Reauth error
}

// String never shows the label or the account id.
func (a Account) String() string {
	if !a.SignedIn {
		return "codex account: signed out"
	}
	return fmt.Sprintf("codex account: signed in since %s, plan %q", a.Since.Format(time.RFC3339), a.Plan)
}

// GoString is String (also for %#v).
func (a Account) GoString() string { return a.String() }

// LogValue keeps the label and the account id out of logs.
func (a Account) LogValue() slog.Value {
	return slog.GroupValue(slog.Bool("signed_in", a.SignedIn), slog.String("plan", a.Plan), slog.Bool("warning", a.Warning != nil))
}

// Account is the signed-in account as last known (SignedIn false when there
// is none). It never waits for a refresh or a sign-out in progress; only
// the first call reads the store (honouring ctx). Errors: KindStorage (the
// store failed), KindReauth (the stored credential is not usable: sign in
// again), KindCancelled.
func (c *Client) Account(ctx context.Context) (Account, error) {
	if _, err := c.ensureLoaded(ctx); err != nil && KindOf(err) != KindNotSignedIn {
		if CodeOf(err) == codeRefreshIdentityChanged {
			return Account{Reauth: err}, nil
		}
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
	var login <-chan struct{}
	if c.login != nil {
		login = c.login.Done()
	}
	return Account{
		Login: login, SignedIn: true, Label: cred.AccountLabel, Since: cred.SignedInAt, AccountID: cred.AccountID, Plan: cred.Plan, Warning: warn,
	}, nil
}

// AccountID is the signed-in account's chatgpt_account_id, for the
// requests' chatgpt-account-id header. Sensitive: never logged, never in
// an error. It never waits for a refresh; only the first call reads the
// store. Errors: KindNotSignedIn, KindReauth, KindStorage, KindCancelled.
func (c *Client) AccountID(ctx context.Context) (string, error) {
	if _, err := c.ensureLoaded(ctx); err != nil {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cred := c.cred
	if c.pending != nil {
		cred = c.pending.cred
	}
	if cred == nil {
		return "", newErr(KindNotSignedIn, "", "not signed in")
	}
	return cred.AccountID, nil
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
	if cred != nil {
		c.beginLoginLocked()
		if c.cred == nil && c.login != nil && c.cfg.OnLoginGeneration != nil {
			c.cfg.OnLoginGeneration(c.login.Done())
		}
	}
	c.loaded, c.cred = true, cred
	c.gen++
}

func (c *Client) beginLoginLocked() {
	if c.login == nil && !c.closed.Load() {
		c.login, c.endLogin = context.WithCancel(context.Background())
	}
}

func (c *Client) endLoginLocked() {
	if c.endLogin != nil {
		c.endLogin()
		c.login, c.endLogin = nil, nil
	}
}

func (c *Client) holdsLoginLocked(login <-chan struct{}) bool {
	return c.login != nil && c.login.Done() == login
}

// remember adds a credential's secrets to the redactor.
func (c *Client) remember(s *secret) {
	if s != nil {
		c.red.add(s.RefreshToken, s.AccountID, s.UserID, s.AccountLabel)
	}
}

// ensureLoaded returns the credential, reading the store the first time.
// It does not take c.opMu (Account must not wait for a refresh): a read
// that raced with a change of the state yields to that change. Errors:
// KindNotSignedIn, KindStorage, KindReauth (the stored value is not a
// usable credential; not cached, so it is read again next time),
// KindCancelled.
func (c *Client) ensureLoaded(ctx context.Context) (*secret, error) {
	c.mu.Lock()
	if c.cfg.LoginHealth.requiresLogin.Load() {
		c.mu.Unlock()
		return nil, identityReauth()
	}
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
			c.log.Warn("codexauth: the stored credential is not usable; sign in again", "reason", perr.Error())
			return nil, &Error{Kind: KindReauth, Code: CodeCredentialInvalid, msg: "the stored credential is not usable; sign in again"}
		}
		c.remember(cred)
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
// error (its scrubbed text as the detail).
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

// RequestCredentials signs one request. Login.Done() identifies this sign-in
// in memory and closes on logout or replacement. A token rotation keeps it.
// None of these values belongs in a response, store or log.
type RequestCredentials struct {
	AccessToken string          `json:"-"`
	AccountID   string          `json:"-"`
	Login       context.Context `json:"-"`
}

func (RequestCredentials) String() string         { return "[codex request credentials]" }
func (r RequestCredentials) GoString() string     { return r.String() }
func (r RequestCredentials) LogValue() slog.Value { return slog.StringValue(r.String()) }

// LoginMarker identifies the current local sign-in without requesting an
// access token. Its channel closes as soon as that sign-in ends.
func (c *Client) LoginMarker(ctx context.Context) (<-chan struct{}, error) {
	if err := c.mayStart(ctx); err != nil {
		return nil, err
	}
	// Reserve the lifetime before the first store read can block. Other readers
	// of that credential share it, but an explicit sign-in cancels it even
	// when the new credential has the same account and timestamp.
	c.mu.Lock()
	if !c.loaded && !c.cfg.LoginHealth.requiresLogin.Load() {
		c.beginLoginLocked()
	}
	entry := c.login
	c.mu.Unlock()
	if _, err := c.ensureLoaded(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry == nil || c.login != entry || c.cred == nil || c.closed.Load() {
		return nil, ErrLoginChanged
	}
	return entry.Done(), nil
}

// RequestCredentials reads the token, account and login together. A non-nil
// expected limits the request to that login, including any refresh it needs.
// A 401 must supply both the rejected token and its login.
func (c *Client) RequestCredentials(ctx context.Context, expected <-chan struct{}, rejected string) (RequestCredentials, error) {
	if err := c.mayStart(ctx); err != nil {
		return RequestCredentials{}, err
	}
	if expected == nil {
		if rejected != "" {
			return RequestCredentials{}, ErrLoginChanged
		}
		var err error
		expected, err = c.LoginMarker(ctx)
		if err != nil {
			return RequestCredentials{}, err
		}
	}
	if _, err := c.token(ctx, rejected, expected); err != nil {
		return RequestCredentials{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.holdsLoginLocked(expected) || c.closed.Load() {
		return RequestCredentials{}, ErrLoginChanged
	}
	// A concurrent caller may already have rotated or invalidated the
	// token returned by the shared refresh. Use only the live pair.
	if c.access == "" || c.access == rejected || !c.now().Before(c.win.exp) {
		return RequestCredentials{}, newErr(KindTemporary, "token_changed", "the access token is no longer available")
	}
	return RequestCredentials{AccessToken: c.access, AccountID: c.cred.AccountID, Login: c.login}, nil
}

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
// to its end (refreshSkew). Concurrent callers share one refresh. When a
// refresh fails (temporarily, with an answer this package does not
// understand, or with an answer that has no usable access token) while the
// current token is still valid, the current token is returned; for
// failureCooldown after such a failure no new refresh is sent (the failure
// is returned again). Errors: KindNotSignedIn,
// KindReauth (sign in again), KindConfig, KindTemporary, KindStorage
// (CodeRotatedUnsaved once the old token ended; CodeStoreUnreadable),
// KindProtocol, KindCancelled.
func (c *Client) AccessToken(ctx context.Context) (string, error) {
	return c.token(ctx, "", nil)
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
// refreshes once (shared with concurrent callers) and returns the new
// token. When the current token is already another one (a concurrent
// caller refreshed), that one is returned without a new refresh. The
// caller retries its request once with the result.
func (c *Client) Invalidate(ctx context.Context, rejected string) (string, error) {
	return c.token(ctx, rejected, nil)
}

func (c *Client) token(ctx context.Context, rejected string, login <-chan struct{}) (string, error) {
	for i := 0; i < 2; i++ {
		c.mu.Lock()
		if login != nil && !c.holdsLoginLocked(login) {
			c.mu.Unlock()
			return "", ErrLoginChanged
		}
		if rejected != "" && c.access == rejected {
			c.access = "" // never handed out again
		}
		now := c.now()
		useOld := rejected == "" && c.pending != nil && now.Before(c.nextSaveTry) && c.access != "" && now.Before(c.win.exp)
		if useOld || c.pending == nil && c.usableLocked(now) {
			tok := c.access
			c.mu.Unlock()
			return tok, nil
		}
		c.mu.Unlock()
		if err := c.mayStart(ctx); err != nil {
			return "", err
		}
		tok, err := c.flights.Do(ctx, func(ctx context.Context) (string, error) { return c.refreshFlow(ctx, rejected, login) })
		if err != nil || rejected == "" || tok != rejected {
			return tok, classify(err)
		}
		// Joined a run that started before the rejection and returned the
		// rejected token: refresh once more.
	}
	return "", &Error{Kind: KindProtocol, Code: "token_rejected", msg: "the refreshed access token is the rejected one"}
}

// refreshFlow is one run of the refresh (inside c.flights; c.opMu taken).
// rejected: the token a 401 rejected ("" from AccessToken).
func (c *Client) refreshFlow(ctx context.Context, rejected string, login <-chan struct{}) (string, error) {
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
	if login != nil && !c.holdsLoginLocked(login) {
		c.mu.Unlock()
		return "", ErrLoginChanged
	}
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
		// The refresh token in the store was rotated away: never send it
		// again. First save the rotated credential the last refresh got.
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
		c.log.Info("codexauth: the renewed credential was saved")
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

	reason := reasonProactive
	if rejected != "" {
		reason = reasonUnauthorized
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
		tr, err = c.refresh(ctx, cred, reason)
		if KindOf(err) != KindReauth {
			break
		}
		newer, rerr := c.reconcileRejected(ctx, cred, err)
		if newer == nil {
			return "", rerr
		}
		if login != nil {
			// Reconciliation adopted a credential from storage and ended the
			// old login. Its request cannot refresh the replacement.
			return "", ErrLoginChanged
		}
		oldAccess = "" // the adopted credential's access token is not known
		if attempt >= 1 {
			return "", &Error{Kind: KindTemporary, Code: "credential_changed", msg: "the stored credential changed during the refresh; try again"}
		}
		cred = newer
	}
	if err != nil {
		// A temporary failure, or an answer this package does not
		// understand (a 403 without a code, a refused redirect, …): no new
		// refresh for failureCooldown, and the current access token while it
		// is valid (review R112 S2).
		if k := KindOf(err); k == KindTemporary || k == KindProtocol {
			c.cool(err)
			if c.stillHolds(oldAccess) {
				c.log.Warn("codexauth: token refresh failed; the current access token is used until it ends", "err", err)
				return oldAccess, nil
			}
		}
		c.log.Warn("codexauth: token refresh failed", "err", err)
		return "", err
	}
	return c.applyRefresh(ctx, cred, tr, sent, rejected, oldAccess)
}

// refreshedDetails is cred with what a refresh answer's ID token tells
// about the same account (plan, label, user id; an empty claim keeps the
// stored value). An unreadable ID token supplies no details; a readable but
// incompatible identity invalidates the entire refresh answer (nil next).
func (c *Client) refreshedDetails(cred *secret, idToken string) (*secret, bool) {
	if idToken == "" {
		return cred, false
	}
	info, err := parseIDToken(idToken)
	if err != nil {
		c.log.Warn("codexauth: the refresh answer's ID token is not usable; it is ignored", "err", err)
		return cred, false
	}
	if !cred.sameAccount(info.AccountID, info.UserID) || info.FedRAMP {
		return nil, false
	}
	c.red.add(info.AccountID, info.UserID, info.Label)
	next := cred.clone()
	if info.Plan != "" {
		next.Plan = info.Plan
	}
	if info.Label != "" {
		next.AccountLabel = info.Label
	}
	if info.UserID != "" {
		next.UserID = info.UserID
	}
	return next, *next != *cred
}

// applyRefresh takes a 200 refresh answer in. A new refresh token is saved
// before anything else is checked: once the server rotated, the old one is
// dead, so an answer with no usable access token or lifetime must not lose
// the new one. Saved first, enabled after: when saving fails the rotation
// is held (pending) and the old state kept. An answer without a usable
// access token starts the cooldown, so calls do not rotate one after the
// other.
func (c *Client) applyRefresh(ctx context.Context, cred *secret, tr *tokenResponse, sent time.Time, rejected, oldAccess string) (string, error) {
	next, detailsChanged := c.refreshedDetails(cred, tr.IDToken)
	if next == nil {
		// End this lifetime before processing any value from the answer. This
		// branch neither writes the credential store nor falls back to access.
		why := identityReauth()
		c.mu.Lock()
		c.cfg.LoginHealth.requiresLogin.Store(true)
		c.resetLocked()
		c.loaded, c.lastReauth = true, why
		c.mu.Unlock()
		c.log.Warn("codexauth: refresh identity changed; sign-in required")
		c.changed()
		return "", why
	}
	c.red.add(tr.AccessToken, tr.RefreshToken, tr.IDToken)
	accessErr := tr.accessProblem()
	access := tr.AccessToken
	if accessErr != nil {
		access = ""
	}
	lifetime, lifeOK := tr.lifetime(sent)
	var protoWarn error
	if !lifeOK {
		lifetime = fallbackLifetime
		if accessErr == nil {
			protoWarn = &Error{Kind: KindProtocol, Code: "no_expires_in", msg: "the token answer gives no usable lifetime; one hour is assumed"}
			c.log.Warn("codexauth: the refresh answer gives no usable lifetime; one hour is assumed", "err", protoWarn)
		}
	}
	win := newWindow(sent, lifetime)

	if tr.RefreshToken != "" && tr.RefreshToken != cred.RefreshToken {
		next = next.clone()
		next.RefreshToken, next.IssuedAt = tr.RefreshToken, sent
		if err := c.save(ctx, next); err != nil {
			werr := rotatedUnsaved("the renewed credential could not be saved", err)
			c.mu.Lock()
			c.pending = &rotation{cred: next, access: access, win: win}
			c.warnStore, c.warnProto = werr, protoWarn
			c.nextSaveTry = c.now().Add(saveRetryInterval)
			c.mu.Unlock()
			c.log.Warn("codexauth: the rotated refresh token could not be saved; the old access token is used until it ends", "err", werr)
			c.changed()
			if rejected == "" && c.stillHolds(oldAccess) {
				return oldAccess, nil
			}
			return "", werr
		}
		c.mu.Lock()
		c.setCredLocked(next)
		c.mu.Unlock()
	} else if detailsChanged {
		// Same refresh token: the store's copy stays usable whatever happens
		// here; the new details are saved when possible.
		if err := c.save(ctx, next); err != nil {
			c.log.Warn("codexauth: the account's updated details could not be saved; kept in memory", "err", err)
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
	if hadWarn != (protoWarn != nil) || detailsChanged {
		c.changed()
	}
	if accessErr != nil {
		c.log.Warn("codexauth: the refresh answer has no usable access token", "err", accessErr)
		if rejected == "" && c.stillHolds(oldAccess) {
			return oldAccess, nil
		}
		return "", accessErr
	}
	return access, nil
}

// refreshBody is the refresh request: JSON, keys in alphabetical order (as
// the Codex CLI sends them).
type refreshBody struct {
	ClientID      string `json:"client_id"`
	GrantType     string `json:"grant_type"`
	RefreshReason string `json:"refresh_reason"`
	RefreshToken  string `json:"refresh_token"`
}

// refresh sends the refresh request (JSON body, LectureFlow's originator
// and User-Agent). Within this one call it retries 5xx, 429 and
// connections that were never made (refreshAttempts in all); a failure
// after the request may have reached the server is not retried here. The
// next call then sends the same refresh token again — the only way
// forward; if the server had rotated it meanwhile, that ends in a
// KindReauth error.
func (c *Client) refresh(ctx context.Context, cred *secret, reason string) (*tokenResponse, error) {
	body := refreshBody{ClientID: ClientID, GrantType: "refresh_token", RefreshReason: reason, RefreshToken: cred.RefreshToken}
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
		a, err := c.postJSON(ctx, c.ends.Token, body, refreshTimeout, true)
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
// another client on the same store (a client of the same provider retired
// before, or this one before a DropCache) may have rotated the token and
// saved a newer credential, which is then adopted and returned instead
// (nil error). Otherwise it returns the error to report:
//   - the store still holds the rejected refresh token, or nothing: it is
//     cleared and why (KindReauth) is returned;
//   - the store cannot be read: nothing is cleared, KindStorage /
//     CodeStoreUnreadable (read again next time);
//   - the store holds something this version cannot use: it is left as it
//     is (like ensureLoaded does), KindReauth / CodeCredentialInvalid.
func (c *Client) reconcileRejected(ctx context.Context, cred *secret, why error) (*secret, error) {
	b, err := c.cfg.Credentials.Load(context.WithoutCancel(ctx))
	if err != nil {
		serr := c.storageErr(CodeStoreUnreadable, "the refresh token was rejected and the stored credential could not be read again; nothing was cleared", err)
		c.log.Warn("codexauth: the refresh token was rejected and the store could not be read again; nothing cleared", "err", serr)
		c.forgetLocked()
		return nil, serr
	}
	var stored *secret
	if len(b) > 0 {
		var perr error
		if stored, perr = parseSecret(b); perr != nil {
			c.log.Warn("codexauth: the refresh token was rejected and the store holds a credential this version cannot use; left as it is", "reason", perr.Error())
			c.forgetLocked()
			return nil, &Error{Kind: KindReauth, Code: CodeCredentialInvalid, msg: "the stored credential is not usable; sign in again"}
		}
	}
	if stored != nil && stored.RefreshToken != cred.RefreshToken {
		c.remember(stored)
		c.mu.Lock()
		c.resetLocked()
		c.setCredLocked(stored)
		c.mu.Unlock()
		c.log.Info("codexauth: the store holds a newer credential than the rejected one; it is used instead",
			"same_account", stored.sameAccount(cred.AccountID, cred.UserID))
		c.changed()
		return stored, nil
	}
	if len(b) > 0 {
		if err := c.cfg.Credentials.Clear(context.WithoutCancel(ctx)); err != nil {
			c.log.Warn("codexauth: clearing the rejected credential failed", "err", c.storageErr("clear_failed", "the credential could not be cleared", err))
		}
	}
	c.mu.Lock()
	c.resetLocked()
	c.loaded = true
	c.lastReauth = why // before changed(): Account tells it from now on
	c.mu.Unlock()
	c.log.Info("codexauth: the refresh token was rejected; local credential cleared", "err", why)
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
