// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package chatgptauth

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
	"strconv"
	"strings"
	"time"

	"lectureflow/internal/db"
)

// maxRedirects: same-origin redirects followed for one request.
const maxRedirects = 5

// hostGuard refuses every request that is not on the allowed origin
// (db.BaseURLOrigin: scheme, db.HostKey of the host, port), before the
// transport sees it: no URL from a discovery document, a redirect or a
// bug reaches another host.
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

// checkRedirect follows a redirect only on the allowed origin, only when
// it keeps the method (a 301/302/303 that turned a POST into a GET would
// make a refresh or a revocation look done) and at most maxRedirects
// times; Referer is never sent.
func (c *Client) checkRedirect(req *http.Request, via []*http.Request) error {
	req.Header.Del("Referer")
	if len(via) >= maxRedirects {
		return &Error{Kind: KindProtocol, Code: "too_many_redirects", msg: "too many redirects"}
	}
	if req.Method != via[0].Method {
		return &Error{Kind: KindProtocol, Code: "redirect_changed_method", msg: "a redirect that changed the method was refused", detail: "host " + safeHost(req.URL)}
	}
	if err := checkOrigin(req.URL, c.origin); err != nil {
		return &Error{Kind: KindProtocol, Code: "foreign_redirect", msg: "a redirect to another host was refused", detail: "host " + safeHost(req.URL)}
	}
	return nil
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
// clone of http.DefaultTransport when nil), the redirect policy, a
// timeout.
func (c *Client) newHTTPClient(transport http.RoundTripper) *http.Client {
	if transport == nil {
		transport = http.DefaultTransport.(*http.Transport).Clone()
	}
	return &http.Client{
		Transport:     &hostGuard{origin: c.origin, next: transport},
		CheckRedirect: c.checkRedirect,
		Timeout:       requestTimeout,
	}
}

// answer is a read response.
type answer struct {
	status int
	body   []byte
}

// do sends req (with a request timeout) and reads at most limit bytes of
// the answer. Transport failures become *Error: KindCancelled when ctx
// ended, KindTemporary otherwise (code "network", "timeout" or
// "connection_refused" when the request certainly never left), a refused
// host or redirect stays as it is.
func (c *Client) do(ctx context.Context, req *http.Request, limit int64) (answer, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req = req.WithContext(ctx)
	req.Header.Set("User-Agent", c.userAgent)
	resp, err := c.hc.Do(req)
	if err != nil {
		return answer{}, c.transportErr(ctx, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return answer{}, c.transportErr(ctx, err)
	}
	if int64(len(body)) > limit {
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

// postForm sends a form-encoded POST (RFC 6749 §4.1.3, §6; RFC 7009 §2.1).
func (c *Client) postForm(ctx context.Context, endpoint string, form url.Values, limit int64) (answer, error) {
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return answer{}, &Error{Kind: KindProtocol, Code: "bad_endpoint", msg: "an endpoint URL is not usable"}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	return c.do(ctx, req, limit)
}

// getJSON fetches a JSON document (discovery, JWKS).
func (c *Client) getJSON(ctx context.Context, endpoint string, limit int64, v any) error {
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return &Error{Kind: KindProtocol, Code: "bad_endpoint", msg: "an endpoint URL is not usable"}
	}
	req.Header.Set("Accept", "application/json")
	a, err := c.do(ctx, req, limit)
	if err != nil {
		return err
	}
	switch {
	case a.status == http.StatusOK:
	case a.status >= 500 || a.status == http.StatusTooManyRequests:
		return &Error{Kind: KindTemporary, Code: "server_error", Status: a.status, msg: "the authorization server is unavailable"}
	default:
		return &Error{Kind: KindProtocol, Code: "unexpected_status", Status: a.status, msg: "the authorization server gave an unexpected answer"}
	}
	if err := json.Unmarshal(a.body, v); err != nil {
		return &Error{Kind: KindProtocol, Code: "not_json", Status: a.status, msg: "the authorization server's answer is not JSON"}
	}
	return nil
}

// ---- OAuth answers ----

// tokenResponse is a token endpoint answer (RFC 6749 §5.1 plus
// earliest_refresh_at, whose meaning is not documented).
type tokenResponse struct {
	AccessToken       string          `json:"access_token"`
	RefreshToken      string          `json:"refresh_token"`
	IDToken           string          `json:"id_token"`
	TokenType         string          `json:"token_type"`
	ExpiresIn         json.RawMessage `json:"expires_in"`
	Scope             *string         `json:"scope"`
	EarliestRefreshAt json.RawMessage `json:"earliest_refresh_at"`
}

// String never shows the tokens.
func (t *tokenResponse) String() string { return "[token response]" }

// GoString is String (also for %#v).
func (t *tokenResponse) GoString() string { return t.String() }

// LogValue keeps the tokens out of logs.
func (t *tokenResponse) LogValue() slog.Value { return slog.StringValue(t.String()) }

// oauthError is the error code of an error answer: RFC 6749 §5.2's
// {"error": "<code>"} or the {"error": {"code": "<code>"}} shape of
// OpenAI's APIs (which one the token endpoint uses is not documented).
func oauthError(body []byte) string {
	var top struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &top) != nil || len(top.Error) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(top.Error, &s) == nil {
		return safeCode(s)
	}
	var obj struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(top.Error, &obj) == nil {
		return safeCode(obj.Code)
	}
	return ""
}

// tokenAnswer reads a token endpoint answer. A 200 answer fails only when
// it is not JSON: the caller checks the fields itself, after keeping any
// refresh token it carries (a rotated refresh token must never be dropped
// because another field is unusable). A non-200 answer is an *Error:
// KindReauth for reauthCodes (refresh only), KindConfig for invalid_client
// / unauthorized_client, KindTemporary for 5xx and 429, KindProtocol
// otherwise.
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
		return nil, &Error{Kind: KindConfig, Code: code, Status: a.status, msg: "the authorization server rejected the client"}
	case a.status >= 500 || a.status == http.StatusTooManyRequests:
		return nil, &Error{Kind: KindTemporary, Code: firstNonEmpty(code, "server_error"), Status: a.status, msg: "the token endpoint is unavailable"}
	case code != "":
		return nil, &Error{Kind: KindProtocol, Code: code, Status: a.status, msg: "the token endpoint refused the request"}
	}
	return nil, &Error{Kind: KindProtocol, Code: "unexpected_status", Status: a.status, msg: "the token endpoint gave an unexpected answer"}
}

