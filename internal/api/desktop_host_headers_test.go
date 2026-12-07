// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package api

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestDesktopRejectsDuplicateHostWithoutAccess(t *testing.T) {
	clearDiagnosticTestEnv(t)
	e := newDesktopEnv(t, &DesktopOptions{Token: testToken})
	addr := e.ts.Listener.Addr().String()
	for _, tc := range []struct {
		name, first, second, token string
		want                       int
	}{
		{"foreign host first", "other.example.invalid", addr, testToken, http.StatusForbidden},
		{"no token", addr, "other.example.invalid", "", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			var request strings.Builder
			fmt.Fprintf(&request, "GET /api/courses HTTP/1.1\r\nHost: %s\r\nHost: %s\r\n", tc.first, tc.second)
			if tc.token != "" {
				fmt.Fprintf(&request, "%s: %s\r\n", TokenHeader, tc.token)
			}
			request.WriteString("Connection: close\r\n\r\n")
			if _, err := fmt.Fprint(conn, request.String()); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Errorf("status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}
