// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package subauth

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"sync"
	"time"

	"lectureflow/internal/chatgptauth"
	"lectureflow/internal/codexauth"
	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/oauthkit"
)

// ProviderSource looks providers up (settings.Service satisfies it).
type ProviderSource interface {
	Provider(id string) (model.Provider, bool)
}

// Options configure a Manager.
type Options struct {
	// Store holds the credentials (db.OAuthCredentialStore) and the kv rows.
	Store db.Store
	// Settings tells a provider's type (the backend follows its track).
	Settings ProviderSource
	Logger   *slog.Logger
	Now      func() time.Time
	// OnChange is called after a provider's sign-in or account changed
	// (signed in or out, the credential dropped, a warning set or cleared, a
	// sign-in started, failed or was cancelled). It runs in a goroutine of
	// its own, may call back into the Manager, and is not called once Close
	// has begun.
	OnChange func(providerID string)
	// OnSignedIn is called once after each successful sign-in of a provider
	// (the scheduler's ResumeProvider: work waiting for provider_auth goes
	// on). Like OnChange: its own goroutine, not once Close has begun.
	OnSignedIn func(providerID string)
	// OnCodexLogin publishes a confirmed Codex lifetime synchronously, before
	// it can produce requests. Must not call back into the sign-in manager.
	OnCodexLogin func(providerID string, login <-chan struct{})
	// ExperimentalAcked tells whether the user has confirmed the current
	// risk notice of an experimental provider type on this computer
	// (settings.Service.ExperimentalAcked). StartLogin of an
	// experimental-track provider asks it first and refuses (KindNotAcked)
	// unless it says true; nil refuses every such sign-in.
	ExperimentalAcked func(ptype string) bool
	// UserAgent of the sign-in requests of both tracks ("" = the login
	// clients' default, "LectureFlow"). It must name LectureFlow (a version
	// and the platform may follow); the experimental track refuses one that
	// contains "codex" (its client then cannot be made: KindUnavailable).
	UserAgent string
	// ChatGPT adjusts the configuration of an official-track client before
	// it is made (tests: a fake authorization server's Transport, Sleep,
	// CallbackPorts). The stores and the change callbacks are the Manager's
	// and cannot be replaced.
	ChatGPT func(providerID string, cfg *chatgptauth.Config)
	// Codex is the same for an experimental-track client (tests: a fake
	// server's Transport, Sleep, and CallbackPorts so that tests do not
	// compete for the registered ports 1455 / 1457, which a Manager never
	// changes by itself).
	Codex func(providerID string, cfg *codexauth.Config)
}

const (
	// cancelWait: how long CancelLogin waits for the sign-in to end.
	cancelWait = 5 * time.Second
	// closeWait bounds Close's wait for the clients to stop.
	closeWait = 15 * time.Second
)

// Manager is the sign-in manager: at most one login client per provider,
// at most one sign-in at a time. Safe for concurrent use.
type Manager struct {
	o     Options
	log   *slog.Logger
	creds db.OAuthCredentialStore // nil: the store has none
	host  chatgptauth.HostIDStore
	cid   clientIDStore

	// loginSem serialises StartLogin (one sign-in at a time); a semaphore so
	// that a caller waiting for it honours its ctx.
	loginSem chan struct{}
	notices  map[string]chan struct{} // last queued notification per provider, protected by mu

	mu          sync.Mutex
	codexHealth map[string]*codexauth.LoginHealth // survives cache reloads, not application restarts
	entries     map[string]*entry                 // the live client of each provider
	retiring    map[string]*entry                 // taken out of service, not stopped yet
	closed      bool
	bg          sync.WaitGroup // retirements and callbacks
}

// entry is one provider's client.
type entry struct {
	id, ptype, track string
	c                backend        // siwcBackend or codexBackend, by track
	ops              sync.WaitGroup // calls inside c (added under Manager.mu)
	done             chan struct{}  // closed once retired and stopped

	mu             sync.Mutex
	confirmedLogin <-chan struct{} // lifetime associated with binding
	binding        string
	registered     bool // official track: a client registration was stored when the current sign-in started
}

