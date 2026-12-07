// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package subauth

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"lectureflow/internal/chatgptauth"
	"lectureflow/internal/codexauth"
	"lectureflow/internal/model"
	"lectureflow/internal/oauthkit"
	"lectureflow/internal/secrets"
)

// Kind classifies an *Error. The first fourteen are chatgptauth's kinds
// (same names and meanings; chatgptauth/errors.go says per kind what
// happened to the local credential), which codexauth shares; KindNotEntitled
// is codexauth's own; the rest are this package's.
type Kind string

const (
	KindNotSignedIn      Kind = "not_signed_in"      // no credential: signed out
	KindReauth           Kind = "reauth"             // sign in again: the credential is gone or unusable here
	KindConfig           Kind = "config"             // the authorization server rejected the client registration
	KindMissingPlanScope Kind = "missing_plan_scope" // the account did not grant ChatGPT plan usage
	KindStorage          Kind = "storage"            // the credential store failed; the stored credential is kept
	KindTemporary        Kind = "temporary"          // network, timeout, 5xx, 429: try again later
	KindProtocol         Kind = "protocol"           // an answer this version does not understand
	KindDenied           Kind = "denied"             // the user declined the authorization
	KindStateMismatch    Kind = "state_mismatch"     // too many callbacks without this sign-in's state
	KindTimeout          Kind = "timeout"            // no callback within the sign-in's timeout
	KindIDToken          Kind = "id_token"           // the ID token failed a check
	KindCancelled        Kind = "cancelled"          // the sign-in or the call was cancelled
	KindLoginRunning     Kind = "login_running"      // a sign-in is already running (Error.Running names its provider)
	KindPortUnavailable  Kind = "port_unavailable"   // no loopback port for the redirect (codex: neither 1455 nor 1457)

	// KindNotEntitled (experimental track): the account cannot use the
	// track (Codex turned off for it by its workspace: codexauth's
	// CodeNotEntitled; a FedRAMP account: CodeFedRAMP).
	KindNotEntitled Kind = "not_entitled"

	// KindNotAcked: the provider's type is experimental and the user has not
	// confirmed its current risk notice on this computer
	// (Options.ExperimentalAcked); no sign-in starts.
	KindNotAcked Kind = "not_acked"
	// KindNotSupported: the operation does not exist on the provider's
	// track (ResetRegistration on the experimental track: CodeNoRegistration;
	// AccountID on the official track: CodeNoAccountID).
	KindNotSupported Kind = "not_supported"
	// KindUnavailable: the provider's login client could not be set up
	// (CodeClientSetup).
	KindUnavailable Kind = "unavailable"
	// KindNoSignIn: the provider's type has no sign-in (an API key type,
	// claude_cli).
	KindNoSignIn Kind = "no_sign_in"
	// KindUnknownProvider: there is no such provider (deleted).
	KindUnknownProvider Kind = "unknown_provider"
	// KindClosed: the Manager was closed (the application quits).
	KindClosed Kind = "closed"
)

// Codes (Error.Code) of this package; the others are chatgptauth's (an
// OAuth error name or a reason: letters, digits, _ - . only).
const (
	// CodeUndecryptable (KindReauth): this run has a data key, and no key of
	// this installation opens the stored credential (the data directory came
	// from another computer or account); a new sign-in replaces it.
	CodeUndecryptable = "credential_undecryptable"
	// CodeDataKeyUnavailable (KindStorage): the stored credential is sealed
	// and this run has no data key (the system's credential store failed or
	// is locked: secrets.Status.Unavailable; the next start tries again). The
	// credential is kept and may open again after a restart: StartLogin and
	// Logout refuse with this code instead of replacing or deleting it.
	CodeDataKeyUnavailable = "data_key_unavailable"
	// CodeOtherTrack (KindStorage, via chatgptauth's save_failed): the
	// provider holds a credential of the other sign-in track; it is not
	// overwritten.
	CodeOtherTrack = "other_track"
	// CodeOtherProvider (KindLoginRunning): another provider's sign-in is
	// running (Error.Running).
	CodeOtherProvider = "other_provider"
	// CodeNoCredentialStore (KindStorage): the database offers no OAuth
	// credential store (db.OAuthCredentialStore).
	CodeNoCredentialStore = "no_credential_store"
	// CodeClientSetup (KindUnavailable): the login client could not be built.
	CodeClientSetup = "client_setup"
	// CodeNoRegistration (KindNotSupported): the experimental track has no
	// client registration to reset.
	CodeNoRegistration = "no_registration"
	// CodeNoAccountID (KindNotSupported): only the experimental track's
	// requests carry an account id.
	CodeNoAccountID = "no_account_id"
)

