// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexauth

import (
	"context"
	"strings"
	"time"

	"lectureflow/internal/oauthkit"
)

// verifierBytes is the entropy of the PKCE verifier: 64 random bytes (86
// base64url characters), as the Codex CLI makes it.
const verifierBytes = 64

// onboardingStateSuffix is what the authorization server may append to the
// state it sends back (UPSTREAM.md: the Codex CLI strips exactly this
// before comparing). A callback whose state is the sign-in's followed by
// exactly this is accepted; nothing else is.
const onboardingStateSuffix = ".onboarding_entrypoint=life_sciences"

// StartLogin begins a sign-in: the returned status (waiting) carries the
// authorization URL the page opens when the user clicks. The outcome
// arrives through Config.OnLoginChange, LoginStatus and WaitLogin. The
// redirect URI is http://127.0.0.1:1455/auth/callback, or 1457 when 1455
// is taken. Errors: KindLoginRunning, KindPortUnavailable (both ports are
// taken; the status is then failed too), KindCancelled (after Close).
func (c *Client) StartLogin(ctx context.Context, o LoginOptions) (LoginStatus, error) {
	if c.closed.Load() {
		return c.LoginStatus(), errClosed()
	}
	if err := ctx.Err(); err != nil {
		return c.LoginStatus(), classify(err)
	}
	if c.machine.Active() {
		return c.LoginStatus(), newErr(KindLoginRunning, "", "a sign-in is already running")
	}
	verifier, err := oauthkit.RandomToken(verifierBytes)
	if err != nil {
		return c.LoginStatus(), classify(err)
	}
	challenge := oauthkit.ChallengeS256(verifier)
	state, err := oauthkit.NewState()
	if err != nil {
		return c.LoginStatus(), classify(err)
	}
	flow := oauthkit.Flow{
		Listen: oauthkit.ListenConfig{
			Ports: c.ports, Path: CallbackPath, State: state, StateSuffixes: []string{onboardingStateSuffix},
			Timeout: c.cfg.LoginTimeout, Page: o.Page, Logger: c.log,
		},
		AuthURL: func(redirectURI string) (string, error) {
			return c.authorizeURL(redirectURI, state, challenge), nil
		},
		Exchange: func(ctx context.Context, redirectURI string, cb *oauthkit.Callback) error {
			return c.exchange(ctx, verifier, redirectURI, cb)
		},
	}
	st, err := c.machine.Start(flow)
	if err == nil {
		c.log.Info("codexauth: sign-in started")
	}
	return wrapStatus(st), classify(err)
}

// LoginStatus is the sign-in's current status.
func (c *Client) LoginStatus() LoginStatus { return wrapStatus(c.machine.Status()) }

// CancelLogin cancels the sign-in in progress and waits up to wait for it
// to end.
func (c *Client) CancelLogin(wait time.Duration) LoginStatus {
	return wrapStatus(c.machine.Cancel(wait))
}

// WaitLogin blocks until no sign-in is in progress (or ctx ends).
func (c *Client) WaitLogin(ctx context.Context) (LoginStatus, error) {
	st, err := c.machine.Wait(ctx)
	return wrapStatus(st), classify(err)
}

// authorizeURL is the authorization request: the Codex CLI's parameters in
// its order (UPSTREAM.md), with LectureFlow's own originator. No workspace
// restriction is sent.
func (c *Client) authorizeURL(redirectURI, state, challenge string) string {
	q := encodeForm([]formPair{
		{"response_type", "code"},
		{"client_id", ClientID},
		{"redirect_uri", redirectURI},
		{"code_challenge", challenge},
		{"code_challenge_method", oauthkit.MethodS256},
		{"state", state},
		{"scope", Scope},
		{"id_token_add_organizations", "true"},
		{"codex_cli_simplified_flow", "true"},
		{"originator", Originator},
	})
	sep := "?"
	if strings.Contains(c.ends.Authorize, "?") {
		sep = "&"
	}
	return c.ends.Authorize + sep + q
}

