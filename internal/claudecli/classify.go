// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

import (
	"bytes"
	"encoding/base64"
	"os"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// errorPhrase maps a message of the CLI to a kind.
type errorPhrase struct {
	phrase string // matched case-insensitively, typographic apostrophes folded
	kind   Kind
}

// errorPhrases are the CLI's own messages: those marked errors.md as quoted
// on the official error reference (https://code.claude.com/docs/en/errors.md,
// read 2026-11-23 by the research for the design note, §5), those marked
// "real" from the result text of a real run (testdata/real/). The first
// match in this order wins: a sign-in problem is reported before a limit, a
// limit before a model problem. parser.failure applies them in its order
// (an unknown model and an authentication failure are recognised by the
// assistant's "error" and the HTTP status first).
//
// The documented "Invalid API key" and "API Error: 401" are not here: a run
// only gets that far when init reported apiKeySource "none" and no billing
// variable was set, so an authentication failure is the subscription's
// sign-in (KindLoginExpired), not a wrong billing path (2.1.330 with a bad
// OAuth token: "Failed to authenticate. API Error: 401 Invalid bearer
// token", api_error_status 401).
var errorPhrases = []errorPhrase{
	{"Not logged in", KindSignedOut},                           // real 2.1.328: "Not logged in · Please run /login"
	{"Login expired", KindLoginExpired},                        // errors.md
	{"You've hit your session limit", KindPlanLimit},           // errors.md
	{"weekly limit", KindPlanLimit},                            // errors.md ("You've hit your weekly limit")
	{"Opus limit", KindPlanLimit},                              // errors.md ("You've hit your Opus limit")
	{"Sonnet limit", KindPlanLimit},                            // errors.md ("You've hit your Sonnet limit")
	{"Usage credits ran out", KindPlanLimit},                   // errors.md
	{"Server is temporarily limiting requests", KindThrottled}, // errors.md
	{"Request rejected (429)", KindThrottled},                  // errors.md
	{"There's an issue with the selected model", KindBadModel}, // real 2.1.330 (an unknown model name)
	{"is not a recognized model id", KindBadModel},             // errors.md
}

// classifyText returns the kind of the first phrase found in one of texts
// (0 when none matches).
func classifyText(texts ...string) Kind {
	for _, p := range errorPhrases {
		needle := foldText(p.phrase)
		for _, t := range texts {
			if t != "" && strings.Contains(foldText(t), needle) {
				return p.kind
			}
		}
	}
	return 0
}

// foldText lowercases s and folds typographic apostrophes (’ ‘) into '.
func foldText(s string) string {
	return strings.ToLower(strings.NewReplacer("’", "'", "‘", "'").Replace(s))
}

// ---- stderr ----

const (
	// stderrTailBytes is how much of the CLI's stderr is kept (the end).
	stderrTailBytes = 64 << 10
	// detailMaxRunes caps the stderr part of an Error.Detail.
	detailMaxRunes = 500
)

// tailBuffer keeps the last n bytes written to it (an io.Writer for
// exec.Cmd.Stderr).
type tailBuffer struct {
	n int

	mu  sync.Mutex
	buf []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) >= b.n {
		b.buf = append(b.buf[:0], p[len(p)-b.n:]...)
		return len(p), nil
	}
	b.buf = append(b.buf, p...)
	if len(b.buf) > 2*b.n {
		b.buf = append(b.buf[:0], b.buf[len(b.buf)-b.n:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf
	if len(s) > b.n {
		s = s[len(s)-b.n:]
	}
	return string(s)
}

// Secrets and personal data that must not reach a detail even when the CLI
// prints them.
var (
	// Match the field name, including quoted object keys and rawHeaders pairs,
	// an environment-style name (HTTP_AUTHORIZATION, Proxy_Authorization) and
	// a name/value object ({"name":"Authorization","value":"…"}).
	reAuthField = regexp.MustCompile(`(?i)(?:\b|_)(?:proxy[-_]?)?authorization(?:` +
		// A quoted object key must close before its separator. An "="
		// inside a rawHeaders string belongs to the credential.
		`\\?["'][ \t]*,(?:[ \t]*(?:\\?"[a-z_]+\\?"|\\?'[a-z_]+\\?'|[a-z_]+)[ \t]*[:=])?|` +
		`(?:\\?["'])?[ \t]*[:=]|(?:[ \t]*,[ \t]*|[ \t]+)value[ \t]*=)[ \t]*`)
	// After a comma, a quoted array element, a stack frame or a sibling
	// field starts new context. An HTTP auth parameter uses "=", not ":".
	reAuthSibling = regexp.MustCompile(`(?i)^[ \t]+(?:\\?["']|at[ \t]+|[a-z_][a-z0-9_-]*[ \t]*:|[}\]])`)
	// A single word can be a raw token or an unrecognized scheme. Only
	// treat its continuation as credentials when it has HTTP auth syntax.
	reAuthSchemeWord   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9!#$%&'*+.^_\x60|~-]*$`)
	reAuthContinuation = regexp.MustCompile(`(?i)^[ \t]+(?:[A-Za-z0-9._~+/\-]+=*[ \t\r]*$|(?:username|nonce|credential|signature|response)[ \t]*=)`)
	reBasic            = regexp.MustCompile(`(?i)\bBasic[ \t]+([A-Za-z0-9+/]+={0,2})`)
	reURLUser          = regexp.MustCompile(`(?i)([a-z][a-z0-9+.\-]*:(?:\\*/){2})[^/?#\s"'<>]*@`)
	reSKKey            = regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{6,}`)
	reBearer           = regexp.MustCompile(`(?i)bearer[ \t]+[A-Za-z0-9._~+/=\-]+`)
	reJWT              = regexp.MustCompile(`eyJ[A-Za-z0-9_\-]{4,}\.[A-Za-z0-9_\-]{4,}\.[A-Za-z0-9_\-]*`)
	// "token": "…" (JSON) and key=…, token: …, secret=…, password=…
	reJSONSecret = regexp.MustCompile(`(?i)("[A-Za-z0-9_\-]*(?:key|token|secret|password|passwd)"\s*:\s*)"[^"]*"`)
	reKVSecret   = regexp.MustCompile(`(?i)\b([A-Za-z0-9_\-]*(?:key|token|secret|password|passwd))(\s*[=:]\s*)("[^"]*"|'[^']*'|[^\s,;&"']+)`)
	reEmail      = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	reUUID       = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	reHex        = regexp.MustCompile(`[0-9A-Fa-f]{32,}`)
	// A user directory in any spelling: C:\Users\x, C:\\Users\\x (JSON),
	// C:/Users/x, file:///C:/Users/x, /home/x, /Users/x.
	reUserDir = regexp.MustCompile(`(?i)((?:[a-z]:)?(?:\\\\|\\|/)+(?:users|home)(?:\\\\|\\|/)+)[^\\/\s"'<>:;|*?]+`)
	reSpace   = regexp.MustCompile(`\s+`)
)

// redact removes what looks like a credential (sk-… keys, Bearer tokens,
// JWTs, key=… / "token": … pairs, long hex strings), e-mail addresses,
// UUIDs, the user's home directory (as written, JSON-escaped, with forward
// slashes) and the name in any user directory from s.
func redact(s string) string {
	s = strings.ToValidUTF8(s, "?")
	s = reURLUser.ReplaceAllString(s, "$1")
	s = redactAuthorization(s)
	s = reBasic.ReplaceAllStringFunc(s, func(m string) string {
		i := strings.IndexAny(m, " \t")
		token := strings.TrimSpace(m[i:])
		plain, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(token, "="))
		if err == nil && bytes.ContainsRune(plain, ':') {
			return m[:i] + " [redacted]"
		}
		return m
	})
	s = reJWT.ReplaceAllString(s, "[jwt]")
	s = reBearer.ReplaceAllString(s, "Bearer [redacted]")
	s = reSKKey.ReplaceAllString(s, "sk-[redacted]")
	s = reJSONSecret.ReplaceAllString(s, `$1"[redacted]"`)
	s = reKVSecret.ReplaceAllString(s, "$1$2[redacted]")
	s = reEmail.ReplaceAllString(s, "[email]")
	s = reUUID.ReplaceAllString(s, "[uuid]")
	s = reHex.ReplaceAllString(s, "[hex]")
	if home, err := os.UserHomeDir(); err == nil && len(home) > 3 {
		for _, h := range []string{strings.ReplaceAll(home, `\`, `\\`), home, strings.ReplaceAll(home, `\`, "/")} {
			s = replaceFold(s, h, "~")
		}
	}
	return reUserDir.ReplaceAllString(s, "${1}[user]")
}

// An unrecognized first word could be the credential itself. Keep only
// recognizable scheme names, never arbitrary words from a raw token.
func authScheme(value string) string {
	word, _, _ := strings.Cut(strings.TrimSpace(value), " ")
	if i := strings.IndexByte(word, '\t'); i >= 0 {
		word = word[:i]
	}
	switch strings.ToLower(word) {
	case "basic", "bearer", "digest", "ntlm", "negotiate", "aws4-hmac-sha256", "custom-auth", "oauth", "dpop", "privatetoken", "scram-sha-1", "scram-sha-256":
		return word
	}
	return ""
}

// A logger quoting an entire JSON object adds one backslash before its
// delimiters and turns an escaped quote within the value into three.
func quotedAuthEnd(value, delimiter string) int {
	slashes := 0
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' {
			slashes++
			continue
		}
		if value[i] == delimiter[len(delimiter)-1] && slashes%(2*len(delimiter)) == len(delimiter)-1 {
			return i - (len(delimiter) - 1)
		}
		slashes = 0
	}
	return len(value)
}

// When the header is printed inside a quoted command argument or error
// message, its value cannot extend past the enclosing string.
func enclosingAuthQuote(prefix string) byte {
	var quote byte
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		switch {
		case quote != 0 && c == '\\':
			i++
		case quote != 0 && c == quote:
			quote = 0
		case quote == 0 && (c == '"' || c == '\'') && (i == 0 || strings.ContainsRune(" \t:=([{,", rune(prefix[i-1]))):
			quote = c
		}
	}
	return quote
}

func redactAuthorization(s string) string {
	if !reAuthField.MatchString(s) {
		return s
	}
	var b strings.Builder
	folded := false
	afterComma := false
	possibleScheme := false
	for line := range strings.SplitSeq(s, "\n") {
		indented := len(line) > 0 && (line[0] == ' ' || line[0] == '\t')
		if indented && (folded || (afterComma && !reAuthSibling.MatchString(line)) || (possibleScheme && reAuthContinuation.MatchString(line))) {
			next := strings.TrimSpace(line)
			afterComma = strings.HasSuffix(next, ",") && !strings.ContainsAny(next[:1], `"'`)
			folded, possibleScheme = false, false
			continue
		}
		folded, afterComma, possibleScheme = false, false, false
		for {
			m := reAuthField.FindStringIndex(line)
			if m == nil {
				b.WriteString(line)
				break
			}
			field, value := line[m[0]:m[1]], line[m[1]:]
			b.WriteString(line[:m[1]])
			var delimiter string
			if strings.HasPrefix(value, `\"`) || strings.HasPrefix(value, `\'`) {
				delimiter = value[:2]
			} else if len(value) > 0 && (value[0] == '"' || value[0] == '\'') {
				delimiter = value[:1]
			}
			if delimiter != "" {
				b.WriteString(delimiter)
				value = value[len(delimiter):]
			} else if !strings.ContainsAny(field, "\"'") {
				if quote := enclosingAuthQuote(line[:m[0]]); quote != 0 {
					delimiter = string(quote)
				}
			}
			end := len(value)
			if delimiter != "" {
				end = quotedAuthEnd(value, delimiter)
			}
			scheme := authScheme(value[:end])
			if scheme != "" {
				b.WriteString(scheme)
				b.WriteByte(' ')
			}
			b.WriteString("[redacted]")
			if end == len(value) {
				if delimiter == "" {
					raw := strings.TrimSpace(value)
					folded = raw == scheme
					afterComma = strings.HasSuffix(raw, ",")
					possibleScheme = scheme == "" && reAuthSchemeWord.MatchString(raw)
				}
				// Keep only the fixed recovery command from an unquoted
				// diagnostic; the rest of the line can contain credentials.
				if strings.Contains(value, ", run claude login") {
					b.WriteString(", run claude login")
				}
				break
			}
			b.WriteString(delimiter)
			line = value[end+len(delimiter):]
		}
		b.WriteByte('\n')
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// replaceFold replaces every occurrence of old in s (ASCII case-insensitive:
// Windows paths) with repl.
func replaceFold(s, old, repl string) string {
	ls, lo := strings.ToLower(s), strings.ToLower(old)
	if len(ls) != len(s) || len(lo) != len(old) {
		return strings.ReplaceAll(s, old, repl) // lowering changed the byte length: exact match only
	}
	var b strings.Builder
	for {
		i := strings.Index(ls, lo)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:i])
		b.WriteString(repl)
		s, ls = s[i+len(old):], ls[i+len(old):]
	}
}

// stderrDetail is the redacted end of the CLI's stderr, on one line, at most
// detailMaxRunes runes ("" when nothing useful is left).
func stderrDetail(raw string) string {
	s := redact(raw)
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(reSpace.ReplaceAllString(s, " "))
	if n := utf8.RuneCountInString(s); n > detailMaxRunes {
		r := []rune(s)
		s = "…" + string(r[len(r)-detailMaxRunes:])
	}
	return s
}

// reUnknownOption finds the option a commander-style parser rejected
// ("error: unknown option '--safe-mode'").
var reUnknownOption = regexp.MustCompile(`(?i)unknown option\s+['"\x60]?(-{1,2}[A-Za-z0-9][A-Za-z0-9-]{0,40})`)

// unknownOption returns the rejected option of stderr ("" when there is no
// "unknown option", ok false).
func unknownOption(stderr string) (opt string, ok bool) {
	if !strings.Contains(strings.ToLower(stderr), "unknown option") {
		return "", false
	}
	if m := reUnknownOption.FindStringSubmatch(stderr); m != nil {
		return m[1], true
	}
	return "", true
}

// reToken is what an enum-like value from the CLI must look like to be
// quoted in a detail (terminal_reason, a subtype).
var reToken = regexp.MustCompile(`^[A-Za-z0-9_.\-]{1,40}$`)

// token returns s when it is a short enum-like value, else "?".
func token(s string) string {
	if reToken.MatchString(s) {
		return s
	}
	return "?"
}

// reVersion is a version as the CLI reports it.
var reVersion = regexp.MustCompile(`^[0-9A-Za-z.+\-]{1,32}$`)

func cleanVersion(s string) string {
	if reVersion.MatchString(s) {
		return s
	}
	return ""
}
