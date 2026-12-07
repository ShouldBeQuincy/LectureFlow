// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexusage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"strings"
	"time"

	"lectureflow/internal/codexauth"
)

// The endpoints (codex-subscription-protocol 5, 6; ChatGPT's "/wham" path
// style under https://chatgpt.com/backend-api). Nothing else is ever asked.
const (
	baseURL     = "https://chatgpt.com/backend-api"
	usageURL    = baseURL + "/wham/usage"
	creditsURL  = baseURL + "/wham/rate-limit-reset-credits"
	consumeURL  = baseURL + "/wham/rate-limit-reset-credits/consume"
	accountHdr  = "Chatgpt-Account-Id"
	defaultName = "LectureFlow"
)

// ManageURL is the ChatGPT settings page of the account's usage, the
// "管理用量" entry of a model.PlanUsage. (OpenAI documents it for Sign in
// with ChatGPT; that it also shows the usage of this track is an
// assumption, to be confirmed in the joint test.)
const ManageURL = "https://chatgpt.com/settings/usage"

// Timeouts of one request (the caller's context may end it sooner) and of
// one call of Auth.
var (
	usageTimeout   = 15 * time.Second
	creditsTimeout = 10 * time.Second
	consumeTimeout = 10 * time.Second // the open-source client's (codex-subscription-protocol 6.2)
	authTimeout    = 30 * time.Second
)

// Limits of an answer read.
const (
	maxUsageBody   = 1 << 20
	maxCreditsBody = 1 << 20
	maxConsumeBody = 64 << 10
	maxErrorBody   = 64 << 10
	maxTokenLen    = 16 << 10
	maxAccountLen  = 256
)

// Auth gives what the requests are signed with: the access token of the
// provider's Codex-compatible sign-in and its ChatGPT account id. The
// caller adapts the sign-in manager to it for one provider. Errors that
// only the user can resolve implement NeedsUser() bool returning true; any
// other is temporary. Neither the token, the account id nor an error's text
// reaches this package's errors or logs.
type Auth interface {
	// Token returns the current access token.
	Token(ctx context.Context) (string, error)
	// Rejected: the service refused token (HTTP 401); it returns a new one,
	// and the request is sent once more with it, never more.
	Rejected(ctx context.Context, token string) (string, error)
	// AccountID returns the ChatGPT account id of the sign-in (the
	// chatgpt-account-id header). Sensitive: never logged.
	AccountID(ctx context.Context) (string, error)
}

// SessionAuth is the application's sign-in adapter. The token, account ID and
// login lifetime come from the same credential. A non-nil expected login must
// still own the request, including when its rejected token is renewed.
// LoginMarker captures the login at request entry without refreshing a token.
type SessionAuth interface {
	Auth
	LoginMarker(ctx context.Context) (<-chan struct{}, error)
	RequestCredentials(ctx context.Context, expected <-chan struct{}, rejected string) (codexauth.RequestCredentials, error)
}

// Options configure a Client.
type Options struct {
	// Auth signs the requests. Credits require SessionAuth. An older adapter
	// with separate token and account lookups can only read usage.
	Auth Auth
	// Transport sends the requests (nil = a clone of
	// http.DefaultTransport); tests inject an in-process one.
	Transport http.RoundTripper
	// UserAgent of every request: LectureFlow's own, never another
	// client's. A value that does not start with "LectureFlow/" (or names
	// another client, or is not a plain header value) is replaced by
	// UserAgent(""); "" too.
	UserAgent string
	// Logger (nil = slog.Default()): the operation, status, kind and
	// duration of a failed call; never a token, an account id or a body.
	Logger *slog.Logger
	// Now (nil = time.Now): the FetchedAt of a usage.
	Now func() time.Time
}

// Client reads the account usage of a Codex-compatible sign-in and lists
// and uses its rate-limit reset credits. Its three methods are the only
// requests it makes; none is ever made by itself (no polling, no retry
// after a failure other than the one resend after a refused token). Safe
// for concurrent use.
type Client struct {
	auth Auth
	hc   *http.Client
	ua   string
	log  *slog.Logger
	now  func() time.Time
}

