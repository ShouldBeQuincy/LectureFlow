// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package oauthkit

import "errors"

// The outcomes of a sign-in that are not the provider's to decide. Their
// texts are fixed: no URL, code, state or token ever goes into them.
var (
	// ErrStateMismatch: more than maxBadCallbacks requests reached the
	// callback path without the state the sign-in sent (RFC 6749 §10.12);
	// fewer are answered and ignored.
	ErrStateMismatch = errors.New("oauthkit: the callback's state does not match")
	// ErrMalformedCallback: a callback with the right state that is not a
	// valid authorization response (code, error or error_description
	// repeated, neither code nor error).
	ErrMalformedCallback = errors.New("oauthkit: the callback is not a valid authorization response")
	// ErrTimeout: no callback arrived within the listener's timeout.
	ErrTimeout = errors.New("oauthkit: the sign-in timed out")
	// ErrCancelled: the sign-in was cancelled.
	ErrCancelled = errors.New("oauthkit: the sign-in was cancelled")
	// ErrClosed: the listener or the machine was closed (the app quits).
	ErrClosed = errors.New("oauthkit: closed")
	// ErrLoginRunning: Machine.Start while a sign-in is in progress.
	ErrLoginRunning = errors.New("oauthkit: a sign-in is already running")
	// ErrPortUnavailable: none of the callback ports could be opened.
	ErrPortUnavailable = errors.New("oauthkit: no callback port could be opened")
	// ErrInvalidConfig: a ListenConfig or Flow the package cannot use.
	ErrInvalidConfig = errors.New("oauthkit: invalid configuration")
)
