// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"lectureflow/internal/codexauth"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// Everything past the decision is local: no request is built, no credential
// exists, and neither method inspects or stores a rejected value. The
// sentinel is the same in both cases; only the admitted lifetime changes.
type renewalDecisionSource struct {
	*codexReadCounter
	live, successor context.Context
	end             context.CancelFunc
	rotate          bool
	ready           bool // group lifetime only; no credential is needed by this decision
	label           <-chan struct{}
}

func (s *renewalDecisionSource) finishRead() error {
	if s.rotate {
		s.end()
		s.live = s.successor
	}
	if s.ready {
		return nil
	}
	return errStopCodexRead
}

func (s *renewalDecisionSource) CodexLoginMarker(context.Context, string) (<-chan struct{}, error) {
	return s.live.Done(), nil
}

func (s *renewalDecisionSource) CodexRequestCredentials(_ context.Context, _ string, expected <-chan struct{}, _ string) (codexauth.RequestCredentials, error) {
	s.grouped++
	s.label = expected
	g := codexauth.RequestCredentials{Login: s.live} // only the lifetime, not header material
	return g, s.finishRead()
}

func (s *renewalDecisionSource) Rejected(context.Context, string, string) (string, error) {
	s.rejected++
	return "", s.finishRead()
}

func TestCodexRenewalGenerationDecision(t *testing.T) {
	for _, tc := range []struct {
		name          string
		rotate, ready bool
	}{
		{"same_generation", false, true}, {"retired_during_renewal", true, true},
		{"same_generation_reader_error", false, false}, {"retired_reader_error", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, end := context.WithCancel(t.Context())
			defer end()
			next, endNext := context.WithCancel(t.Context())
			defer endNext()
			s := &renewalDecisionSource{codexReadCounter: &codexReadCounter{}, live: first, successor: next, end: end, rotate: tc.rotate, ready: tc.ready}
			tg := target{providerID: "local", ptype: model.ProviderCodexCompat}
			tk := &subToken{auth: s, providerID: tg.providerID}
			c := &HTTPClient{}
			admission, err := admitCodex(t.Context(), s, tg.providerID)
			if err != nil {
				t.Fatal(err)
			}
			d := c.codexDialect(tg, admission)(tk, responsesFields{})
			a := responsesTry{aerr: &attemptErr{kind: failStatus, status: http.StatusUnauthorized}, fail: responsesFailure{class: respClassReauth, status: http.StatusUnauthorized}}
			c.settleResponses(t.Context(), tg, callInfo{}, d, tk, &a, 0, false, nil)
			var terminal markerEndpoint
			// Only a ready decision has a continuation. Stop there, before
			// header construction; keep only local labels, never a request.
			if a.renewed {
				_, _ = terminal.stop(first.Done(), s.label, s.live.Done())
			}
			_, waiting := sched.AsProviderWait(a.wait)
			t.Logf("grouped=%d legacy=%d terminal=%d labels_match=%t needs_sign_in=%t", s.grouped, s.rejected, terminal.calls, terminal.matched, waiting)
			if s.grouped != 1 || s.rejected != 0 || s.label != first.Done() {
				t.Fatal("the renewal must use the admitted local grouped reader")
			}
			if tc.rotate {
				if terminal.calls != 0 || !waiting || codeOf(a.wait) != CodeSubSignInNeeded {
					t.Fatal("retirement must win over the reader result before any continuation")
				}
			} else if tc.ready {
				if terminal.calls != 1 || !terminal.matched || waiting {
					t.Fatal("the same-generation control must reach the local marker endpoint once")
				}
			} else if terminal.calls != 0 || !errors.Is(a.renewErr, errStopCodexRead) || waiting {
				t.Fatal("a current login retains its transient reader error without a continuation")
			}
		})
	}
}
