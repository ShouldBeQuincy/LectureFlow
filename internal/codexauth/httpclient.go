// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"lectureflow/internal/db"
)

// hostGuard refuses every request that is not on the allowed origin
// (db.BaseURLOrigin: scheme, db.HostKey of the host, port), before the
// transport sees it: no URL from a redirect or a bug reaches another host.
type hostGuard struct {
	origin string
	next   http.RoundTripper
}

func (g *hostGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := checkOrigin(req.URL, g.origin); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return g.next.RoundTrip(req)
}

// checkOrigin: u is on origin and carries no user info.
func checkOrigin(u *url.URL, origin string) error {
	if u == nil || u.User != nil || u.Host == "" || db.BaseURLOrigin(u.String()) != origin {
		return &Error{Kind: KindProtocol, Code: "foreign_host", msg: "a request to another host was refused", detail: "host " + safeHost(u)}
	}
	return nil
}

// checkRedirect follows no redirect at all (review R112): every request of
// this track carries a one-time code, a refresh token or a revocation, and
// a 307 / 308 would send it again. A 3xx answer is a protocol error
// ("redirect_refused") and nothing is sent to its Location.
func (c *Client) checkRedirect(req *http.Request, via []*http.Request) error {
	return &Error{Kind: KindProtocol, Code: "redirect_refused", msg: "the authorization server answered with a redirect; it is not followed", detail: "host " + safeHost(req.URL)}
}

// safeHost is u's host[:port] for a message: letters, digits and . - : [ ] _
// only, at most 255 bytes; anything else is "?".
func safeHost(u *url.URL) string {
	if u == nil {
		return "?"
	}
	h := u.Host
	if h == "" || len(h) > 255 {
		return "?"
	}
	for _, r := range h {
		if !(r == '.' || r == '-' || r == ':' || r == '[' || r == ']' || r == '_' ||
			r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return "?"
		}
	}
	return h
}

// newHTTPClient is the client of the package: the guard over transport (a
// clone of http.DefaultTransport when nil), the redirect policy, no
// cookies, and an overall timeout (each request has its own, shorter one).
func (c *Client) newHTTPClient(transport http.RoundTripper) *http.Client {
	if transport == nil {
		transport = http.DefaultTransport.(*http.Transport).Clone()
	}
	return &http.Client{
		Transport:     &hostGuard{origin: c.origin, next: transport},
		CheckRedirect: c.checkRedirect,
		Timeout:       exchangeTimeout,
	}
}

// answer is a read response.
type answer struct {
	status int
	body   []byte
}

// do sends req within timeout and reads at most maxTokenBody bytes of the
// answer. Every request carries LectureFlow's User-Agent; the refresh also
// carries the originator (withOriginator). Transport failures become
// *Error: KindCancelled when ctx ended, KindTemporary otherwise (code
// "network", "timeout" or "connection_refused" when the request certainly
// never left), a refused host or redirect stays as it is.
func (c *Client) do(ctx context.Context, req *http.Request, timeout time.Duration, withOriginator bool) (answer, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req = req.WithContext(ctx)
	req.Header.Set("User-Agent", c.userAgent)
	if withOriginator {
		req.Header.Set("originator", Originator)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return answer{}, c.transportErr(ctx, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenBody+1))
	if err != nil {
		return answer{}, c.transportErr(ctx, err)
	}
	if len(body) > maxTokenBody {
		return answer{}, &Error{Kind: KindProtocol, Code: "answer_too_large", Status: resp.StatusCode, msg: "the authorization server's answer is too large"}
	}
	return answer{status: resp.StatusCode, body: body}, nil
}

func (c *Client) transportErr(ctx context.Context, err error) error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	if errors.Is(ctx.Err(), context.Canceled) { // the caller gave up (whatever the cause)
		return &Error{Kind: KindCancelled, msg: "cancelled", err: context.Canceled}
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err // the URL is left out of the text
	}
	text := c.red.scrub(err.Error())
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout() {
		return &Error{Kind: KindTemporary, Code: "timeout", msg: "the authorization server did not answer in time", err: &scrubbedErr{text: text, cause: err}}
	}
	code := "network"
	if notSent(err) {
		code = "connection_refused"
	}
	return &Error{Kind: KindTemporary, Code: code, msg: "the authorization server could not be reached", detail: text, err: &scrubbedErr{text: text, cause: err}}
}

// notSent: the request certainly never reached the server (the connection
// was not made), so sending it again cannot repeat a refresh.
func notSent(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// formPair is one field of a form body, in the order it is sent.
type formPair struct{ key, value string }

// encodeForm is application/x-www-form-urlencoded in the given order
// (spaces as '+', like the Codex CLI's encoder).
func encodeForm(pairs []formPair) string {
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(p.key))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(p.value))
	}
	return b.String()
}

// postForm sends a form-encoded POST (the code exchange).
func (c *Client) postForm(ctx context.Context, endpoint string, pairs []formPair, timeout time.Duration) (answer, error) {
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(encodeForm(pairs)))
	if err != nil {
		return answer{}, &Error{Kind: KindProtocol, Code: "bad_endpoint", msg: "an endpoint URL is not usable"}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return c.do(ctx, req, timeout, false)
}

// postJSON sends a JSON POST (the refresh and the revocation).
func (c *Client) postJSON(ctx context.Context, endpoint string, body any, timeout time.Duration, withOriginator bool) (answer, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return answer{}, &Error{Kind: KindProtocol, Code: "encode_failed", msg: "the request could not be encoded"}
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return answer{}, &Error{Kind: KindProtocol, Code: "bad_endpoint", msg: "an endpoint URL is not usable"}
	}
	req.Header.Set("Content-Type", "application/json")
	return c.do(ctx, req, timeout, withOriginator)
}