// New makes a Manager. It does no I/O.
func New(o Options) *Manager {
	m := &Manager{o: o, log: o.Logger, entries: map[string]*entry{}, codexHealth: map[string]*codexauth.LoginHealth{}, retiring: map[string]*entry{},
		loginSem: make(chan struct{}, 1)}
	if m.log == nil {
		m.log = slog.Default()
	}
	if o.Store != nil {
		if cs, ok := o.Store.(db.OAuthCredentialStore); ok {
			m.creds = cs
		}
		m.host = hostIDStore{kv: o.Store}
		m.cid = clientIDStore{kv: o.Store}
	}
	return m
}

// ---- llm.SubscriptionAuth ----

// Token is a valid access token of the provider (refreshed when close to
// its end; concurrent callers share one refresh). Errors are *Error;
// NeedsUser tells whether only the user can fix it. An experimental-track
// provider whose risk notice is not confirmed here gets KindNotAcked
// without its client being asked (review R112 M1).
func (m *Manager) Token(ctx context.Context, providerID string) (string, error) {
	if err := m.ackBefore(providerID); err != nil {
		return "", err
	}
	return withClient(m, ctx, providerID, func(e *entry) (string, error) {
		if err := m.ackGate(e); err != nil {
			return "", err
		}
		tok, err := e.c.AccessToken(ctx)
		if err != nil {
			return "", e.fail(ctx, err)
		}
		return tok, nil
	})
}

// Rejected is for a 401 from the API that rejected token: it refreshes
// once and returns the new token; the caller retries its request once.
// KindNotAcked as for Token.
func (m *Manager) Rejected(ctx context.Context, providerID, token string) (string, error) {
	if err := m.ackBefore(providerID); err != nil {
		return "", err
	}
	return withClient(m, ctx, providerID, func(e *entry) (string, error) {
		if err := m.ackGate(e); err != nil {
			return "", err
		}
		tok, err := e.c.Invalidate(ctx, token)
		if err != nil {
			return "", e.fail(ctx, err)
		}
		return tok, nil
	})
}

// AccountID is the signed-in account's ChatGPT account id of an
// experimental-track provider: its requests' chatgpt-account-id header
// (llm.SubscriptionAccount). Sensitive: it never goes into a log or an
// error. It never waits for a refresh. Errors are *Error, as Token's
// (KindNotSignedIn, KindReauth, KindStorage, KindNotAcked, …); an
// official-track provider has none (KindNotSupported / CodeNoAccountID).
func (m *Manager) AccountID(ctx context.Context, providerID string) (string, error) {
	return withCodexClient(m, ctx, providerID, true, func(c *codexauth.Client) (string, error) { return c.AccountID(ctx) })
}

// CodexLoginMarker reads the local sign-in lifetime before a confirmed
// request queues. It does not refresh a credential.
func (m *Manager) CodexLoginMarker(ctx context.Context, providerID string) (<-chan struct{}, error) {
	return withCodexClient(m, ctx, providerID, false, func(c *codexauth.Client) (<-chan struct{}, error) { return c.LoginMarker(ctx) })
}

// SIWCLoginMarker identifies the current official sign-in without renewing it.
func (m *Manager) SIWCLoginMarker(ctx context.Context, providerID string) (<-chan struct{}, error) {
	return useClient(m, ctx, providerID, false, func(e *entry) (<-chan struct{}, error) {
		if e.track != model.TrackSIWC {
			return nil, &Error{Kind: KindNotSupported, ProviderID: providerID}
		}
		a, err := e.c.Account(ctx)
		if err != nil {
			return nil, e.fail(ctx, err)
		}
		if !a.SignedIn || a.login == nil {
			return nil, &Error{Kind: KindNotSignedIn, Code: CodeErrNotSignedIn, ProviderID: providerID}
		}
		return a.login, nil
	})
}

// SIWCRequestToken reads or renews a token only for the admitted sign-in.
func (m *Manager) SIWCRequestToken(ctx context.Context, providerID string, login <-chan struct{}, rejected string) (string, error) {
	return useClient(m, ctx, providerID, false, func(e *entry) (string, error) {
		if e.track != model.TrackSIWC {
			return "", &Error{Kind: KindNotSupported, ProviderID: providerID}
		}
		check := func() error {
			a, err := e.c.Account(ctx)
			if err != nil {
				return e.fail(ctx, err)
			}
			if login == nil || a.login != login {
				return ErrLoginChanged
			}
			select {
			case <-login:
				return ErrLoginChanged
			default:
				return nil
			}
		}
		if err := check(); err != nil {
			return "", err
		}
		var tok string
		var err error
		if rejected == "" {
			tok, err = e.c.AccessToken(ctx)
		} else {
			tok, err = e.c.Invalidate(ctx, rejected)
		}
		if changed := check(); changed != nil {
			return "", changed
		}
		if err != nil {
			return "", e.fail(ctx, err)
		}
		return tok, nil
	})
}

