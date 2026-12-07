// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package state

// oai-step5: RoleConfigured's credential check by capability.

import (
	"fmt"
	"testing"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
	"lectureflow/internal/settings"
)

func (f *fixture) providerOf(name, typ, baseURL, key string) model.Provider {
	f.t.Helper()
	p := model.Provider{ID: db.NewID(), Name: name, Type: typ, BaseURL: baseURL, APIKey: key,
		MaxConcurrency: 4, RPM: 60, BalanceAPI: model.BalanceNone}
	if err := f.st.InsertProvider(f.ctx, p); err != nil {
		f.t.Fatal(err)
	}
	return p
}

// For the API-key types the answer is the former
// p.APIKey != "" || isLocalURL(p.BaseURL) on every sample.
func TestRoleConfiguredAPIKeyUnchanged(t *testing.T) {
	f := newFixture(t)
	n := 0
	for _, typ := range []string{model.ProviderOpenAI, model.ProviderAnthropic} {
		for _, key := range []string{"", "sk-test-not-a-real-key"} {
			for _, base := range []string{"https://api.example.test/v1", "http://localhost:11434/v1", "http://127.0.0.1:8080",
				"http://[::1]:8080", "http://app.localhost:3000", "https://localhost.example.test"} {
				n++
				p := f.providerOf(fmt.Sprintf("P%d", n), typ, base, key)
				f.setRole(model.RoleOrganizer, p.ID, "m")
				got, err := RoleConfigured(f.ctx, f.st, model.RoleOrganizer)
				if err != nil {
					t.Fatal(err)
				}
				if want := p.APIKey != "" || isLocalURL(p.BaseURL); got != want {
					t.Errorf("%s key=%v %s: %v, want %v", typ, key != "", base, got, want)
				}
			}
		}
	}
}

