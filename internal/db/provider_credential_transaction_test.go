// SPDX-License-Identifier: AGPL-3.0-or-later
package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestProviderKeyTransactionAndCleanupRecovery(t *testing.T) {
	withKey(t, dataKey(42))
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "app.db")
	st := openAt(t, path)
	logs := captureLogs(t)
	p := provider("review-provider", fakeKeyA)
	if err := st.InsertProvider(ctx, p); err != nil {
		t.Fatal(err)
	}
	raw := rawKey(t, st, p.ID)
	if len(fileHolds(t, path, raw)) == 0 {
		t.Fatal("ciphertext scan control failed")
	}
	usd := "USD"
	p.Currency = &usd
	p.APIKey = fakeKeyB
	rollback := errors.New("synthetic rollback of other fields")
	err := st.Tx(ctx, func(tx Store) error {
		if err := tx.UpdateProvider(ctx, p); err != nil {
			return err
		}
		if v, ok, err := tx.GetKV(ctx, KVScrubPending); err != nil || !ok || v != "1" {
			return errors.New("missing transactional marker")
		}
		return rollback
	})
	if !errors.Is(err, rollback) || rawKey(t, st, p.ID) != raw {
		t.Fatal("rollback changed live ciphertext")
	}
	if _, ok, err := st.GetKV(ctx, KVScrubPending); ok || err != nil {
		t.Fatal("rollback left marker")
	}
	get, err := st.GetProvider(ctx, p.ID)
	if err != nil || get.APIKey != fakeKeyA || get.Currency != nil {
		t.Fatal("live rolled-back configuration changed")
	}
	if err := st.Tx(ctx, func(tx Store) error { return tx.UpdateProvider(ctx, p) }); err != nil {
		t.Fatal(err)
	}
	get, err = st.GetProvider(ctx, p.ID)
	if err != nil || get.APIKey != fakeKeyB || len(fileHolds(t, path, raw)) != 0 {
		t.Fatal("successful replacement did not clean old live files")
	}
	if _, ok, err := st.GetKV(ctx, KVScrubPending); ok || err != nil {
		t.Fatal("successful cleanup left marker")
	}
	raw = rawKey(t, st, p.ID)
	if err := st.Tx(ctx, func(tx Store) error { return tx.UpdateProvider(ctx, p) }); err != nil || rawKey(t, st, p.ID) != raw {
		t.Fatal("unchanged key rewritten")
	}

	// A snapshot held by another connection is a normal reason a WAL checkpoint must wait.
	if _, err := st.db.Exec("PRAGMA busy_timeout=30"); err != nil {
		t.Fatal(err)
	}
	reader, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	snap, err := reader.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Rollback()
	var n int
	if err := snap.QueryRow("SELECT count(*) FROM provider").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := st.Tx(ctx, func(tx Store) error { return tx.(ProviderKeyClearer).UpdateProviderClearKey(ctx, p) }); err != nil {
		t.Fatal(err)
	}
	get, err = st.GetProvider(ctx, p.ID)
	if err != nil || get.APIKey != "" {
		t.Fatal("committed explicit deletion failed")
	}
	pending, ok, err := st.GetKV(ctx, KVScrubPending)
	if err != nil || !ok || pending != "1" || len(fileHolds(t, path, raw)) == 0 {
		t.Fatal("expected pending cleanup while reader open")
	}
	if !strings.Contains(logs.String(), "cleanup after removing or replacing a credential") || strings.Contains(logs.String(), raw) {
		t.Fatal("unexpected cleanup diagnostic")
	}
	assertNoSecretInLogs(t, logs.String(), st, p.ID)
	if err := snap.Rollback(); err != nil {
		t.Fatal(err)
	}
	res, err := st.SealStoredSecrets(ctx)
	if err != nil || !res.Scrubbed || len(fileHolds(t, path, raw)) != 0 {
		t.Fatalf("startup retry scrubbed=%v err=%v", res.Scrubbed, err)
	}
	if _, ok, err := st.GetKV(ctx, KVScrubPending); ok || err != nil {
		t.Fatal("startup retry left marker")
	}
	t.Log("rollback preserved key; commit scrubbed; busy checkpoint kept marker; startup retry removed old ciphertext; captured log contains no test key")
}

func TestDeletedProviderCredentialCleanupSurvivesBusyCheckpoint(t *testing.T) {
	withKey(t, dataKey(43))
	ctx := context.Background()
	for _, kind := range []string{"key", "oauth", "none"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.db")
			st := openAt(t, path)
			p := provider("removed", "")
			if kind == "key" {
				p.APIKey = fakeKeyA
			}
			if err := st.InsertProvider(ctx, p); err != nil {
				t.Fatal(err)
			}
			var ciphertext string
			switch kind {
			case "key":
				ciphertext = rawKey(t, st, p.ID)
			case "oauth":
				if err := st.PutOAuthCredential(ctx, OAuthCredential{ProviderID: p.ID, Track: OAuthTrackCodex, Secret: oauthSecret(oauthTok1)}); err != nil {
					t.Fatal(err)
				}
				_, sealed := rawOAuth(t, st, p.ID)
				ciphertext = cipherNeedle(sealed)
			}
			rolledBack := errors.New("rollback")
			remove := func(tx Store) error {
				if err := tx.DeleteProvider(ctx, p.ID); err != nil {
					return err
				}
				value, ok, err := tx.GetKV(ctx, KVScrubPending)
				if err != nil || ok != (kind != "none") || (ok && value != "1") {
					return fmt.Errorf("cleanup marker present=%v err=%v", ok, err)
				}
				return nil
			}
			err := st.Tx(ctx, func(tx Store) error {
				if err := remove(tx); err != nil {
					return err
				}
				return rolledBack
			})
			if !errors.Is(err, rolledBack) {
				t.Fatal(err)
			}
			if _, err := st.GetProvider(ctx, p.ID); err != nil {
				t.Fatal(err)
			}
			if _, ok, err := st.GetKV(ctx, KVScrubPending); ok || err != nil {
				t.Fatal("marker survived rollback")
			}
			if kind == "none" {
				if err := st.Tx(ctx, remove); err != nil {
					t.Fatal(err)
				}
				return
			}
			if _, err := st.db.Exec("PRAGMA busy_timeout=30"); err != nil {
				t.Fatal(err)
			}
			reader, err := openRaw(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			snap, err := reader.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer snap.Rollback()
			var count int
			if err := snap.QueryRow("SELECT count(*) FROM provider").Scan(&count); err != nil {
				t.Fatal(err)
			}
			if err := st.Tx(ctx, remove); err != nil {
				t.Fatal(err)
			}
			if _, err := st.GetProvider(ctx, p.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("deleted provider: %v", err)
			}
			if v, ok, err := st.GetKV(ctx, KVScrubPending); err != nil || !ok || v != "1" || len(fileHolds(t, path, ciphertext)) == 0 {
				t.Fatal("missing recovery obligation with open snapshot")
			}
			if err := snap.Rollback(); err != nil {
				t.Fatal(err)
			}
			if result, err := st.SealStoredSecrets(ctx); err != nil || !result.Scrubbed {
				t.Fatalf("cleanup: %v", err)
			}
			if _, ok, err := st.GetKV(ctx, KVScrubPending); err != nil || ok || len(fileHolds(t, path, ciphertext)) != 0 {
				t.Fatal("startup cleanup incomplete")
			}
		})
	}
}