// CodexRequestCredentials signs an account request using one provider entry
// and one login. Both the first attempt and a renewal pass the notice gate.
func (m *Manager) CodexRequestCredentials(ctx context.Context, providerID string, login <-chan struct{}, rejected string) (codexauth.RequestCredentials, error) {
	return withCodexClient(m, ctx, providerID, false, func(c *codexauth.Client) (codexauth.RequestCredentials, error) {
		return c.RequestCredentials(ctx, login, rejected)
	})
}

func withCodexClient[T any](m *Manager, ctx context.Context, providerID string, followReplacement bool, op func(*codexauth.Client) (T, error)) (T, error) {
	var zero T
	if err := m.ackBefore(providerID); err != nil {
		return zero, err
	}
	return useClient(m, ctx, providerID, followReplacement, func(e *entry) (T, error) {
		if err := m.ackGate(e); err != nil {
			return zero, err
		}
		cb, ok := e.c.(codexBackend)
		if !ok {
			return zero, &Error{Kind: KindNotSupported, Code: CodeNoAccountID, ProviderID: providerID, ProviderType: e.ptype}
		}
		v, err := op(cb.c)
		if err != nil {
			return zero, e.fail(ctx, err)
		}
		// A refresh may have waited while the notice was withdrawn.
		if err := m.ackGate(e); err != nil {
			return zero, err
		}
		return v, nil
	})
}

// withClient runs op on the provider's live client (acquire; the call is
// counted in its ops while op runs). A client that was taken out of
// service while op ran in it (Forget, ForgetAll, Prune or a type change
// met the call: the client answers "closed") is not the caller's
// cancellation: when the Manager is not closed and ctx is still alive, op
// runs once more on the client that replaces it (acquire waits until the
// old one stopped). Once the Manager is closed, the client's "closed" is
// the Manager's KindClosed.
func withClient[T any](m *Manager, ctx context.Context, providerID string, op func(e *entry) (T, error)) (T, error) {
	return useClient(m, ctx, providerID, true, op)
}

// A local confirmation ends with its client. It can neither wait for a
// retiring client's successor nor restart a closed operation on that successor.
func useClient[T any](m *Manager, ctx context.Context, providerID string, followReplacement bool, op func(e *entry) (T, error)) (T, error) {
	for try := 0; ; try++ {
		e, err := m.acquire(ctx, providerID, followReplacement)
		if err != nil {
			var zero T
			return zero, err
		}
		v, err := func() (T, error) {
			defer e.ops.Done()
			return op(e)
		}()
		if !clientClosed(err) {
			return v, err
		}
		if m.isClosed() {
			return v, &Error{Kind: KindClosed, ProviderID: providerID}
		}
		if !followReplacement {
			return v, toError(providerID, codexauth.ErrLoginChanged)
		}
		if try > 0 || ctx.Err() != nil {
			return v, err
		}
		m.log.Debug("subauth: the provider's sign-in client was replaced during a call; it runs again", "provider", providerID)
	}
}

// clientClosed reports whether err is a login client's "closed"
// (KindCancelled / "closed": the client was closed before or while the
// call ran in it), also inside an *Error of this package.
func clientClosed(err error) bool {
	kind, code, _, _, ok := causeOf(err)
	return ok && kind == string(chatgptauth.KindCancelled) && code == codeClientClosed
}

// codeClientClosed is the code of a closed login client's errors (the same
// in both packages: codexauth.CodeClosed).
const codeClientClosed = "closed"

// isClosed reports whether Close has begun.
func (m *Manager) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

// ---- sign-in ----

