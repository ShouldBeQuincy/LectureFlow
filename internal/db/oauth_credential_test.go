// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package db

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/secrets"
)

// Fake values only (never real tokens or accounts).
const (
	oauthTok1 = "tok_test_refresh_first_5d1c0a77"
	oauthTok2 = "tok_test_refresh_second_93be41f0"
	oauthTok3 = "tok_test_refresh_third_0c7a2e19"
)

func oauthSecret(refresh string) []byte {
	return []byte(fmt.Sprintf(`{"refresh_token":%q,"client_id":"app_test_client_77","account_id":"acct_test_0001","label":"test@example.invalid"}`, refresh))
}

func oauthProvider(id string) model.Provider {
	return model.Provider{ID: id, Name: "Plan " + id, Type: "chatgpt_plan", MaxConcurrency: 2, RPM: 60, BalanceAPI: model.BalanceNone}
}

func rawOAuth(t *testing.T, st *sqlStore, id string) (track, sealed string) {
	t.Helper()
	if err := st.db.QueryRow(`SELECT track, sealed FROM oauth_credential WHERE provider_id = ?`, id).Scan(&track, &sealed); err != nil {
		t.Fatal(err)
	}
	return track, sealed
}

func oauthRows(t *testing.T, st *sqlStore) int {
	t.Helper()
	var n int
	if err := st.db.QueryRow(`SELECT count(*) FROM oauth_credential`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// cipherNeedle is a piece of a sealed value to look for in the files.
func cipherNeedle(sealed string) string {
	return sealed[len(secrets.PrefixV2) : len(secrets.PrefixV2)+24]
}

// assertNoTokenIn fails when text holds a token, the account values or a
// sealed value (whole, its prefix or a piece of it).
func assertNoTokenIn(t *testing.T, what, text string, sealed ...string) {
	t.Helper()
	for _, needle := range []string{oauthTok1, oauthTok2, oauthTok3, "tok_test", "app_test_client", "acct_test", "example.invalid", secrets.Prefix, secrets.PrefixV2} {
		if strings.Contains(text, needle) {
			t.Errorf("%s holds %q: %s", what, needle, text)
		}
	}
	for _, s := range sealed {
		if len(s) > 12 && strings.Contains(text, s[len(s)-12:]) {
			t.Errorf("%s holds a piece of a sealed value: %s", what, text)
		}
	}
}

func newOAuthStore(t *testing.T, ids ...string) (*sqlStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "lectureflow.db")
	st := openAt(t, path)
	for _, id := range ids {
		if err := st.InsertProvider(context.Background(), oauthProvider(id)); err != nil {
			t.Fatal(err)
		}
	}
	return st, path
}

// A credential is written sealed for its provider and track, read back as
// it was given, replaced whole (also by one of the other track); the plain
// secret is in no database file, nor the ciphertext it replaced.
func TestOAuthCredentialRoundTrip(t *testing.T) {
	withKey(t, dataKey(21))
	ctx := context.Background()
	st, path := newOAuthStore(t, "p1")
	var ocs OAuthCredentialStore = st // the optional interface
	at := time.Date(2026, 11, 23, 9, 30, 15, 0, time.FixedZone("CST", 8*3600))
	if err := ocs.PutOAuthCredential(ctx, OAuthCredential{ProviderID: "p1", Track: OAuthTrackSIWC, Secret: oauthSecret(oauthTok1), UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	track, sealed1 := rawOAuth(t, st, "p1")
	if track != "siwc" || !secrets.IsBound(sealed1) || strings.Contains(sealed1, oauthTok1) {
		t.Fatalf("stored %q %q", track, sealed1)
	}
	if b, err := secrets.OpenFor(SealPurposeOAuthCredential, "p1\x00siwc", sealed1); err != nil || !bytes.Equal(b, oauthSecret(oauthTok1)) {
		t.Fatalf("binding: %v", err)
	}
	c, err := ocs.GetOAuthCredential(ctx, "p1", OAuthTrackSIWC)
	if err != nil || c.ProviderID != "p1" || c.Track != "siwc" || !bytes.Equal(c.Secret, oauthSecret(oauthTok1)) || !c.UpdatedAt.Equal(at) {
		t.Fatalf("read back %v %q %v", c, c.Secret, err)
	}
	var stamp string
	st.db.QueryRow(`SELECT updated_at FROM oauth_credential WHERE provider_id = 'p1'`).Scan(&stamp)
	if stamp != "2026-11-23T01:30:15Z" {
		t.Errorf("updated_at %q, want UTC RFC3339", stamp)
	}
	for _, args := range [][2]string{{"p1", "codex"}, {"p1", ""}, {"p1", "SIWC"}, {"nope", "siwc"}, {"", "siwc"}} {
		if _, err := ocs.GetOAuthCredential(ctx, args[0], args[1]); err != ErrNotFound {
			t.Errorf("Get(%q, %q): %v", args[0], args[1], err)
		}
	}

	// replaced: the old ciphertext leaves no copy (sec2-app L5)
	before := time.Now().Add(-time.Second)
	if err := ocs.PutOAuthCredential(ctx, OAuthCredential{ProviderID: "p1", Track: OAuthTrackSIWC, Secret: oauthSecret(oauthTok2)}); err != nil {
		t.Fatal(err)
	}
	c, err = ocs.GetOAuthCredential(ctx, "p1", OAuthTrackSIWC)
	if err != nil || !bytes.Equal(c.Secret, oauthSecret(oauthTok2)) || c.UpdatedAt.Before(before.Truncate(time.Second)) || c.UpdatedAt.After(time.Now()) {
		t.Fatalf("replaced %q at %v (%v)", c.Secret, c.UpdatedAt, err)
	}
	if got := fileHolds(t, path, cipherNeedle(sealed1)); len(got) > 0 {
		t.Errorf("the replaced ciphertext is still in %v", got)
	}
	// the other track replaces it too: one credential per provider
	if err := ocs.PutOAuthCredential(ctx, OAuthCredential{ProviderID: "p1", Track: OAuthTrackCodex, Secret: oauthSecret(oauthTok3)}); err != nil {
		t.Fatal(err)
	}
	if _, err := ocs.GetOAuthCredential(ctx, "p1", OAuthTrackSIWC); err != ErrNotFound {
		t.Errorf("the replaced track: %v", err)
	}
	if c, err := ocs.GetOAuthCredential(ctx, "p1", OAuthTrackCodex); err != nil || !bytes.Equal(c.Secret, oauthSecret(oauthTok3)) {
		t.Errorf("codex %q %v", c.Secret, err)
	}
	if n := oauthRows(t, st); n != 1 {
		t.Errorf("%d rows", n)
	}
	for _, tok := range []string{oauthTok1, oauthTok2, oauthTok3} {
		if got := fileHolds(t, path, tok); len(got) > 0 {
			t.Errorf("%q is in %v", tok, got)
		}
	}
	// inside a transaction (a plain write; the caller scrubs afterwards)
	err = st.Tx(ctx, func(tx Store) error {
		o := tx.(OAuthCredentialStore)
		if err := o.PutOAuthCredential(ctx, OAuthCredential{ProviderID: "p1", Track: OAuthTrackSIWC, Secret: oauthSecret(oauthTok1)}); err != nil {
			return err
		}
		c, err := o.GetOAuthCredential(ctx, "p1", OAuthTrackSIWC)
		if err == nil && !bytes.Equal(c.Secret, oauthSecret(oauthTok1)) {
			err = errors.New("read back another secret")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := st.SealStoredSecrets(ctx); err != nil || res.Changed() || res.Unreadable != 0 {
		t.Fatalf("nothing to seal: %+v %v", res, err)
	}
}

// A sealed credential opens only for its provider and track: moved to the
// other track or to another provider, in place of another credential,
// unbound, damaged or under another key, it reads as unreadable
// (secrets.ErrUndecryptable), and nothing of it reaches an error or the log.
// Nothing is overwritten: the right key opens it again.
func TestOAuthCredentialBinding(t *testing.T) {
	ctx := context.Background()
	withKey(t, dataKey(22))
	st, _ := newOAuthStore(t, "p1", "p2")
	if err := st.InsertProvider(ctx, provider("k1", fakeKeyA)); err != nil {
		t.Fatal(err)
	}
	if err := st.PutOAuthCredential(ctx, OAuthCredential{ProviderID: "p1", Track: OAuthTrackSIWC, Secret: oauthSecret(oauthTok1)}); err != nil {
		t.Fatal(err)
	}
	_, sealed := rawOAuth(t, st, "p1")
	l := captureLogs(t)
	var errs []error
	unreadable := func(name, id, track string) {
		t.Helper()
		c, err := st.GetOAuthCredential(ctx, id, track)
		if !errors.Is(err, secrets.ErrUndecryptable) || c.Secret != nil || c.ProviderID != "" {
			t.Errorf("%s: %v %q", name, err, c.Secret)
		}
		errs = append(errs, err)
	}
	set := func(id, track, v string) {
		t.Helper()
		if _, err := st.db.Exec(`INSERT INTO oauth_credential (provider_id, track, sealed, updated_at) VALUES (?, ?, ?, ?)
			ON CONFLICT(provider_id) DO UPDATE SET track = excluded.track, sealed = excluded.sealed`, id, track, v, Now()); err != nil {
			t.Fatal(err)
		}
	}

	// moved to the other track in place
	set("p1", "codex", sealed)
	unreadable("other track", "p1", OAuthTrackCodex)
	if _, err := st.GetOAuthCredential(ctx, "p1", OAuthTrackSIWC); err != ErrNotFound {
		t.Errorf("the original track after the move: %v", err)
	}
	set("p1", "siwc", sealed)
	// copied to another provider
	set("p2", "siwc", sealed)
	unreadable("other provider", "p2", OAuthTrackSIWC)
	if c, err := st.GetOAuthCredential(ctx, "p1", OAuthTrackSIWC); err != nil || !bytes.Equal(c.Secret, oauthSecret(oauthTok1)) {
		t.Fatalf("the original still opens: %v", err)
	}
	// another credential's ciphertext: a provider key, a kv value
	set("p2", "siwc", rawKey(t, st, "k1"))
	unreadable("a provider key", "p2", OAuthTrackSIWC)
	kvSealed, _ := secrets.SealFor(SealPurposeKV, "p2\x00siwc", oauthSecret(oauthTok2))
	set("p2", "siwc", kvSealed)
	unreadable("another purpose", "p2", OAuthTrackSIWC)
	// unbound (enc:v1:), although the key opens it
	v1, err := secrets.Seal(oauthSecret(oauthTok2))
	if err != nil {
		t.Fatal(err)
	}
	set("p2", "siwc", v1)
	unreadable("unbound", "p2", OAuthTrackSIWC)
	// damaged
	mid := len(secrets.PrefixV2) + (len(sealed)-len(secrets.PrefixV2))/2
	flip := byte('A')
	if sealed[mid] == 'A' {
		flip = 'B'
	}
	set("p1", "siwc", sealed[:mid]+string(flip)+sealed[mid+1:])
	unreadable("flipped", "p1", OAuthTrackSIWC)
	set("p1", "siwc", sealed[:len(sealed)-5])
	unreadable("truncated", "p1", OAuthTrackSIWC)
	set("p1", "siwc", secrets.PrefixV2+"not base64 at all!")
	unreadable("garbage", "p1", OAuthTrackSIWC)
	set("p1", "siwc", secrets.PrefixV2)
	unreadable("empty body", "p1", OAuthTrackSIWC)
	// another installation's key; the right one opens it again
	set("p1", "siwc", sealed)
	withKey(t, dataKey(23))
	unreadable("another key", "p1", OAuthTrackSIWC)
	if _, s := rawOAuth(t, st, "p1"); s != sealed {
		t.Fatal("an unreadable credential was overwritten")
	}
	if res, err := st.SealStoredSecrets(ctx); err != nil || res.Changed() || res.Unreadable < 2 {
		t.Fatalf("SealStoredSecrets %+v %v", res, err)
	}
	if _, s := rawOAuth(t, st, "p1"); s != sealed {
		t.Fatal("SealStoredSecrets overwrote an unreadable credential")
	}
	secrets.ResetForTest() // no key at all: a sealed value stays unreadable
	unreadable("no key", "p1", OAuthTrackSIWC)
	withKey(t, dataKey(22))
	if c, err := st.GetOAuthCredential(ctx, "p1", OAuthTrackSIWC); err != nil || !bytes.Equal(c.Secret, oauthSecret(oauthTok1)) {
		t.Fatalf("the original key: %v", err)
	}

	for _, err := range errs {
		assertNoTokenIn(t, "an error", err.Error(), sealed, v1, kvSealed)
	}
	out := l.String()
	if !strings.Contains(out, "cannot be decrypted") || strings.Count(out, "oauth_credential=p1") != 1 || strings.Count(out, "oauth_credential=p2") != 1 {
		t.Errorf("one warning per credential expected:\n%s", out)
	}
	assertNoTokenIn(t, "the log", out, sealed, v1, kvSealed)
}

// Put refuses what it cannot store as given, before writing anything; the
// refusals carry no part of the secret.
func TestOAuthCredentialPutRefusals(t *testing.T) {
	ctx := context.Background()
	withKey(t, dataKey(24))
	st, _ := newOAuthStore(t, "p1")
	sealed, _ := secrets.SealFor(SealPurposeOAuthCredential, "p1\x00siwc", oauthSecret(oauthTok1))
	cases := map[string]OAuthCredential{
		"no provider":    {Track: OAuthTrackSIWC, Secret: oauthSecret(oauthTok1)},
		"track":          {ProviderID: "p1", Track: "chatgpt", Secret: oauthSecret(oauthTok1)},
		"empty track":    {ProviderID: "p1", Secret: oauthSecret(oauthTok1)},
		"empty secret":   {ProviderID: "p1", Track: OAuthTrackSIWC},
		"sealed secret":  {ProviderID: "p1", Track: OAuthTrackSIWC, Secret: []byte(sealed)},
		"unbound secret": {ProviderID: "p1", Track: OAuthTrackSIWC, Secret: []byte(secrets.Prefix + "dGVzdA")},
	}
	for name, c := range cases {
		err := st.PutOAuthCredential(ctx, c)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		assertNoTokenIn(t, name, err.Error(), sealed)
	}
	err := st.PutOAuthCredential(ctx, OAuthCredential{ProviderID: "missing", Track: OAuthTrackSIWC, Secret: oauthSecret(oauthTok1)})
	if err != ErrNotFound {
		t.Errorf("a missing provider: %v", err)
	}
	if n := oauthRows(t, st); n != 0 {
		t.Errorf("%d rows written", n)
	}
	if _, ok, _ := st.GetKV(ctx, kvScrubPending); ok {
		t.Error("a refused write left the clean-up mark")
	}
	// inside a transaction, a missing provider is ErrNotFound too
	err = st.Tx(ctx, func(tx Store) error {
		return tx.(OAuthCredentialStore).PutOAuthCredential(ctx, OAuthCredential{ProviderID: "missing", Track: OAuthTrackCodex, Secret: oauthSecret(oauthTok1)})
	})
	if err != ErrNotFound {
		t.Errorf("a missing provider in a transaction: %v", err)
	}
}

// Without a data key the secret is stored as it comes (like an API key);
// a replaced or deleted one, also deleted with its provider, leaves no copy
// in the files (sec2-app L5), and the first start with a key seals it.
func TestOAuthCredentialLeavesNoCopy(t *testing.T) {
	ctx := context.Background()
	secrets.ResetForTest()

	// control: a plain replacement leaves the old token in the files, so the
	// scans below can see one
	cst, cpath := newOAuthStore(t, "c1")
	churn(t, ctx, cst, "filler")
	if _, err := cst.db.Exec(`INSERT INTO oauth_credential (provider_id, track, sealed, updated_at) VALUES ('c1', 'siwc', ?, ?)`, string(oauthSecret(oauthTok1)), Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := cst.db.Exec(`UPDATE oauth_credential SET sealed = ? WHERE provider_id = 'c1'`, string(oauthSecret(oauthTok2))); err != nil {
		t.Fatal(err)
	}
	if got := fileHolds(t, cpath, oauthTok1); len(got) == 0 {
		t.Fatal("control: a plain replacement left no copy; the scan proves nothing")
	}

	st, path := newOAuthStore(t, "p1", "p2", "p3")
	churn(t, ctx, st, "filler")
	for _, id := range []string{"p1", "p2", "p3"} {
		if err := st.PutOAuthCredential(ctx, OAuthCredential{ProviderID: id, Track: OAuthTrackSIWC, Secret: oauthSecret(oauthTok1 + id)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, raw := rawOAuth(t, st, "p1"); raw != string(oauthSecret(oauthTok1+"p1")) {
		t.Fatalf("stored without a key: %q", raw)
	}
	if c, err := st.GetOAuthCredential(ctx, "p1", OAuthTrackSIWC); err != nil || !bytes.Equal(c.Secret, oauthSecret(oauthTok1+"p1")) {
		t.Fatalf("plain read back: %v", err)
	}
	// rotation
	if err := st.PutOAuthCredential(ctx, OAuthCredential{ProviderID: "p1", Track: OAuthTrackSIWC, Secret: oauthSecret(oauthTok2)}); err != nil {
		t.Fatal(err)
	}
	if got := fileHolds(t, path, oauthTok1+"p1"); len(got) > 0 {
		t.Errorf("the rotated token is still in %v", got)
	}
	// sign-out
	if err := st.DeleteOAuthCredential(ctx, "p2"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetOAuthCredential(ctx, "p2", OAuthTrackSIWC); err != ErrNotFound {
		t.Errorf("after the delete: %v", err)
	}
	if err := st.DeleteOAuthCredential(ctx, "p2"); err != ErrNotFound {
		t.Errorf("second delete: %v", err)
	}
	if got := fileHolds(t, path, oauthTok1+"p2"); len(got) > 0 {
		t.Errorf("the deleted token is still in %v", got)
	}
	// the provider deleted (no API key: the credential sends it down the secure path)
	if err := st.DeleteProvider(ctx, "p3"); err != nil {
		t.Fatal(err)
	}
	if got := fileHolds(t, path, oauthTok1+"p3"); len(got) > 0 {
		t.Errorf("the token of a deleted provider is still in %v", got)
	}
	if n := oauthRows(t, st); n != 1 {
		t.Errorf("%d rows left", n)
	}
	if fi, err := os.Stat(path + "-wal"); err == nil && fi.Size() != 0 {
		t.Errorf("the WAL was not truncated: %d bytes", fi.Size())
	}
	if _, ok, _ := st.GetKV(ctx, kvScrubPending); ok {
		t.Error("the clean-up mark stayed")
	}

	// the first start with a data key seals it, and the plain copy goes
	withKey(t, dataKey(25))
	res, err := st.SealStoredSecrets(ctx)
	if err != nil || res.Sealed != 1 || res.Unreadable != 0 {
		t.Fatalf("SealStoredSecrets %+v %v", res, err)
	}
	if _, raw := rawOAuth(t, st, "p1"); !secrets.IsBound(raw) {
		t.Fatalf("not sealed: %q", raw)
	}
	if c, err := st.GetOAuthCredential(ctx, "p1", OAuthTrackSIWC); err != nil || !bytes.Equal(c.Secret, oauthSecret(oauthTok2)) {
		t.Fatalf("sealed read back: %v", err)
	}
	if got := fileHolds(t, path, oauthTok2); len(got) > 0 {
		t.Errorf("the plain token is still in %v", got)
	}
	if res, err := st.SealStoredSecrets(ctx); err != nil || res.Changed() {
		t.Fatalf("second start: %+v %v", res, err)
	}
}

// Deleting a provider deletes its credential (ON DELETE CASCADE), also
// inside a transaction (then ScrubFreedSecrets), and also with an API key.
func TestOAuthCredentialDeletedWithItsProvider(t *testing.T) {
	ctx := context.Background()
	withKey(t, dataKey(26))
	st, path := newOAuthStore(t, "p1", "p2")
	k := provider("k1", fakeKeyA)
	if err := st.InsertProvider(ctx, k); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"p1", "p2", "k1"} {
		if err := st.PutOAuthCredential(ctx, OAuthCredential{ProviderID: id, Track: OAuthTrackCodex, Secret: oauthSecret(oauthTok1)}); err != nil {
			t.Fatal(err)
		}
	}
	_, s1 := rawOAuth(t, st, "p1")
	_, s2 := rawOAuth(t, st, "p2")
	_, sk := rawOAuth(t, st, "k1")
	if err := st.DeleteProvider(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetOAuthCredential(ctx, "p1", OAuthTrackCodex); err != ErrNotFound {
		t.Errorf("p1: %v", err)
	}
	if got := fileHolds(t, path, cipherNeedle(s1)); len(got) > 0 {
		t.Errorf("p1's ciphertext is still in %v", got)
	}
	if err := st.Tx(ctx, func(tx Store) error { return tx.DeleteProvider(ctx, "p2") }); err != nil {
		t.Fatal(err)
	}
	if err := st.ScrubFreedSecrets(ctx); err != nil {
		t.Fatal(err)
	}
	if got := fileHolds(t, path, cipherNeedle(s2)); len(got) > 0 {
		t.Errorf("p2's ciphertext is still in %v", got)
	}
	if err := st.DeleteProvider(ctx, "k1"); err != nil {
		t.Fatal(err)
	}
	if got := fileHolds(t, path, cipherNeedle(sk)); len(got) > 0 {
		t.Errorf("k1's ciphertext is still in %v", got)
	}
	if n := oauthRows(t, st); n != 0 {
		t.Errorf("%d rows left", n)
	}
	// a delete inside a transaction
	if err := st.InsertProvider(ctx, oauthProvider("p4")); err != nil {
		t.Fatal(err)
	}
	if err := st.PutOAuthCredential(ctx, OAuthCredential{ProviderID: "p4", Track: OAuthTrackSIWC, Secret: oauthSecret(oauthTok2)}); err != nil {
		t.Fatal(err)
	}
	err := st.Tx(ctx, func(tx Store) error { return tx.(OAuthCredentialStore).DeleteOAuthCredential(ctx, "p4") })
	if err != nil {
		t.Fatal(err)
	}
	err = st.Tx(ctx, func(tx Store) error { return tx.(OAuthCredentialStore).DeleteOAuthCredential(ctx, "p4") })
	if err != ErrNotFound {
		t.Errorf("second delete in a transaction: %v", err)
	}
}

// Copies without credentials (the backup before an upgrade, relocate's
// ScrubSecrets for replaced and left-behind databases) delete every OAuth
// credential, which alone counts as a credential (InspectFile); the other
// rows stay.
func TestOAuthCredentialScrubbed(t *testing.T) {
	ctx := context.Background()
	secrets.ResetForTest() // plain values: the scan can see them
	dir := t.TempDir()
	src := filepath.Join(dir, "lectureflow.db")
	st := openAt(t, src)
	churn(t, ctx, st, "filler")
	for _, id := range []string{"p1", "p2"} {
		if err := st.InsertProvider(ctx, oauthProvider(id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.PutOAuthCredential(ctx, OAuthCredential{ProviderID: "p1", Track: OAuthTrackSIWC, Secret: oauthSecret(oauthTok1)}); err != nil {
		t.Fatal(err)
	}
	// a sealed one too (written by an installation with a key)
	withKey(t, dataKey(27))
	if err := st.PutOAuthCredential(ctx, OAuthCredential{ProviderID: "p2", Track: OAuthTrackCodex, Secret: oauthSecret(oauthTok2)}); err != nil {
		t.Fatal(err)
	}
	_, sealed := rawOAuth(t, st, "p2")
	secrets.ResetForTest()
	// no API key, no credential kv row: the OAuth credentials alone count
	info, err := InspectFile(ctx, src)
	if err != nil || !info.HasSecrets {
		t.Fatalf("OAuth credentials are credentials: %+v %v", info, err)
	}

	dst := filepath.Join(dir, "backup.db")
	if err := SnapshotWithoutSecrets(ctx, src, dst); err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{oauthTok1, oauthTok2, cipherNeedle(sealed), secrets.PrefixV2} {
		if where := fileHolds(t, dst, needle); len(where) > 0 {
			t.Errorf("the backup holds %q in %v", needle, where)
		}
	}
	b, err := openFile(dst, true)
	if err != nil {
		t.Fatal(err)
	}
	var creds, provs, fillers int
	b.QueryRow(`SELECT count(*) FROM oauth_credential`).Scan(&creds)
	b.QueryRow(`SELECT count(*) FROM provider`).Scan(&provs)
	b.QueryRow(`SELECT count(*) FROM kv WHERE key LIKE 'filler.%'`).Scan(&fillers)
	b.Close()
	if creds != 0 || provs != 2 || fillers == 0 {
		t.Fatalf("backup: %d credentials, %d providers, %d fillers", creds, provs, fillers)
	}
	if info, err := InspectFile(ctx, dst); err != nil || info.HasSecrets {
		t.Fatalf("the backup has credentials: %+v %v", info, err)
	}
	if n := oauthRows(t, st); n != 2 {
		t.Fatalf("the source changed: %d rows", n)
	}

	st.Close()
	if err := ScrubSecretsFile(ctx, src, SealedKVKeys()...); err != nil {
		t.Fatal(err)
	}
	d, err := openRaw(src)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM oauth_credential`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("credentials left: %d %v", n, err)
	}
	if err := d.QueryRow(`SELECT count(*) FROM provider`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("providers: %d %v", n, err)
	}
	for _, needle := range []string{oauthTok1, oauthTok2, cipherNeedle(sealed)} {
		if where := fileHolds(t, src, needle); len(where) > 0 {
			t.Errorf("%q is still in %v", needle, where)
		}
	}
	// a database of schema 15 (no oauth_credential) is fine
	old := filepath.Join(dir, "v15.db")
	oldDB(t, old, 15).Close()
	if info, err := InspectFile(ctx, old); err != nil || !info.HasSecrets {
		t.Fatalf("schema 15: %+v %v", info, err)
	}
	if err := ScrubSecretsFile(ctx, old, SealedKVKeys()...); err != nil {
		t.Fatalf("schema 15: %v", err)
	}
}

// Brought to the current key like the other credentials: a fallback key's
// value is sealed again at the start, and an imported data directory's
// value with that directory's key (relocate's resealImported); an unbound
// value is left as it is and counted as unreadable.
func TestOAuthCredentialResealed(t *testing.T) {
	ctx := context.Background()
	withKey(t, dataKey(28))
	st, path := newOAuthStore(t, "p1", "p2")
	if err := st.PutOAuthCredential(ctx, OAuthCredential{ProviderID: "p1", Track: OAuthTrackSIWC, Secret: oauthSecret(oauthTok1)}); err != nil {
		t.Fatal(err)
	}
	_, old := rawOAuth(t, st, "p1")
	withKey(t, dataKey(29))
	if err := secrets.SetFallbackKeys(dataKey(28)); err != nil {
		t.Fatal(err)
	}
	if c, err := st.GetOAuthCredential(ctx, "p1", OAuthTrackSIWC); err != nil || !bytes.Equal(c.Secret, oauthSecret(oauthTok1)) {
		t.Fatalf("through the fallback: %v", err)
	}
	v1, _ := secrets.Seal(oauthSecret(oauthTok2))
	if _, err := st.db.Exec(`INSERT INTO oauth_credential (provider_id, track, sealed, updated_at) VALUES ('p2', 'codex', ?, ?)`, v1, Now()); err != nil {
		t.Fatal(err)
	}
	res, err := st.SealStoredSecrets(ctx)
	if err != nil || res.Resealed != 1 || res.Bound != 0 || res.Unreadable != 1 {
		t.Fatalf("SealStoredSecrets %+v %v", res, err)
	}
	_, now := rawOAuth(t, st, "p1")
	if b, err := secrets.OpenWithFor(dataKey(29), SealPurposeOAuthCredential, OAuthCredentialBinding("p1", "siwc"), now); err != nil || !bytes.Equal(b, oauthSecret(oauthTok1)) {
		t.Fatalf("not sealed with the current key: %v", err)
	}
	if got := fileHolds(t, path, cipherNeedle(old)); len(got) > 0 {
		t.Errorf("the old ciphertext is still in %v", got)
	}
	if _, raw := rawOAuth(t, st, "p2"); raw != v1 {
		t.Error("the unbound value was changed")
	}
	st.Close()

	// the import: sealed with the imported directory's key
	withKey(t, dataKey(30))
	d, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	res, err = SealSecrets(ctx, d, dataKey(31), dataKey(29))
	if err != nil || res.Resealed != 1 || res.Unreadable != 1 {
		t.Fatalf("SealSecrets %+v %v", res, err)
	}
	c, err := New(d).(OAuthCredentialStore).GetOAuthCredential(ctx, "p1", OAuthTrackSIWC)
	if err != nil || !bytes.Equal(c.Secret, oauthSecret(oauthTok1)) {
		t.Fatalf("after the import: %v", err)
	}
}

// No formatting of a credential, and no slog record of one, shows the secret.
func TestOAuthCredentialFormatting(t *testing.T) {
	c := OAuthCredential{ProviderID: "p1", Track: OAuthTrackSIWC, Secret: oauthSecret(oauthTok1), UpdatedAt: time.Now()}
	var out []string
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d"} {
		out = append(out, fmt.Sprintf(verb, c), fmt.Sprintf(verb, &c), fmt.Sprintf(verb, []OAuthCredential{c}))
	}
	out = append(out, fmt.Sprint(c), fmt.Sprintln(&c), c.String(), c.GoString())
	// as an exported field of a printed struct, and in a map
	type holder struct {
		Name string
		Cred OAuthCredential
		Ptr  *OAuthCredential
	}
	h := holder{Name: "h", Cred: c, Ptr: &c}
	for _, verb := range []string{"%v", "%+v", "%#v"} {
		out = append(out, fmt.Sprintf(verb, h), fmt.Sprintf(verb, &h), fmt.Sprintf(verb, map[string]OAuthCredential{"k": c}))
	}
	// JSON: Secret is left out, for the value, a pointer and a holder
	for _, v := range []any{c, &c, h, []OAuthCredential{c}} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), `"ProviderID":"p1"`) || strings.Contains(string(b), "Secret") {
			t.Errorf("json %s", b)
		}
		out = append(out, string(b))
	}
	var back OAuthCredential
	if err := json.Unmarshal([]byte(`{"ProviderID":"p1","Secret":"dG9rX3Rlc3Q="}`), &back); err != nil || back.Secret != nil || back.ProviderID != "p1" {
		t.Errorf("json.Unmarshal filled %q (%v)", back.Secret, err)
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	log.Info("x", "cred", c, "ptr", &c, "holder", h)
	slog.New(slog.NewTextHandler(&buf, nil)).Info("x", "cred", c)
	out = append(out, buf.String())
	hexTok := fmt.Sprintf("%x", oauthTok1)
	b64 := base64.StdEncoding.EncodeToString(c.Secret)[:16]
	for _, s := range out {
		assertNoTokenIn(t, "a formatting", s)
		if strings.Contains(strings.ToLower(s), hexTok) || strings.Contains(s, b64) {
			t.Errorf("the secret encoded in %s", s)
		}
	}
	if !strings.Contains(c.String(), "p1") || !strings.Contains(c.String(), "siwc") {
		t.Errorf("String %q", c.String())
	}
}

// The diagnostics' two lists of OAuth credentials: stored in the clear, and
// unreadable here. UnreadableSecrets and UnsealedSecrets keep meaning API
// keys and kv rows: a sign-in provider never shows up in them.
func TestOAuthCredentialInspection(t *testing.T) {
	ctx := context.Background()
	secrets.ResetForTest()
	st, _ := newOAuthStore(t, "p1", "p2", "p3", "p4")
	var store Store = st
	ins, ok1 := store.(OAuthSecretInspector)
	plain, ok2 := store.(OAuthSecretPlainInspector)
	if !ok1 || !ok2 {
		t.Fatal("the store lacks the inspectors")
	}
	lists := func(name, wantUnreadable, wantPlain string) {
		t.Helper()
		u, err := ins.UnreadableOAuthCredentials(ctx)
		if err != nil {
			t.Fatal(err)
		}
		p, err := plain.UnsealedOAuthCredentials(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(u, ",") != wantUnreadable || strings.Join(p, ",") != wantPlain {
			t.Errorf("%s: unreadable %v (want %q), plain %v (want %q)", name, u, wantUnreadable, p, wantPlain)
		}
		provs, kv, err := st.UnreadableSecrets(ctx)
		if err != nil || len(provs) != 0 || len(kv) != 0 {
			t.Errorf("%s: UnreadableSecrets %v %v %v", name, provs, kv, err)
		}
		provs, kv, err = st.UnsealedSecrets(ctx)
		if err != nil || len(provs) != 0 || len(kv) != 0 {
			t.Errorf("%s: UnsealedSecrets %v %v %v", name, provs, kv, err)
		}
	}
	lists("empty", "", "")
	// without a data key: stored in the clear
	for _, id := range []string{"p2", "p1"} {
		if err := st.PutOAuthCredential(ctx, OAuthCredential{ProviderID: id, Track: OAuthTrackSIWC, Secret: oauthSecret(oauthTok1)}); err != nil {
			t.Fatal(err)
		}
	}
	lists("plain", "", "p1,p2")
	// the first start with a key seals them; a new one is sealed at once
	withKey(t, dataKey(34))
	if _, err := st.SealStoredSecrets(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.PutOAuthCredential(ctx, OAuthCredential{ProviderID: "p3", Track: OAuthTrackCodex, Secret: oauthSecret(oauthTok2)}); err != nil {
		t.Fatal(err)
	}
	lists("sealed", "", "")
	// an unbound value, and a sealed one moved to the other track
	v1, _ := secrets.Seal(oauthSecret(oauthTok3))
	if _, err := st.db.Exec(`INSERT INTO oauth_credential (provider_id, track, sealed, updated_at) VALUES ('p4', 'siwc', ?, ?)`, v1, Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE oauth_credential SET track = 'codex' WHERE provider_id = 'p2'`); err != nil {
		t.Fatal(err)
	}
	lists("unbound and moved", "p2,p4", "")
	// another installation's key; no key at all
	withKey(t, dataKey(35))
	lists("another key", "p1,p2,p3,p4", "")
	secrets.ResetForTest()
	lists("no key", "p1,p2,p3,p4", "")
}

// HasOAuthCredential: whether a row exists, of either track, readable or
// not; also on a Store bound to a transaction.
func TestOAuthCredentialHas(t *testing.T) {
	ctx := context.Background()
	withKey(t, dataKey(32))
	st, _ := newOAuthStore(t, "p1", "p2")
	var ocs OAuthCredentialStore = st
	has := func(name string, o OAuthCredentialStore, id string, want bool) {
		t.Helper()
		if got, err := o.HasOAuthCredential(ctx, id); err != nil || got != want {
			t.Errorf("%s: %v %v, want %v", name, got, err, want)
		}
	}
	has("none", ocs, "p1", false)
	has("missing provider", ocs, "nope", false)
	has("empty id", ocs, "", false)
	if err := ocs.PutOAuthCredential(ctx, OAuthCredential{ProviderID: "p1", Track: OAuthTrackSIWC, Secret: oauthSecret(oauthTok1)}); err != nil {
		t.Fatal(err)
	}
	has("siwc", ocs, "p1", true)
	has("the other provider", ocs, "p2", false)
	if err := ocs.PutOAuthCredential(ctx, OAuthCredential{ProviderID: "p1", Track: OAuthTrackCodex, Secret: oauthSecret(oauthTok2)}); err != nil {
		t.Fatal(err)
	}
	has("codex", ocs, "p1", true)
	withKey(t, dataKey(33)) // no longer opens
	if _, err := ocs.GetOAuthCredential(ctx, "p1", OAuthTrackCodex); !errors.Is(err, secrets.ErrUndecryptable) {
		t.Fatalf("control: %v", err)
	}
	has("unreadable", ocs, "p1", true)
	if err := ocs.DeleteOAuthCredential(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	has("deleted", ocs, "p1", false)
	// in a transaction: what settings does before deleting a provider
	var before, after bool
	err := st.Tx(ctx, func(tx Store) error {
		o := tx.(OAuthCredentialStore)
		if err := o.PutOAuthCredential(ctx, OAuthCredential{ProviderID: "p2", Track: OAuthTrackSIWC, Secret: oauthSecret(oauthTok3)}); err != nil {
			return err
		}
		var err error
		if before, err = o.HasOAuthCredential(ctx, "p2"); err != nil {
			return err
		}
		if err := tx.DeleteProvider(ctx, "p2"); err != nil {
			return err
		}
		after, err = o.HasOAuthCredential(ctx, "p2")
		return err
	})
	if err != nil || !before || after {
		t.Fatalf("in a transaction: before %v after %v (%v)", before, after, err)
	}
	if err := st.ScrubFreedSecrets(ctx); err != nil {
		t.Fatal(err)
	}
	has("after the transaction", ocs, "p2", false)
}
