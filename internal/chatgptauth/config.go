// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package chatgptauth

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"lectureflow/internal/oauthkit"
)

// The official endpoints and parameters (UPSTREAM.md: developers.openai.com
// /siwc/token-sharing-open-source/sign-in, read 2026-11-23).
const (
	DefaultIssuer       = "https://auth.openai.com"
	DefaultAuthorizeURL = "https://auth.openai.com/api/accounts/authorize"
	DefaultTokenURL     = "https://auth.openai.com/api/accounts/oauth/token"
	DefaultDiscoveryURL = "https://auth.openai.com/.well-known/openid-configuration"

	// Resource is the resource indicator of every authorization, token and
	// refresh request.
	Resource = "https://api.openai.com/v1"
	// Scope is the scope the sign-in asks for.
	Scope = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"
	// PlanScope must be among the granted scopes, or the account cannot
	// use its ChatGPT plan here (KindMissingPlanScope).
	PlanScope = "chatgpt.tokens.use.direct"
	// DynamicClientID is the client_id of the first sign-in of an
	// installation (dynamic registration). It is never stored.
	DynamicClientID = "dynamic_agent_client"
	// DefaultAppName is agent_name_hint: the app's own name, sent at the
	// first registration only.
	DefaultAppName = "LectureFlow"
	// CallbackPath is the redirect URI's path; only the port may vary.
	CallbackPath = "/auth/callback"
)

// Endpoints are the authorization server's URLs. The zero value means
// DefaultEndpoints. Every URL (and every URL the discovery document names)
// must be on Issuer's origin: the client reaches no other host.
type Endpoints struct {
	Issuer    string // the expected "iss" of ID tokens and "issuer" of discovery
	Authorize string
	Token     string
	Discovery string // OIDC discovery: jwks_uri, revocation_endpoint
}

// DefaultEndpoints are the official ones.
func DefaultEndpoints() Endpoints {
	return Endpoints{Issuer: DefaultIssuer, Authorize: DefaultAuthorizeURL, Token: DefaultTokenURL, Discovery: DefaultDiscoveryURL}
}

// CredentialStore keeps the sealed credential of one provider on the siwc
// track (the lead wires it to db.Put/Get/DeleteOAuthCredential). Load
// returns (nil, nil) when there is none; Save replaces atomically and
// returns nil only once the new value is durable.
type CredentialStore interface {
	Load(ctx context.Context) ([]byte, error)
	Save(ctx context.Context, secret []byte) error
	Clear(ctx context.Context) error
}

// HostIDStore keeps the installation's host id (ext_agent_host_id). Load
// returns ("", nil) when none was saved yet. Not a credential: it is
// opaque and identifies nothing about the user.
type HostIDStore interface {
	Load(ctx context.Context) (string, error)
	Save(ctx context.Context, id string) error
}

// ClientIDStore keeps the client_id issued by the dynamic registration,
// apart from the credential: a sign-out clears the credential but keeps
// this, so the next sign-in reuses the registration. Load returns ("",
// nil) when there is none.
type ClientIDStore interface {
	Load(ctx context.Context) (string, error)
	Save(ctx context.Context, clientID string) error
	Clear(ctx context.Context) error
}

// Config configures a Client. Credentials, HostID and ClientID are
// required.
type Config struct {
	Credentials CredentialStore
	HostID      HostIDStore
	ClientID    ClientIDStore

	// AppName is agent_name_hint ("" = DefaultAppName).
	AppName string
	// UserAgent of every request ("" = "LectureFlow").
	UserAgent string
	// Endpoints (zero = DefaultEndpoints). Tests point them at a fake
	// server; production leaves them alone.
	Endpoints Endpoints
	// Transport under the host guard (nil = a clone of
	// http.DefaultTransport). Tests inject one that reaches a fake server.
	Transport http.RoundTripper

	// CallbackPorts are tried in order for the loopback redirect (empty =
	// any free port).
	CallbackPorts []int
	// LoginTimeout bounds the sign-in in the browser (0 =
	// oauthkit.DefaultTimeout, 10 minutes).
	LoginTimeout time.Duration

	// OnLoginChange is called after every change of the sign-in status.
	OnLoginChange func(LoginStatus)
	// OnChange is called after the account changed: signed in, signed out,
	// the credential dropped (re-login needed), a warning set or cleared.
	// It runs in a goroutine of its own and may call back into the client
	// (re-read Account).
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
	// failed; the outcome of the token exchange is shown in the app.
	Page oauthkit.PageText
	// ForceConsent adds prompt=consent (re-authorization that shows the
	// consent screen again).
	ForceConsent bool
}

const (
	requestTimeout = 30 * time.Second
	// refreshSkew: an access token closer than this to its end is
	// refreshed (at most half its lifetime; never before
	// earliest_refresh_at).
	refreshSkew = 5 * time.Minute
	// saveRetryInterval: after a rotated credential could not be saved,
	// how long the old access token is handed out before saving is tried
	// again.
	saveRetryInterval = 30 * time.Second
	// discoveryTTL and jwksTTL: how long a fetched document is used.
	discoveryTTL = time.Hour
	jwksTTL      = time.Hour
	// jwksMinRefetch: an unknown key id refetches the key set at most this
	// often (key rotation).
	jwksMinRefetch = time.Minute
	// idTokenLeeway: clock skew allowed on exp.
	idTokenLeeway = 2 * time.Minute
	// maxAccessLifetime caps expires_in.
	maxAccessLifetime = 24 * time.Hour
	// fallbackLifetime is assumed when a token answer has no usable
	// expires_in: the documented 3600 s. A shorter guess would rotate the
	// refresh token every few minutes; a token that ends earlier is caught
	// by the API's 401 and Invalidate.
	fallbackLifetime = time.Hour
	// failureCooldown: after a failed refresh (temporary, or a 200 answer
	// without a usable access token) no new refresh is sent for this long;
	// the failure is returned again (or the current access token while it
	// is valid).
	failureCooldown = 15 * time.Second
	// jwksAttempts: fetching discovery + JWKS is tried this often when it
	// fails temporarily, before a sign-in fails.
	jwksAttempts = 3
	// logoutCancelWait: how long Logout waits for a cancelled sign-in.
	logoutCancelWait = 10 * time.Second

	refreshAttempts = 3 // 5xx / 429 / connection refused: 1 + 2 retries
	revokeAttempts  = 3

	maxTokenBody     = 64 << 10
	maxDiscoveryBody = 64 << 10
	maxJWKSBody      = 256 << 10
	maxIDToken       = 32 << 10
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