// StartLogin begins the provider's sign-in: the returned status (waiting)
// carries the authorization URL the page opens when the user clicks; page
// is the text the browser shows after the redirect (in the interface's
// language). The outcome arrives through OnChange and LoginStatus.
// Errors: KindNotAcked (an experimental-track provider whose risk notice
// is not confirmed here: checked first, nothing else happens),
// KindLoginRunning (this or another provider's sign-in is running:
// Error.Running), KindStorage (CodeDataKeyUnavailable: the stored
// credential cannot be read in this run and is not replaced),
// KindPortUnavailable, KindCancelled (also while waiting for another
// StartLogin, honouring ctx), and the provider errors (KindUnknownProvider,
// KindNoSignIn, KindUnavailable, KindClosed).
func (m *Manager) StartLogin(ctx context.Context, providerID string, page oauthkit.PageText) (LoginStatus, error) {
	idle := LoginStatus{ProviderID: providerID, State: LoginIdle}
	select {
	case m.loginSem <- struct{}{}:
		defer func() { <-m.loginSem }()
	case <-ctx.Done():
		return idle, &Error{Kind: KindCancelled, ProviderID: providerID}
	}
	if err := m.ackBefore(providerID); err != nil {
		m.log.Info("subauth: the experimental sign-in is refused: its risk notice is not confirmed here", "provider", providerID)
		return idle, err
	}
	st, err := withClient(m, ctx, providerID, func(e *entry) (LoginStatus, error) {
		if err := m.ackGate(e); err != nil {
			m.log.Info("subauth: the experimental sign-in is refused: its risk notice is not confirmed here", "provider", providerID)
			return m.status(e, e.c.LoginStatus()), err
		}
		if err := e.keyUnavailable(ctx); err != nil {
			return m.status(e, e.c.LoginStatus()), err
		}
		if e.track == model.TrackSIWC {
			if err := m.registrationKeyUnavailable(ctx, providerID); err != nil {
				return m.status(e, e.c.LoginStatus()), err
			}
		}
		if running := m.activeLogin(); running != "" {
			code := CodeOtherProvider
			if running == providerID {
				code = ""
			}
			return m.status(e, e.c.LoginStatus()), &Error{Kind: KindLoginRunning, Code: code, ProviderID: providerID, Running: running}
		}
		registered := false
		if e.track == model.TrackSIWC {
			if id, err := m.cid.Load(ctx); err == nil && id != "" {
				registered = true
			}
		}
		e.mu.Lock()
		e.registered = registered
		e.mu.Unlock()
		st, err := e.c.StartLogin(ctx, page)
		if err != nil && !clientClosed(err) {
			m.log.Warn("subauth: the sign-in did not start", "provider", providerID, "err", toError(providerID, err))
		}
		return m.status(e, st), wrapErr(providerID, err)
	})
	if err != nil && st.ProviderID == "" {
		st = idle
	}
	return st, err
}

// LoginStatus is the provider's sign-in (idle when it has no client).
func (m *Manager) LoginStatus(providerID string) LoginStatus {
	m.mu.Lock()
	e := m.entries[providerID]
	m.mu.Unlock()
	if e == nil {
		return LoginStatus{ProviderID: providerID, State: LoginIdle}
	}
	return m.status(e, e.c.LoginStatus())
}

// CancelLogin cancels the provider's sign-in in progress (waiting a few
// seconds for it to end); nothing when there is none.
func (m *Manager) CancelLogin(providerID string) {
	m.mu.Lock()
	e := m.entries[providerID]
	m.mu.Unlock()
	if e != nil {
		e.c.CancelLogin(cancelWait)
	}
}

// Logout signs the provider out: a sign-in in progress is cancelled, the
// refresh token revoked at OpenAI (LogoutResult says whether that was
// confirmed) and the local credential cleared whatever the revocation's
// outcome. A credential that cannot be read or used (sealed for another
// installation, or unparsable) is cleared without a revocation:
// HadCredential with RevokeErr. The official track's registration and host
// id stay. The
// error is non-nil when the local credential could not be cleared
// (KindStorage; in memory the provider is signed out either way), when the
// stored credential cannot be read in this run for want of the data key
// (KindStorage / CodeDataKeyUnavailable: refused, nothing is deleted or
// sent), or for the provider errors.
func (m *Manager) Logout(ctx context.Context, providerID string) (LogoutResult, error) {
	return withClient(m, ctx, providerID, func(e *entry) (LogoutResult, error) {
		if err := e.keyUnavailable(ctx); err != nil {
			return LogoutResult{}, err
		}
		res, err := e.c.Logout(ctx)
		out := LogoutResult{HadCredential: res.HadCredential, Revoked: res.Revoked, RevokeErr: toError(providerID, res.RevokeErr)}
		return out, wrapErr(providerID, err)
	})
}