// A type with an OAuth track: configured while the provider has a stored
// credential, also asked inside a transaction (the one connection);
// a sign-in LectureFlow keeps no credential for (the CLI): configured.
func TestRoleConfiguredSignIn(t *testing.T) {
	f := newFixture(t)
	check := func(what string, want bool) {
		t.Helper()
		got, err := RoleConfigured(f.ctx, f.st, model.RoleChapters)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s: RoleConfigured = %v, want %v", what, got, want)
		}
		var inTx bool
		if err := f.st.Tx(f.ctx, func(tx db.Store) error {
			var err error
			inTx, err = RoleConfigured(f.ctx, tx, model.RoleChapters)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if inTx != want {
			t.Errorf("%s in a transaction: %v, want %v", what, inTx, want)
		}
	}
	oc := f.st.(db.OAuthCredentialStore)
	f.confirmExperimental(model.ProviderCodexCompat) // TestRoleConfiguredUnconfirmedExperimental has the other case
	for _, tc := range []struct{ typ, track string }{
		{model.ProviderChatGPTPlan, model.TrackSIWC},
		{model.ProviderCodexCompat, model.TrackCodex},
	} {
		p := f.providerOf("Sub "+tc.typ, tc.typ, "", "")
		f.setRole(model.RoleChapters, p.ID, "m")
		check(tc.typ+" signed out", false)
		if err := oc.PutOAuthCredential(f.ctx, db.OAuthCredential{ProviderID: p.ID, Track: tc.track,
			Secret: []byte(`{"refresh_token":"tok_test_state_1f2e"}`)}); err != nil {
			t.Fatal(err)
		}
		check(tc.typ+" signed in", true)
		if err := oc.DeleteOAuthCredential(f.ctx, p.ID); err != nil {
			t.Fatal(err)
		}
		check(tc.typ+" signed out again", false)
	}
	cli := f.providerOf("CLI", model.ProviderClaudeCLI, "", "")
	f.setRole(model.RoleChapters, cli.ID, "opus")
	check("claude_cli", true)
	// a Store that keeps no OAuth credentials has none
	plan := f.providerOf("Plan", model.ProviderChatGPTPlan, "", "")
	if err := oc.PutOAuthCredential(f.ctx, db.OAuthCredential{ProviderID: plan.ID, Track: model.TrackSIWC,
		Secret: []byte(`{"refresh_token":"tok_test_state_77aa"}`)}); err != nil {
		t.Fatal(err)
	}
	f.setRole(model.RoleChapters, plan.ID, "m")
	if ok, err := RoleConfigured(f.ctx, bareStore{f.st}, model.RoleChapters); err != nil || ok {
		t.Fatalf("bare store: %v %v", ok, err)
	}
}

// bareStore hides every optional method of the store it wraps.
type bareStore struct{ db.Store }

// confirmExperimental stores the confirmation of the current risk notice of
// ptype, as settings.AckExperimental writes it.
func (f *fixture) confirmExperimental(ptype string) {
	f.t.Helper()
	v := fmt.Sprintf(`{"at":%q,"text_version":%d}`, db.Now(), settings.ExperimentalTextVersion)
	if err := f.st.SetKV(f.ctx, settings.KVExperimentalAckPrefix+ptype+".ack", v); err != nil {
		f.t.Fatal(err)
	}
}

// R104 S4: a provider of an Experimental type is not configured while the
// database holds no confirmation of the current notice (one that came with
// an imported database), signed in or not; also inside a transaction.
func TestRoleConfiguredUnconfirmedExperimental(t *testing.T) {
	f := newFixture(t)
	p := f.providerOf("Imported Codex", model.ProviderCodexCompat, "", "")
	if err := f.st.(db.OAuthCredentialStore).PutOAuthCredential(f.ctx, db.OAuthCredential{ProviderID: p.ID, Track: model.TrackCodex,
		Secret: []byte(`{"refresh_token":"tok_test_state_5c3b"}`)}); err != nil {
		t.Fatal(err)
	}
	f.setRole(model.RoleOrganizer, p.ID, "m")
	check := func(what string, want bool) {
		t.Helper()
		got, err := RoleConfigured(f.ctx, f.st, model.RoleOrganizer)
		if err != nil || got != want {
			t.Errorf("%s: %v %v, want %v", what, got, err, want)
		}
		var inTx bool
		if err := f.st.Tx(f.ctx, func(tx db.Store) error {
			var err error
			inTx, err = RoleConfigured(f.ctx, tx, model.RoleOrganizer)
			return err
		}); err != nil || inTx != want {
			t.Errorf("%s in a transaction: %v %v, want %v", what, inTx, err, want)
		}
	}
	check("no confirmation", false)
	old := fmt.Sprintf(`{"at":"2026-11-23T10:00:00Z","text_version":%d}`, settings.ExperimentalTextVersion-1)
	if err := f.st.SetKV(f.ctx, settings.KVExperimentalAckPrefix+model.ProviderCodexCompat+".ack", old); err != nil {
		t.Fatal(err)
	}
	check("an older text's confirmation", false)
	if credential, err := f.st.(db.OAuthCredentialStore).GetOAuthCredential(f.ctx, p.ID, model.TrackCodex); err != nil || len(credential.Secret) == 0 {
		t.Fatalf("stale notice must preserve sign-in: %+v %v", credential, err)
	}
	f.confirmExperimental(model.ProviderCodexCompat)
	check("confirmed", true)
}

// state reads the confirmation with the rules of settings (it cannot
// import settings): the same key, the same notice text version, the same
// answer for every stored value.
func TestExperimentalAckSameAsSettings(t *testing.T) {
	if experimentalTextVersion != settings.ExperimentalTextVersion || kvExperimentalAckPrefix != settings.KVExperimentalAckPrefix {
		t.Fatalf("state %d %q, settings %d %q", experimentalTextVersion, kvExperimentalAckPrefix,
			settings.ExperimentalTextVersion, settings.KVExperimentalAckPrefix)
	}
	f := newFixture(t)
	if err := f.st.SetKV(f.ctx, model.KVSettingsImported, "1"); err != nil {
		t.Fatal(err)
	}
	svc, err := settings.Open(f.ctx, f.st, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, ptype := range model.ProviderTypes {
		if !model.CapsFor(ptype).Experimental {
			continue
		}
		key := settings.KVExperimentalAckPrefix + ptype + ".ack"
		cur := settings.ExperimentalTextVersion
		rec := func(at string, v int) string { return fmt.Sprintf(`{"at":%q,"text_version":%d}`, at, v) }
		for _, v := range []string{
			"", " ", "not json", "null", "[]", `{}`, `{"text_version":1}`,
			rec("2026-11-23T10:00:00Z", 0), rec("2026-11-23T10:00:00Z", -1),
			rec("2026-11-23T10:00:00Z", cur), rec("2026-11-23T18:00:00+08:00", cur), rec("2026-11-23 10:00:00", cur),
			rec("yesterday", cur), rec("2026-11-23T10:00:00Z", cur-1), rec("2026-11-23T10:00:00Z", cur+1),
			`{"at":"2026-11-23T10:00:00Z","text_version":"1"}`, `{"at":"2026-11-23T10:00:00Z","text_version":1,"extra":true}`,
		} {
			if err := f.st.SetKV(f.ctx, key, v); err != nil {
				t.Fatal(err)
			}
			if err := svc.Load(f.ctx); err != nil {
				t.Fatal(err)
			}
			want, _ := svc.ExperimentalAcked(ptype)
			got, err := experimentalAcked(f.ctx, f.st, ptype)
			if err != nil || got != want {
				t.Errorf("%s %q: state %v %v, settings %v", ptype, v, got, err, want)
			}
		}
		// what AckExperimental writes
		if err := svc.AckExperimental(f.ctx, ptype, settings.ExperimentalTextVersion); err != nil {
			t.Fatal(err)
		}
		if got, err := experimentalAcked(f.ctx, f.st, ptype); err != nil || !got {
			t.Errorf("%s after AckExperimental: %v %v", ptype, got, err)
		}
	}
}
