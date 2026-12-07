// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package subauth

// Error codes of this package (SPEC-v2 P14.3): Error.Info gives one of
// them with exactly the params of ErrorParams. The comments say what the
// user is told. No param ever carries a token, a client id, the account's
// sub, account id or email: "provider" is the provider's id, "reason" the
// login client's safe code (an OAuth error name or a reason), "type" a
// provider type, "running" another provider's id, "ignored" a count. The catalog entries and texts are the lead's
// (testdata/api/error_codes_backend.json, web/i18n).
const (
	CodeErrNotSignedIn        = "subauth.not_signed_in"        // not signed in: sign in
	CodeErrReauth             = "subauth.reauth"               // the sign-in ended (refresh token no longer accepted, or the stored credential unusable): sign in again
	CodeErrUndecryptable      = "subauth.undecryptable"        // the stored sign-in cannot be decrypted on this computer or account: sign in again
	CodeErrConfig             = "subauth.config"               // OpenAI rejected LectureFlow's registration on this computer: register again, then sign in
	CodeErrMissingPlanScope   = "subauth.missing_plan_scope"   // signed in, but the account did not allow ChatGPT plan usage
	CodeErrStorage            = "subauth.storage"              // the saved sign-in cannot be read or written right now (still kept; not signed out)
	CodeErrDataKeyUnavailable = "subauth.data_key_unavailable" // the saved sign-in cannot be read now: this computer's key is unavailable; not signed out; restart LectureFlow
	CodeErrRotatedUnsaved     = "subauth.rotated_unsaved"      // warning: the renewed sign-in could not be saved; works until the current access ends
	CodeErrTemporary          = "subauth.temporary"            // OpenAI's sign-in service could not be reached: try again later
	CodeErrProtocol           = "subauth.protocol"             // OpenAI's sign-in service answered in an unexpected way
	CodeErrNoExpiresIn        = "subauth.no_expires_in"        // warning: the last answer had no lifetime; one hour is assumed
	CodeErrDenied             = "subauth.denied"               // the authorization was declined in the browser
	CodeErrStateMismatch      = "subauth.state_mismatch"       // the sign-in was ended: callbacks that did not belong to it
	CodeErrTimeout            = "subauth.timeout"              // the sign-in in the browser did not finish in time (no callback was ignored meanwhile)
	CodeErrIDToken            = "subauth.id_token"             // the sign-in's identity could not be verified
	CodeErrCancelled          = "subauth.cancelled"            // the sign-in was cancelled
	CodeErrLoginRunning       = "subauth.login_running"        // a sign-in is already running (for the provider "running")
	CodeErrPortUnavailable    = "subauth.port_unavailable"     // no local port for the sign-in could be opened
	CodeErrUnavailable        = "subauth.unavailable"          // this sign-in cannot be used in this version
	CodeErrNoSignIn           = "subauth.no_sign_in"           // this provider type has no sign-in
	CodeErrUnknownProvider    = "subauth.unknown_provider"     // the provider no longer exists
	CodeErrClosed             = "subauth.closed"               // LectureFlow is quitting

	// The experimental track (codex_compat, oai-step6). None of the texts
	// may suggest that OpenAI approves of, endorses or works with
	// LectureFlow.
	CodeErrExperimentalNotAcked    = "subauth.experimental_not_acked"    // read and confirm the risk notice of this experimental sign-in in the settings first
	CodeErrNotSupported            = "subauth.not_supported"             // this kind of sign-in does not support the action (register again; an account id)
	CodeErrCodexClientRejected     = "subauth.codex_client_rejected"     // OpenAI's sign-in service refused the client Codex Compatibility uses; it may no longer work
	CodeErrCodexNotEntitled        = "subauth.codex_not_entitled"        // the ChatGPT workspace has Codex turned off for the account
	CodeErrCodexAccountUnsupported = "subauth.codex_account_unsupported" // the account cannot be used this way (its requests go to a server LectureFlow does not reach)
	CodeErrCodexPortsBusy          = "subauth.codex_ports_busy"          // local ports 1455 and 1457 cannot be used (usually another program, e.g. a Codex CLI signing in); no other port is used
	// CodeErrTimeoutIgnored is subauth.timeout when callbacks that did not
	// belong to the sign-in were ignored meanwhile ("ignored" > 0): if the
	// browser showed that the sign-in failed, sign in again (both tracks).
	CodeErrTimeoutIgnored = "subauth.timeout_ignored"
)