// LogoutIfBinding only consults an existing client. An account that was never
// displayed, is retiring, or belongs to an earlier run has no usable binding.
func (m *Manager) LogoutIfBinding(ctx context.Context, providerID, binding string) (LogoutResult, error) {
	m.mu.Lock()
	e := m.entries[providerID]
	if binding == "" || e == nil || m.closed {
		m.mu.Unlock()
		return LogoutResult{}, ErrLoginChanged
	}
	e.ops.Add(1)
	m.mu.Unlock()
	defer e.ops.Done()

	expected := e.resolveBinding(binding)
	if expected == nil {
		return LogoutResult{}, ErrLoginChanged
	}
	res, err := e.c.LogoutIfLogin(ctx, expected)
	if errors.Is(err, chatgptauth.ErrLoginChanged) || errors.Is(err, codexauth.ErrLoginChanged) || clientClosed(err) {
		return LogoutResult{}, ErrLoginChanged
	}
	out := LogoutResult{HadCredential: res.HadCredential, Revoked: res.Revoked, RevokeErr: toError(providerID, res.RevokeErr)}
	return out, wrapErr(providerID, err)
}

// ErrLoginChanged means the local sign-out confirmation no longer identifies this sign-in.
var ErrLoginChanged = errors.New("subauth: login changed")

func (e *entry) bindingFor(login <-chan struct{}) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if login == nil {
		return ""
	}
	select {
	case <-login:
		return ""
	default:
	}
	if e.confirmedLogin != login {
		e.confirmedLogin, e.binding = login, rand.Text()
	}
	return e.binding
}

func (e *entry) resolveBinding(binding string) <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	if binding == "" || e.binding != binding {
		return nil
	}
	select {
	case <-e.confirmedLogin:
		return nil
	default:
		return e.confirmedLogin
	}
}

// Account is the provider's account as last known; only the first call
// for a client reads the store. The error is set only when there is no
// account to show: the provider errors (KindUnknownProvider, KindNoSignIn,
// KindUnavailable, KindClosed; Account.State is AuthError) and a cancelled
// ctx. A credential that cannot be read or used is a state (AuthError,
// AuthExpired with Account.Err), not an error.
func (m *Manager) Account(ctx context.Context, providerID string) (Account, error) {
	a, err := withClient(m, ctx, providerID, func(e *entry) (Account, error) {
		a := Account{ProviderID: providerID}
		acc, err := e.c.Account(ctx)
		if err != nil {
			me := toError(providerID, err)
			switch me.Kind {
			case KindCancelled:
				a.State, a.Err = AuthError, me
				return a, me
			case KindReauth:
				a.State = AuthExpired
			default:
				a.State = AuthError
			}
			a.Err = me
			return a, nil
		}
		if !acc.SignedIn {
			if acc.Reauth != nil {
				// the refresh token was rejected and the credential cleared
				// (the login client keeps that until the next sign-in or
				// sign-out)
				a.State, a.Err = AuthExpired, toError(providerID, acc.Reauth)
				return a, nil
			}
			a.State = AuthNone
			return a, nil
		}
		a.State, a.Label, a.Since, a.PlanUsage, a.Plan = AuthSignedIn, acc.Label, acc.Since, acc.PlanUsage, acc.Plan
		a.LoginBinding = e.bindingFor(acc.login)
		a.Warning = toError(providerID, acc.Warning)
		return a, nil
	})
	if err != nil {
		// the provider errors, a cancelled ctx, a closed Manager: no account
		a = Account{ProviderID: providerID, State: AuthError, Err: toError(providerID, err)}
	}
	return a, err
}

// ResetRegistration forgets the installation's client registration (the
// host id stays): the next sign-in registers again. For a "register again"
// action after LoginStatus.ResetSuggested. The registration is shared by
// every chatgpt_plan provider; their stored credentials keep their own
// client id, and it is assumed (not documented; doc.go, "to confirm") that
// the server goes on refreshing them. The experimental track has no
// registration: KindNotSupported / CodeNoRegistration, nothing changes.
func (m *Manager) ResetRegistration(ctx context.Context, providerID string) error {
	_, err := withClient(m, ctx, providerID, func(e *entry) (struct{}, error) {
		sb, ok := e.c.(siwcBackend)
		if !ok {
			return struct{}{}, &Error{Kind: KindNotSupported, Code: CodeNoRegistration, ProviderID: providerID, ProviderType: e.ptype}
		}
		if err := m.registrationKeyUnavailable(ctx, providerID); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, wrapErr(providerID, sb.c.ResetRegistration(ctx))
	})
	return err
}

