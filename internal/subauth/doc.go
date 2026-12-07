// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Package subauth manages the sign-ins of the subscription providers
// (oai-step2, .claude/oai-brief-2.md W4). It owns exactly one login client
// per provider and hands the LLM wire its access tokens (Token and
// Rejected: the shape of llm.SubscriptionAuth, without importing
// internal/llm), and gives the HTTP layer sign-in, status, account and
// sign-out.
//
// # Tracks
//
// The backend is chosen by model.TrackOf(provider.Type), never by the type
// name:
//
//   - model.TrackSIWC (chatgpt_plan): internal/chatgptauth, the official
//     "Sign in with ChatGPT" track;
//   - model.TrackCodex (codex_compat): internal/codexauth, the experimental
//     "Codex Compatibility" track (oai-step6). Off by default: StartLogin,
//     Token, Rejected and AccountID refuse (KindNotAcked, without asking
//     the client) unless Options.ExperimentalAcked says the user confirmed
//     the current risk notice on this computer (no check injected: always
//     refused); Account, LoginStatus, CancelLogin and Logout always work,
//     so the user can see the state and sign out. Its requests carry the
//     account id that
//     AccountID gives. It has no registration (ResetRegistration:
//     KindNotSupported) and never suggests "register again";
//   - no track (API key types, claude_cli): every call returns an *Error of
//     KindNoSignIn; nothing panics.
//
// The two tracks never share anything: each provider's client is of its own
// track only (backend.go), its credential adapter reads and writes only the
// oauth_credential row of its own track (a row of the other track reads as
// "none" and is never deleted or overwritten by it), and the
// installation-wide kv rows belong to the official track only (KVHostID,
// KVSIWCClientID; the experimental track keeps none). Nothing switches a
// provider from one track to the other.
//
// # One client per provider
//
// Two clients over the same stored credential would spend each other's
// rotating refresh tokens (security review R102), so the Manager keeps at
// most one live client per provider. A client is taken out of service
// (Forget, ForgetAll, Prune, Close, or the provider's type changing) in
// the background: it is closed first (chatgptauth.Client.Close: a sign-in
// in progress is cancelled, and from then on the client sends no request
// and does not touch the store, also from a refresh that runs detached
// from a caller who gave up, review R107 M1), then the calls already
// inside it are waited for and its in-memory state is dropped
// (DropCache, which also waits for an operation still holding the
// credential lock). Until that is done, a call for the same provider waits
// instead of building a second client.
//
// At most one sign-in runs at a time across all providers (StartLogin
// refuses a second one with KindLoginRunning, naming the provider whose
// sign-in is running).
//
// # Errors and states
//
// Every error is an *Error (Kind, Code, NeedsUser). What the account looks
// like follows chatgptauth's rule on the local credential: only
// KindNotSignedIn ("none") and KindReauth ("expired": sign in again) mean
// the credential is gone or unusable; a store that could not be read
// (KindStorage) is AuthError ("the credential cannot be read right now"),
// never "signed out". A sealed credential that does not open
// (secrets.ErrUndecryptable) is told by whether this run has a data key,
// as provider.api_key's "key unreadable" is: with one, no key of this
// installation opens it (the data directory came from another computer or
// account): KindReauth / CodeUndecryptable, "sign in again", and a
// sign-out deletes it (without a revocation). Without one (the system's
// credential store failed or is locked this run; the next start tries
// again): KindStorage / CodeDataKeyUnavailable, AuthError, and StartLogin
// and Logout refuse with that code, so a credential that may open after a
// restart is neither replaced (in the clear) nor deleted. After a refresh
// token was rejected (the credential was cleared), the account stays
// "expired" until the next sign-in or sign-out of this process
// (chatgptauth's Account.Reauth: also when the caller that met the
// rejection had given up). NeedsUser is a table by kind and code
// (errors.go): a one-off store failure is retried by the wire, a provider a
// sign-in cannot help does not wait for one.
//
// # To confirm against the real server
//
// Assumptions of this package the documentation does not settle (see also
// chatgptauth's and codexauth's UPSTREAM.md):
//
//   - ResetRegistration clears the one registration every chatgpt_plan
//     provider shares; the credentials stored before keep their own client
//     id, and it is assumed that the server goes on refreshing them.
//   - Two providers signed in to the same ChatGPT account hold two grants
//     of the same client: whether one provider's sign-out (a revocation),
//     or the revocation of the unused refresh token after one's failed
//     sign-in, also ends the other provider's grant is not documented.
//   - The experimental track's sign-in uses the fixed loopback ports 1455 /
//     1457 that its client is registered with: while the user's own Codex
//     CLI holds both, it fails (KindPortUnavailable, its own code).
//
// No error text, log line, String, GoString or LogValue of this package
// carries a token, a client id, the account's sub, account id or email
// (the login clients' errors carry fixed texts and safe codes only;
// Account and LoginStatus redact their label and authorization URL;
// AccountID's value is never logged).
package subauth