// kindCodes are the codes by Kind (Error.code has the exceptions).
var kindCodes = map[Kind]string{
	KindNotEntitled:      CodeErrCodexNotEntitled,
	KindNotAcked:         CodeErrExperimentalNotAcked,
	KindNotSupported:     CodeErrNotSupported,
	KindNotSignedIn:      CodeErrNotSignedIn,
	KindReauth:           CodeErrReauth,
	KindConfig:           CodeErrConfig,
	KindMissingPlanScope: CodeErrMissingPlanScope,
	KindStorage:          CodeErrStorage,
	KindTemporary:        CodeErrTemporary,
	KindProtocol:         CodeErrProtocol,
	KindDenied:           CodeErrDenied,
	KindStateMismatch:    CodeErrStateMismatch,
	KindTimeout:          CodeErrTimeout,
	KindIDToken:          CodeErrIDToken,
	KindCancelled:        CodeErrCancelled,
	KindLoginRunning:     CodeErrLoginRunning,
	KindPortUnavailable:  CodeErrPortUnavailable,
	KindUnavailable:      CodeErrUnavailable,
	KindNoSignIn:         CodeErrNoSignIn,
	KindUnknownProvider:  CodeErrUnknownProvider,
	KindClosed:           CodeErrClosed,
}

// ErrorCodes lists the codes this package defines (for cmd's
// TestBackendErrorCodesCatalog once the lead adds the package there).
var ErrorCodes = []string{
	CodeErrNotSignedIn, CodeErrReauth, CodeErrUndecryptable, CodeErrConfig, CodeErrMissingPlanScope,
	CodeErrStorage, CodeErrDataKeyUnavailable, CodeErrRotatedUnsaved, CodeErrTemporary, CodeErrProtocol, CodeErrNoExpiresIn,
	CodeErrDenied, CodeErrStateMismatch, CodeErrTimeout, CodeErrIDToken, CodeErrCancelled,
	CodeErrLoginRunning, CodeErrPortUnavailable, CodeErrUnavailable, CodeErrNoSignIn,
	CodeErrUnknownProvider, CodeErrClosed,
	CodeErrExperimentalNotAcked, CodeErrNotSupported, CodeErrCodexClientRejected, CodeErrCodexNotEntitled,
	CodeErrCodexAccountUnsupported, CodeErrCodexPortsBusy, CodeErrTimeoutIgnored,
}

// ErrorWarnings are the codes of ErrorCodes that are warnings (Account.Warning),
// not errors.
var ErrorWarnings = []string{CodeErrRotatedUnsaved, CodeErrNoExpiresIn}

// ErrorParams lists each code's params (Error.Info sends exactly these).
var ErrorParams = map[string][]string{
	CodeErrNotSignedIn:        {"provider"},
	CodeErrReauth:             {"provider", "reason"},
	CodeErrUndecryptable:      {"provider"},
	CodeErrConfig:             {"provider", "reason"},
	CodeErrMissingPlanScope:   {"provider"},
	CodeErrStorage:            {"provider", "reason"},
	CodeErrDataKeyUnavailable: {"provider"},
	CodeErrRotatedUnsaved:     {"provider"},
	CodeErrTemporary:          {"provider", "reason"},
	CodeErrProtocol:           {"provider", "reason"},
	CodeErrNoExpiresIn:        {"provider"},
	CodeErrDenied:             {"provider"},
	CodeErrStateMismatch:      {"provider"},
	CodeErrTimeout:            {"provider"},
	CodeErrIDToken:            {"provider", "reason"},
	CodeErrCancelled:          {"provider"},
	CodeErrLoginRunning:       {"provider", "running"},
	CodeErrPortUnavailable:    {"provider"},
	CodeErrUnavailable:        {"provider", "type"},
	CodeErrNoSignIn:           {"provider", "type"},
	CodeErrUnknownProvider:    {"provider"},
	CodeErrClosed:             {"provider"},

	CodeErrExperimentalNotAcked:    {"provider", "type"},
	CodeErrNotSupported:            {"provider", "type"},
	CodeErrCodexClientRejected:     {"provider", "reason"},
	CodeErrCodexNotEntitled:        {"provider"},
	CodeErrCodexAccountUnsupported: {"provider", "reason"},
	CodeErrCodexPortsBusy:          {"provider"},
	CodeErrTimeoutIgnored:          {"provider", "ignored"},
}