// ---- lifecycle ----

// Forget takes the provider's client out of service (the provider was
// deleted, or its credential changed behind the Manager's back, e.g. the
// data was restored): its sign-in is cancelled and its in-memory state
// dropped once the calls inside it ended. It does not wait; a later call
// for the provider waits for that and then reads the store again.
func (m *Manager) Forget(providerID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.entries[providerID]; e != nil {
		m.retireLocked(e)
	}
}

// ForgetAll is Forget for every provider (the data was imported or
// restored: every credential may have changed behind the Manager's back).
// It does not wait; later calls wait for the old clients to stop.
func (m *Manager) ForgetAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.entries {
		m.retireLocked(e)
	}
}

// Prune forgets the clients whose provider no longer exists or now has
// another track (settings.Service.OnChange: after every settings write,
// provider deletions included). It does not wait.
func (m *Manager) Prune() {
	m.mu.Lock()
	live := make([]*entry, 0, len(m.entries))
	for _, e := range m.entries {
		live = append(live, e)
	}
	m.mu.Unlock()
	var gone []*entry
	for _, e := range live {
		p, ok := m.lookup(e.id)
		if !ok || model.TrackOf(p.Type) != e.track {
			gone = append(gone, e)
		}
	}
	if len(gone) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range gone {
		if m.entries[e.id] == e {
			m.log.Info("subauth: the provider is gone or changed its type; its sign-in client is dropped", "provider", e.id)
			m.retireLocked(e)
		}
	}
}

// Close stops every client (sign-ins in progress are cancelled) and refuses
// further calls (KindClosed). It waits up to closeWait for the clients to
// stop; OnChange is not called once it has begun.
func (m *Manager) Close() {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		for _, e := range m.entries {
			m.retireLocked(e)
		}
	}
	m.mu.Unlock()
	done := make(chan struct{})
	go func() {
		m.bg.Wait()
		close(done)
	}()
	t := time.NewTimer(closeWait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		m.log.Warn("subauth: the sign-in clients did not stop in time")
	}
}

// ---- internals ----

// lookup is the provider of id.
func (m *Manager) lookup(id string) (model.Provider, bool) {
	if m.o.Settings == nil {
		return model.Provider{}, false
	}
	return m.o.Settings.Provider(id)
}

// acquire returns the provider's live client with a call counted in
// e.ops (the caller ends it with e.ops.Done), making the client the first
// time. Only callers allowed to follow a replacement wait for a retired
// client to stop. Two clients never work on one credential.
func (m *Manager) acquire(ctx context.Context, providerID string, followReplacement bool) (*entry, error) {
	for {
		p, ok := m.lookup(providerID)
		if !ok {
			m.Forget(providerID) // deleted: its client must not stay
			return nil, &Error{Kind: KindUnknownProvider, ProviderID: providerID}
		}
		track := model.TrackOf(p.Type)
		m.mu.Lock()
		if e := m.entries[providerID]; e != nil && e.track != track {
			m.retireLocked(e) // the type changed: the old client stops
		}
		var perr *Error
		switch {
		case m.closed:
			perr = &Error{Kind: KindClosed, ProviderID: providerID}
		case track != model.TrackSIWC && track != model.TrackCodex:
			perr = &Error{Kind: KindNoSignIn, ProviderID: providerID, ProviderType: p.Type}
		}
		if perr != nil {
			m.mu.Unlock()
			return nil, perr
		}
		if r := m.retiring[providerID]; r != nil {
			m.mu.Unlock()
			if !followReplacement {
				return nil, toError(providerID, codexauth.ErrLoginChanged)
			}
			select {
			case <-r.done:
				continue
			case <-ctx.Done():
				return nil, &Error{Kind: KindCancelled, ProviderID: providerID}
			}
		}
		e := m.entries[providerID]
		if e == nil {
			var err error
			if e, err = m.newEntry(p, track); err != nil {
				m.mu.Unlock()
				return nil, err
			}
			m.entries[providerID] = e
		}
		e.ops.Add(1)
		m.mu.Unlock()
		return e, nil
	}
}

