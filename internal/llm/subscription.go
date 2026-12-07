// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"lectureflow/internal/codexauth"
)

// The sign-in side of the subscription wires (OpenAI subscription, step 3;
// task brief W2). The access tokens come from a SubscriptionAuth the application sets (HTTPClient
// SetSubscriptionAuth; the sign-in manager of internal/subauth). A provider's
// api_key is never read for these providers, and no token reaches an error,
// a log line, the call log or the debug log.

// SubscriptionAuth gives the access tokens of the subscription providers'
// sign-ins.
type SubscriptionAuth interface {
	// Token returns the current access token of the provider's sign-in.
	Token(ctx context.Context, providerID string) (string, error)
	// Rejected: the service refused token (HTTP 401, or a code that asks for
	// a new sign-in); it returns a new token, and the caller sends the
	// request once more with it, never more.
	Rejected(ctx context.Context, providerID, token string) (string, error)
}

// needsUser is implemented by the errors of a SubscriptionAuth that only the
// user can resolve (not signed in, signed out, the plan's permission
// missing, the credential store unusable). An error without it, or whose
// NeedsUser is false, is temporary: the request is retried with the usual
// backoff.
type needsUser interface{ NeedsUser() bool }

// authNeedsUser reports whether err asks for the user (needsUser).
func authNeedsUser(err error) bool {
	var nu needsUser
	return errors.Is(err, codexauth.ErrLoginChanged) || errors.Is(err, errSIWCLoginChanged) || errors.As(err, &nu) && nu.NeedsUser()
}

// errNoUsableToken: the sign-in gave an empty or malformed access token. Only
// a new sign-in can change that.
var errNoUsableToken error = noUsableTokenError{}

type noUsableTokenError struct{}

func (noUsableTokenError) Error() string   { return "the sign-in gave no usable access token" }
func (noUsableTokenError) NeedsUser() bool { return true }

// maxTokenLen bounds an access token (a JWT is a few kilobytes).
const maxTokenLen = 16 << 10

// usableToken reports whether tok can be sent as a bearer token: 1..
// maxTokenLen visible ASCII characters (no space, no control character).
func usableToken(tok string) bool {
	if tok == "" || len(tok) > maxTokenLen {
		return false
	}
	for i := 0; i < len(tok); i++ {
		if c := tok[i]; c <= ' ' || c >= 0x7f {
			return false
		}
	}
	return true
}

// subToken is the token source of one call (one Complete, one probe): the
// header function of its dialect. Not safe for concurrent use; a call sends
// its requests one after the other.
type subToken struct {
	auth       SubscriptionAuth
	providerID string
	siwc       *siwcSession
	codex      *codexSession                 // non-nil only for the Codex dialect
	codexNext  *codexauth.RequestCredentials // one complete group, for the next attempt only
	// next: the token Rejected returned, for the next request only.
	next string
	// sent: the token of the last request (for Rejected and redaction).
	sent string
	// err: the failure of the token source on the last request; nil when it
	// gave a token.
	err error
	// seen: every token this call sent, for redaction.
	seen []string
	// timeout bounds each call of Token and Rejected (0 = only the caller's
	// context); see authCall.
	timeout time.Duration
}

// subAuthTimeout bounds one call of SubscriptionAuth.Token or Rejected (a
// refresh against the sign-in service), within the attempt's own timeout.
var subAuthTimeout = 60 * time.Second

// authTimeoutError: the sign-in did not answer within subAuthTimeout. A
// temporary failure (the request is retried with the backoff).
type authTimeoutError struct{ err error }

func (e *authTimeoutError) Error() string   { return "the sign-in did not answer in time" }
func (e *authTimeoutError) Unwrap() error   { return e.err }
func (e *authTimeoutError) NeedsUser() bool { return false }

// authCall bounds a sign-in operation even when its implementation ignores
// cancellation. Late results stay in the buffered channel, not in call state.
func authCall[T any](ctx context.Context, timeout time.Duration, f func(context.Context) (T, error)) (T, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	type answer struct {
		value T
		err   error
	}
	ch := make(chan answer, 1)
	go func() {
		value, err := f(ctx)
		ch <- answer{value, err}
	}()
	select {
	case a := <-ch:
		return a.value, a.err
	case <-ctx.Done():
		var zero T
		return zero, &authTimeoutError{err: ctx.Err()}
	}
}

