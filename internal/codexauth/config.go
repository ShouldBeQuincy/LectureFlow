// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexauth

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"lectureflow/internal/oauthkit"
)

// The endpoints and parameters of the Codex CLI's ChatGPT sign-in, taken
// from a protocol description of openai/codex at 06d76ee7 (UPSTREAM.md);
// no Codex code was read for this package or copied into it.
const (
	DefaultIssuer       = "https://auth.openai.com"
	DefaultAuthorizeURL = "https://auth.openai.com/oauth/authorize"
	DefaultTokenURL     = "https://auth.openai.com/oauth/token"
	DefaultRevokeURL    = "https://auth.openai.com/oauth/revoke"

	// ClientID is the public client of the open-source Codex CLI: the only
	// identity this track can sign in with (the user knows and accepted
	// this), and the client whose registered redirect URIs are
	// http://127.0.0.1:PrimaryPort/auth/callback and FallbackPort's.
	ClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
	// Scope is the scope the Codex CLI asks for, unchanged (another scope
	// may be refused or grant other rights: UPSTREAM.md, to confirm).
	Scope = "openid profile email offline_access api.connectors.read api.connectors.invoke"
	// Originator is LectureFlow's own originator: the authorization
	// parameter and the refresh request's header say who is asking.
	Originator = "lectureflow"
	// DefaultUserAgent is the User-Agent when Config.UserAgent is empty.
	DefaultUserAgent = "LectureFlow"
	// CallbackPath is the redirect URI's path.
	CallbackPath = "/auth/callback"
	// PrimaryPort and FallbackPort are the only loopback ports of the
	// redirect URI: the authorization server accepts no other (they are
	// registered for ClientID). When both are taken the sign-in fails with
	// KindPortUnavailable; no other port is ever tried.
	PrimaryPort  = 1455
	FallbackPort = 1457
)

// RegisteredPorts are the redirect URI's ports in the order they are tried.
func RegisteredPorts() []int { return []int{PrimaryPort, FallbackPort} }

// Endpoints are the authorization server's URLs. The zero value means
// DefaultEndpoints. Every URL must be on Issuer's origin: the client
// reaches no other host.
type Endpoints struct {
	Issuer    string
	Authorize string
	Token     string // the code exchange (form) and the refresh (JSON)
	Revoke    string
}

// DefaultEndpoints are the real ones (auth.openai.com).
func DefaultEndpoints() Endpoints {
	return Endpoints{Issuer: DefaultIssuer, Authorize: DefaultAuthorizeURL, Token: DefaultTokenURL, Revoke: DefaultRevokeURL}
}

// CredentialStore keeps the sealed credential of one provider on the codex
// track (internal/subauth wires it to the oauth_credential row of that
// track). Load returns (nil, nil) when there is none; Save replaces
// atomically and returns nil only once the new value is durable.
type CredentialStore interface {
	Load(ctx context.Context) ([]byte, error)
	Save(ctx context.Context, secret []byte) error
	Clear(ctx context.Context) error
}

// Config configures a Client. Credentials is required.
type Config struct {
	Credentials CredentialStore
	// LoginHealth is shared by replacement clients of one provider within the application.
	// Nil gives this client its own in-memory disposition.
	LoginHealth *LoginHealth

	// UserAgent of every request ("" = DefaultUserAgent). It names
	// LectureFlow (a version and the platform may follow); New refuses one
	// that contains "codex".
	UserAgent string
	// Endpoints (zero = DefaultEndpoints). Tests point them at a fake
	// server; production leaves them alone.
	Endpoints Endpoints
	// Transport under the host guard (nil = a clone of
	// http.DefaultTransport). Tests inject one that reaches a fake server.
	Transport http.RoundTripper

	// CallbackPorts: nil = RegisteredPorts (production; the server refuses
	// any other redirect URI). Only tests set it, so that parallel test
	// processes do not compete for the registered ports.
	CallbackPorts []int
	// LoginTimeout bounds the sign-in in the browser (0 =
	// oauthkit.DefaultTimeout, 10 minutes).
	LoginTimeout time.Duration

	// OnLoginChange is called after every change of the sign-in status.
	OnLoginChange func(LoginStatus)
	// OnLoginGeneration publishes an in-memory lifetime before its credential is
	// exposed. It must only update local state and must not call back into Client.
	OnLoginGeneration func(<-chan struct{})
	// OnChange is called after the account changed: signed in, signed out,
	// the credential dropped (sign in again), a warning set or cleared, the
	// plan or the label updated. It runs in a goroutine of its own and may
	// call back into the client.
	OnChange func()

	Logger *slog.Logger
	Now    func() time.Time
	// Sleep waits between retries (nil = a timer honouring ctx; tests make
	// it instant).
	Sleep func(ctx context.Context, d time.Duration) error
}

// LoginStatus is the sign-in's status; Err, when set, is an *Error.
type LoginStatus = oauthkit.LoginStatus

// LoginOptions configure one sign-in.
type LoginOptions struct {
	// Page is the text of the page the browser shows after the callback
	// (localised by the caller). It says the sign-in was received or
	// failed; the outcome of the code exchange is shown in the app.
	Page oauthkit.PageText
}

const (
	// refreshTimeout bounds one refresh request (the Codex CLI's 45 s).
	refreshTimeout = 45 * time.Second
	// revokeTimeout bounds one revocation request (the Codex CLI's 10 s).
	revokeTimeout = 10 * time.Second
	// exchangeTimeout bounds the code exchange. The Codex CLI sets no
	// answer timeout there (a code may already be spent, so it is never
	// sent again); the sign-in's own exchange timeout bounds it anyway.
	exchangeTimeout = oauthkit.DefaultExchangeTimeout
	// refreshSkew: an access token closer than this to its end is
	// refreshed (at most half its lifetime).
	refreshSkew = 5 * time.Minute
	// saveRetryInterval: after a rotated credential could not be saved,
	// how long the old access token is handed out before saving is tried
	// again.
	saveRetryInterval = 30 * time.Second
	// maxAccessLifetime caps the lifetime of an access token (from its
	// exp, or expires_in): it is refreshed at least this often.
	maxAccessLifetime = 24 * time.Hour
	// fallbackLifetime is assumed when neither the access token's exp nor
	// expires_in gives a usable lifetime (Account.Warning no_expires_in); a
	// token that ends earlier is caught by the API's 401 and Invalidate.
	fallbackLifetime = time.Hour
	// failureCooldown: after a failed refresh (temporary, or a 200 answer
	// without a usable access token) no new refresh is sent for this long;
	// the failure is returned again (or the current access token while it
	// is valid).
	failureCooldown = 15 * time.Second
	// logoutCancelWait: how long Logout waits for a cancelled sign-in.
	logoutCancelWait = 10 * time.Second

	refreshAttempts = 3 // 5xx / 429 / connection refused: 1 + 2 retries
	revokeAttempts  = 3

	maxTokenBody = 64 << 10
	// maxAccessToken: the LLM wire takes access tokens of 1 to 16 KiB of
	// visible ASCII; anything else is not a usable access token.
	maxAccessToken = 16 << 10

	// The refresh_reason values sent (diagnostic only, UPSTREAM.md).
	reasonProactive    = "proactive_expiry"
	reasonUnauthorized = "unauthorized_recovery"
)

// backoff is the wait before attempt n+1 (n = 1, 2, …).
func backoff(n int) time.Duration {
	switch n {
	case 1:
		return time.Second
	case 2:
		return 3 * time.Second
	}
	return 5 * time.Second
}
