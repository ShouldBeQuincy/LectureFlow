// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexauth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"lectureflow/internal/oauthkit"
)

// Kind classifies an *Error for the caller (waiting_for provider_auth, the
// message and the next action). The names and meanings are those of the
// official track's package (internal/chatgptauth), so that the sign-in
// manager reads both the same way; this track has no plan scope and adds
// KindNotEntitled. Each Kind's comment says what it means for the local
// credential ("kept": still stored and in use; the caller must not show
// the account as signed out).
type Kind string

const (
	// KindReauth: the user must sign in again; the local credential is no
	// longer usable. With one of the refresh codes (reauthCodes, or
	// "unauthorized" for a 401) it has been cleared; with
	// CodeCredentialInvalid the store holds something this version cannot
	// use, left as it is until the next sign-in replaces it.
	KindReauth Kind = "reauth"
	// KindConfig: the authorization server refused the client
	// (invalid_client, unauthorized_client). Signing in again does not help:
	// the Codex client this track uses is refused. Kept.
	KindConfig Kind = "config"
	// KindTemporary: network failure, timeout, 5xx, 429, or the store's
	// credential changed during a refresh (credential_changed): try again
	// later. Kept.
	KindTemporary Kind = "temporary"
	// The next six end a sign-in; a credential stored before it is kept.
	//
	// KindDenied: the user declined the authorization (access_denied).
	KindDenied Kind = "denied"
	// KindNotEntitled: the account cannot use this track. Code
	// CodeNotEntitled: the workspace has Codex turned off for it
	// (access_denied with missing_codex_entitlement). Code CodeFedRAMP: the
	// account belongs to the FedRAMP environment, whose requests go to a
	// host LectureFlow does not reach.
	KindNotEntitled Kind = "not_entitled"
	// KindStateMismatch: too many requests reached the callback without
	// this sign-in's state.
	KindStateMismatch Kind = "state_mismatch"
	// KindTimeout: no callback within the sign-in's timeout.
	KindTimeout Kind = "timeout"
	// KindCancelled: the sign-in (or the call) was cancelled; "closed"
	// after Close. Kept.
	KindCancelled Kind = "cancelled"
	// KindIDToken: the ID token cannot be read or lacks what the requests
	// need (Code: malformed, no_account_id, bad_account_id). It is decoded,
	// not verified, as the Codex CLI does (UPSTREAM.md).
	KindIDToken Kind = "id_token"
	// KindStorage: the credential store failed. CodeRotatedUnsaved: a
	// rotated refresh token could not be saved (kept in memory, the old
	// access token used until it ends; sign in again if saving never
	// succeeds). CodeStoreUnreadable: the stored credential could not be
	// read again after the server rejected the refresh token; nothing was
	// cleared. Otherwise (load_failed, save_failed, clear_failed,
	// encode_failed) the store's operation failed: whatever was stored
	// before is still there.
	KindStorage Kind = "storage"
	// KindProtocol: an answer this package does not understand, a refused
	// host or redirect, a malformed callback, an answer without a usable
	// access token (no_access_token, token_type, bad_access_token). Kept.
	KindProtocol Kind = "protocol"
	// KindNotSignedIn: there is no credential (signed out).
	KindNotSignedIn Kind = "not_signed_in"
	// KindLoginRunning: a sign-in is already in progress. Kept.
	KindLoginRunning Kind = "login_running"
	// KindPortUnavailable: neither registered loopback port (PrimaryPort,
	// FallbackPort) could be opened. Kept.
	KindPortUnavailable Kind = "port_unavailable"
)

// reauthCodes are the refresh failures after which the credential is
// cleared and the user signs in again (UPSTREAM.md: the Codex CLI's three
// refresh_token_* codes, and invalid_grant). A 401 without one of them is
// the same ("unauthorized").
var reauthCodes = []string{
	"refresh_token_expired",
	"refresh_token_reused",
	"refresh_token_invalidated",
	"invalid_grant",
}

