// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package chatgptauth

// OIDC discovery, the JWKS and the ID token checks (OpenID Connect Core
// §3.1.3.7; RFC 7515, 7517, 7518, 7519). Only RS256 is accepted: any
// other "alg" (none, HS256, …) is refused as unsupported, never let
// through.

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/url"
	"strings"
	"time"
)

// discoveryDoc is the part of the OIDC discovery document used here.
type discoveryDoc struct {
	Issuer             string `json:"issuer"`
	JWKSURI            string `json:"jwks_uri"`
	RevocationEndpoint string `json:"revocation_endpoint"`
}

// discovery is the cached discovery document (fetched again after
// discoveryTTL). Its issuer must be Endpoints.Issuer, and jwks_uri (and
// revocation_endpoint, when present) must be on the allowed origin.
func (c *Client) discovery(ctx context.Context) (discoveryDoc, error) {
	c.discMu.Lock()
	defer c.discMu.Unlock()
	if c.disc != nil && c.now().Before(c.discAt.Add(discoveryTTL)) {
		return *c.disc, nil
	}
	var d discoveryDoc
	if err := c.getJSON(ctx, c.ends.Discovery, maxDiscoveryBody, &d); err != nil {
		return discoveryDoc{}, err
	}
	if d.Issuer != c.ends.Issuer {
		return discoveryDoc{}, &Error{Kind: KindProtocol, Code: "issuer_mismatch", msg: "the discovery document names another issuer"}
	}
	if err := c.checkEndpointURL(d.JWKSURI); err != nil {
		return discoveryDoc{}, err
	}
	if d.RevocationEndpoint != "" {
		if err := c.checkEndpointURL(d.RevocationEndpoint); err != nil {
			return discoveryDoc{}, err
		}
	}
	c.disc, c.discAt = &d, c.now()
	return d, nil
}

// checkEndpointURL: an absolute URL on the allowed origin.
func (c *Client) checkEndpointURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || !u.IsAbs() {
		return &Error{Kind: KindProtocol, Code: "bad_endpoint", msg: "the discovery document names an unusable URL"}
	}
	if err := checkOrigin(u, c.origin); err != nil {
		return err
	}
	return nil
}

// jwk is one key of a JWK set (RFC 7517 §4; RSA: RFC 7518 §6.3.1).
type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
}

// signingKey is the RS256 key for kid: from the cached set (fetched again
// after jwksTTL), else from a fresh fetch (an unknown kid fetches again at
// most once per jwksMinRefetch: the server may have rotated its keys). A
// fetch that fails temporarily is tried jwksAttempts times in all.
// Without kid, a set with exactly one usable key gives that key.
func (c *Client) signingKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	c.keysMu.Lock()
	defer c.keysMu.Unlock()
	now := c.now()
	fresh := c.keys != nil && now.Before(c.keysAt.Add(jwksTTL))
	if fresh {
		if k := pickKey(c.keys, kid); k != nil {
			return k, nil
		}
		if now.Before(c.keysAt.Add(jwksMinRefetch)) {
			return nil, &Error{Kind: KindIDToken, Code: "unknown_key", msg: "the ID token is signed with an unknown key"}
		}
	}
	var keys map[string]*rsa.PublicKey
	var err error
	for attempt := 1; attempt <= jwksAttempts; attempt++ {
		if attempt > 1 {
			if serr := c.sleep(ctx, backoff(attempt-1)); serr != nil {
				return nil, classify(serr)
			}
		}
		if keys, err = c.fetchKeys(ctx); err == nil || KindOf(err) != KindTemporary {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	c.keys, c.keysAt = keys, now
	if k := pickKey(keys, kid); k != nil {
		return k, nil
	}
	return nil, &Error{Kind: KindIDToken, Code: "unknown_key", msg: "the ID token is signed with an unknown key"}
}

func pickKey(keys map[string]*rsa.PublicKey, kid string) *rsa.PublicKey {
	if kid != "" {
		return keys[kid]
	}
	if len(keys) == 1 {
		for _, k := range keys {
			return k
		}
	}
	return nil
}

func (c *Client) fetchKeys(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	d, err := c.discovery(ctx)
	if err != nil {
		return nil, err
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := c.getJSON(ctx, d.JWKSURI, maxJWKSBody, &set); err != nil {
		return nil, err
	}
	keys := map[string]*rsa.PublicKey{}
	for i, k := range set.Keys {
		if i >= 100 {
			break
		}
		if k.Kty != "RSA" || (k.Use != "" && k.Use != "sig") || (k.Alg != "" && k.Alg != "RS256") {
			continue
		}
		pub, ok := rsaKey(k.N, k.E)
		if !ok {
			continue
		}
		keys[k.Kid] = pub
	}
	return keys, nil
}

// rsaKey decodes an RSA public key; at least 2048 bits, a sane exponent.
func rsaKey(n64, e64 string) (*rsa.PublicKey, bool) {
	nb, err := base64.RawURLEncoding.DecodeString(n64)
	if err != nil || len(nb) == 0 {
		return nil, false
	}
	eb, err := base64.RawURLEncoding.DecodeString(e64)
	if err != nil || len(eb) == 0 || len(eb) > 4 {
		return nil, false
	}
	n := new(big.Int).SetBytes(nb)
	e := 0
	for _, b := range eb {
		e = e<<8 | int(b)
	}
	if n.BitLen() < 2048 || n.BitLen() > 8192 || e < 3 || e%2 == 0 {
		return nil, false
	}
	return &rsa.PublicKey{N: n, E: e}, true
}

// audience is "aud": one string or an array (RFC 7519 §4.1.3).
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*a = audience{s}
		return nil
	}
	var arr []string
	if err := json.Unmarshal(b, &arr); err != nil {
		return err
	}
	*a = arr
	return nil
}

