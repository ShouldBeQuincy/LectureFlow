// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package chatgptauth

import (
	"crypto/rsa"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestIDTokenChecks(t *testing.T) {
	_, other := rsaKeys(t)
	cases := []struct {
		name   string
		mutate func(hdr, claims map[string]any) (*rsa.PrivateKey, string)
		code   string
	}{
		{"bad signature", func(h, c map[string]any) (*rsa.PrivateKey, string) { return other, "" }, "bad_signature"},
		{"tampered payload", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			raw := signJWT(h, c, testKey)
			parts := strings.Split(raw, ".")
			c["sub"] = "sub_test_attacker"
			cb, _ := json.Marshal(c)
			return nil, parts[0] + "." + b64(cb) + "." + parts[2]
		}, "bad_signature"},
		{"wrong issuer", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			c["iss"] = "https://evil.example"
			return nil, ""
		}, "wrong_issuer"},
		{"issuer with trailing slash", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			c["iss"] = "https://auth.openai.com/"
			return nil, ""
		}, "wrong_issuer"},
		{"wrong audience", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			c["aud"] = "oaiapp_test_other"
			return nil, ""
		}, "wrong_audience"},
		{"audience is dynamic_agent_client", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			c["aud"] = DynamicClientID
			return nil, ""
		}, "wrong_audience"},
		{"one audience, azp of another client", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			c["azp"] = "oaiapp_test_other"
			return nil, ""
		}, "wrong_audience"},
		{"several audiences without azp", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			c["aud"] = []string{testIssuedClientID, "oaiapp_test_other"}
			return nil, ""
		}, "wrong_audience"},
		{"expired", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			c["exp"] = time.Now().Add(-time.Hour).Unix()
			return nil, ""
		}, "expired"},
		{"no exp", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			delete(c, "exp")
			return nil, ""
		}, "expired"},
		{"wrong nonce", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			c["nonce"] = "nonce_test_other"
			return nil, ""
		}, "wrong_nonce"},
		{"no nonce", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			delete(c, "nonce")
			return nil, ""
		}, "wrong_nonce"},
		{"no sub", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			delete(c, "sub")
			return nil, ""
		}, "missing_sub"},
		{"alg none", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			h["alg"] = "none"
			hb, _ := json.Marshal(h)
			cb, _ := json.Marshal(c)
			return nil, b64(hb) + "." + b64(cb) + "."
		}, "unsupported_alg"},
		{"alg HS256", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			h["alg"] = "HS256"
			return nil, hmacJWT(h, c, testKey.PublicKey.N.Bytes())
		}, "unsupported_alg"},
		{"alg RS512", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			h["alg"] = "RS512"
			return nil, ""
		}, "unsupported_alg"},
		{"alg ES256", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			h["alg"] = "ES256"
			return nil, ""
		}, "unsupported_alg"},
		{"crit header", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			h["crit"] = []string{"exp"}
			return nil, ""
		}, "unsupported_alg"},
		{"unknown kid", func(h, c map[string]any) (*rsa.PrivateKey, string) {
			h["kid"] = "test-key-unknown"
			return nil, ""
		}, "unknown_key"},
		{"not a JWT", func(h, c map[string]any) (*rsa.PrivateKey, string) { return nil, "tok_test_not_a_jwt" }, "malformed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.f.mutateID = tc.mutate
			st := h.login()
			e := wantKind(t, st.Err, KindIDToken)
			if e.Code != tc.code {
				t.Fatalf("code %q, want %q (%v)", e.Code, tc.code, e)
			}
			if !errors.Is(st.Err, ErrIDToken) {
				t.Fatal("errors.Is ErrIDToken")
			}
			if h.creds.stored(t) != nil {
				t.Fatal("credential stored")
			}
			if r := h.f.revokedTokens(); len(r) != 1 {
				t.Fatalf("unused refresh token not revoked: %v", r)
			}
			h.assertNoLeak()
		})
	}
}