// codeRotatedUnsaved is the login clients' code for a rotated refresh token
// that could not be saved (the same in both packages; TestCodexErrorMapping
// pins it).
const codeRotatedUnsaved = chatgptauth.CodeRotatedUnsaved

// Error is every error the Manager returns. Its text is the login client's
// fixed text (no secret) or a fixed text of this package, with the
// provider id; Unwrap reaches the *chatgptauth.Error or *codexauth.Error
// (and through it, errors.Is finds the store's sentinels such as
// db.ErrNotFound or secrets.ErrUndecryptable).
type Error struct {
	Kind         Kind
	Code         string // the reason (see the Code constants and the login clients')
	Status       int    // HTTP status of the authorization server's answer, 0 when none
	ProviderID   string // the provider the error is about
	ProviderType string // KindUnavailable, KindNoSignIn, KindNotAcked, KindNotSupported: the provider's type
	Running      string // KindLoginRunning: the provider whose sign-in is running
	err          error
}

// Error is "subauth: provider "<id>": <text>".
func (e *Error) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "subauth: provider %q: ", e.ProviderID)
	if e.err != nil {
		b.WriteString(e.err.Error())
		if c := causeCode(e.err); e.Code != c && e.Code != "" {
			b.WriteString(" (" + e.Code + ")") // this package's reading of the cause
		}
		return b.String()
	}
	txt := kindText[e.Kind]
	if txt == "" {
		txt = string(e.Kind)
	}
	b.WriteString(txt)
	if e.Code != "" {
		b.WriteString(" (" + e.Code + ")")
	}
	return b.String()
}

// kindText are the fixed texts of the errors this package makes itself.
var kindText = map[Kind]string{
	KindNotSignedIn:     "not signed in",
	KindReauth:          "sign in again",
	KindStorage:         "the credential store is not available",
	KindLoginRunning:    "a sign-in is already running",
	KindNotAcked:        "the risk notice of this experimental sign-in is not confirmed here",
	KindNotSupported:    "this sign-in does not support the operation",
	KindUnavailable:     "this sign-in cannot be used in this version",
	KindNoSignIn:        "this provider type has no sign-in",
	KindUnknownProvider: "no such provider",
	KindClosed:          "the sign-in manager is closed",
	KindCancelled:       "cancelled",
}

// Unwrap is the *chatgptauth.Error or *codexauth.Error the error came from
// (nil for the errors of this package).
func (e *Error) Unwrap() error { return e.err }

// GoString is Error (also for %#v).
func (e *Error) GoString() string { return e.Error() }

// LogValue is the kind, the code, the status and the provider.
func (e *Error) LogValue() slog.Value {
	attrs := []slog.Attr{slog.String("kind", string(e.Kind)), slog.String("provider", e.ProviderID)}
	if e.Code != "" {
		attrs = append(attrs, slog.String("code", e.Code))
	}
	if e.Status != 0 {
		attrs = append(attrs, slog.Int("status", e.Status))
	}
	return slog.GroupValue(attrs...)
}

