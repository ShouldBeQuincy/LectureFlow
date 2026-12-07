// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package oauthkit

// The one-shot loopback redirect listener (RFC 8252 §7.3). The browser is
// sent to http://127.0.0.1:<port><path>?code=…&state=… by the provider; the
// listener:
//   - binds 127.0.0.1 only (tcp4; never "localhost", which may resolve to
//     ::1 or be redefined, and which some providers refuse);
//   - answers only GET on exactly the configured path with the Host header
//     127.0.0.1:<port> (a DNS-rebinding page sends its own host name);
//     anything else is 404 (405 for another method on the path) and does
//     not count;
//   - accepts exactly one callback: the first GET on the path that carries
//     this sign-in's state (compared in constant time; also with one of the
//     configured fixed suffixes appended, ListenConfig.StateSuffixes)
//     decides the sign-in, every later request is 404 and the listener is
//     shut down right after that answer. A GET whose state is missing,
//     repeated or wrong (a stale tab of an earlier sign-in, a page probing
//     local ports) gets the failure page and does not count, so it cannot
//     end the sign-in (a line without any part of it is logged when a
//     Logger is given); after more than maxBadCallbacks of them the sign-in
//     ends with ErrStateMismatch;
//   - stops by itself at its timeout (a *TimeoutError, errors.Is
//     ErrTimeout, with the number of ignored requests), on Close
//     (ErrClosed) and when Wait's context ends (ErrCancelled).

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultTimeout bounds a sign-in in the browser.
const DefaultTimeout = 10 * time.Minute

// LoopbackHost is the only address the listener binds and the host of its
// redirect URI.
const LoopbackHost = "127.0.0.1"

const (
	// shutdownGrace: how long the answer to the callback may take to be
	// written once the listener stopped accepting connections.
	shutdownGrace  = 5 * time.Second
	maxHeaderBytes = 16 << 10
	// maxQueryBytes caps the callback's query (an authorization response is
	// a few hundred bytes).
	maxQueryBytes = 8 << 10
	// maxBadCallbacks: GETs on the path without this sign-in's state that
	// are answered and ignored; one more ends the sign-in.
	maxBadCallbacks = 16
)

// PageText is the text of the page the browser shows after the callback;
// the caller passes it localised. Empty fields fall back to short English
// defaults. The text is HTML-escaped; it cannot add markup.
type PageText struct {
	Lang         string // BCP 47 tag for <html lang>; "" or invalid = "en"
	SuccessTitle string
	SuccessBody  string
	FailureTitle string
	FailureBody  string
}

// ListenConfig configures Listen.
type ListenConfig struct {
	// Ports are tried in order; the first that can be bound is used. Empty
	// means {0}: any free port.
	Ports []int
	// Path is the exact callback path, e.g. "/auth/callback".
	Path string
	// State is the state the authorization request carries; the callback
	// must return it exactly.
	State string
	// StateSuffixes (optional) are fixed strings a provider is known to
	// append to the state it returns: the callback's state is accepted when
	// it is exactly State, or exactly State followed by one of them (each
	// compared in constant time). Nothing else is accepted. Each suffix is
	// 1 to 128 bytes of printable ASCII.
	StateSuffixes []string
	// Timeout bounds the wait for the callback, counted from Listen
	// (0 = DefaultTimeout).
	Timeout time.Duration
	// Page is the text of the answer page.
	Page PageText
	// Logger (optional) gets one line, with no part of the request, each
	// time a request on the callback path without this sign-in's state is
	// ignored. Nil: nothing is logged.
	Logger *slog.Logger
}

// TimeoutError is the error of a sign-in that timed out (errors.Is
// ErrTimeout): Ignored is how many requests on the callback path without
// this sign-in's state were answered and ignored meanwhile (a stale tab, a
// page probing local ports, or a provider that changed the state).
type TimeoutError struct{ Ignored int }

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("oauthkit: the sign-in timed out (%d callbacks without its state were ignored)", e.Ignored)
}