func TestIDTokenSeveralAudiencesWithAzp(t *testing.T) {
	h := newHarness(t)
	h.f.mutateID = func(hdr, c map[string]any) (*rsa.PrivateKey, string) {
		c["aud"] = []string{"oaiapp_test_other", testIssuedClientID}
		c["azp"] = testIssuedClientID
		return nil, ""
	}
	if st := h.login(); st.Err != nil {
		t.Fatalf("ended %+v", st)
	}
}

func TestIDTokenLabelFallsBackToName(t *testing.T) {
	h := newHarness(t)
	h.f.mutateID = func(hdr, c map[string]any) (*rsa.PrivateKey, string) {
		delete(c, "email")
		c["name"] = "Test\u0007 User"
		return nil, ""
	}
	h.mustLogin()
	if s := h.creds.stored(t); s.AccountLabel != "Test User" {
		t.Fatalf("label %q", s.AccountLabel)
	}
}

func TestDiscoveryChecks(t *testing.T) {
	cases := []struct {
		name string
		mod  func(d map[string]any)
		code string
	}{
		{"issuer mismatch", func(d map[string]any) { d["issuer"] = "https://evil.example" }, "issuer_mismatch"},
		{"jwks on another host", func(d map[string]any) { d["jwks_uri"] = "https://evil.example/jwks" }, "foreign_host"},
		{"jwks over http", func(d map[string]any) { d["jwks_uri"] = "http://auth.openai.com/.well-known/jwks.json" }, "foreign_host"},
		{"jwks with user info", func(d map[string]any) { d["jwks_uri"] = "https://u:p@auth.openai.com/.well-known/jwks.json" }, "foreign_host"},
		{"jwks relative", func(d map[string]any) { d["jwks_uri"] = "/.well-known/jwks.json" }, "bad_endpoint"},
		{"revocation on another host", func(d map[string]any) { d["revocation_endpoint"] = "https://evil.example/revoke" }, "foreign_host"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.f.discDoc = tc.mod
			e := wantKind(t, h.login().Err, KindProtocol)
			if e.Code != tc.code {
				t.Fatalf("code %q, want %q", e.Code, tc.code)
			}
			for _, host := range h.tr.seenHosts() {
				if host != officialHost {
					t.Fatalf("request reached %q", host)
				}
			}
		})
	}
}

func TestJWKSCachedAndRefetchedForNewKey(t *testing.T) {
	h := newHarness(t)
	h.mustLogin()
	h.mustLogin()
	if n := len(h.f.requests("/.well-known/jwks.json")); n != 1 {
		t.Fatalf("JWKS fetched %d times", n)
	}
	if n := len(h.f.requests("/.well-known/openid-configuration")); n != 1 {
		t.Fatalf("discovery fetched %d times", n)
	}
	// An unknown kid soon after: not fetched again (rate limit).
	h.f.mutateID = func(hdr, c map[string]any) (*rsa.PrivateKey, string) { hdr["kid"] = "test-key-new"; return nil, "" }
	wantKind(t, h.login().Err, KindIDToken)
	if n := len(h.f.requests("/.well-known/jwks.json")); n != 1 {
		t.Fatalf("JWKS fetched %d times", n)
	}
	// Later: fetched again (the server may have rotated its keys).
	h.clock.Advance(2 * jwksMinRefetch)
	wantKind(t, h.login().Err, KindIDToken)
	if n := len(h.f.requests("/.well-known/jwks.json")); n != 2 {
		t.Fatalf("JWKS fetched %d times", n)
	}
}

func TestRSAKeyRejectsWeakKeys(t *testing.T) {
	if _, ok := rsaKey(b64(make([]byte, 128)), "AQAB"); ok {
		t.Fatal("1024-bit modulus accepted")
	}
	n := testKey.PublicKey.N.Bytes()
	if _, ok := rsaKey(b64(n), b64([]byte{2})); ok {
		t.Fatal("even exponent accepted")
	}
	if _, ok := rsaKey(b64(n), "AQAB"); !ok {
		t.Fatal("good key refused")
	}
}
