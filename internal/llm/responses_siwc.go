// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
package llm

import (
	"context"
	"errors"
)

// siwcRequestAuth supplies the lifetime associated with an official sign-in.
type siwcRequestAuth interface {
	SIWCLoginMarker(context.Context, string) (<-chan struct{}, error)
	SIWCRequestToken(context.Context, string, <-chan struct{}, string) (string, error)
}

var errSIWCLoginChanged = errors.New("subscription sign-in changed")

type siwcSession struct {
	source siwcRequestAuth
	id     string
	login  <-chan struct{}
}

func admitSIWC(ctx context.Context, source siwcRequestAuth, id string) (*siwcSession, error) {
	login, err := authCall(ctx, subAuthTimeout, func(ctx context.Context) (<-chan struct{}, error) { return source.SIWCLoginMarker(ctx, id) })
	if err != nil {
		return nil, err
	}
	s := &siwcSession{source: source, id: id, login: login}
	return s, s.check()
}

func (s *siwcSession) check() error {
	if s.login == nil {
		return errSIWCLoginChanged
	}
	select {
	case <-s.login:
		return errSIWCLoginChanged
	default:
		return nil
	}
}

func (s *siwcSession) read(ctx context.Context, rejected string) (string, error) {
	if err := s.check(); err != nil {
		return "", err
	}
	tok, err := s.source.SIWCRequestToken(ctx, s.id, s.login, rejected)
	if changed := s.check(); changed != nil {
		return "", changed
	}
	return tok, err
}