// New returns a Client.
func New(o Options) *Client {
	tr := o.Transport
	if tr == nil {
		tr = http.DefaultTransport.(*http.Transport).Clone()
	}
	c := &Client{
		auth: o.Auth,
		// No cookie jar and no redirect: the requests go to the three fixed
		// addresses only, and a 3xx comes back as the answer (a bad one).
		hc:  &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		ua:  o.UserAgent,
		log: o.Logger,
		now: o.Now,
	}
	if !lectureFlowUA(c.ua) {
		c.ua = UserAgent("")
	}
	if c.log == nil {
		c.log = slog.Default()
	}
	if c.now == nil {
		c.now = time.Now
	}
	return c
}

// UserAgent returns the User-Agent of LectureFlow's requests to the
// Codex-compatible endpoints: "LectureFlow/<version> (<os>; <arch>)". The
// version is appVersion when it is a plain version string (letters, digits,
// ".", "-", "+", "_"; at most 64 bytes), else "dev"; it never names another
// client (a value containing "codex" is "dev" too).
func UserAgent(appVersion string) string {
	return defaultName + "/" + CleanVersion(appVersion) + " (" + runtime.GOOS + "; " + runtime.GOARCH + ")"
}

// CleanVersion is appVersion as UserAgent sends it ("dev" when it is not a
// plain version string).
func CleanVersion(appVersion string) string {
	v := strings.TrimSpace(appVersion)
	if v == "" || len(v) > 64 || containsCodex(v) {
		return "dev"
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '+' || c == '_') {
			return "dev"
		}
	}
	return v
}

func containsCodex(s string) bool { return strings.Contains(strings.ToLower(s), "codex") }

// lectureFlowUA reports a User-Agent this package may send as it is: it
// starts with "LectureFlow/", is a plain header value of at most 256 bytes
// and names no other client. Anything else (a browser's, curl's, empty) is
// replaced by UserAgent("").
func lectureFlowUA(ua string) bool {
	return strings.HasPrefix(ua, defaultName+"/") && len(ua) <= 256 && validHeaderValue(ua) && !containsCodex(ua)
}

// validHeaderValue: visible ASCII and spaces, nothing else.
func validHeaderValue(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < ' ' || c >= 0x7f {
			return false
		}
	}
	return true
}

// usableSecret reports whether s can be sent as a header value: 1..limit
// visible ASCII characters, no space.
func usableSecret(s string, limit int) bool {
	if s == "" || len(s) > limit {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c <= ' ' || c >= 0x7f {
			return false
		}
	}
	return true
}

// errNoUsable: the sign-in gave an empty or malformed token or account id.
var errNoUsable = errors.New("the sign-in gave no usable token or account id")

// needsUser is implemented by the errors of an Auth that only the user can
// resolve.
type needsUser interface{ NeedsUser() bool }