// newEntry makes the provider's client of its track (m.mu held; no I/O).
// The two tracks share nothing: each client gets its own credential store
// over its own track's row, and only the official one the installation's
// host id and registration.
func (m *Manager) newEntry(p model.Provider, track string) (*entry, error) {
	if m.creds == nil {
		return nil, &Error{Kind: KindStorage, Code: CodeNoCredentialStore, ProviderID: p.ID}
	}
	e := &entry{id: p.ID, ptype: p.Type, track: track, done: make(chan struct{})}
	onLogin := func(st oauthkit.LoginStatus) {
		if st.State == oauthkit.StateDone {
			m.call(m.o.OnSignedIn, e.id)
		}
		m.call(m.o.OnChange, e.id)
	}
	onChange := func() { m.call(m.o.OnChange, e.id) }
	var err error
	switch track {
	case model.TrackCodex:
		cfg := codexauth.Config{Logger: m.log.With("provider", p.ID), Now: m.o.Now, UserAgent: m.o.UserAgent}
		if m.o.Codex != nil {
			m.o.Codex(p.ID, &cfg)
		}
		if m.codexHealth[p.ID] == nil {
			m.codexHealth[p.ID] = new(codexauth.LoginHealth)
		}
		cfg.LoginHealth = m.codexHealth[p.ID]
		if m.o.OnCodexLogin != nil {
			cfg.OnLoginGeneration = func(login <-chan struct{}) { m.o.OnCodexLogin(p.ID, login) }
		}
		cfg.Credentials = &credStore{st: m.creds, id: p.ID, track: db.OAuthTrackCodex}
		cfg.OnLoginChange, cfg.OnChange = onLogin, onChange
		var c *codexauth.Client
		if c, err = codexauth.New(cfg); err == nil {
			e.c = codexBackend{c: c}
		}
	default:
		cfg := chatgptauth.Config{Logger: m.log.With("provider", p.ID), Now: m.o.Now, UserAgent: m.o.UserAgent}
		if m.o.ChatGPT != nil {
			m.o.ChatGPT(p.ID, &cfg)
		}
		cfg.Credentials = &credStore{st: m.creds, id: p.ID, track: db.OAuthTrackSIWC}
		cfg.HostID, cfg.ClientID = m.host, m.cid
		cfg.OnLoginChange, cfg.OnChange = onLogin, onChange
		var c *chatgptauth.Client
		if c, err = chatgptauth.New(cfg); err == nil {
			e.c = siwcBackend{c: c}
		}
	}
	if err != nil {
		m.log.Error("subauth: the sign-in client could not be made", "provider", p.ID, "err", err)
		return nil, &Error{Kind: KindUnavailable, Code: CodeClientSetup, ProviderID: p.ID, ProviderType: p.Type}
	}
	return e, nil
}

// experimentalAcked reports whether the risk notice of ptype is confirmed
// here (Options.ExperimentalAcked; false without one).
func (m *Manager) experimentalAcked(ptype string) bool {
	return m.o.ExperimentalAcked != nil && m.o.ExperimentalAcked(ptype)
}

// ackGate is the KindNotAcked error for e when it is an experimental-track
// client whose risk notice is not confirmed here (nil otherwise): no
// sign-in, token or account id then (hard rule 2: no request without a
// valid confirmation; a confirmation stops counting when the notice's text
// version goes up, or after data from elsewhere was imported). Sign-out,
// Account, LoginStatus and CancelLogin are never gated: the user must be
// able to see the state and sign out.
func (m *Manager) ackGate(e *entry) error {
	if e.track == model.TrackCodex && !m.experimentalAcked(e.ptype) {
		return &Error{Kind: KindNotAcked, ProviderID: e.id, ProviderType: e.ptype}
	}
	return nil
}

// ackBefore is ackGate before any client is made or asked: by the
// provider's type as the settings know it (nil for an unknown provider or
// once the Manager is closed: withClient reports those).
func (m *Manager) ackBefore(providerID string) error {
	if m.isClosed() {
		return nil
	}
	p, ok := m.lookup(providerID)
	if !ok || model.TrackOf(p.Type) != model.TrackCodex || m.experimentalAcked(p.Type) {
		return nil
	}
	return &Error{Kind: KindNotAcked, ProviderID: providerID, ProviderType: p.Type}
}

