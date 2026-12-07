// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package oauthkit

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"testing"
)

// RFC 7636 Appendix B.
func TestChallengeS256RFC7636Vector(t *testing.T) {
	got := ChallengeS256("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")
	if want := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"; got != want {
		t.Fatalf("challenge = %q, want %q", got, want)
	}
}

var unreserved43 = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

func TestNewPKCE(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		p, err := NewPKCE()
		if err != nil {
			t.Fatal(err)
		}
		if !unreserved43.MatchString(p.Verifier) {
			t.Fatalf("verifier %q is not 43..128 unreserved characters", p.Verifier)
		}
		if p.Method != MethodS256 || p.Challenge != ChallengeS256(p.Verifier) {
			t.Fatalf("bad pkce %#v", p)
		}
		if seen[p.Verifier] {
			t.Fatal("verifier repeated")
		}
		seen[p.Verifier] = true
	}
}

func TestStateAndNonceAreFreshAndLong(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		s, err := NewState()
		if err != nil {
			t.Fatal(err)
		}
		n, err := NewNonce()
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range []string{s, n} {
			if len(v) < 43 || seen[v] {
				t.Fatalf("token %q too short or repeated", v)
			}
			seen[v] = true
		}
	}
	if _, err := RandomToken(8); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("RandomToken(8) err = %v", err)
	}
}

func TestPKCENeverPrinted(t *testing.T) {
	p, _ := NewPKCE()
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "pkce", p)
	for _, s := range []string{fmt.Sprint(p), fmt.Sprintf("%+v", p), fmt.Sprintf("%#v", p), buf.String()} {
		if strings.Contains(s, p.Verifier) {
			t.Fatalf("verifier printed: %s", s)
		}
	}
}
