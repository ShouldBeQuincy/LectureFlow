// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

//go:build windows

package relocate

// Independent review of C01, round 3: real DPAPI (CryptProtectData of this
// account, user and machine scope, with the program's entropy) end to end —
// the confirmation's disposition and the import's result — and blobs whose
// header was tampered with. A failing test here is a review finding.

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"

	"lectureflow/internal/colab"
	"lectureflow/internal/db"
	"lectureflow/internal/secrets"
)

func r3DPAPIKeyFile(blob []byte) []byte {
	b, _ := json.Marshal(map[string]any{"format": "lectureflow-datakey", "version": 1, "protection": "dpapi", "key": base64.StdEncoding.EncodeToString(blob)})
	return b
}

// R3-K1 (round-3 P2-2, lead check 2): a library whose key file holds its
// data key in a real DPAPI blob of this account. User scope (the user's own
// other installation): every credential is retained, and the confirmation
// says so. Machine scope (any local account can make it), or a header that
// was tampered with: every credential is discarded, the confirmation says
// so, and nothing panics.
func TestReviewC01R3RealDPAPIEndToEnd(t *testing.T) {
	colabPlain, sshPlain := `{"refresh_token":"test-only"}`, "test-only-private-key"
	user := r2DPAPI(t, r3Foreign, windows.CRYPTPROTECT_UI_FORBIDDEN)
	machine := r2DPAPI(t, r3Foreign, windows.CRYPTPROTECT_UI_FORBIDDEN|windows.CRYPTPROTECT_LOCAL_MACHINE)
	t.Logf("dwFlags: user %#x, machine %#x", binary.LittleEndian.Uint32(user[40:44]), binary.LittleEndian.Uint32(machine[40:44]))
	flip := func(b []byte, set bool) []byte {
		c := append([]byte(nil), b...)
		f := binary.LittleEndian.Uint32(c[40:44])
		if set {
			f |= windows.CRYPTPROTECT_LOCAL_MACHINE
		} else {
			f &^= windows.CRYPTPROTECT_LOCAL_MACHINE
		}
		binary.LittleEndian.PutUint32(c[40:44], f)
		return c
	}
	for _, tc := range []struct {
		name string
		blob []byte
		want string
	}{
		{"user scope (control)", user, "retained"},
		{"machine scope", machine, "discarded"},
		{"user blob marked machine", flip(user, true), "discarded"},
		{"machine blob unmarked", flip(machine, false), "discarded"},
		{"cut to 43 bytes", user[:43], "discarded"},
		{"cut short", user[:len(user)-16], "discarded"},
		{"empty", []byte{}, "discarded"},
		{"one zero byte", []byte{0}, "discarded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lib := r3Library{
				provider: r3Seal(t, r3Foreign, db.SealPurposeProviderKey, db.ProviderKeyBinding("p1", r3Base), relocKeyA, 1),
				colab:    r3Seal(t, r3Foreign, db.SealPurposeKV, colab.KVCredential, colabPlain, 1),
				ssh:      r3Seal(t, r3Foreign, db.SealPurposeKV, r3SSHKey, sshPlain, 1),
				keyFile:  r3DPAPIKeyFile(tc.blob),
			}
			preview, actual := r3Outcome(t, lib)
			for _, k := range []string{"provider", "colab", "ssh"} {
				if preview[k] != actual[k] {
					t.Errorf("%s: the confirmation says %q, the import does %q", k, preview[k], actual[k])
				}
				if actual[k] != tc.want {
					t.Errorf("%s: imported as %q, want %q", k, actual[k], tc.want)
				}
			}
		})
	}
	// trailing bytes after a valid blob of this account: reported, not
	// asserted (the key would still be this account's own)
	t.Run("user blob with trailing bytes", func(t *testing.T) {
		lib := r3Library{
			provider: r3Seal(t, r3Foreign, db.SealPurposeProviderKey, db.ProviderKeyBinding("p1", r3Base), relocKeyA, 1),
			colab:    r3Seal(t, r3Foreign, db.SealPurposeKV, colab.KVCredential, colabPlain, 1),
			ssh:      r3Seal(t, r3Foreign, db.SealPurposeKV, r3SSHKey, sshPlain, 1),
			keyFile:  r3DPAPIKeyFile(append(append([]byte(nil), user...), bytes.Repeat([]byte{0xee}, 64)...)),
		}
		preview, actual := r3Outcome(t, lib)
		t.Logf("trailing bytes: preview %v, import %v", preview, actual)
		for _, k := range []string{"provider", "colab", "ssh"} {
			if preview[k] != actual[k] {
				t.Errorf("%s: the confirmation says %q, the import does %q", k, preview[k], actual[k])
			}
		}
	})
}

// R3-K2 (lead check 2): the application writes its own data key only in user
// scope, so refusing machine scope never refuses its own key: a data
// directory set up here, started again and offered as an import source keeps
// its key (no new key, nothing renamed) and is trusted.
func TestReviewC01R3AppWritesUserScopedKeys(t *testing.T) {
	secrets.ResetForTest()
	t.Cleanup(secrets.ResetForTest)
	dir := t.TempDir()
	st, err := secrets.Setup(dir, nil)
	if err != nil || !st.Created || st.Protection != secrets.ProtectionDPAPI {
		t.Fatalf("setup: %+v %v", st, err)
	}
	b, err := os.ReadFile(filepath.Join(dir, secrets.KeyFileName))
	if err != nil {
		t.Fatal(err)
	}
	var kf struct {
		Protection string `json:"protection"`
		Key        string `json:"key"`
	}
	if err := json.Unmarshal(b, &kf); err != nil {
		t.Fatal(err)
	}
	blob, err := base64.StdEncoding.DecodeString(kf.Key)
	if err != nil || len(blob) < 44 {
		t.Fatalf("blob: %d %v", len(blob), err)
	}
	if f := binary.LittleEndian.Uint32(blob[40:44]); f&windows.CRYPTPROTECT_LOCAL_MACHINE != 0 {
		t.Fatalf("the application's own key blob is machine-scoped: %#x", f)
	}
	sealed, err := secrets.SealFor(db.SealPurposeKV, "k", []byte("test-only"))
	if err != nil {
		t.Fatal(err)
	}
	k, err := secrets.PeekTrustedImportKey(dir)
	if err != nil {
		t.Fatalf("the application's own key file is not trusted as an import source: %v", err)
	}
	if p, err := secrets.OpenWithFor(k, db.SealPurposeKV, "k", sealed); err != nil || string(p) != "test-only" {
		t.Fatalf("the peeked key is not the data key: %v", err)
	}
	secrets.ResetForTest()
	st, err = secrets.Setup(dir, nil) // the next start
	if err != nil || st.Created || st.Replaced != "" {
		t.Fatalf("the next start replaced the application's own key: %+v %v", st, err)
	}
	if p, _, err := secrets.OpenAnyFor(db.SealPurposeKV, "k", sealed); err != nil || string(p) != "test-only" {
		t.Fatalf("a value sealed before the restart no longer opens: %v", err)
	}
}
