// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/chatgptauth"
	"lectureflow/internal/config"
	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/oauthkit"
	"lectureflow/internal/subauth"
	"lectureflow/internal/tariff"
)

// noNetwork refuses every request: these tests never reach OpenAI.
type noNetwork struct{}

func (noNetwork) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		r.Body.Close()
	}
	return nil, errors.New("test: no network")
}

// A damaged built-in public price table stops the start with a clear
// error, before the data directory is touched.
func TestBuildAppStopsOnBrokenPublicPrices(t *testing.T) {
	prev := builtinPublicPrices
	t.Cleanup(func() { builtinPublicPrices = prev })
	builtinPublicPrices = func() (*tariff.PublicPrices, error) {
		return nil, errors.New("tariff: the embedded public_prices.json: openai: gpt-test: input: negative")
	}
	cfg := config.Default()
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	llmtest.New(t).Configure(cfg)
	app, err := buildApp(context.Background(), cfg, AppOptions{})
	if err == nil {
		app.Close()
		t.Fatal("started with a broken price table")
	}
	for _, want := range []string{"公开价目表", "public price table", tariff.CodeInvalidPublicPrices, "gpt-test"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err.Error(), want)
		}
	}
	if _, err := os.Stat(cfg.DataDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the data directory was touched: %v", err)
	}
	// the real table is fine
	builtinPublicPrices = prev
	if err := checkPublicPrices(); err != nil {
		t.Fatal(err)
	}
}

// The sign-in manager is built with the app: its changes reach OnChange
// (the hub), a provider deleted in the settings loses its client (and a
// sign-in in progress), and the app's stop closes it.
func TestBuildAppWiresSubAuth(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cfg := config.Default()
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	llmtest.New(t).Configure(cfg) // never the real API
	changed := make(chan string, 64)
	app, err := buildApp(ctx, cfg, AppOptions{SubAuth: func(o *subauth.Options) {
		hub := o.OnChange
		if hub == nil || o.Store == nil || o.Settings == nil {
			t.Error("the manager is not wired to the hub, the store and the settings")
		}
		o.OnChange = func(id string) {
			hub(id)
			select {
			case changed <- id:
			default:
			}
		}
		o.ChatGPT = func(_ string, c *chatgptauth.Config) { c.Transport = noNetwork{} }
	}})
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			app.Close()
		}
	}()
	if app.Subs == nil {
		t.Fatal("no sign-in manager")
	}
	for _, id := range []string{"plan1", "plan2"} {
		p := model.Provider{ID: id, Name: "ChatGPT " + id, Type: model.ProviderChatGPTPlan, MaxConcurrency: 2, RPM: 60, BalanceAPI: model.BalanceNone}
		if err := app.Store.InsertProvider(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.Settings.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if a, err := app.Subs.Account(ctx, "plan1"); err != nil || a.State != subauth.AuthNone {
		t.Fatalf("account %v %v", a, err)
	}
	// starting a sign-in reaches no server: only the loopback listener opens
	st, err := app.Subs.StartLogin(ctx, "plan1", oauthkit.PageText{})
	if err != nil || st.State != subauth.LoginWaiting {
		t.Fatalf("StartLogin %v %v", st, err)
	}
	select {
	case id := <-changed:
		if id != "plan1" {
			t.Fatalf("OnChange %q", id)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no OnChange for the sign-in")
	}
	if _, err := app.Settings.DeleteProvider(ctx, "plan1"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for app.Subs.LoginStatus("plan1").State != subauth.LoginIdle {
		if time.Now().After(deadline) {
			t.Fatalf("the deleted provider's sign-in is still %v", app.Subs.LoginStatus("plan1"))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := app.Subs.Token(ctx, "plan1"); subauth.KindOf(err) != subauth.KindUnknownProvider {
		t.Fatalf("Token after the deletion: %v", err)
	}

	if a, err := app.Subs.Account(ctx, "plan2"); err != nil || a.State != subauth.AuthNone {
		t.Fatalf("plan2 %v %v", a, err)
	}
	app.Close()
	closed = true
	if _, err := app.Subs.Token(ctx, "plan2"); subauth.KindOf(err) != subauth.KindClosed {
		t.Fatalf("after the app's stop: %v", err)
	}
}
