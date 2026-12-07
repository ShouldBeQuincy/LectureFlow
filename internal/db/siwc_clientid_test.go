// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package db

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"lectureflow/internal/secrets"
)

// The kv rows of the official ChatGPT sign-in (oai-step2, subauth): the
// client id its registration issued is sealed like the Colab credential and
// removed wherever the credentials are; the host id is not a credential and
// stays as it is. Fake values only.
const (
	kvSIWCClientID = "chatgpt.siwc.client_id"
	kvChatGPTHost  = "chatgpt.host_id"
	testClientID   = "oaiapp_test_client_9f31c2"
	testHostID     = "urn:uuid:00000000-0000-4000-8000-0000000000aa"
)

func TestSIWCClientIDIsSealed(t *testing.T) {
	if !slices.Contains(SealedKVKeys(), kvSIWCClientID) {
		t.Fatalf("SealedKVKeys %v lacks %s", SealedKVKeys(), kvSIWCClientID)
	}
	if slices.Contains(SealedKVKeys(), kvChatGPTHost) {
		t.Fatal("the host id is not a credential")
	}
	ctx := context.Background()
	withKey(t, dataKey(41))
	path := filepath.Join(t.TempDir(), "lectureflow.db")
	st := openAt(t, path)
	if err := st.SetKV(ctx, kvSIWCClientID, testClientID); err != nil {
		t.Fatal(err)
	}
	if err := st.SetKV(ctx, kvChatGPTHost, testHostID); err != nil {
		t.Fatal(err)
	}
	raw := rawKV(t, st, kvSIWCClientID)
	if !secrets.IsBound(raw) || strings.Contains(raw, testClientID) {
		t.Fatalf("stored %q", raw)
	}
	if b, err := secrets.OpenFor(SealPurposeKV, kvSIWCClientID, raw); err != nil || string(b) != testClientID {
		t.Fatalf("not bound to its key: %v", err)
	}
	if rawKV(t, st, kvChatGPTHost) != testHostID {
		t.Fatal("the host id was sealed")
	}
	if v, ok, err := st.GetKV(ctx, kvSIWCClientID); err != nil || !ok || v != testClientID {
		t.Fatalf("GetKV %q %v %v", v, ok, err)
	}
	if m, err := st.BatchKV(ctx, []string{kvSIWCClientID, kvChatGPTHost}); err != nil || m[kvSIWCClientID] != testClientID || m[kvChatGPTHost] != testHostID {
		t.Fatalf("BatchKV %v %v", m, err)
	}
	if got := fileHolds(t, path, testClientID); len(got) > 0 {
		t.Errorf("the client id is in %v in the clear", got)
	}

	// another installation's key: reads as absent (the next sign-in
	// registers again) and is listed as unreadable
	withKey(t, dataKey(42))
	if v, ok, err := st.GetKV(ctx, kvSIWCClientID); err != nil || ok || v != "" {
		t.Fatalf("unreadable: GetKV %q %v %v", v, ok, err)
	}
	if _, kv, err := st.UnreadableSecrets(ctx); err != nil || strings.Join(kv, ",") != kvSIWCClientID {
		t.Fatalf("UnreadableSecrets kv %v %v", kv, err)
	}

	// deleting it (subauth's ResetRegistration) removes the row
	withKey(t, dataKey(41))
	if err := st.SetSecretKV(ctx, kvSIWCClientID, ""); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := st.GetKV(ctx, kvSIWCClientID); ok {
		t.Fatal("the row is still there")
	}
	if got := fileHolds(t, path, raw[len(secrets.PrefixV2):len(secrets.PrefixV2)+24]); len(got) > 0 {
		t.Errorf("the deleted ciphertext is still in %v", got)
	}
}

