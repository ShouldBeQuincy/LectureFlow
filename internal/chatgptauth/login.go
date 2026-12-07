// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package chatgptauth

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"time"

	"lectureflow/internal/oauthkit"
)

// StartLogin begins a sign-in: the returned status (waiting) carries the
// authorization URL the page opens when the user clicks. The outcome
// arrives through Config.OnLoginChange, LoginStatus and WaitLogin.
// Errors: KindLoginRunning, KindStorage (the host id could not be saved),
// KindPortUnavailable (the status is then failed too), KindCancelled
// (after Close).
func (c *Client) StartLogin(ctx context.Context, o LoginOptions) (LoginStatus, error) {
	if c.closed.Load() {
		return c.LoginStatus(), errClosed() // nothing is read or saved after Close
	}
	if c.machine.Active() {
		return c.LoginStatus(), newErr(KindLoginRunning, "", "a sign-in is already running")
	}
	hostID, err := c.ensureHostID(ctx)
	if err != nil {
		return c.LoginStatus(), err
	}
	clientID := c.registeredClientID(ctx)
	pk, err := oauthkit.NewPKCE()
	if err != nil {
		return c.LoginStatus(), classify(err)
	}
	state, err := oauthkit.NewState()
	if err != nil {
		return c.LoginStatus(), classify(err)
	}
	nonce, err := oauthkit.NewNonce()
	if err != nil {
		return c.LoginStatus(), classify(err)
	}
	at := attempt{clientID: clientID, nonce: nonce, verifier: pk.Verifier}
	flow := oauthkit.Flow{
		Listen: oauthkit.ListenConfig{
			Ports: c.cfg.CallbackPorts, Path: CallbackPath, State: state, Timeout: c.cfg.LoginTimeout, Page: o.Page,
		},
		AuthURL: func(redirectURI string) (string, error) {
			return c.authorizeURL(redirectURI, clientID, hostID, state, nonce, pk.Challenge, o.ForceConsent), nil
		},
		Exchange: func(ctx context.Context, redirectURI string, cb *oauthkit.Callback) error {
			return c.exchange(ctx, at, redirectURI, cb)
		},
	}
	st, err := c.machine.Start(flow)
	if err == nil {
		c.log.Info("chatgptauth: sign-in started", "first_registration", clientID == "")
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

// attempt is what one sign-in keeps in memory between the authorization
// URL and the callback.
type attempt struct {
	clientID string // the registered client id sent, "" = dynamic_agent_client
	nonce    string
	verifier string
}

// authorizeURL is the authorization request (UPSTREAM.md, sign-in).
func (c *Client) authorizeURL(redirectURI, clientID, hostID, state, nonce, challenge string, consent bool) string {
	q := url.Values{
		"response_type":         {"code"},
		"redirect_uri":          {redirectURI},
		"scope":                 {Scope},
		"resource":              {Resource},
		"state":                 {state},
		"nonce":                 {nonce},
		"code_challenge":        {challenge},
		"code_challenge_method": {oauthkit.MethodS256},
		"ext_agent_host_id":     {hostID},
	}
	if clientID == "" {
		q.Set("client_id", DynamicClientID)
		q.Set("agent_name_hint", c.appName)
	} else {
		q.Set("client_id", clientID)
	}
	if consent {
		q.Set("prompt", "consent")
	}
	sep := "?"
	if strings.Contains(c.ends.Authorize, "?") {
		sep = "&"
	}
	return c.ends.Authorize + sep + q.Encode()
}

// ensureHostID returns the installation's host id, making and saving one
// the first time (a stored value that is not urn:uuid:<UUIDv4> is
// replaced).
func (c *Client) ensureHostID(ctx context.Context) (string, error) {
	c.hostMu.Lock()
	defer c.hostMu.Unlock()
	if c.hostID != "" {
		return c.hostID, nil
	}
	id, err := c.cfg.HostID.Load(ctx)
	if err != nil {
		return "", c.storageErr("host_id_load_failed", "the installation id could not be read", err)
	}
	if validHostID(id) {
		c.hostID = id
		return id, nil
	}
	if id != "" {
		c.log.Warn("chatgptauth: the stored installation id is not a urn:uuid; a new one is made")
	}
	id, err = newHostID()
	if err != nil {
		return "", classify(err)
	}
	if err := c.cfg.HostID.Save(ctx, id); err != nil {
		return "", c.storageErr("host_id_save_failed", "the installation id could not be saved", err)
	}
	c.hostID = id
	return id, nil
}

// registeredClientID is the issued client id of earlier sign-ins ("" =
// none: register with dynamic_agent_client). A store failure or an
// unusable value only means registering again.
func (c *Client) registeredClientID(ctx context.Context) string {
	id, err := c.cfg.ClientID.Load(ctx)
	if err != nil {
		c.log.Warn("chatgptauth: the registered client could not be read; registering again", "err", c.storageErr("client_id_load_failed", "load failed", err))
		return ""
	}
	if id != "" && !validClientID(id) {
		c.log.Warn("chatgptauth: the registered client id is not usable; registering again")
		return ""
	}
	c.red.add(id)
	return id
}

// exchange redeems the callback: the error response, the client id,
// the token request, the ID token, the plan scope, the commit.
func (c *Client) exchange(ctx context.Context, at attempt, redirectURI string, cb *oauthkit.Callback) error {
	if cb.Error != "" {
		code := safeCode(cb.Error)
		switch cb.Error {
		case "access_denied":
			c.log.Info("chatgptauth: the user declined the sign-in")
			return &Error{Kind: KindDenied, Code: code, msg: "the authorization was declined"}
		case "invalid_client", "unauthorized_client":
			return &Error{Kind: KindConfig, Code: code, msg: "the authorization server rejected the client"}
		}
		return &Error{Kind: KindProtocol, Code: code, msg: "the authorization server returned an error"}
	}
	if len(cb.Params["client_id"]) > 1 || len(cb.Params["scope"]) > 1 {
		return &Error{Kind: KindProtocol, Code: "malformed_callback", msg: "the sign-in callback repeats a parameter"}
	}
	clientID := at.clientID
	if issued := cb.Params.Get("client_id"); issued != "" {
		if !validClientID(issued) {
			return &Error{Kind: KindProtocol, Code: "bad_client_id", msg: "the sign-in callback's client id is not usable"}
		}
		c.red.add(issued)
		if issued != clientID {
			// Kept at once: a failure further on must not lead to another
			// registration next time.
			if err := c.cfg.ClientID.Save(context.WithoutCancel(ctx), issued); err != nil {
				c.log.Warn("chatgptauth: the issued client id could not be saved; the next sign-in registers again",
					"err", c.storageErr("client_id_save_failed", "save failed", err))
			}
		}
		clientID = issued
	} else if clientID == "" {
		return &Error{Kind: KindProtocol, Code: "no_client_id", msg: "the sign-in callback did not include the issued client id"}
	}
	c.red.add(cb.Code)

	sent := c.now()
	a, err := c.postForm(ctx, c.ends.Token, url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"code":          {cb.Code},
		"code_verifier": {at.verifier},
		"redirect_uri":  {redirectURI},
		"resource":      {Resource},
	}, maxTokenBody)
	if err != nil {
		return err
	}
	tr, err := tokenAnswer(a, false)
	if err != nil { // not 200, or not JSON: no refresh token was obtained
		c.log.Warn("chatgptauth: the code exchange failed", "err", err)
		return err
	}
	// From here on a refresh token may be alive on the server: it is either
	// saved or handed to discardUnused, never just dropped.
	c.red.add(tr.AccessToken, tr.RefreshToken, tr.IDToken)
	if tr.RefreshToken == "" {
		return &Error{Kind: KindProtocol, Code: "incomplete_tokens", msg: "the token endpoint's answer lacks the refresh token"}
	}
	if tr.IDToken == "" {
		c.discardUnused(ctx, clientID, tr.RefreshToken, "")
		return &Error{Kind: KindProtocol, Code: "incomplete_tokens", msg: "the token endpoint's answer lacks the ID token"}
	}
	claims, err := c.verifyIDToken(ctx, tr.IDToken, clientID, at.nonce)
	if err != nil {
		c.log.Warn("chatgptauth: the ID token was refused", "err", err)
		c.discardUnused(ctx, clientID, tr.RefreshToken, "")
		return err
	}
	label := accountLabel(claims.Email, claims.Name)
	c.red.add(claims.Sub, label, claims.Email)
	scopes := grantedScopes(tr.Scope, cb.Params.Get("scope"))
	if !slices.Contains(scopes, PlanScope) {
		c.log.Warn("chatgptauth: signed in without the plan usage scope")
		c.discardUnused(ctx, clientID, tr.RefreshToken, claims.Sub)
		return &Error{Kind: KindMissingPlanScope, msg: "signed in, but the account did not grant ChatGPT plan usage"}
	}
	// The credential is kept even when the access token or its lifetime is
	// unusable: the first AccessToken then refreshes.
	lifetime, lifeOK := tr.lifetime()
	var protoWarn error
	if !lifeOK {
		lifetime = fallbackLifetime
		protoWarn = &Error{Kind: KindProtocol, Code: "no_expires_in", msg: "the token endpoint's answer has no usable expires_in; the documented 3600 s are assumed"}
		c.log.Warn("chatgptauth: the code exchange answer has no usable expires_in; the documented 3600 s are assumed", "err", protoWarn)
	}
	accessErr := tr.accessProblem()
	cred := &secret{
		Version: secretVersion, RefreshToken: tr.RefreshToken, ClientID: clientID, Subject: claims.Sub,
		AccountLabel: label, Scopes: scopes, SignedInAt: sent, IssuedAt: sent,
	}
	win := newWindow(sent, lifetime, tr, c.now())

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
		c.discardUnused(ctx, clientID, tr.RefreshToken, claims.Sub)
		return classify(err)
	}
	prev, prevKnown := c.liveCredential(ctx)
	if err := c.save(ctx, cred); err != nil {
		c.opMu.Unlock()
		c.log.Warn("chatgptauth: the new credential could not be saved", "err", err)
		c.discardUnused(ctx, clientID, tr.RefreshToken, claims.Sub)
		return err
	}
	c.mu.Lock()
	c.resetLocked()
	c.setCredLocked(cred)
	if accessErr == nil {
		c.access, c.win = tr.AccessToken, win
	}
	c.warnProto = protoWarn
	c.mu.Unlock()
	c.opMu.Unlock()
	c.log.Info("chatgptauth: signed in")
	if accessErr != nil {
		c.log.Warn("chatgptauth: the code exchange answer has no usable access token; it is refreshed on first use", "err", accessErr)
	}
	c.changed()
	if prevKnown && prev != nil && prev.Subject != cred.Subject {
		// Another account replaced the previous one: its refresh token is no
		// longer kept anywhere, so it is revoked (best effort).
		c.revokeBestEffort(ctx, prev.ClientID, prev.RefreshToken, "the previous account's refresh token")
	}
	return nil
}