// NeedsUser reports whether only the user can make the provider work
// again (llm's needsUser: the wire then waits for provider_auth instead of
// retrying with backoff). True: not signed in, sign in again, a rejected
// registration or client, a missing plan scope, an account the
// experimental track cannot use, an unconfirmed risk notice, and the store
// failures that do not go away by trying again (storageNeedsUser). False:
// temporary and protocol failures, a one-off store failure (load_failed,
// store_unreadable, …: the wire retries), a cancellation, a closed Manager,
// and what a sign-in cannot fix (a provider that does not exist, has no
// sign-in, or whose sign-in this version cannot use; an operation its track
// does not have).
func (e *Error) NeedsUser() bool {
	switch e.Kind {
	case KindNotSignedIn, KindReauth, KindConfig, KindMissingPlanScope, KindNotEntitled, KindNotAcked:
		return true
	case KindStorage:
		return storageNeedsUser[e.Code]
	}
	return false
}

// storageNeedsUser are the KindStorage codes that need the user: a rotated
// credential that could not be saved (sign in again unless saving
// succeeds), no credential store at all, no data key in this run (restart,
// unlock the system's credential store), a credential of the other track.
// Every other code (load_failed, save_failed, clear_failed, encode_failed,
// store_unreadable, host_id_*, client_id_*) is a failure of one store
// operation: trying again may work.
var storageNeedsUser = map[string]bool{
	codeRotatedUnsaved:     true,
	CodeNoCredentialStore:  true,
	CodeDataKeyUnavailable: true,
	CodeOtherTrack:         true,
}

// Is matches a target *Error that carries only a Kind (and optionally a
// Code): errors.Is(err, &subauth.Error{Kind: subauth.KindReauth}).
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok || t.err != nil || t.ProviderID != "" {
		return false
	}
	return t.Kind == e.Kind && (t.Code == "" || t.Code == e.Code)
}

// KindOf is err's Kind ("" for nil or an error of another package).
func KindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return ""
}

// Info is the error for the HTTP layer and the job record (P14.3): the
// code (ErrorCodes) and exactly its params (ErrorParams).
func (e *Error) Info() model.ErrorInfo {
	code := e.code()
	params := map[string]any{}
	for _, p := range ErrorParams[code] {
		switch p {
		case "provider":
			params[p] = e.ProviderID
		case "reason":
			params[p] = e.Code
		case "type":
			params[p] = e.ProviderType
		case "running":
			params[p] = e.Running
		case "ignored":
			// requests on the callback path without the sign-in's state
			// that were answered and ignored before it timed out
			params[p] = oauthkit.IgnoredCallbacks(e.err)
		}
	}
	return model.ErrorInfo{Code: code, Params: params}
}

// code is Info's code: a distinct one where the user needs another text
// (a rotation that could not be saved, an answer without a lifetime, a
// credential this installation cannot decrypt, no data key in this run, a
// timeout after ignored callbacks; on the experimental track a refused
// client, both registered ports taken, an account it cannot use), else by
// Kind.
func (e *Error) code() string {
	_, _, _, codex, _ := causeOf(e.err)
	switch {
	case e.Kind == KindStorage && e.Code == codeRotatedUnsaved:
		return CodeErrRotatedUnsaved
	case e.Kind == KindProtocol && e.Code == "no_expires_in":
		return CodeErrNoExpiresIn
	case e.Kind == KindReauth && e.Code == CodeUndecryptable:
		return CodeErrUndecryptable
	case e.Kind == KindStorage && e.Code == CodeDataKeyUnavailable:
		return CodeErrDataKeyUnavailable
	case codex && e.Kind == KindConfig:
		return CodeErrCodexClientRejected
	case codex && e.Kind == KindPortUnavailable:
		return CodeErrCodexPortsBusy
	case e.Kind == KindNotEntitled && e.Code != codexauth.CodeNotEntitled:
		return CodeErrCodexAccountUnsupported
	case e.Kind == KindTimeout && oauthkit.IgnoredCallbacks(e.err) > 0:
		return CodeErrTimeoutIgnored
	}
	if c, ok := kindCodes[e.Kind]; ok {
		return c
	}
	return CodeErrProtocol
}