// retireLocked takes e out of service (m.mu held): in the background its
// client is closed (a sign-in in progress cancelled; from then on it sends
// no request and does not touch the store, also from a refresh that runs
// detached from a caller who gave up: chatgptauth.Client.Close), the calls
// inside it are waited for, its in-memory state is dropped (DropCache waits
// for the credential lock, so for an operation Close stopped waiting for),
// and only then is e.done closed: acquire builds no new client for the
// provider before that.
func (m *Manager) retireLocked(e *entry) {
	if m.entries[e.id] == e {
		delete(m.entries, e.id)
	}
	m.retiring[e.id] = e
	m.bg.Add(1)
	go func() {
		defer m.bg.Done()
		e.c.Close()
		e.ops.Wait()
		e.c.DropCache()
		m.mu.Lock()
		if m.retiring[e.id] == e {
			delete(m.retiring, e.id)
		}
		m.mu.Unlock()
		close(e.done)
	}()
}

// activeLogin is the provider whose sign-in is in progress ("" = none).
func (m *Manager) activeLogin() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, e := range m.entries {
		if s := loginState(e.c.LoginStatus().State); s == LoginWaiting || s == LoginExchanging {
			return id
		}
	}
	return ""
}

// status converts a client's sign-in status. ResetSuggested is only ever
// set on the official track (the experimental one has no registration).
func (m *Manager) status(e *entry, st oauthkit.LoginStatus) LoginStatus {
	out := LoginStatus{ProviderID: e.id, State: loginState(st.State), AuthURL: st.AuthURL, StartedAt: st.StartedAt}
	if out.State == LoginFailed {
		out.Err = toError(e.id, st.Err)
		if out.Err != nil && e.track == model.TrackSIWC {
			e.mu.Lock()
			registered := e.registered
			e.mu.Unlock()
			out.ResetSuggested = out.Err.Kind == KindConfig || out.Err.Kind == KindTimeout && registered
		}
	}
	if out.State != LoginWaiting {
		out.AuthURL = ""
	}
	return out
}

// call calls fn (OnChange, OnSignedIn; nil: nothing) in a goroutine of its
// own, not once Close began.
func (m *Manager) call(fn func(string), providerID string) {
	if fn == nil {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	if m.notices == nil {
		m.notices = make(map[string]chan struct{})
	}
	prev := m.notices[providerID]
	done := make(chan struct{})
	m.notices[providerID] = done
	m.bg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.bg.Done()
		if prev != nil {
			<-prev
		}
		defer func() {
			m.mu.Lock()
			if m.notices[providerID] == done {
				delete(m.notices, providerID)
			}
			close(done)
			m.mu.Unlock()
		}()
		if !m.isClosed() {
			fn(providerID)
		}
	}()
}

// fail maps a client's error for Token and Rejected: once the credential
// was cleared after a rejected refresh token, "not signed in" is reported
// as that "sign in again" (chatgptauth's Account.Reauth, memory only).
func (e *entry) fail(ctx context.Context, err error) error {
	me := toError(e.id, err)
	if me.Kind == KindNotSignedIn {
		if acc, aerr := e.c.Account(ctx); aerr == nil && acc.Reauth != nil {
			return toError(e.id, acc.Reauth)
		}
	}
	return me
}

// registrationKeyUnavailable is the KindStorage / CodeDataKeyUnavailable
// error when the installation's client registration (KVSIWCClientID) is
// sealed and this run has no data key (nil otherwise, also when that cannot
// be told). StartLogin and ResetRegistration refuse then, as for such a
// credential (keyUnavailable): a sign-in would register again and store the
// new registration in place of one that may open after a restart, in the
// clear; a reset would delete it.
func (m *Manager) registrationKeyUnavailable(ctx context.Context, providerID string) error {
	if sealed, err := m.cid.registrationSealed(ctx); err == nil && sealed {
		return &Error{Kind: KindStorage, Code: CodeDataKeyUnavailable, ProviderID: providerID}
	}
	return nil
}

// keyUnavailable is the KindStorage / CodeDataKeyUnavailable error when
// the provider's stored credential is sealed and this run has no data key
// (nil otherwise, also when the state cannot be told: the operation then
// fails by itself). StartLogin and Logout refuse then: a new credential
// would replace one that may open after a restart (in the clear), a
// sign-out would delete it without a revocation.
func (e *entry) keyUnavailable(ctx context.Context) error {
	_, err := e.c.Account(ctx)
	if me := toError(e.id, err); me != nil && me.Kind == KindStorage && me.Code == CodeDataKeyUnavailable {
		return me
	}
	return nil
}