// grantedScopes is the token answer's scope, else the callback's, else the
// requested one (RFC 6749 §5.1: omitted means as requested); sorted.
func grantedScopes(token *string, callback string) []string {
	var s string
	switch {
	case token != nil:
		s = *token
	case callback != "":
		s = callback
	default:
		s = Scope
	}
	out := strings.Fields(s)
	slices.Sort(out)
	return slices.Compact(out)
}

// discardUnused handles a refresh token this sign-in got but does not keep.
// What a revocation ends besides the token itself (other grants of the same
// client and account?) is not documented, so it is revoked only when that
// cannot touch the credential in use:
//   - not signed in: revoked (nothing else to lose);
//   - signed in to another account (newSub known and different): revoked;
//   - signed in to the same account, or the account unknown (no verified
//     sub; the store unreadable): left alone, the current credential stays.
func (c *Client) discardUnused(ctx context.Context, clientID, refreshToken, newSub string) {
	if refreshToken == "" {
		return
	}
	if c.closed.Load() {
		c.log.Info("chatgptauth: the unused refresh token is not revoked: the client is closed")
		return
	}
	cur, known := c.liveCredential(ctx)
	switch {
	case !known:
		c.log.Info("chatgptauth: the unused refresh token is not revoked: the current credential could not be read")
		return
	case cur == nil:
	case newSub == "" || newSub == cur.Subject:
		c.log.Info("chatgptauth: the unused refresh token is not revoked: already signed in to this or an unknown account")
		return
	}
	c.revokeBestEffort(ctx, clientID, refreshToken, "the unused refresh token")
}

// revokeBestEffort sends one revocation (10 s at most) and only logs a
// failure.
func (c *Client) revokeBestEffort(ctx context.Context, clientID, refreshToken, what string) {
	if c.closed.Load() {
		c.log.Info("chatgptauth: " + what + " is not revoked: the client is closed")
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := c.revokeOnce(ctx, clientID, refreshToken); err != nil {
		c.log.Warn("chatgptauth: revoking "+what+" failed", "err", err)
		return
	}
	c.log.Info("chatgptauth: " + what + " was revoked")
}
