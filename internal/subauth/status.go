// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package subauth

import (
	"fmt"
	"log/slog"
	"time"

	"lectureflow/internal/oauthkit"
)

// LoginState is the state of a provider's sign-in (oauthkit's states).
type LoginState string

const (
	LoginIdle       LoginState = "idle"       // no sign-in since the client was made
	LoginWaiting    LoginState = "waiting"    // the user signs in in the browser (AuthURL set)
	LoginExchanging LoginState = "exchanging" // the browser came back: the code is being redeemed
	LoginDone       LoginState = "done"       // signed in
	LoginFailed     LoginState = "failed"     // Err says why
	LoginCancelled  LoginState = "cancelled"  // cancelled, or the client was taken out of service
)

// LoginStatus is a provider's sign-in. AuthURL (waiting only) carries the
// state, the PKCE challenge, the host id and the client id: the page opens
// it when the user clicks; it is never logged (String, GoString, LogValue).
type LoginStatus struct {
	ProviderID string
	State      LoginState
	AuthURL    string
	StartedAt  time.Time // zero before the first sign-in
	Err        *Error    // LoginFailed only
	// ResetSuggested: the sign-in failed in a way that a stale client
	// registration explains (KindConfig, or KindTimeout while a registration
	// was in use): the page offers "register again" (ResetRegistration, then
	// StartLogin), as chatgptauth's ResetRegistration describes.
	ResetSuggested bool
}

// Active reports whether the sign-in is in progress.
func (s LoginStatus) Active() bool { return s.State == LoginWaiting || s.State == LoginExchanging }

// String never shows the authorization URL.
func (s LoginStatus) String() string {
	if s.Err != nil {
		return fmt.Sprintf("sign-in of %q %s: %v", s.ProviderID, s.State, s.Err)
	}
	return fmt.Sprintf("sign-in of %q %s", s.ProviderID, s.State)
}

// GoString is String (also for %#v).
func (s LoginStatus) GoString() string { return s.String() }

// LogValue keeps the authorization URL out of logs.
func (s LoginStatus) LogValue() slog.Value {
	attrs := []slog.Attr{slog.String("provider", s.ProviderID), slog.String("state", string(s.State))}
	if s.Err != nil {
		attrs = append(attrs, slog.Any("err", s.Err))
	}
	return slog.GroupValue(attrs...)
}

// loginState maps oauthkit's states.
func loginState(s oauthkit.LoginState) LoginState {
	switch s {
	case oauthkit.StateWaiting:
		return LoginWaiting
	case oauthkit.StateExchanging:
		return LoginExchanging
	case oauthkit.StateDone:
		return LoginDone
	case oauthkit.StateFailed:
		return LoginFailed
	case oauthkit.StateCancelled:
		return LoginCancelled
	}
	return LoginIdle
}

// AuthState is the account's state as the settings page shows it (the
// shared contract's ProviderView.auth.state, of the values a sign-in
// provider uses).
type AuthState string

const (
	// AuthNone: no credential (never signed in, or signed out).
	AuthNone AuthState = "none"
	// AuthSignedIn: signed in; Warning may be set.
	AuthSignedIn AuthState = "signed_in"
	// AuthExpired: sign in again (Err: KindReauth). The refresh token was
	// rejected and the credential cleared, or what is stored cannot be used
	// here (CodeCredentialInvalid, CodeUndecryptable).
	AuthExpired AuthState = "expired"
	// AuthError: the state cannot be told right now (Err). KindStorage: the
	// stored credential could not be read; it is kept, the account is NOT
	// signed out (CodeDataKeyUnavailable: this run has no data key; restart
	// LectureFlow; StartLogin and Logout refuse meanwhile). Also a provider
	// this package cannot sign in (KindUnavailable, KindNoSignIn), returned
	// with an error.
	AuthError AuthState = "error"
)

// Account is a provider's account. Label is the email (or name) from the
// ID token: shown on the settings page, never logged (String, GoString,
// LogValue).
type Account struct {
	LoginBinding string `json:"-"` // locally confirms this sign-in, omitted from logs
	ProviderID   string
	State        AuthState
	Label        string
	Since        time.Time // when the user signed in
	// PlanUsage (official track only): the plan usage scope was granted.
	// The experimental track has no such scope: always false there (see
	// Plan).
	PlanUsage bool
	// Plan (experimental track only): the ID token's ChatGPT plan type
	// (plus, pro, team, …), "" when it named none. Not the usage.
	Plan string
	// Warning (AuthSignedIn only): KindStorage / rotated_credential_unsaved
	// (the renewed sign-in could not be saved: it works until the current
	// access token ends, then the user signs in again unless saving succeeds
	// meanwhile) or KindProtocol / no_expires_in (one hour assumed).
	Warning *Error
	// Err: why the state is AuthExpired or AuthError.
	Err *Error
}

// SignedIn reports whether the account is signed in.
func (a Account) SignedIn() bool { return a.State == AuthSignedIn }

// String never shows the label.
func (a Account) String() string {
	s := fmt.Sprintf("account of %q: %s", a.ProviderID, a.State)
	if a.State == AuthSignedIn {
		s += fmt.Sprintf(" since %s, plan usage %v", a.Since.Format(time.RFC3339), a.PlanUsage)
		if a.Plan != "" {
			s += fmt.Sprintf(", plan %q", a.Plan)
		}
	}
	if a.Err != nil {
		s += ": " + a.Err.Error()
	}
	return s
}

// GoString is String (also for %#v).
func (a Account) GoString() string { return a.String() }

// LogValue keeps the label out of logs.
func (a Account) LogValue() slog.Value {
	attrs := []slog.Attr{slog.String("provider", a.ProviderID), slog.String("state", string(a.State)),
		slog.Bool("plan_usage", a.PlanUsage), slog.String("plan", a.Plan), slog.Bool("warning", a.Warning != nil)}
	if a.Err != nil {
		attrs = append(attrs, slog.Any("err", a.Err))
	}
	return slog.GroupValue(attrs...)
}

// LogoutResult is the outcome of a sign-out once the local credential is
// gone.
type LogoutResult struct {
	// HadCredential: there was a credential to sign out of; also one that
	// could not be read or used (sealed for another installation,
	// unparsable): cleared without a revocation, RevokeErr says why.
	HadCredential bool
	// Revoked: OpenAI confirmed the revocation. False with HadCredential:
	// cleared here, but not confirmed (RevokeErr); the user may disconnect
	// LectureFlow in the ChatGPT settings.
	Revoked   bool
	RevokeErr *Error
}

// String is the outcome without detail.
func (r LogoutResult) String() string {
	return fmt.Sprintf("sign-out: had credential %v, revoked %v", r.HadCredential, r.Revoked)
}

// LogValue is the outcome without detail.
func (r LogoutResult) LogValue() slog.Value {
	return slog.GroupValue(slog.Bool("had_credential", r.HadCredential), slog.Bool("revoked", r.Revoked))
}