// Is makes errors.Is(err, ErrTimeout) true.
func (e *TimeoutError) Is(target error) bool { return target == ErrTimeout }

// IgnoredCallbacks is the Ignored count of a *TimeoutError in err's chain
// (0 when there is none).
func IgnoredCallbacks(err error) int {
	var te *TimeoutError
	if errors.As(err, &te) {
		return te.Ignored
	}
	return 0
}

// Callback is the authorization response the browser brought back (the
// state already checked). Code is a credential until redeemed: Callback
// never prints or logs it.
type Callback struct {
	Code             string
	Error            string // RFC 6749 §4.1.2.1 error code; "" = none
	ErrorDescription string
	// Params are all query parameters of the callback (provider-specific
	// ones such as client_id or scope included).
	Params url.Values
}

// String never shows the code or the parameters.
func (c *Callback) String() string {
	if c == nil {
		return "<nil callback>"
	}
	if c.Error != "" {
		return "[callback error]"
	}
	return "[callback]"
}

// GoString is String (also for %#v).
func (c *Callback) GoString() string { return c.String() }

// LogValue keeps the code and the parameters out of logs.
func (c *Callback) LogValue() slog.Value { return slog.StringValue(c.String()) }

// Loopback is a listening one-shot redirect listener.
type Loopback struct {
	ln     net.Listener
	srv    *http.Server
	port   int
	host   string // "127.0.0.1:<port>", the only Host header accepted
	path   string
	states [][]byte // the accepted states: State, then State + each suffix
	page   PageText
	log    *slog.Logger // nil: no log

	mu       sync.Mutex
	timer    *time.Timer     // published under mu: its callback may run before AfterFunc returns
	got      bool            // the one callback arrived
	bad      int             // GETs on the path without this sign-in's state
	res      *callbackResult // the outcome, once known
	resReady chan struct{}   // closed when res is set
	stopErr  error           // why the listener stopped (nil: after the callback)
	stopOnce sync.Once
	stopped  chan struct{} // closed once the listener is closed and the answer written
}

type callbackResult struct {
	cb  *Callback
	err error
}

