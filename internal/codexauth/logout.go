// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexauth

import (
	"context"
	"log/slog"
	"net/http"
)

// LogoutResult is the outcome of Logout once the local credential is gone.
type LogoutResult struct {
	// HadCredential: there was a credential to sign out of. Also true when
	// one is stored but could not be read or used (the store failed, no key
	// opens it, this version cannot parse it): it was cleared without a
	// revocation, Revoked is false and RevokeErr says why.
	HadCredential bool
	// Revoked: the authorization server confirmed the revocation (a 2xx).
	// False with HadCredential: cleared here, but the server did not
	// confirm; RevokeErr says why.
	Revoked   bool
	RevokeErr error
}

// LogValue is the outcome without detail.
func (r LogoutResult) LogValue() slog.Value {
	return slog.GroupValue(slog.Bool("had_credential", r.HadCredential), slog.Bool("revoked", r.Revoked))
}

// Logout signs out: a sign-in in progress is cancelled first (and waited
// for, so a code exchange cannot sign the user in again afterwards),
// access tokens stop being handed out at once, the refresh token is
// revoked (network failures, 5xx and 429 retried, revokeAttempts in all),
// and the local credential is cleared whatever the revocation's outcome. A
// stored credential that cannot be read or used is cleared without a
// revocation (HadCredential, RevokeErr). The error is non-nil only when
// the local credential could not be cleared (KindStorage; in memory the
// client is signed out either way), when ctx ended before the store could
// be read (KindCancelled, or KindTemporary / "timeout" for a deadline:
// nothing sent or cleared; a sign-in in progress is still cancelled, and
// never commits), and after Close (KindCancelled / "closed": nothing sent
// or cleared).
func (c *Client) Logout(ctx context.Context) (LogoutResult, error) {
	if c.closed.Load() {
		return LogoutResult{}, errClosed()
	}
	if c.machine.Active() {
		// Before opMu: the exchange takes it to commit. The wait honours
		// ctx; the sign-out goes on either way.
		c.machine.Cancel(0)
		wctx, cancel := context.WithTimeout(ctx, logoutCancelWait)
		_, _ = c.machine.Wait(wctx)
		cancel()
	}
	c.opMu.Lock()
	defer c.opMu.Unlock()
	return c.logoutLocked(ctx)
}

// LogoutIfLogin checks the lifetime under the same lock as sign-in commit.
// Cancel(0) signals the pending exchange synchronously. It will check its
// cancelled context under opMu before it can commit, so no wait is needed here.
func (c *Client) LogoutIfLogin(ctx context.Context, expected <-chan struct{}) (LogoutResult, error) {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	c.mu.Lock()
	matches := expected != nil && c.holdsLoginLocked(expected) && !c.closed.Load()
	c.mu.Unlock()
	if !matches {
		return LogoutResult{}, ErrLoginChanged
	}
	if c.machine.Active() {
		c.machine.Cancel(0)
	}
	return c.logoutLocked(ctx)
}

// logoutLocked is the existing sign-out operation. Both callers hold opMu.
func (c *Client) logoutLocked(ctx context.Context) (LogoutResult, error) {
	if c.closed.Load() {
		return LogoutResult{}, errClosed() // Close began: no request, nothing cleared
	}
	cred, lerr := c.ensureLoaded(ctx)
	if lerr != nil && KindOf(lerr) != KindNotSignedIn && ctx.Err() != nil {
		// The store was not read because the caller gave up: what it holds
		// is unknown, so nothing is cleared or revoked (review R112 S1).
		return LogoutResult{}, classify(ctx.Err())
	}
	c.mu.Lock()
	c.endLoginLocked()
	c.access = "" // stop handing out tokens
	var pending *secret
	if c.pending != nil {
		pending = c.pending.cred
	}
	c.mu.Unlock()
	if pending != nil {
		cred = pending // the live refresh token is the rotated one
	}
	var res LogoutResult
	if cred != nil {
		res.HadCredential = true
		if err := c.revoke(ctx, cred.RefreshToken); err != nil {
			res.RevokeErr = err
			c.log.Warn("codexauth: the revocation was not confirmed; the local credential is cleared anyway", "err", err)
		} else {
			res.Revoked = true
		}
	} else if k := KindOf(lerr); k == KindStorage || k == KindReauth && CodeOf(lerr) == CodeCredentialInvalid {
		// Something is stored that cannot be read or used: its refresh token
		// (if any) is unknown, so nothing is revoked; reported as such.
		res.HadCredential, res.RevokeErr = true, lerr
		c.log.Warn("codexauth: the stored credential could not be read; clearing it without revocation", "err", lerr)
	}
	cerr := c.cfg.Credentials.Clear(context.WithoutCancel(ctx))
	c.mu.Lock()
	c.resetLocked()
	if cerr == nil {
		c.cfg.LoginHealth.requiresLogin.Store(false)
	}
	c.loaded = true // signed out in memory, even when clearing failed
	c.mu.Unlock()
	c.changed()
	if cerr != nil {
		return res, c.storageErr("clear_failed", "the local credential could not be cleared", cerr)
	}
	c.log.Info("codexauth: signed out", "result", res)
	return res, nil
}

// revoke revokes refreshToken, retrying what may succeed later.
func (c *Client) revoke(ctx context.Context, refreshToken string) error {
	var last error
	for attempt := 1; attempt <= revokeAttempts; attempt++ {
		if attempt > 1 {
			if err := c.sleep(ctx, backoff(attempt-1)); err != nil {
				return classify(err)
			}
			if c.closed.Load() {
				return errClosed() // no further attempt once Close began
			}
		}
		err := c.revokeOnce(ctx, refreshToken)
		if err == nil || KindOf(err) != KindTemporary {
			return err
		}
		last = err
	}
	return last
}

// revokeBody is the revocation request (JSON), as the Codex CLI sends it
// for a refresh token.
type revokeBody struct {
	Token         string `json:"token"`
	TokenTypeHint string `json:"token_type_hint"`
	ClientID      string `json:"client_id"`
}

// revokeOnce sends one revocation request to Endpoints.Revoke. A 2xx is
// success.
func (c *Client) revokeOnce(ctx context.Context, refreshToken string) error {
	a, err := c.postJSON(ctx, c.ends.Revoke, revokeBody{Token: refreshToken, TokenTypeHint: "refresh_token", ClientID: ClientID}, revokeTimeout, false)
	if err != nil {
		return err
	}
	if a.status >= 200 && a.status < 300 {
		return nil
	}
	code := oauthError(a.body)
	switch {
	case a.status >= 500 || a.status == http.StatusTooManyRequests:
		return &Error{Kind: KindTemporary, Code: firstNonEmpty(code, "server_error"), Status: a.status, msg: "the revocation endpoint is unavailable"}
	case code == "invalid_client" || code == "unauthorized_client":
		return &Error{Kind: KindConfig, Code: code, Status: a.status, msg: "the revocation endpoint refused the client"}
	}
	return &Error{Kind: KindProtocol, Code: firstNonEmpty(code, "unexpected_status"), Status: a.status, msg: "the revocation endpoint refused the request"}
}