// header is the responsesDialect.header of the call: the Authorization of
// one request.
func (t *subToken) header(ctx context.Context) (http.Header, error) {
	t.err = nil
	tok := t.next
	t.next = ""
	if tok == "" {
		var err error
		tok, err = authCall(ctx, t.timeout, func(ctx context.Context) (string, error) {
			if t.siwc != nil {
				return t.siwc.read(ctx, "")
			}
			return t.auth.Token(ctx, t.providerID)
		})
		if err != nil {
			t.err = t.redacted(err)
			return nil, t.err
		}
	}
	if !usableToken(tok) {
		t.err = errNoUsableToken
		return nil, t.err
	}
	t.sent = tok
	t.remember(tok)
	return http.Header{"Authorization": {"Bearer " + tok}}, nil
}

// rejected tells the sign-in that the service refused the last request's
// token; the token it returns goes with the next request.
func (t *subToken) rejected(ctx context.Context) error {
	sent := t.sent
	if t.codex != nil {
		g, err := t.codex.read(ctx, t.timeout, sent)
		if err != nil {
			return t.redacted(err)
		}
		t.codexNext = &g
		return nil
	}
	tok, err := authCall(ctx, t.timeout, func(ctx context.Context) (string, error) {
		if t.siwc != nil {
			return t.siwc.read(ctx, sent)
		}
		return t.auth.Rejected(ctx, t.providerID, sent)
	})
	if err != nil {
		return t.redacted(err)
	}
	t.next = tok
	t.remember(tok)
	return nil
}

// authKind is what an error of the sign-in may show of itself: whether it
// needs the user, never its text (it may hold a refresh token, a client id,
// an e-mail address that this package never saw to take out).
func authKind(err error) string {
	if authNeedsUser(err) {
		return "需要用户操作"
	}
	return "暂时不可用"
}

func (t *subToken) remember(tok string) {
	for _, s := range t.seen {
		if s == tok {
			return
		}
	}
	t.seen = append(t.seen, tok)
}

// redacted returns err with every token of the call taken out of its text
// (errors.Is and errors.As still see err). A SubscriptionAuth must not put a
// token into its errors; this is the second line.
func (t *subToken) redacted(err error) error {
	if err == nil {
		return nil
	}
	s := err.Error()
	changed := false
	for _, tok := range t.seen {
		if tok != "" && strings.Contains(s, tok) {
			s = strings.ReplaceAll(s, tok, "[token]")
			changed = true
		}
	}
	if !changed {
		return err
	}
	return &redactedError{err: err, text: s}
}

// redactedError is an error whose text had a secret taken out.
type redactedError struct {
	err  error
	text string
}

func (e *redactedError) Error() string { return e.text }
func (e *redactedError) Unwrap() error { return e.err }

// The token source of TestConnection and ProbeModels: package functions
// without a client, so SetSubscriptionAuth registers its source here too.
var probeAuth atomic.Pointer[authBox]

type authBox struct{ a SubscriptionAuth }

// registerProbeAuth makes a the probes' source and returns its
// registration; nil registers nothing.
func registerProbeAuth(a SubscriptionAuth) *authBox {
	if a == nil {
		return nil
	}
	b := &authBox{a: a}
	probeAuth.Store(b)
	return b
}

// unregisterProbeAuth removes registration b, only while it is still the
// current one: another client's later registration stays.
func unregisterProbeAuth(b *authBox) {
	if b != nil {
		probeAuth.CompareAndSwap(b, nil)
	}
}

// registeredProbeAuth returns the registered source; nil = none.
func registeredProbeAuth() SubscriptionAuth {
	if b := probeAuth.Load(); b != nil {
		return b.a
	}
	return nil
}

// subscriptionAuth and subscriptionRecorder read the client's two ends.
func (c *HTTPClient) subscriptionAuth() SubscriptionAuth {
	c.subMu.RLock()
	defer c.subMu.RUnlock()
	return c.subAuth
}

func (c *HTTPClient) subscriptionRecorder() SubscriptionRecorder {
	c.subMu.RLock()
	defer c.subMu.RUnlock()
	return c.subUsage
}
