// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexauth

// Reading the claims of the ID token and the access token. The Codex CLI
// decodes their payloads without checking a signature (UPSTREAM.md: it
// has no JWKS step); the tokens come straight from the token endpoint over
// TLS. This package does the same and is not looser: the claims are read,
// never trusted for anything but what the CLI uses them for (the account
// id of the requests, the plan and email shown, the access token's exp as
// the moment to refresh).

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"
)

// maxJWT caps a token whose payload is decoded.
const maxJWT = 32 << 10

// The claim namespaces of OpenAI's tokens.
const (
	claimAuth    = "https://api.openai.com/auth"
	claimProfile = "https://api.openai.com/profile"
)

// jwtPayload decodes the payload (the second part) of a compact JWS into
// its top-level claims; ok is false when raw is not one.
func jwtPayload(raw string) (map[string]json.RawMessage, bool) {
	if raw == "" || len(raw) > maxJWT {
		return nil, false
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 || parts[1] == "" {
		return nil, false
	}
	p := strings.TrimRight(parts[1], "=")
	b, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil {
		return nil, false
	}
	var claims map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(b))
	if dec.Decode(&claims) != nil || claims == nil {
		return nil, false
	}
	return claims, true
}

// jsonString is raw when it is a JSON string, else "".
func jsonString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// jsonObject is raw's members when it is a JSON object (nil otherwise).
func jsonObject(raw json.RawMessage) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

// jsonTrue: raw is true, or the string "true" (any case).
func jsonTrue(raw json.RawMessage) bool {
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b
	}
	return strings.EqualFold(strings.TrimSpace(jsonString(raw)), "true")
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

// idInfo is what an ID token tells about the account.
type idInfo struct {
	AccountID string // chatgpt_account_id
	UserID    string // chatgpt_user_id, else user_id
	Plan      string // chatgpt_plan_type, "" when none
	Label     string // email, else the profile's email
	FedRAMP   bool   // chatgpt_account_is_fedramp
}

// String never shows the claims.
func (i *idInfo) String() string { return "[id token claims]" }

// GoString is String (also for %#v).
func (i *idInfo) GoString() string { return i.String() }

// LogValue keeps the claims out of logs.
func (i *idInfo) LogValue() slog.Value { return slog.StringValue(i.String()) }

// parseIDToken reads an ID token's claims (UPSTREAM.md, the claims the
// Codex CLI reads). Errors (KindIDToken): malformed (not a JWT with a JSON
// payload), no_account_id (no chatgpt_account_id: the requests cannot be
// made), bad_account_id (not a value a header can carry).
func parseIDToken(raw string) (*idInfo, error) {
	claims, ok := jwtPayload(raw)
	if !ok {
		return nil, &Error{Kind: KindIDToken, Code: "malformed", msg: "the ID token is not a JWT with a readable payload"}
	}
	auth := jsonObject(claims[claimAuth])
	info := &idInfo{}
	if auth != nil {
		info.AccountID = jsonString(auth["chatgpt_account_id"])
		info.UserID = jsonString(auth["chatgpt_user_id"])
		if info.UserID == "" {
			info.UserID = jsonString(auth["user_id"])
		}
		info.Plan = cleanPlan(jsonString(auth["chatgpt_plan_type"]))
		info.FedRAMP = jsonTrue(auth["chatgpt_account_is_fedramp"])
	}
	info.UserID = cleanID(info.UserID)
	email := jsonString(claims["email"])
	if email == "" {
		if p := jsonObject(claims[claimProfile]); p != nil {
			email = jsonString(p["email"])
		}
	}
	info.Label = accountLabel(email)
	switch {
	case info.AccountID == "":
		return nil, &Error{Kind: KindIDToken, Code: "no_account_id", msg: "the ID token names no ChatGPT account id"}
	case !validAccountID(info.AccountID):
		return nil, &Error{Kind: KindIDToken, Code: "bad_account_id", msg: "the ID token's ChatGPT account id is not usable"}
	}
	return info, nil
}

// accessExpiry is the access token's exp claim (Unix seconds), when the
// token is a JWT that has one.
func accessExpiry(raw string) (time.Time, bool) {
	claims, ok := jwtPayload(raw)
	if !ok {
		return time.Time{}, false
	}
	f, ok := jsonNumber(claims["exp"])
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 || f > 1e11 {
		return time.Time{}, false
	}
	return time.Unix(int64(f), 0), true
}
