// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

//go:build windows

package secrets

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestUserScopedKeyBlobFlag(t *testing.T) {
	blob := make([]byte, 44)
	if !userScopedKeyBlob(blob) {
		t.Fatal("user-scoped blob rejected")
	}
	binary.LittleEndian.PutUint32(blob[40:44], windows.CRYPTPROTECT_LOCAL_MACHINE)
	if userScopedKeyBlob(blob) {
		t.Fatal("machine-scoped blob trusted")
	}
	if userScopedKeyBlob(blob[:43]) {
		t.Fatal("truncated blob trusted")
	}
}

func TestPeekTrustedImportKeyRejectsMachineScopeFlag(t *testing.T) {
	dir := t.TempDir()
	blob := make([]byte, 44)
	binary.LittleEndian.PutUint32(blob[40:44], windows.CRYPTPROTECT_LOCAL_MACHINE)
	file, err := json.Marshal(map[string]any{"format": keyFileFormat, "version": 1, "protection": "dpapi", "key": base64.StdEncoding.EncodeToString(blob)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, KeyFileName), file, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PeekTrustedImportKey(dir); err == nil || !strings.Contains(err.Error(), "machine-scoped") {
		t.Fatalf("machine-scoped key: %v", err)
	}
}

// DPAPI round trip for the current account; a changed blob, or one made
// without LectureFlow's entropy, does not open.
func TestDPAPIRoundTrip(t *testing.T) {
	key := testKey(0x5a)
	blob, err := protect(key)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(blob, key) {
		t.Fatal("the blob holds the key")
	}
	got, err := unprotect(blob)
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("unprotect: %x %v", got, err)
	}
	mod := append([]byte(nil), blob...)
	mod[len(mod)-5] ^= 0x40
	if _, err := unprotect(mod); err == nil {
		t.Fatal("a changed blob opened")
	}
	if _, err := unprotect(mod[:10]); err == nil {
		t.Fatal("a truncated blob opened")
	}
	// without the entropy (another program of the same account)
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(dataBlob(blob), nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err == nil {
		takeBlob(&out)
		t.Fatal("opened without LectureFlow's entropy")
	}
}