// Listen opens the listener. Errors: ErrInvalidConfig, ErrPortUnavailable
// (wrapping the last bind error).
func Listen(cfg ListenConfig) (*Loopback, error) {
	if cfg.Path == "" || cfg.Path[0] != '/' || strings.ContainsAny(cfg.Path, "?#") {
		return nil, fmt.Errorf("%w: the callback path must be an absolute path without query", ErrInvalidConfig)
	}
	if cfg.State == "" {
		return nil, fmt.Errorf("%w: the state is empty", ErrInvalidConfig)
	}
	states := [][]byte{[]byte(cfg.State)}
	for _, s := range cfg.StateSuffixes {
		if s == "" || len(s) > 128 || !printableASCII(s) {
			return nil, fmt.Errorf("%w: a state suffix must be 1 to 128 bytes of printable ASCII", ErrInvalidConfig)
		}
		states = append(states, []byte(cfg.State+s))
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	ports := cfg.Ports
	if len(ports) == 0 {
		ports = []int{0}
	}
	var ln net.Listener
	var lastErr error
	for _, p := range ports {
		if p < 0 || p > 65535 {
			return nil, fmt.Errorf("%w: port %d is out of range", ErrInvalidConfig, p)
		}
		l, err := net.Listen("tcp4", net.JoinHostPort(LoopbackHost, strconv.Itoa(p)))
		if err == nil {
			ln = l
			break
		}
		lastErr = err
	}
	if ln == nil {
		return nil, fmt.Errorf("%w (tried %v): %w", ErrPortUnavailable, ports, lastErr)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	l := &Loopback{
		ln:       ln,
		port:     port,
		host:     net.JoinHostPort(LoopbackHost, strconv.Itoa(port)),
		path:     cfg.Path,
		states:   states,
		page:     cfg.Page,
		log:      cfg.Logger,
		resReady: make(chan struct{}),
		stopped:  make(chan struct{}),
	}
	l.srv = &http.Server{
		Handler:           l,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       5 * time.Second,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	// The timer's callback takes l.mu (in stop), so it sees l.timer set
	// even when the timeout is shorter than this assignment.
	l.mu.Lock()
	l.timer = time.AfterFunc(cfg.Timeout, func() { l.stop(ErrTimeout) })
	l.mu.Unlock()
	go func() { _ = l.srv.Serve(ln) }()
	return l, nil
}

// Port is the bound port.
func (l *Loopback) Port() int { return l.port }

// RedirectURI is http://127.0.0.1:<port><path>.
func (l *Loopback) RedirectURI() string { return "http://" + l.host + l.path }

// Wait blocks until the callback arrived (its *Callback, or
// ErrStateMismatch / ErrMalformedCallback), the timeout passed (a
// *TimeoutError, errors.Is ErrTimeout), Close was called (ErrClosed) or
// ctx ended (ErrCancelled; a deadline of ctx is a *TimeoutError too). The
// listener is closed when Wait returns. Wait may be called again and
// returns the same outcome.
func (l *Loopback) Wait(ctx context.Context) (*Callback, error) {
	select {
	case <-l.resReady:
	case <-l.stopped:
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			l.stop(ErrTimeout)
		} else {
			l.stop(ErrCancelled)
		}
	}
	<-l.stopped
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.res == nil {
		err := l.stopErr
		switch err {
		case nil:
			err = ErrClosed
		case ErrTimeout:
			err = &TimeoutError{Ignored: l.bad}
		}
		l.res = &callbackResult{err: err}
		close(l.resReady)
	}
	return l.res.cb, l.res.err
}

// Close stops the listener and waits until it is closed; a Wait in
// progress returns ErrClosed (unless the callback arrived first).
func (l *Loopback) Close() error {
	l.stop(ErrClosed)
	<-l.stopped
	return nil
}

// stop closes the listener (no new connection is accepted from here on)
// and lets an answer in progress finish within shutdownGrace; the first
// cause wins (nil: the callback arrived). It returns at once; stopped is
// closed when the listener is closed.
func (l *Loopback) stop(cause error) {
	l.stopOnce.Do(func() {
		l.mu.Lock()
		l.stopErr = cause
		t := l.timer
		l.mu.Unlock()
		if t != nil {
			t.Stop()
		}
		_ = l.ln.Close() // also when Serve has not registered it yet
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
			defer cancel()
			if err := l.srv.Shutdown(ctx); err != nil {
				_ = l.srv.Close()
			}
			close(l.stopped)
		}()
	})
}

// ServeHTTP answers the browser.
func (l *Loopback) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setPageHeaders(w.Header())
	if r.Host != l.host || r.URL.EscapedPath() != l.path {
		writePlain(w, http.StatusNotFound, "404 page not found")
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writePlain(w, http.StatusMethodNotAllowed, "405 method not allowed")
		return
	}
	l.mu.Lock()
	if l.got || l.res != nil {
		l.mu.Unlock()
		writePlain(w, http.StatusNotFound, "404 page not found")
		return
	}
	res, counts := l.judge(r.URL.RawQuery)
	if !counts {
		l.bad++
		bad := l.bad
		if l.log != nil {
			l.log.Info("oauthkit: a request on the callback path without this sign-in's state was ignored", "ignored", bad)
		}
		if bad <= maxBadCallbacks {
			l.mu.Unlock()
			writePage(w, http.StatusBadRequest, l.page, false)
			return
		}
		res = callbackResult{err: ErrStateMismatch}
	}
	l.got = true
	l.mu.Unlock()

	ok := res.err == nil && res.cb.Error == ""
	w.Header().Set("Connection", "close")
	if ok {
		writePage(w, http.StatusOK, l.page, true)
	} else {
		writePage(w, http.StatusBadRequest, l.page, false)
	}
	if f, isFlusher := w.(http.Flusher); isFlusher {
		f.Flush()
	}
	l.mu.Lock()
	if l.res == nil {
		l.res = &res
		close(l.resReady)
	}
	l.mu.Unlock()
	go l.stop(nil) // Shutdown waits for this handler: never from inside it
}

