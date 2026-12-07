// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Package codexauth is the experimental "Codex Compatibility" track
// (provider type codex_compat, credential track "codex"): the ChatGPT
// sign-in of the open-source Codex CLI — OAuth 2.0 authorization code +
// PKCE at auth.openai.com with the CLI's public client id, refresh with
// rotating refresh tokens (a JSON request), revocation. It is written from
// scratch from a protocol description of the Codex repository's source
// (UPSTREAM.md); no Codex code was copied or translated. It shares nothing
// with the official track (internal/chatgptauth): no import either way, no
// client id, host id, kv row, token or credential.
//
// The track is off by default: internal/subauth refuses a sign-in, an
// access token and the account id unless the user has confirmed the
// current risk notice on this computer. This package does not check that
// itself.
//
// # What is sent, and what is not
//
// Only the Codex CLI's public client (ClientID) and its registered
// redirect URIs (http://127.0.0.1:1455/auth/callback, 1457 when 1455 is
// taken; never any other port) identify the sign-in. Everything else is
// LectureFlow's own: originator=lectureflow, LectureFlow's User-Agent (New
// refuses one containing "codex"). No attestation, no other client's
// version or name, no cookies, no other workaround; a refusal by the
// server is reported as it is. The local Codex CLI's auth.json is never
// read or written. The "exchange for an API key" step and the device code
// sign-in are not implemented.
//
// # What is stored where
//
// The credential (CredentialStore, sealed by the caller and bound to
// provider id + track) is a JSON object with the refresh token, the client
// id it belongs to, the ID token's chatgpt_account_id, user id, plan type
// and email (display only) and the times (secret.go). Access tokens and
// the raw ID token live in memory only. There is no kv row and no
// registration.
//
// # The ID token
//
// The Codex CLI decodes the ID token's payload without checking a
// signature, issuer or audience; so does this package (it is not looser):
// the claims give the account id of the requests' chatgpt-account-id
// header (required: a sign-in without one fails with KindIDToken /
// no_account_id), the plan and the email. A FedRAMP account (its requests
// go to another host) cannot sign in (KindNotEntitled / fedramp_account).
//
// # Refresh
//
// Access tokens are refreshed 5 minutes (at most half their lifetime)
// before their end: the access token's exp claim, else expires_in, else
// one hour (Account.Warning no_expires_in), and at most 24 hours. Refresh
// tokens rotate: a 200 answer's new refresh token is saved before its
// other fields are checked, and enabled only once saved; when saving fails
// the rotation is held in memory, the old access token is used until it
// ends, saving is retried, and the rotated-away refresh token is never
// sent again (Account.Warning says so). Concurrent callers share one
// refresh. Within one call, 5xx, 429 and connections that were never made
// are retried; a failure after the request may have reached the server is
// not. After a temporary failure, or an answer without a usable access
// token, no refresh is sent for 15 s. A rejected refresh token
// (refresh_token_expired / _reused / _invalidated, invalid_grant, or any
// 401) clears the credential only when the store still holds that same
// token; a newer one found there is adopted instead.
//
// # Errors and the local credential
//
// Every error is an *Error with a Kind (errors.go says, per Kind, what
// happened to the local credential). KindNotSignedIn means signed out;
// KindReauth means the user must sign in again; every other Kind leaves a
// stored credential in place. After a rejected refresh token cleared the
// credential, Account.Reauth keeps that KindReauth until the next sign-in,
// sign-out or DropCache.
//
// # Close
//
// Close takes a client out of use for good. From its first instruction no
// refresh, sign-in commit, sign-out, sign-in, revocation or first read of
// the store starts: they end with KindCancelled / "closed" before any
// request. Close waits for the operation holding the credential lock,
// whose loop sends no further attempt; a rotated refresh token it receives
// is saved before Close returns.
//
// # Network
//
// Every request goes to the origin of Endpoints.Issuer only
// (https://auth.openai.com): the transport refuses any other host, no
// redirect is followed at all (a 307 would send a one-time code or a
// refresh token again: a 3xx is "redirect_refused"), no cookie is kept, and
// every request has a timeout. The transport is a clone of
// http.DefaultTransport (HTTP(S)_PROXY and NO_PROXY apply).
//
// A callback whose state carries the suffix the server may append (the one
// the Codex CLI strips) is accepted; every ignored callback is logged
// without its content, and a timed-out sign-in says how many there were
// (oauthkit.IgnoredCallbacks).
//
// # Secrets in text
//
// Tokens, codes, the verifier, the account id, the user id and the email
// never go into logs, error texts, String, GoString or LogValue: errors
// carry fixed texts and safe OAuth error codes only, and the types that
// hold such values redact themselves. The client id is public but is kept
// out of them too.
package codexauth