// ---- OAuth answers ----

// tokenResponse is a token endpoint answer. The Codex CLI reads id_token,
// access_token and refresh_token (all optional on a refresh); token_type
// and expires_in are read when present.
type tokenResponse struct {
	AccessToken  string          `json:"access_token"`
	RefreshToken string          `json:"refresh_token"`
	IDToken      string          `json:"id_token"`
	TokenType    string          `json:"token_type"`
	ExpiresIn    json.RawMessage `json:"expires_in"`
}

// String never shows the tokens.
func (t *tokenResponse) String() string { return "[token response]" }

// GoString is String (also for %#v).
func (t *tokenResponse) GoString() string { return t.String() }

// LogValue keeps the tokens out of logs.
func (t *tokenResponse) LogValue() slog.Value { return slog.StringValue(t.String()) }

// oauthError is the error code of an error answer, in lower case: the
// string "error", or "error"."code", or a top-level "code" (the shapes the
// Codex CLI reads).
func oauthError(body []byte) string {
	var top struct {
		Error json.RawMessage `json:"error"`
		Code  json.RawMessage `json:"code"`
	}
	if json.Unmarshal(body, &top) != nil {
		return ""
	}
	if s := jsonString(top.Error); s != "" {
		return strings.ToLower(safeCode(s))
	}
	if obj := jsonObject(top.Error); obj != nil {
		if s := jsonString(obj["code"]); s != "" {
			return strings.ToLower(safeCode(s))
		}
	}
	if s := jsonString(top.Code); s != "" {
		return strings.ToLower(safeCode(s))
	}
	return ""
}

// tokenAnswer reads a token endpoint answer. A 200 answer fails only when
// it is not JSON: the caller checks the fields itself, after keeping any
// refresh token it carries (a rotated refresh token must never be dropped
// because another field is unusable). A non-200 answer is an *Error:
//   - refresh: KindReauth for reauthCodes and for any 401 ("unauthorized"
//     without a code);
//   - KindConfig for invalid_client / unauthorized_client;
//   - KindTemporary for 5xx and 429;
//   - KindProtocol otherwise.
func tokenAnswer(a answer, refresh bool) (*tokenResponse, error) {
	if a.status == http.StatusOK {
		dec := json.NewDecoder(bytes.NewReader(a.body))
		var tr tokenResponse
		if err := dec.Decode(&tr); err != nil {
			return nil, &Error{Kind: KindProtocol, Code: "not_json", Status: a.status, msg: "the token endpoint's answer is not JSON"}
		}
		return &tr, nil
	}
	code := oauthError(a.body)
	switch {
	case refresh && isReauthCode(code):
		return nil, &Error{Kind: KindReauth, Code: code, Status: a.status, msg: "the refresh token is no longer accepted; sign in again"}
	case code == "invalid_client" || code == "unauthorized_client":
		return nil, &Error{Kind: KindConfig, Code: code, Status: a.status, msg: "the authorization server refused the client"}
	case refresh && a.status == http.StatusUnauthorized:
		return nil, &Error{Kind: KindReauth, Code: firstNonEmpty(code, "unauthorized"), Status: a.status, msg: "the refresh token is no longer accepted; sign in again"}
	case a.status >= 500 || a.status == http.StatusTooManyRequests:
		return nil, &Error{Kind: KindTemporary, Code: firstNonEmpty(code, "server_error"), Status: a.status, msg: "the token endpoint is unavailable"}
	case code != "":
		return nil, &Error{Kind: KindProtocol, Code: code, Status: a.status, msg: "the token endpoint refused the request"}
	}
	return nil, &Error{Kind: KindProtocol, Code: "unexpected_status", Status: a.status, msg: "the token endpoint gave an unexpected answer"}
}

// accessProblem says why the answer's access token cannot be used (nil
// when it can): missing, not a bearer token, or not 1 to maxAccessToken
// bytes of visible ASCII (what the requests' Authorization header takes).
func (t *tokenResponse) accessProblem() *Error {
	switch {
	case t.AccessToken == "":
		return &Error{Kind: KindProtocol, Code: "no_access_token", msg: "the token endpoint's answer has no access token"}
	case t.TokenType != "" && !strings.EqualFold(t.TokenType, "bearer"):
		return &Error{Kind: KindProtocol, Code: "token_type", msg: "the token endpoint's answer is not a bearer token"}
	case len(t.AccessToken) > maxAccessToken || !visibleASCII(t.AccessToken):
		return &Error{Kind: KindProtocol, Code: "bad_access_token", msg: "the token endpoint's access token is not usable"}
	}
	return nil
}

// visibleASCII: every byte is 0x21–0x7e.
func visibleASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// lifetime is the access token's lifetime from sent: its exp claim when it
// is a JWT with one after sent, else expires_in (a number or a numeric
// string, in seconds); at most maxAccessLifetime. ok is false when neither
// gives one.
func (t *tokenResponse) lifetime(sent time.Time) (time.Duration, bool) {
	if exp, ok := accessExpiry(t.AccessToken); ok {
		if d := exp.Sub(sent); d > 0 {
			return min(d, maxAccessLifetime), true
		}
	}
	f, ok := jsonNumber(t.ExpiresIn)
	if !ok || f <= 0 || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, false
	}
	return time.Duration(math.Min(f, maxAccessLifetime.Seconds()) * float64(time.Second)), true
}

func isReauthCode(code string) bool {
	for _, c := range reauthCodes {
		if code == c {
			return true
		}
	}
	return false
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// sleepCtx waits d or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
