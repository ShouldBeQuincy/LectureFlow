// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package subauth

// The two login clients behind one shape: chatgptauth.Client (the official
// track) and codexauth.Client (the experimental one). The Manager's
// one-client-per-provider, retirement and single sign-in rules are the
// same for both; nothing passes from one track to the other.

import (
	"context"
	"errors"
	"time"

	"lectureflow/internal/chatgptauth"
	"lectureflow/internal/codexauth"
	"lectureflow/internal/oauthkit"
)

// backend is a provider's login client.
type backend interface {
	StartLogin(ctx context.Context, page oauthkit.PageText) (oauthkit.LoginStatus, error)
	LoginStatus() oauthkit.LoginStatus
	CancelLogin(wait time.Duration) oauthkit.LoginStatus
	AccessToken(ctx context.Context) (string, error)
	Invalidate(ctx context.Context, rejected string) (string, error)
	Account(ctx context.Context) (backendAccount, error)
	Logout(ctx context.Context) (backendLogout, error)
	LogoutIfLogin(ctx context.Context, expected <-chan struct{}) (backendLogout, error)
	DropCache()
	Close()
}

// backendAccount is the account as either client tells it.
type backendAccount struct {
	login     <-chan struct{}
	SignedIn  bool
	Label     string
	Since     time.Time
	PlanUsage bool   // official track: the plan scope was granted
	Plan      string // experimental track: the ID token's plan type
	Warning   error
	Reauth    error
}

// backendLogout is a sign-out's outcome as either client tells it.
type backendLogout struct {
	HadCredential, Revoked bool
	RevokeErr              error
}

// siwcBackend is the official track's client.
type siwcBackend struct{ c *chatgptauth.Client }

func (b siwcBackend) StartLogin(ctx context.Context, page oauthkit.PageText) (oauthkit.LoginStatus, error) {
	return b.c.StartLogin(ctx, chatgptauth.LoginOptions{Page: page})
}
func (b siwcBackend) LoginStatus() oauthkit.LoginStatus { return b.c.LoginStatus() }
func (b siwcBackend) CancelLogin(wait time.Duration) oauthkit.LoginStatus {
	return b.c.CancelLogin(wait)
}
func (b siwcBackend) AccessToken(ctx context.Context) (string, error) { return b.c.AccessToken(ctx) }
func (b siwcBackend) Invalidate(ctx context.Context, rejected string) (string, error) {
	return b.c.Invalidate(ctx, rejected)
}
func (b siwcBackend) Account(ctx context.Context) (backendAccount, error) {
	a, err := b.c.Account(ctx)
	return backendAccount{login: a.Login, SignedIn: a.SignedIn, Label: a.Label, Since: a.Since, PlanUsage: a.PlanUsage, Warning: a.Warning, Reauth: a.Reauth}, err
}
func (b siwcBackend) Logout(ctx context.Context) (backendLogout, error) {
	r, err := b.c.Logout(ctx)
	return backendLogout{HadCredential: r.HadCredential, Revoked: r.Revoked, RevokeErr: r.RevokeErr}, err
}
func (b siwcBackend) LogoutIfLogin(ctx context.Context, expected <-chan struct{}) (backendLogout, error) {
	r, err := b.c.LogoutIfLogin(ctx, expected)
	return backendLogout{HadCredential: r.HadCredential, Revoked: r.Revoked, RevokeErr: r.RevokeErr}, err
}
func (b siwcBackend) DropCache() { b.c.DropCache() }
func (b siwcBackend) Close()     { b.c.Close() }

// codexBackend is the experimental track's client.
type codexBackend struct{ c *codexauth.Client }

func (b codexBackend) StartLogin(ctx context.Context, page oauthkit.PageText) (oauthkit.LoginStatus, error) {
	return b.c.StartLogin(ctx, codexauth.LoginOptions{Page: page})
}
func (b codexBackend) LoginStatus() oauthkit.LoginStatus { return b.c.LoginStatus() }
func (b codexBackend) CancelLogin(wait time.Duration) oauthkit.LoginStatus {
	return b.c.CancelLogin(wait)
}
func (b codexBackend) AccessToken(ctx context.Context) (string, error) { return b.c.AccessToken(ctx) }
func (b codexBackend) Invalidate(ctx context.Context, rejected string) (string, error) {
	return b.c.Invalidate(ctx, rejected)
}
func (b codexBackend) Account(ctx context.Context) (backendAccount, error) {
	a, err := b.c.Account(ctx)
	return backendAccount{login: a.Login, SignedIn: a.SignedIn, Label: a.Label, Since: a.Since, Plan: a.Plan, Warning: a.Warning, Reauth: a.Reauth}, err
}
func (b codexBackend) Logout(ctx context.Context) (backendLogout, error) {
	r, err := b.c.Logout(ctx)
	return backendLogout{HadCredential: r.HadCredential, Revoked: r.Revoked, RevokeErr: r.RevokeErr}, err
}
func (b codexBackend) LogoutIfLogin(ctx context.Context, expected <-chan struct{}) (backendLogout, error) {
	r, err := b.c.LogoutIfLogin(ctx, expected)
	return backendLogout{HadCredential: r.HadCredential, Revoked: r.Revoked, RevokeErr: r.RevokeErr}, err
}
func (b codexBackend) DropCache() { b.c.DropCache() }
func (b codexBackend) Close()     { b.c.Close() }

// causeOf is the kind (as a string: both packages use the same names), the
// code and the status of the login client's error inside err, and whether
// it came from the experimental track; ok is false when err holds neither
// package's error.
func causeOf(err error) (kind, code string, status int, codex, ok bool) {
	var ce *chatgptauth.Error
	if errors.As(err, &ce) {
		return string(ce.Kind), ce.Code, ce.Status, false, true
	}
	var xe *codexauth.Error
	if errors.As(err, &xe) {
		return string(xe.Kind), xe.Code, xe.Status, true, true
	}
	return "", "", 0, false, false
}

// causeCode is the login client's code inside err ("" when none).
func causeCode(err error) string {
	_, code, _, _, _ := causeOf(err)
	return code
}