// Written without a data key it is listed as stored in the clear, and the
// first start with a key seals it.
func TestSIWCClientIDSealedAtStart(t *testing.T) {
	ctx := context.Background()
	secrets.ResetForTest()
	st := openAt(t, filepath.Join(t.TempDir(), "lectureflow.db"))
	if err := st.SetKV(ctx, kvSIWCClientID, testClientID); err != nil {
		t.Fatal(err)
	}
	if rawKV(t, st, kvSIWCClientID) != testClientID {
		t.Fatal("without a key the value is stored as it comes")
	}
	if _, kv, err := st.UnsealedSecrets(ctx); err != nil || strings.Join(kv, ",") != kvSIWCClientID {
		t.Fatalf("UnsealedSecrets kv %v %v", kv, err)
	}
	withKey(t, dataKey(43))
	res, err := st.SealStoredSecrets(ctx)
	if err != nil || res.Sealed != 1 {
		t.Fatalf("SealStoredSecrets %+v %v", res, err)
	}
	if raw := rawKV(t, st, kvSIWCClientID); !secrets.IsBound(raw) {
		t.Fatalf("not sealed: %q", raw)
	}
	if v, ok, _ := st.GetKV(ctx, kvSIWCClientID); !ok || v != testClientID {
		t.Fatalf("GetKV %q %v", v, ok)
	}
}

// The copy before an upgrade (SnapshotWithoutSecrets), relocate's
// ScrubSecrets (the database an import replaced, the one a move left) and
// cmd's ScrubSecretsFile remove the client id, plain or sealed, and count
// it as a credential (InspectFile); the host id stays everywhere.
func TestSIWCClientIDScrubbed(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		name := "plain"
		if sealed {
			name = "sealed"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			secrets.ResetForTest()
			if sealed {
				withKey(t, dataKey(44))
			}
			dir := t.TempDir()
			src := filepath.Join(dir, "lectureflow.db")
			st := openAt(t, src)
			churn(t, ctx, st, "filler")
			if err := st.SetKV(ctx, kvSIWCClientID, testClientID); err != nil {
				t.Fatal(err)
			}
			if err := st.SetKV(ctx, kvChatGPTHost, testHostID); err != nil {
				t.Fatal(err)
			}
			raw := rawKV(t, st, kvSIWCClientID)
			if secrets.IsSealed(raw) != sealed {
				t.Fatalf("stored %q", raw)
			}
			needle := testClientID
			if sealed {
				needle = raw[len(secrets.PrefixV2) : len(secrets.PrefixV2)+24]
			}
			// the client id alone counts as a credential
			if info, err := InspectFile(ctx, src); err != nil || !info.HasSecrets {
				t.Fatalf("InspectFile %+v %v", info, err)
			}

			rows := func(path string) (cid, host int) {
				t.Helper()
				d, err := openFile(path, true)
				if err != nil {
					t.Fatal(err)
				}
				defer d.Close()
				d.QueryRow(`SELECT count(*) FROM kv WHERE key = ?`, kvSIWCClientID).Scan(&cid)
				d.QueryRow(`SELECT count(*) FROM kv WHERE key = ?`, kvChatGPTHost).Scan(&host)
				return cid, host
			}

			dst := filepath.Join(dir, "backup.db")
			if err := SnapshotWithoutSecrets(ctx, src, dst); err != nil {
				t.Fatal(err)
			}
			if cid, host := rows(dst); cid != 0 || host != 1 {
				t.Fatalf("backup: %d client id rows, %d host id rows", cid, host)
			}
			if got := fileHolds(t, dst, needle); len(got) > 0 {
				t.Errorf("the backup holds the client id in %v", got)
			}
			if info, err := InspectFile(ctx, dst); err != nil || info.HasSecrets {
				t.Fatalf("the backup has credentials: %+v %v", info, err)
			}
			if cid, _ := rows(src); cid != 1 {
				t.Fatal("the source changed")
			}

			st.Close()
			if err := ScrubSecretsFile(ctx, src, SealedKVKeys()...); err != nil {
				t.Fatal(err)
			}
			if cid, host := rows(src); cid != 0 || host != 1 {
				t.Fatalf("scrubbed: %d client id rows, %d host id rows", cid, host)
			}
			if got := fileHolds(t, src, needle); len(got) > 0 {
				t.Errorf("the scrubbed database holds the client id in %v", got)
			}
		})
	}
}