// Codes the caller may need to tell apart.
const (
	// CodeRotatedUnsaved (KindStorage): a rotated refresh token could not
	// be saved.
	CodeRotatedUnsaved = "rotated_credential_unsaved"
	// CodeStoreUnreadable (KindStorage): the server rejected the refresh
	// token and the store could not be read again to tell whether another
	// client saved a newer one; nothing was cleared.
	CodeStoreUnreadable = "store_unreadable"
	// CodeCredentialInvalid (KindReauth): the store holds something this
	// version cannot use (left as it is).
	CodeCredentialInvalid = "credential_invalid"
	// CodeNotEntitled (KindNotEntitled): the workspace has Codex turned off
	// for the account.
	CodeNotEntitled = "missing_codex_entitlement"
	// CodeFedRAMP (KindNotEntitled): a FedRAMP account (another host).
	CodeFedRAMP = "fedramp_account"
	// CodeClosed (KindCancelled): the client was closed.
	CodeClosed = "closed"
)

// Error is every error the package returns (except programming errors in
// New). Its text is fixed per case plus a safe code and status; secrets
// never go into it.
type Error struct {
	Kind   Kind
	Code   string // an OAuth error code or a reason; letters, digits, _ - . only
	Status int    // HTTP status of the answer, 0 when there was none
	msg    string
	detail string // already scrubbed
	err    error
}

// Error is the fixed text: "codexauth: <msg> (<code>) [HTTP n]: <detail>".
func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("codexauth: ")
	if e.msg != "" {
		b.WriteString(e.msg)
	} else {
		b.WriteString(string(e.Kind))
	}
	if e.Code != "" {
		b.WriteString(" (" + e.Code + ")")
	}
	if e.Status != 0 {
		fmt.Fprintf(&b, " [HTTP %d]", e.Status)
	}
	if e.detail != "" {
		b.WriteString(": " + e.detail)
	}
	return b.String()
}

// Unwrap is the cause: an oauthkit sentinel, a context error, or a
// scrubbedErr standing for a store's or the transport's error.
func (e *Error) Unwrap() error { return e.err }

// GoString is Error (also for %#v, which would otherwise print the fields).
func (e *Error) GoString() string { return e.Error() }

// Is matches the Kind sentinels (ErrReauth, …): same Kind, and same Code
// when the target has one.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok || t.msg != "" || t.err != nil {
		return false
	}
	return t.Kind == e.Kind && (t.Code == "" || t.Code == e.Code)
}

// LogValue is the kind, the code and the status.
func (e *Error) LogValue() slog.Value {
	attrs := []slog.Attr{slog.String("kind", string(e.Kind))}
	if e.Code != "" {
		attrs = append(attrs, slog.String("code", e.Code))
	}
	if e.Status != 0 {
		attrs = append(attrs, slog.Int("status", e.Status))
	}
	return slog.GroupValue(attrs...)
}

// scrubbedErr stands in the Unwrap chain for an error from outside the
// package (a store, the transport) whose text could quote a secret: its
// text is the scrubbed one, errors.Is still matches the original chain
// (db's "not found" / "key unreadable", context.DeadlineExceeded, …), and
// errors.As cannot reach the original.
type scrubbedErr struct {
	text  string
	cause error
}

func (s *scrubbedErr) Error() string { return s.text }

// GoString is Error (also for %#v).
func (s *scrubbedErr) GoString() string { return s.text }

// Is matches the original chain's sentinels.
func (s *scrubbedErr) Is(target error) bool { return errors.Is(s.cause, target) }

// Sentinels for errors.Is.
var (
	ErrReauth          = &Error{Kind: KindReauth}
	ErrConfig          = &Error{Kind: KindConfig}
	ErrTemporary       = &Error{Kind: KindTemporary}
	ErrDenied          = &Error{Kind: KindDenied}
	ErrNotEntitled     = &Error{Kind: KindNotEntitled}
	ErrStateMismatch   = &Error{Kind: KindStateMismatch}
	ErrTimeout         = &Error{Kind: KindTimeout}
	ErrCancelled       = &Error{Kind: KindCancelled}
	ErrIDToken         = &Error{Kind: KindIDToken}
	ErrStorage         = &Error{Kind: KindStorage}
	ErrProtocol        = &Error{Kind: KindProtocol}
	ErrNotSignedIn     = &Error{Kind: KindNotSignedIn}
	ErrLoginRunning    = &Error{Kind: KindLoginRunning}
	ErrPortUnavailable = &Error{Kind: KindPortUnavailable}
)

