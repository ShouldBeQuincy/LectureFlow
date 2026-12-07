// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexauth

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// secretVersion is the version of the credential JSON.
const secretVersion = 1

// secret is the credential JSON the CredentialStore keeps (sealed by the
// store, bound to provider id + track "codex"). Field names are part of
// the stored format. Access tokens and the raw ID token are never stored:
// only what the requests and the settings page need.
type secret struct {
	Version      int    `json:"v"`
	RefreshToken string `json:"refresh_token"`
	// ClientID is the client the refresh token belongs to (always the
	// ClientID constant; a credential of another client is not usable).
	ClientID string `json:"client_id"`
	// AccountID is the ID token's chatgpt_account_id: the requests'
	// chatgpt-account-id header. Sensitive.
	AccountID string `json:"account_id"`
	// UserID is the ID token's chatgpt_user_id (else user_id); with
	// AccountID it tells one account from another. Sensitive.
	UserID string `json:"user_id,omitempty"`
	// Plan is the ID token's chatgpt_plan_type (plus, pro, team, …), ""
	// when it had none.
	Plan string `json:"plan,omitempty"`
	// AccountLabel is for display only: the ID token's email.
	AccountLabel string    `json:"account_label,omitempty"`
	SignedInAt   time.Time `json:"signed_in_at"` // when the user signed in
	IssuedAt     time.Time `json:"issued_at"`    // when RefreshToken was issued (sign-in or last rotation)
}

// String never shows the credential.
func (s *secret) String() string { return "[codex credential]" }

// GoString is String (also for %#v).
func (s *secret) GoString() string { return s.String() }

// LogValue keeps the credential out of logs.
func (s *secret) LogValue() slog.Value { return slog.StringValue(s.String()) }

func (s *secret) clone() *secret {
	c := *s
	return &c
}

func (s *secret) marshal() ([]byte, error) { return json.Marshal(s) }

// sameAccount: o names the same account as s (the account id, and the
// user id when both know one).
func (s *secret) sameAccount(accountID, userID string) bool {
	return s.AccountID == accountID && (s.UserID == "" || userID == "" || s.UserID == userID)
}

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
	case s.ClientID != ClientID:
		return nil, fmt.Errorf("another client")
	case !validAccountID(s.AccountID):
		return nil, fmt.Errorf("no usable account id")
	}
	s.UserID = cleanID(s.UserID)
	s.Plan = cleanPlan(s.Plan)
	s.AccountLabel = accountLabel(s.AccountLabel)
	return &s, nil
}

// validAccountID: a value the chatgpt-account-id header can carry: 1 to
// 256 bytes of visible ASCII (its format is not documented).
func validAccountID(s string) bool {
	if s == "" || len(s) > 256 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// cleanID is s when it is a usable identifier (as validAccountID), else "".
func cleanID(s string) string {
	if validAccountID(s) {
		return s
	}
	return ""
}

// cleanPlan is the plan type in lower case when it looks like one (letters,
// digits, _ - ., at most 64), else "".
func cleanPlan(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || len(s) > 64 {
		return ""
	}
	for _, r := range s {
		if !(r == '_' || r == '-' || r == '.' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			return ""
		}
	}
	return s
}

// accountLabel is the display label (the ID token's email): control
// characters removed, at most 254 bytes.
func accountLabel(email string) string {
	v := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == utf8.RuneError {
			return -1
		}
		return r
	}, strings.TrimSpace(email))
	for len(v) > 254 {
		_, size := utf8.DecodeLastRuneInString(v)
		v = v[:len(v)-size]
	}
	return v
}