// idClaims are the ID token claims used here.
type idClaims struct {
	Iss   string          `json:"iss"`
	Sub   string          `json:"sub"`
	Aud   audience        `json:"aud"`
	Azp   string          `json:"azp"`
	Exp   json.RawMessage `json:"exp"`
	Nonce string          `json:"nonce"`
	Email string          `json:"email"`
	Name  string          `json:"name"`
}

func idErr(code, msg string) error { return &Error{Kind: KindIDToken, Code: code, msg: msg} }

// verifyIDToken checks the ID token of a sign-in: RS256 signature with a
// key of the server's JWKS, iss = Endpoints.Issuer, aud contains clientID
// (and azp = clientID when there are several audiences or azp is present), exp in the future
// (idTokenLeeway), nonce = this sign-in's, sub present.
func (c *Client) verifyIDToken(ctx context.Context, raw, clientID, nonce string) (*idClaims, error) {
	if len(raw) > maxIDToken {
		return nil, idErr("malformed", "the ID token is too large")
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, idErr("malformed", "the ID token is not a signed JWT")
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, idErr("malformed", "the ID token's header does not decode")
	}
	var hdr struct {
		Alg  string          `json:"alg"`
		Kid  string          `json:"kid"`
		Crit json.RawMessage `json:"crit"`
	}
	if json.Unmarshal(hb, &hdr) != nil {
		return nil, idErr("malformed", "the ID token's header is not JSON")
	}
	if hdr.Alg != "RS256" {
		return nil, &Error{Kind: KindIDToken, Code: "unsupported_alg", msg: "the ID token's signature algorithm is not supported", detail: "alg " + safeCode(hdr.Alg)}
	}
	if len(hdr.Crit) > 0 {
		return nil, idErr("unsupported_alg", "the ID token has critical header parameters")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) == 0 {
		return nil, idErr("malformed", "the ID token's signature does not decode")
	}
	key, err := c.signingKey(ctx, hdr.Kid)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig) != nil {
		return nil, idErr("bad_signature", "the ID token's signature is not valid")
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, idErr("malformed", "the ID token's payload does not decode")
	}
	var cl idClaims
	dec := json.NewDecoder(bytes.NewReader(pb))
	if dec.Decode(&cl) != nil {
		return nil, idErr("malformed", "the ID token's payload is not JSON")
	}
	if cl.Iss != c.ends.Issuer {
		return nil, idErr("wrong_issuer", "the ID token was issued by another issuer")
	}
	found := false
	for _, a := range cl.Aud {
		if a == clientID {
			found = true
		}
	}
	// azp, when present, must be this client also with a single audience
	// (OIDC Core §3.1.3.7 steps 4–5).
	if !found || len(cl.Aud) > 1 && cl.Azp != clientID || cl.Azp != "" && cl.Azp != clientID {
		return nil, idErr("wrong_audience", "the ID token is meant for another client")
	}
	exp, ok := jsonNumber(cl.Exp)
	if !ok {
		return nil, idErr("expired", "the ID token has no expiry")
	}
	if !c.now().Before(time.Unix(int64(exp), 0).Add(idTokenLeeway)) {
		return nil, idErr("expired", "the ID token has expired")
	}
	if cl.Nonce == "" || subtle.ConstantTimeCompare([]byte(cl.Nonce), []byte(nonce)) != 1 {
		return nil, idErr("wrong_nonce", "the ID token's nonce is not this sign-in's")
	}
	if cl.Sub == "" {
		return nil, idErr("missing_sub", "the ID token names no account")
	}
	return &cl, nil
}
