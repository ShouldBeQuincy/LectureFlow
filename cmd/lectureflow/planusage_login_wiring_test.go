// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"path/filepath"
	"testing"

	"lectureflow/internal/config"
	"lectureflow/internal/model"
	"lectureflow/internal/subauth"
)

func TestAppNativeUsageNotifications(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	var installed *subauth.Options
	app, err := buildApp(t.Context(), cfg, AppOptions{SubAuth: func(o *subauth.Options) { installed = o }})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if installed == nil || installed.OnCodexLogin == nil || installed.OnSignedIn == nil {
		t.Fatal("missing installed sign-in notifications")
	}
	const id = "fixture"
	cache := app.PlanUsage
	first, second := make(chan struct{}), make(chan struct{})
	t.Run("unbound snapshot", func(t *testing.T) {
		cache.Note(id, model.PlanUsage{Available: true, Plan: "unbound-sample"})
		old := cache.BindNote(id)
		if _, ok := cache.Get(id); !ok || old == nil {
			t.Fatal("unbound control missing")
		}
		installed.OnCodexLogin(id, first)
		old(model.PlanUsage{Available: true, Plan: "unbound-sample"})
		if _, ok := cache.Get(id); ok {
			t.Fatal("native sign-in retained the unbound snapshot or receiver")
		}
	})
	t.Run("native and ordered notifications", func(t *testing.T) {
		cache.Note(id, model.PlanUsage{Available: true, Plan: "current-sample"})
		installed.OnCodexLogin(id, first)
		installed.OnSignedIn(id)
		if u, ok := cache.Get(id); !ok || u.Plan != "current-sample" {
			t.Fatal("duplicate notice cleared the native sample")
		}
		close(first)
		installed.OnCodexLogin(id, second)
		cache.Note(id, model.PlanUsage{Available: true, Plan: "next-sample"})
		installed.OnCodexLogin(id, first)
		installed.OnSignedIn(id)
		if u, ok := cache.Get(id); !ok || u.Plan != "next-sample" {
			t.Fatal("late notice cleared the replacement sample")
		}
	})
	t.Run("sealed entry", func(t *testing.T) {
		close(second)
		cache.Forget(id)
		installed.OnCodexLogin(id, second)
		installed.OnSignedIn(id)
		cache.Note(id, model.PlanUsage{Available: true, Plan: "closed-sample"})
		if _, ok := cache.Get(id); ok || cache.BindNote(id) != nil {
			t.Fatal("late notice reopened the sealed entry")
		}
	})
}
