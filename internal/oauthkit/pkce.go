// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package oauthkit

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"log/slog"
)

// MethodS256 is the only PKCE code challenge method this package makes
// (RFC 7636 §4.2; "plain" is never used).
const MethodS256 = "S256"

// tokenBytes is the entropy of a verifier, a state and a nonce: 32 bytes
// (RFC 7636 §4.1 recommends 32 octets), 43 base64url characters.
const tokenBytes = 32

// PKCE is one sign-in's proof key. The verifier stays in memory and goes
// only to the token endpoint; the challenge goes into the authorization URL.
type PKCE struct {
	Verifier  string
	Challenge string
	Method    string // MethodS256
}

// NewPKCE makes a fresh verifier (32 bytes from crypto/rand, base64url
// without padding: 43 characters of RFC 7636's unreserved set) and its S256
// challenge.
func NewPKCE() (PKCE, error) {
	v, err := RandomToken(tokenBytes)
	if err != nil {
		return PKCE{}, err
	}
	return PKCE{Verifier: v, Challenge: ChallengeS256(v), Method: MethodS256}, nil
}

// ChallengeS256 is BASE64URL(SHA256(ASCII(verifier))) without padding
// (RFC 7636 §4.2).
func ChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// String and LogValue never show the verifier.
func (p PKCE) String() string { return "[pkce]" }

// GoString is String (also for %#v).
func (p PKCE) GoString() string { return p.String() }

// LogValue keeps the verifier out of logs.
func (p PKCE) LogValue() slog.Value { return slog.StringValue("[pkce]") }

// RandomToken is n bytes from crypto/rand in base64url without padding;
// n must be at least 16.
func RandomToken(n int) (string, error) {
	if n < 16 {
		return "", fmt.Errorf("%w: a random token needs at least 16 bytes", ErrInvalidConfig)
	}
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("oauthkit: reading random bytes: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// NewState is a fresh state for one authorization request (32 random
// bytes).
func NewState() (string, error) { return RandomToken(tokenBytes) }

// NewNonce is a fresh OpenID Connect nonce for one authorization request
// (32 random bytes).
func NewNonce() (string, error) { return RandomToken(tokenBytes) }
