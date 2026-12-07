// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Package chatgptauth is the official "Sign in with ChatGPT" track (open
// source / local apps; provider type chatgpt_plan, credential track
// "siwc"): OAuth 2.0 authorization code + PKCE with dynamic client
// registration at auth.openai.com, OpenID Connect ID token checks, refresh
// with rotating refresh tokens and revocation. It is written from
// OpenAI's documentation (UPSTREAM.md); it shares nothing with the
// experimental Codex track (no client id, token, host id or code).
//
// # What is stored where
//
//   - The credential (CredentialStore, sealed by the caller and bound to
//     provider id + track): a JSON object with the refresh token, the
//     client_id issued to this installation, the account's sub, a display
//     label (email or name, from the ID token only), the granted scopes and
//     the times (secret.go). Access tokens live in memory only.
//   - The installation's host id (HostIDStore): urn:uuid:<UUIDv4>, made
//     once and reused across restarts, sign-ins, account switches and
//     sign-outs. Not a credential.
//   - The issued client_id (ClientIDStore), kept apart from the credential
//     so that a sign-out (which clears the credential) keeps the
//     registration: the next sign-in sends it instead of
//     dynamic_agent_client and agent_name_hint. dynamic_agent_client itself
//     is never stored. When the server stops accepting the stored
//     registration (a sign-in fails with KindConfig, or the browser shows
//     an error at auth.openai.com and the sign-in only ends at its timeout),
//     the UI offers "register again": ResetRegistration, then StartLogin.
//
// # Refresh
//
// Refresh tokens rotate. A 200 answer's new refresh token is saved before
// its other fields are checked (an unusable access token or lifetime
// never loses it), and enabled only once saved: when saving fails the
// rotation is held in memory, the old access token is used until it ends,
// saving is retried, and the rotated-away refresh token is never sent
// again (Account.Warning says so). Within one call, 5xx, 429 and
// connections that were never made are retried; a failure after the
// request may have reached the server is not, and the next call sends the
// same refresh token again (the only way forward: if the server did
// rotate, that ends in KindReauth). After a temporary failure, or an
// answer without a usable access token, no refresh is sent for 15 s. A
// rejected refresh token clears the credential only when the store still
// holds that same token; a newer one saved by another client on the same
// store is adopted instead.
//
// Access tokens are refreshed 5 minutes (at most half their lifetime)
// before expires_in ends; without a usable expires_in the documented 3600 s
// are assumed. When an answer carries earliest_refresh_at, no proactive
// refresh happens before it, whatever the lifetime; a token that ends
// earlier is caught by the API's 401 and Invalidate, which always
// refreshes.
//
// # Errors and the local credential
//
// Every error is an *Error with a Kind (errors.go says, per Kind, what
// happened to the local credential). In short: KindNotSignedIn means
// signed out; KindReauth means the user must sign in again (the
// credential was cleared, or what the store holds is unusable:
// CodeCredentialInvalid); every other Kind leaves a stored credential in
// place, including KindStorage / CodeStoreUnreadable (the store could not
// be read again after a rejection; nothing was cleared) and KindStorage /
// CodeRotatedUnsaved (still signed in until the current access token
// ends). Only KindNotSignedIn and KindReauth may be shown as "signed out /
// sign in again". After a rejected refresh token cleared the credential,
// Account.Reauth keeps that KindReauth until the next sign-in, sign-out or
// DropCache (set before OnChange is called), so the account reads "sign in
// again" also when the caller that met the rejection had given up. A
// sign-out of a credential that cannot be read or used clears it without a
// revocation and reports HadCredential with RevokeErr.
//
// # Close
//
// Close takes a client out of use for good (the provider was deleted, the
// application quits; internal/subauth retires a client with it before
// another one may use the same credential). From its first instruction no
// refresh, sign-in commit, sign-out, sign-in, revocation or first read of
// the store starts: they end with KindCancelled / "closed" before any
// request. A refresh runs detached from its callers (oauthkit.Group): one
// that took off before Close sees the flag once it holds the credential
// lock, and a caller whose ctx has already ended starts none. Close waits
// (up to closeWait) for the operation holding that lock, whose loop sends
// no further attempt; a rotated refresh token it receives is saved before
// Close returns. A refresh token a sign-in got and Close kept from being
// committed is not revoked (no request after Close).
//
// # Network
//
// Every request goes to the origin of Endpoints.Issuer only
// (https://auth.openai.com by default; the hosts compared with db.HostKey
// through db.BaseURLOrigin): the client's transport refuses any other
// host, also for URLs taken from the discovery document, and redirects are
// followed only on that origin and only when they keep the method. The
// transport is a clone of http.DefaultTransport (HTTP(S)_PROXY and
// NO_PROXY apply); every request has a timeout.
//
// # Secrets in text
//
// Tokens, codes, client ids, sub and email never go into logs, error
// texts, String, GoString or LogValue: errors carry fixed texts and safe
// OAuth error codes only, and the types that hold such values redact
// themselves.
package chatgptauth