// exchange redeems the callback: the error response, the code exchange
// (form, sent once and never again), the ID token's claims, the commit.
func (c *Client) exchange(ctx context.Context, verifier, redirectURI string, cb *oauthkit.Callback) error {
	if cb.Error != "" {
		code := strings.ToLower(safeCode(cb.Error))
		switch {
		case code == "access_denied" && strings.Contains(cb.ErrorDescription, CodeNotEntitled):
			c.log.Info("codexauth: the workspace has Codex turned off for this account")
			return &Error{Kind: KindNotEntitled, Code: CodeNotEntitled, msg: "Codex is not enabled for the account's workspace"}
		case code == "access_denied":
			c.log.Info("codexauth: the user declined the sign-in")
			return &Error{Kind: KindDenied, Code: code, msg: "the authorization was declined"}
		case code == "invalid_client" || code == "unauthorized_client":
			return &Error{Kind: KindConfig, Code: code, msg: "the authorization server refused the client"}
		}
		return &Error{Kind: KindProtocol, Code: code, msg: "the authorization server returned an error"}
	}
	c.red.add(cb.Code, verifier)

	sent := c.now()
	a, err := c.postForm(ctx, c.ends.Token, []formPair{
		{"grant_type", "authorization_code"},
		{"client_id", ClientID},
		{"code", cb.Code},
		{"redirect_uri", redirectURI},
		{"code_verifier", verifier},
	}, exchangeTimeout)
	if err != nil {
		return err
	}
	tr, err := tokenAnswer(a, false)
	if err != nil { // not 200, or not JSON: no refresh token was obtained
		c.log.Warn("codexauth: the code exchange failed", "err", err)
		return err
	}
	// From here on a refresh token may be alive on the server: it is either
	// saved or handed to discardUnused, never just dropped.
	c.red.add(tr.AccessToken, tr.RefreshToken, tr.IDToken)
	if tr.RefreshToken == "" {
		return &Error{Kind: KindProtocol, Code: "incomplete_tokens", msg: "the token endpoint's answer lacks the refresh token"}
	}
	if tr.IDToken == "" {
		c.discardUnused(ctx, tr.RefreshToken, nil)
		return &Error{Kind: KindProtocol, Code: "incomplete_tokens", msg: "the token endpoint's answer lacks the ID token"}
	}
	info, err := parseIDToken(tr.IDToken)
	if err != nil {
		c.log.Warn("codexauth: the ID token cannot be used", "err", err)
		c.discardUnused(ctx, tr.RefreshToken, nil)
		return err
	}
	c.red.add(info.AccountID, info.UserID, info.Label)
	if info.FedRAMP {
		c.log.Warn("codexauth: the account is a FedRAMP account, whose requests go to another host")
		c.discardUnused(ctx, tr.RefreshToken, info)
		return &Error{Kind: KindNotEntitled, Code: CodeFedRAMP, msg: "the account belongs to the FedRAMP environment, which this track does not reach"}
	}
	// The credential is kept even when the access token or its lifetime is
	// unusable: the first AccessToken then refreshes.
	accessErr := tr.accessProblem()
	lifetime, lifeOK := tr.lifetime(sent)
	var protoWarn error
	if !lifeOK {
		lifetime = fallbackLifetime
		if accessErr == nil {
			protoWarn = &Error{Kind: KindProtocol, Code: "no_expires_in", msg: "the token answer gives no usable lifetime; one hour is assumed"}
			c.log.Warn("codexauth: the code exchange answer gives no usable lifetime; one hour is assumed", "err", protoWarn)
		}
	}
	cred := &secret{
		Version: secretVersion, RefreshToken: tr.RefreshToken, ClientID: ClientID, AccountID: info.AccountID, UserID: info.UserID,
		Plan: info.Plan, AccountLabel: info.Label, SignedInAt: sent, IssuedAt: sent,
	}
	win := newWindow(sent, lifetime)

	c.opMu.Lock()
	if c.closed.Load() {
		// Close began: no commit, no store access, no request (the new
		// refresh token is not revoked either; see Close).
		c.opMu.Unlock()
		return errClosed()
	}
	if err := ctx.Err(); err != nil {
		// Cancelled meanwhile (a sign-out): never commit afterwards.
		c.opMu.Unlock()
		c.discardUnused(ctx, tr.RefreshToken, info)
		return classify(err)
	}
	prev, prevKnown := c.liveCredential(ctx)
	if err := c.save(ctx, cred); err != nil {
		c.opMu.Unlock()
		c.log.Warn("codexauth: the new credential could not be saved", "err", err)
		c.discardUnused(ctx, tr.RefreshToken, info)
		return err
	}
	c.mu.Lock()
	c.resetLocked()
	c.cfg.LoginHealth.requiresLogin.Store(false) // explicit successful sign-in
	c.setCredLocked(cred)
	if accessErr == nil {
		c.access, c.win = tr.AccessToken, win
	}
	c.warnProto = protoWarn
	c.mu.Unlock()
	c.opMu.Unlock()
	c.log.Info("codexauth: signed in")
	if accessErr != nil {
		c.log.Warn("codexauth: the code exchange answer has no usable access token; it is refreshed on first use", "err", accessErr)
	}
	c.changed()
	if prevKnown && prev != nil && !prev.sameAccount(cred.AccountID, cred.UserID) {
		// Another account replaced the previous one: its refresh token is no
		// longer kept anywhere, so it is revoked (best effort).
		c.revokeBestEffort(ctx, prev.RefreshToken, "the previous account's refresh token")
	}
	return nil
}

// discardUnused handles a refresh token this sign-in got but does not keep.
// What a revocation ends besides the token itself (other grants of the same
// client and account?) is not known, so it is revoked only when that cannot
// touch the credential in use:
//   - not signed in: revoked (nothing else to lose);
//   - signed in to another account (info known and naming another one):
//     revoked;
//   - signed in to the same account, or the account unknown (no usable ID
//     token; the store unreadable): left alone, the current credential
//     stays.
func (c *Client) discardUnused(ctx context.Context, refreshToken string, info *idInfo) {
	if refreshToken == "" {
		return
	}
	if c.closed.Load() {
		c.log.Info("codexauth: the unused refresh token is not revoked: the client is closed")
		return
	}
	cur, known := c.liveCredential(ctx)
	switch {
	case !known:
		c.log.Info("codexauth: the unused refresh token is not revoked: the current credential could not be read")
		return
	case cur == nil:
	case info == nil || cur.sameAccount(info.AccountID, info.UserID):
		c.log.Info("codexauth: the unused refresh token is not revoked: already signed in to this or an unknown account")
		return
	}
	c.revokeBestEffort(ctx, refreshToken, "the unused refresh token")
}

// revokeBestEffort sends one revocation (revokeTimeout at most) and only
// logs a failure.
func (c *Client) revokeBestEffort(ctx context.Context, refreshToken, what string) {
	if c.closed.Load() {
		c.log.Info("codexauth: " + what + " is not revoked: the client is closed")
		return
	}
	if err := c.revokeOnce(context.WithoutCancel(ctx), refreshToken); err != nil {
		c.log.Warn("codexauth: revoking "+what+" failed", "err", err)
		return
	}
	c.log.Info("codexauth: " + what + " was revoked")
}
