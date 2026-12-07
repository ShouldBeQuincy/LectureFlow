// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package subauth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/model"
)

// These observations have no login flow, credential or transport. A matched
// confirmation records the native lifetime passed to the existing operation.
type bindingObserver struct {
	backend
	login   chan struct{}
	matched int
}

func (b *bindingObserver) Account(context.Context) (backendAccount, error) {
	return backendAccount{login: b.login, SignedIn: b.login != nil, Label: "fixture", Since: time.Unix(42, 0)}, nil
}
func (b *bindingObserver) LogoutIfLogin(_ context.Context, expected <-chan struct{}) (backendLogout, error) {
	if expected == nil || expected != b.login {
		return backendLogout{}, ErrLoginChanged
	}
	b.matched++
	return backendLogout{HadCredential: true}, nil
}
func (*bindingObserver) Close()     {}
func (*bindingObserver) DropCache() {}

func TestLogoutBindingFollowsNativeLifetime(t *testing.T) {
	for _, ptype := range []string{model.ProviderChatGPTPlan, model.ProviderCodexCompat} {
		t.Run(ptype, func(t *testing.T) {
			p := model.Provider{ID: "fixture", Type: ptype}
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			process := func(login chan struct{}) (*Manager, *bindingObserver) {
				m := New(Options{Settings: creditProviderSettings{p}, Logger: logger})
				b := &bindingObserver{login: login}
				m.entries[p.ID] = &entry{id: p.ID, ptype: ptype, track: model.TrackOf(ptype), c: b, done: make(chan struct{})}
				t.Cleanup(m.Close)
				return m, b
			}
			view := func(m *Manager) string {
				t.Helper()
				a, err := m.Account(t.Context(), p.ID)
				if err != nil || a.State != AuthSignedIn || a.LoginBinding == "" {
					t.Fatal("signed-in view lacks a binding")
				}
				logger.Info("account", "view", a)
				if strings.Contains(fmt.Sprintf("%s %#v", a, a), a.LoginBinding) || strings.Contains(logs.String(), a.LoginBinding) {
					t.Fatal("manager diagnostic printed a binding")
				}
				return a.LoginBinding
			}
			refused := func(m *Manager, b *bindingObserver, handle string) {
				t.Helper()
				before := b.matched
				if _, err := m.LogoutIfBinding(t.Context(), p.ID, handle); !errors.Is(err, ErrLoginChanged) || b.matched != before {
					t.Fatal("ended confirmation reached logout")
				}
			}
			m, b := process(make(chan struct{}))
			first := view(m)
			if view(m) != first {
				t.Fatal("unchanged login received a different binding")
			}
			close(b.login)
			b.login = make(chan struct{})
			refused(m, b, first) // even before anyone reads the replacement account
			second := view(m)
			if first == second {
				t.Fatal("same profile in a new login reused its binding")
			}
			refused(m, b, first)
			refused(m, b, "unknown-local-binding")
			if res, err := m.LogoutIfBinding(t.Context(), p.ID, second); err != nil || !res.HadCredential || b.matched != 1 {
				t.Fatal("current confirmation did not reach the observer exactly once")
			}
			m.Close()
			again, next := process(b.login)
			refused(again, next, second)
			if view(again) == second {
				t.Fatal("a restarted manager reused the old binding")
			}
			refused(again, next, second)
		})
	}
}