// authCall runs f within authTimeout. It waits in its own goroutine, so an
// Auth that ignores its context cannot hold the call past the limit.
func authCall[T any](ctx context.Context, f func(context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, authTimeout)
	defer cancel()
	type answer struct {
		value T
		err   error
	}
	ch := make(chan answer, 1)
	go func() {
		v, err := f(ctx)
		ch <- answer{v, err}
	}()
	select {
	case a := <-ch:
		return a.value, a.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// authError is the Error of a sign-in that gave nothing usable.
func authError(op string, err error) *Error {
	if errors.Is(err, codexauth.ErrLoginChanged) {
		return &Error{Op: op, Kind: KindInvalid, err: err}
	}
	var nu needsUser
	if errors.Is(err, errNoUsable) || errors.As(err, &nu) && nu.NeedsUser() {
		return &Error{Op: op, Kind: KindSignIn, err: err}
	}
	return &Error{Op: op, Kind: KindTemporary, err: err}
}

// request is one call: its method, address, body (nil for a GET), the cap
// of the answer and the timeout of each attempt.
type request struct {
	op, method, url string
	body            []byte
	limit           int64
	timeout         time.Duration
	// consume: a failure after the request may have reached the service is
	// MaybeSent.
	consume bool
}

type creditLoginKey struct{}

// WithCreditLogin binds a credit request to the login that supplied its list.
// Once the POST has an entry login, the list must agree with it. A missing,
// conflicting or expired binding fails before dispatch.
func WithCreditLogin(ctx context.Context, login <-chan struct{}) context.Context {
	if entry, bound := ctx.Value(creditLoginKey{}).(<-chan struct{}); bound {
		if entry == login {
			return ctx
		}
		login = nil
	}
	return context.WithValue(ctx, creditLoginKey{}, login)
}

// PinCreditLogin captures the sign-in as the POST enters, before reading its
// body or queuing it. Capturing it never asks for an access token. A binding
// already supplied by the caller must identify this same sign-in.
func (c *Client) PinCreditLogin(ctx context.Context) (context.Context, error) {
	auth, ok := c.auth.(SessionAuth)
	if !ok {
		return nil, authError(OpConsume, codexauth.ErrLoginChanged)
	}
	login, err := authCall(ctx, auth.LoginMarker)
	if err != nil {
		return nil, authError(OpConsume, err)
	}
	expected, bound := ctx.Value(creditLoginKey{}).(<-chan struct{})
	if login == nil || bound && expected != login {
		return nil, authError(OpConsume, codexauth.ErrLoginChanged)
	}
	select {
	case <-login:
		return nil, authError(OpConsume, codexauth.ErrLoginChanged)
	default:
		return WithCreditLogin(ctx, login), nil
	}
}

// credentials signs an attempt. A renewal uses the first attempt's login
// even if the original call came without a list binding.
func (c *Client) credentials(ctx context.Context, op string, previous *codexauth.RequestCredentials) (codexauth.RequestCredentials, error) {
	var zero codexauth.RequestCredentials
	login, bound := ctx.Value(creditLoginKey{}).(<-chan struct{})
	if previous != nil && previous.Login != nil {
		login, bound = previous.Login.Done(), true
	}
	auth, session := c.auth.(SessionAuth)
	var err error
	if session && !bound {
		login, err = authCall(ctx, auth.LoginMarker)
		if err != nil {
			return zero, authError(op, err)
		}
		bound = true
	}
	if bound && login == nil {
		return zero, authError(op, codexauth.ErrLoginChanged)
	}
	select {
	case <-login:
		return zero, authError(op, codexauth.ErrLoginChanged)
	default:
	}
	var s codexauth.RequestCredentials
	if session {
		var rejected string
		if previous != nil {
			rejected = previous.AccessToken
		}
		s, err = authCall(ctx, func(ctx context.Context) (codexauth.RequestCredentials, error) {
			return auth.RequestCredentials(ctx, login, rejected)
		})
		if err == nil && (s.Login == nil || s.Login.Done() != login || s.Login.Err() != nil) {
			err = codexauth.ErrLoginChanged
		}
	} else if bound || op != OpUsage {
		// Separate token and account lookups cannot authorise a credit.
		err = codexauth.ErrLoginChanged
	} else {
		s, err = c.legacyCredentials(ctx, previous)
	}
	if err != nil {
		return zero, authError(op, err)
	}
	if !usableSecret(s.AccessToken, maxTokenLen) || !usableSecret(s.AccountID, maxAccountLen) {
		return zero, authError(op, errNoUsable)
	}
	if previous != nil && s.AccountID != previous.AccountID {
		return zero, authError(op, codexauth.ErrLoginChanged)
	}
	return s, nil
}

func (c *Client) legacyCredentials(ctx context.Context, previous *codexauth.RequestCredentials) (s codexauth.RequestCredentials, err error) {
	if c.auth == nil {
		return s, errNoUsable
	}
	if previous == nil {
		s.AccessToken, err = authCall(ctx, c.auth.Token)
	} else {
		s.AccessToken, err = authCall(ctx, func(ctx context.Context) (string, error) { return c.auth.Rejected(ctx, previous.AccessToken) })
	}
	if err == nil && usableSecret(s.AccessToken, maxTokenLen) {
		s.AccountID, err = authCall(ctx, c.auth.AccountID)
	}
	return s, err
}

// reply is a 2xx answer: its body (at most the request's limit), status,
// and whether it carried cf-mitigated: challenge.
type reply struct {
	body      []byte
	status    int
	challenge bool
	login     <-chan struct{} // the sign-in that actually sent this request
}

// do sends r and returns its 2xx answer — any 2xx: the caller parses the
// body first, and one it cannot parse is badAnswer's, never a rejection. A
// refused token (HTTP 401) is renewed once (Auth.Rejected) and the request
// sent once more; nothing else is ever sent again.
func (c *Client) do(ctx context.Context, r request) (reply, error) {
	start := time.Now()
	rep, sent, err := c.doOnce(ctx, r, nil)
	if errors.Is(err, errRefused) {
		rep, _, err = c.doOnce(ctx, r, &sent)
	}
	if err != nil {
		c.logFailure(r.op, err, start)
		return reply{}, err
	}
	return rep, nil
}

// badAnswer is the Error of a 2xx answer whose body could not be parsed:
// KindBlocked when it carried cf-mitigated: challenge (a challenge page
// sent with 2xx), else KindBadAnswer. A consume's is always MaybeSent: a
// 2xx may have been acted on. It is logged like the other failures.
func (c *Client) badAnswer(r request, rep reply, err error, start time.Time) error {
	kind := KindBadAnswer
	if rep.challenge {
		kind = KindBlocked
	}
	e := &Error{Op: r.op, Kind: kind, Status: rep.status, MaybeSent: r.consume, err: err}
	c.logFailure(r.op, e, start)
	return e
}

// logFailure logs a failed call: its operation, kind, status, cleaned code
// and duration — nothing else.
func (c *Client) logFailure(op string, err error, start time.Time) {
	var e *Error
	if errors.As(err, &e) {
		c.log.Info("codexusage: a request failed", "op", op, "kind", string(e.Kind), "status", e.Status,
			"code", e.Code, "maybe_sent", e.MaybeSent, "duration", time.Since(start).Round(time.Millisecond))
	}
}

// errRefused marks the first HTTP 401 of a call (do renews the token).
var errRefused = errors.New("the service refused the sign-in")

// doOnce sends r once. Only a 401 from the first send allows a renewal.
func (c *Client) doOnce(ctx context.Context, r request, previous *codexauth.RequestCredentials) (reply, codexauth.RequestCredentials, error) {
	s, err := c.credentials(ctx, r.op, previous)
	if err != nil {
		return reply{}, s, err
	}
	rep, err := c.send(ctx, r, s, previous != nil)
	if err == nil && s.Login != nil {
		rep.login = s.Login.Done()
	}
	return rep, s, err
}

// send sends r signed with s; renewed: s holds a renewed token (a second
// HTTP 401 is final). It returns a 2xx answer as a reply.
func (c *Client) send(ctx context.Context, r request, s codexauth.RequestCredentials, renewed bool) (reply, error) {
	actx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	var rb io.Reader
	if r.body != nil {
		rb = bytes.NewReader(r.body)
	}
	req, err := http.NewRequestWithContext(actx, r.method, r.url, rb)
	if err != nil {
		return reply{}, &Error{Op: r.op, Kind: KindInvalid, err: err}
	}
	req.Header = http.Header{
		"Authorization": {"Bearer " + s.AccessToken},
		accountHdr:      {s.AccountID},
		"User-Agent":    {c.ua},
	}
	if r.body != nil {
		req.Header["Content-Type"] = []string{"application/json"}
	}
	if s.Login != nil {
		stop := context.AfterFunc(s.Login, cancel)
		defer stop()
		if s.Login.Err() != nil {
			return reply{}, authError(r.op, codexauth.ErrLoginChanged)
		}
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		// The transport's error names the address, never a header; it is
		// kept as the cause only.
		return reply{}, &Error{Op: r.op, Kind: KindTemporary, MaybeSent: r.consume, err: err}
	}
	defer resp.Body.Close()
	st := resp.StatusCode
	success := st >= 200 && st < 300
	limit := r.limit
	if !success {
		limit = maxErrorBody
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err == nil && actx.Err() != nil {
		err = actx.Err() // a body cut by the cancel is not the answer
	}
	if err != nil {
		return reply{}, &Error{Op: r.op, Kind: KindTemporary, Status: st, MaybeSent: r.consume, err: err}
	}
	fail := func(e *Error) (reply, error) { return reply{}, e }
	switch {
	case success:
		// Any 2xx: a 201, 202 or 204 may mean the request was taken (a
		// consume perhaps acted on), so it is never "rejected". The caller
		// parses it first: a body it can parse is the answer, even with a
		// challenge header; one it cannot is badAnswer's (blocked when it has
		// that header) — MaybeSent for a consume either way.
		if int64(len(b)) > r.limit {
			return fail(&Error{Op: r.op, Kind: KindBadAnswer, Status: st, MaybeSent: r.consume, err: errors.New("the answer is too long")})
		}
		return reply{body: b, status: st, challenge: ChallengeHeader(resp.Header)}, nil
	case ChallengeHeader(resp.Header):
		// The bot protection's challenge on any other status (one with 429
		// or 503 is not the service being busy). Not tried again.
		return fail(&Error{Op: r.op, Kind: KindBlocked, Status: st})
	case st == http.StatusUnauthorized:
		if !renewed {
			return fail(&Error{Op: r.op, Kind: KindSignIn, Status: st, err: errRefused})
		}
		return fail(&Error{Op: r.op, Kind: KindSignIn, Status: st})
	case st >= 300 && st < 400:
		return fail(&Error{Op: r.op, Kind: KindBadAnswer, Status: st, MaybeSent: r.consume, err: errors.New("a redirect (not followed)")})
	case st == http.StatusTooManyRequests:
		return fail(&Error{Op: r.op, Kind: KindTemporary, Status: st, Code: errorCode(b)})
	case st >= 500:
		return fail(&Error{Op: r.op, Kind: KindTemporary, Status: st, Code: errorCode(b), MaybeSent: r.consume})
	case BlockedPage(st, resp.Header, b) && errorCode(b) == "":
		return fail(&Error{Op: r.op, Kind: KindBlocked, Status: st})
	}
	return fail(&Error{Op: r.op, Kind: KindRejected, Status: st, Code: errorCode(b)})
}

// ChallengeHeader reports an answer that carries cf-mitigated: challenge:
// the service's bot protection answered instead of the endpoint. Only the
// header is trusted here, never the body. A 2xx with it is parsed first and
// counts as blocked only when its body is not the endpoint's answer.
func ChallengeHeader(h http.Header) bool {
	return strings.EqualFold(strings.TrimSpace(h.Get("Cf-Mitigated")), "challenge")
}

// BlockedPage reports whether an answer is the page of the service's bot
// protection rather than the endpoint's: one with the cf-mitigated:
// challenge header, whatever its status (ChallengeHeader; an assumption, to
// be confirmed in the joint test); or HTTP 403 whose body names Cloudflare
// and says the request was blocked (what the open-source client recognises,
// codex-subscription-protocol 2.7) or — an assumption too — names
// Cloudflare with "challenge", "just a moment" or "attention required". The
// body is looked at only for a 403, and only its first 64 KiB.
func BlockedPage(status int, h http.Header, body []byte) bool {
	if ChallengeHeader(h) {
		return true
	}
	if status != http.StatusForbidden {
		return false
	}
	b := strings.ToLower(string(body[:min(len(body), maxErrorBody)]))
	if !strings.Contains(b, "cloudflare") {
		return false
	}
	for _, w := range []string{"blocked", "challenge", "just a moment", "attention required"} {
		if strings.Contains(b, w) {
			return true
		}
	}
	return false
}
