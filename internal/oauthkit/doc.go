// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Package oauthkit holds the vendor-neutral parts of an OAuth 2.0
// authorization-code sign-in for a native app (RFC 6749, RFC 7636 PKCE,
// RFC 8252 loopback redirect). It knows no provider, client id, endpoint or
// credential format; the provider packages (internal/chatgptauth) build on
// it.
//
//   - pkce.go: PKCE (S256, verifier from crypto/rand), state and nonce.
//   - loopback.go: a one-shot loopback listener on 127.0.0.1 (never
//     "localhost") for the redirect: one callback carrying the sign-in's
//     state (compared in constant time; optionally with a provider's known
//     fixed suffix appended, ListenConfig.StateSuffixes) is accepted on one
//     fixed path and the listener closes right after it; requests without
//     that state are answered and ignored (up to a limit; a line without
//     their content is logged when a Logger is given, and a timeout's
//     TimeoutError counts them), other paths, methods, hosts and a second
//     callback are refused; a total timeout (DefaultTimeout) and
//     cancellation. Its
//     answer is a small self-contained page (no script, no external
//     resource, Cache-Control: no-store, a strict CSP) whose text the caller
//     gives.
//   - machine.go: the sign-in state machine, modelled on the Colab sign-in
//     (internal/colab/login.go): idle, waiting, exchanging, done, failed,
//     cancelled; one sign-in at a time; safe for concurrent use.
//   - singleflight.go: concurrent callers of a refresh share one run; the
//     run is detached from the callers' cancellation, and a caller whose
//     ctx has already ended starts none.
//
// The package never opens a browser: it only produces the authorization
// URL; the page opens it when the user clicks (desktop: openExternal).
package oauthkit