// accessProblem says why the answer's access token cannot be used (nil
// when it can): missing, or not a bearer token.
func (t *tokenResponse) accessProblem() *Error {
	switch {
	case t.AccessToken == "":
		return &Error{Kind: KindProtocol, Code: "no_access_token", msg: "the token endpoint's answer has no access token"}
	case t.TokenType != "" && !strings.EqualFold(t.TokenType, "bearer"):
		return &Error{Kind: KindProtocol, Code: "token_type", msg: "the token endpoint's answer is not a bearer token"}
	}
	return nil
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

// lifetime is expires_in (a number or a numeric string, in seconds), at
// most maxAccessLifetime.
func (t *tokenResponse) lifetime() (time.Duration, bool) {
	f, ok := jsonNumber(t.ExpiresIn)
	if !ok || f <= 0 || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, false
	}
	d := time.Duration(math.Min(f, maxAccessLifetime.Seconds()) * float64(time.Second))
	return d, true
}

// earliestRefresh reads earliest_refresh_at, whose format and meaning are
// not documented: an RFC 3339 string, or a number (≥ 1e12: Unix
// milliseconds; ≥ 1e9: Unix seconds; smaller: seconds from now). Anything
// else is ignored.
func (t *tokenResponse) earliestRefresh(now time.Time) (time.Time, bool) {
	raw := bytes.TrimSpace(t.EarliestRefreshAt)
	if len(raw) == 0 || string(raw) == "null" {
		return time.Time{}, false
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return ts, true
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			return instant(f, now)
		}
		return time.Time{}, false
	}
	if f, ok := jsonNumber(raw); ok {
		return instant(f, now)
	}
	return time.Time{}, false
}

func instant(f float64, now time.Time) (time.Time, bool) {
	switch {
	case math.IsNaN(f) || math.IsInf(f, 0) || f < 0:
		return time.Time{}, false
	case f >= 1e12:
		return time.UnixMilli(int64(f)), true
	case f >= 1e9:
		return time.Unix(int64(f), 0), true
	}
	return now.Add(time.Duration(f * float64(time.Second))), true
}

// jsonNumber reads a JSON number or a numeric JSON string.
func jsonNumber(raw json.RawMessage) (float64, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return f, true
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if v, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			return v, true
		}
	}
	return 0, false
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
