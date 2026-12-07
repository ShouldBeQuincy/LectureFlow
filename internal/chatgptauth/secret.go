// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package chatgptauth

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// secretVersion is the version of the credential JSON.
const secretVersion = 1

// secret is the credential JSON the CredentialStore keeps (sealed by the
// store). Field names are part of the stored format.
type secret struct {
	Version      int       `json:"v"`
	RefreshToken string    `json:"refresh_token"`
	ClientID     string    `json:"client_id"`               // issued to this installation; never dynamic_agent_client
	Subject      string    `json:"sub"`                     // the account's identity (ID token "sub")
	AccountLabel string    `json:"account_label,omitempty"` // display only: ID token email (else name)
	Scopes       []string  `json:"scopes"`                  // granted, sorted
	SignedInAt   time.Time `json:"signed_in_at"`            // when the user signed in
	IssuedAt     time.Time `json:"issued_at"`               // when RefreshToken was issued (sign-in or last rotation)
}

// String never shows the credential.
func (s *secret) String() string { return "[chatgpt credential]" }

// GoString is String (also for %#v).
func (s *secret) GoString() string { return s.String() }

// LogValue keeps the credential out of logs.
func (s *secret) LogValue() slog.Value { return slog.StringValue(s.String()) }

func (s *secret) hasPlanScope() bool { return slices.Contains(s.Scopes, PlanScope) }

func (s *secret) clone() *secret {
	c := *s
	c.Scopes = slices.Clone(s.Scopes)
	return &c
}

func (s *secret) marshal() ([]byte, error) { return json.Marshal(s) }

// parseSecret reads a stored credential; anything unusable is an error
// (the caller reports KindReauth: the user signs in again).
func parseSecret(b []byte) (*secret, error) {
	var s secret
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("not JSON")
	}
	switch {
	case s.Version != secretVersion:
		return nil, fmt.Errorf("version %d", s.Version)
	case s.RefreshToken == "":
		return nil, fmt.Errorf("no refresh token")
	case !validClientID(s.ClientID):
		return nil, fmt.Errorf("no usable client id")
	case s.Subject == "":
		return nil, fmt.Errorf("no subject")
	}
	slices.Sort(s.Scopes)
	return &s, nil
}

// clientIDRe: an issued client id (examples look like "oaiapp_…"; the
// format is not documented, so RFC 3986 unreserved characters and ':' are
// accepted).
var clientIDRe = regexp.MustCompile(`^[A-Za-z0-9._~:-]{1,256}$`)

// validClientID: an issued client id; never dynamic_agent_client.
func validClientID(s string) bool { return s != DynamicClientID && clientIDRe.MatchString(s) }

// accountLabel is the display label: the ID token's email, else its name;
// control characters removed, at most 254 bytes.
func accountLabel(email, name string) string {
	v := strings.TrimSpace(email)
	if v == "" {
		v = strings.TrimSpace(name)
	}
	v = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == utf8.RuneError {
			return -1
		}
		return r
	}, v)
	for len(v) > 254 {
		_, size := utf8.DecodeLastRuneInString(v)
		v = v[:len(v)-size]
	}
	return v
}

// ---- host id ----

var hostIDRe = regexp.MustCompile(`^urn:uuid:[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// validHostID: urn:uuid:<lower-case UUIDv4>, the form this package makes.
func validHostID(s string) bool { return hostIDRe.MatchString(s) }

// newHostID is urn:uuid:<UUIDv4> from crypto/rand (RFC 9562 §5.4).
func newHostID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