// ErrLoginChanged cancels a request tied to an earlier sign-in. The
// current sign-in, if any, remains usable for newly authorised requests.
var ErrLoginChanged = &Error{Kind: KindCancelled, Code: "login_changed"}

// KindOf is err's Kind ("" for nil or an error of another package).
func KindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return ""
}

// CodeOf is err's Code ("" when none).
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// Retryable reports whether trying again later may succeed (KindTemporary).
func Retryable(err error) bool { return KindOf(err) == KindTemporary }

func newErr(kind Kind, code, msg string) *Error {
	return &Error{Kind: kind, Code: safeCode(code), msg: msg}
}

// errClosed is what the operations of a closed client return.
func errClosed() *Error {
	return &Error{Kind: KindCancelled, Code: CodeClosed, msg: "the client is closed"}
}

// classify turns any error into an *Error (an *Error stays as it is).
func classify(err error) error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	wrap := func(kind Kind, code, msg string) *Error {
		return &Error{Kind: kind, Code: code, msg: msg, err: err}
	}
	switch {
	case errors.Is(err, oauthkit.ErrStateMismatch):
		return wrap(KindStateMismatch, "", "the sign-in callback's state did not match")
	case errors.Is(err, oauthkit.ErrMalformedCallback):
		return wrap(KindProtocol, "malformed_callback", "the sign-in callback was not a valid authorization response")
	case errors.Is(err, oauthkit.ErrTimeout):
		return wrap(KindTimeout, "", "the sign-in timed out")
	case errors.Is(err, oauthkit.ErrCancelled), errors.Is(err, oauthkit.ErrClosed), errors.Is(err, context.Canceled):
		return wrap(KindCancelled, "", "cancelled")
	case errors.Is(err, oauthkit.ErrLoginRunning):
		return wrap(KindLoginRunning, "", "a sign-in is already running")
	case errors.Is(err, oauthkit.ErrPortUnavailable):
		return wrap(KindPortUnavailable, "", "neither registered loopback port for the sign-in could be opened")
	case errors.Is(err, context.DeadlineExceeded):
		return wrap(KindTemporary, "timeout", "the authorization server did not answer in time")
	}
	// Of unknown origin: its text is not kept (it could quote anything).
	return &Error{Kind: KindProtocol, Code: "unexpected", msg: "unexpected failure", err: &scrubbedErr{text: "unexpected failure", cause: err}}
}

// safeCode keeps a short identifier-like string (an OAuth error name);
// anything else becomes "unrecognized".
func safeCode(s string) string {
	if s == "" {
		return ""
	}
	if len(s) > 64 {
		return "unrecognized"
	}
	for _, r := range s {
		if !(r == '_' || r == '-' || r == '.' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return "unrecognized"
		}
	}
	return s
}

// ---- scrubbing ----

// redactor replaces the secrets the client has seen with "[redacted]" in
// texts that come from elsewhere (a store's error, a transport error).
type redactor struct {
	mu   sync.Mutex
	vals []string
}

const maxRedacted = 64

func (r *redactor) add(vs ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range vs {
		if len(v) < 4 {
			continue
		}
		dup := false
		for _, have := range r.vals {
			if have == v {
				dup = true
				break
			}
		}
		if !dup {
			r.vals = append(r.vals, v)
		}
	}
	if n := len(r.vals); n > maxRedacted {
		r.vals = append([]string(nil), r.vals[n-maxRedacted:]...)
	}
}

func (r *redactor) scrub(s string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range r.vals {
		s = strings.ReplaceAll(s, v, "[redacted]")
	}
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return strings.ToValidUTF8(s, "?")
}