// judge reads an authorization response (RFC 6749 §4.1.2, §4.1.2.1).
// counts is false when the request does not carry exactly this sign-in's
// state (it is then answered and ignored); with the state, the response
// decides the sign-in: its callback, or ErrMalformedCallback.
func (l *Loopback) judge(rawQuery string) (res callbackResult, counts bool) {
	if len(rawQuery) > maxQueryBytes {
		return callbackResult{}, false
	}
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return callbackResult{}, false
	}
	sts := q["state"]
	if len(sts) != 1 || sts[0] == "" {
		return callbackResult{}, false
	}
	match := 0
	for _, want := range l.states {
		match |= subtle.ConstantTimeCompare([]byte(sts[0]), want)
	}
	if match != 1 {
		return callbackResult{}, false
	}
	// A repeated parameter is not a valid response (RFC 6749 §3.1).
	for _, k := range []string{"code", "error", "error_description"} {
		if len(q[k]) > 1 {
			return callbackResult{err: ErrMalformedCallback}, true
		}
	}
	cb := &Callback{Code: q.Get("code"), Error: q.Get("error"), ErrorDescription: q.Get("error_description"), Params: q}
	if cb.Error == "" && cb.Code == "" {
		return callbackResult{err: ErrMalformedCallback}, true
	}
	return callbackResult{cb: cb}, true
}

// ---- the answer page ----

// pageStyle is the page's only style; its hash is in the CSP, so nothing
// else (no script, no external resource, no other style) can run or load.
const pageStyle = `body{margin:0;padding:48px 16px;font:16px/1.5 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;background:#f5f7fa;color:#1c2733}` +
	`main{max-width:32rem;margin:0 auto}h1{font-size:1.25rem;margin:0 0 .5rem}p{margin:0}` +
	`@media (prefers-color-scheme:dark){body{background:#12171d;color:#e3e9f0}}`

// PageCSP is the Content-Security-Policy of every answer of the listener.
var PageCSP = func() string {
	sum := sha256.Sum256([]byte(pageStyle))
	return "default-src 'none'; style-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) +
		"'; img-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
}()

func setPageHeaders(h http.Header) {
	h.Set("Cache-Control", "no-store")
	h.Set("Pragma", "no-cache")
	h.Set("Content-Security-Policy", PageCSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
}

func writePlain(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, text+"\n")
}

func writePage(w http.ResponseWriter, status int, t PageText, ok bool) {
	title, body := t.FailureTitle, t.FailureBody
	defTitle, defBody := "Sign-in failed", "Return to LectureFlow to see what happened. You can close this tab."
	if ok {
		title, body = t.SuccessTitle, t.SuccessBody
		defTitle, defBody = "Sign-in received", "Return to LectureFlow. You can close this tab."
	}
	if strings.TrimSpace(title) == "" {
		title = defTitle
	}
	if strings.TrimSpace(body) == "" {
		body = defBody
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, renderPage(pageLang(t.Lang), title, body))
}

func renderPage(lang, title, body string) string {
	var b strings.Builder
	b.WriteString(`<!doctype html><html lang="`)
	b.WriteString(lang)
	b.WriteString(`"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">`)
	b.WriteString(`<meta name="referrer" content="no-referrer"><title>`)
	b.WriteString(html.EscapeString(title))
	b.WriteString(`</title><style>`)
	b.WriteString(pageStyle)
	b.WriteString(`</style></head><body><main><h1>`)
	b.WriteString(html.EscapeString(title))
	b.WriteString(`</h1><p>`)
	b.WriteString(html.EscapeString(body))
	b.WriteString(`</p></main></body></html>`)
	return b.String()
}

// printableASCII: every byte is 0x20–0x7e.
func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// pageLang keeps a BCP 47-looking tag (letters, digits, '-', at most 35
// bytes); anything else is "en".
func pageLang(s string) string {
	if s == "" || len(s) > 35 {
		return "en"
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c == '-' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return "en"
		}
	}
	return s
}