// codexKindOf maps codexauth's kinds (unknown ones are protocol failures).
var codexKindOf = map[codexauth.Kind]Kind{
	codexauth.KindReauth:          KindReauth,
	codexauth.KindConfig:          KindConfig,
	codexauth.KindTemporary:       KindTemporary,
	codexauth.KindDenied:          KindDenied,
	codexauth.KindNotEntitled:     KindNotEntitled,
	codexauth.KindStateMismatch:   KindStateMismatch,
	codexauth.KindTimeout:         KindTimeout,
	codexauth.KindCancelled:       KindCancelled,
	codexauth.KindIDToken:         KindIDToken,
	codexauth.KindStorage:         KindStorage,
	codexauth.KindProtocol:        KindProtocol,
	codexauth.KindNotSignedIn:     KindNotSignedIn,
	codexauth.KindLoginRunning:    KindLoginRunning,
	codexauth.KindPortUnavailable: KindPortUnavailable,
}

// kindOf maps chatgptauth's kinds (unknown ones are protocol failures).
var kindOf = map[chatgptauth.Kind]Kind{
	chatgptauth.KindReauth:           KindReauth,
	chatgptauth.KindConfig:           KindConfig,
	chatgptauth.KindTemporary:        KindTemporary,
	chatgptauth.KindDenied:           KindDenied,
	chatgptauth.KindStateMismatch:    KindStateMismatch,
	chatgptauth.KindTimeout:          KindTimeout,
	chatgptauth.KindCancelled:        KindCancelled,
	chatgptauth.KindIDToken:          KindIDToken,
	chatgptauth.KindMissingPlanScope: KindMissingPlanScope,
	chatgptauth.KindStorage:          KindStorage,
	chatgptauth.KindProtocol:         KindProtocol,
	chatgptauth.KindNotSignedIn:      KindNotSignedIn,
	chatgptauth.KindLoginRunning:     KindLoginRunning,
	chatgptauth.KindPortUnavailable:  KindPortUnavailable,
}

// toError turns err (from chatgptauth or codexauth, or already an *Error)
// into an *Error about providerID; nil for nil. A credential store failure
// whose cause is secrets.ErrUndecryptable is told by whether this run has
// a data key (as provider.api_key's "key unreadable"): with one, no key of
// this installation opens the credential (KindReauth / CodeUndecryptable:
// the only way on is a new sign-in); without one, the system's credential
// store is unavailable now (KindStorage / CodeDataKeyUnavailable: the
// credential may open after a restart and must not be replaced). A store
// failure caused by a credential of the other track becomes
// CodeOtherTrack. An error of unknown origin keeps no text (it could quote
// anything).
func toError(providerID string, err error) *Error {
	if err == nil {
		return nil
	}
	var se *Error
	if errors.As(err, &se) {
		return se
	}
	var e *Error
	var ce *chatgptauth.Error
	var xe *codexauth.Error
	switch {
	case errors.As(err, &ce):
		k, ok := kindOf[ce.Kind]
		if !ok {
			k = KindProtocol
		}
		e = &Error{Kind: k, Code: ce.Code, Status: ce.Status, ProviderID: providerID, err: ce}
	case errors.As(err, &xe):
		k, ok := codexKindOf[xe.Kind]
		if !ok {
			k = KindProtocol
		}
		e = &Error{Kind: k, Code: xe.Code, Status: xe.Status, ProviderID: providerID, err: xe}
	default:
		return &Error{Kind: KindProtocol, Code: "unexpected", ProviderID: providerID}
	}
	switch {
	case e.Kind == KindStorage && errors.Is(err, secrets.ErrUndecryptable) && secrets.HasKey():
		e.Kind, e.Code = KindReauth, CodeUndecryptable
	case e.Kind == KindStorage && errors.Is(err, secrets.ErrUndecryptable):
		e.Code = CodeDataKeyUnavailable
	case e.Kind == KindStorage && errors.Is(err, errOtherTrack):
		e.Code = CodeOtherTrack
	}
	return e
}

// wrapErr is toError as an error (a nil interface for nil).
func wrapErr(providerID string, err error) error {
	if e := toError(providerID, err); e != nil {
		return e
	}
	return nil
}
