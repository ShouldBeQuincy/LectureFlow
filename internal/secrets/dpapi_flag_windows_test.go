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
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func protectDPAPIFixture(t *testing.T, plain []byte, flags uint32) []byte {
	t.Helper()
	in := windows.DataBlob{Size: uint32(len(plain)), Data: &plain[0]}
	ent := windows.DataBlob{Size: uint32(len(dpapiEntropy)), Data: &dpapiEntropy[0]}
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, &ent, 0, nil, flags, &out); err != nil {
		t.Skipf("DPAPI is not usable in this environment: %v", err)
	}
	b := append([]byte(nil), unsafe.Slice(out.Data, out.Size)...)
	windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	return b
}

func writeDPAPIKeyDir(t *testing.T, blob []byte) string {
	t.Helper()
	dir := t.TempDir()
	b, err := json.Marshal(map[string]any{"format": keyFileFormat, "version": 1, "protection": "dpapi",
		"key": base64.StdEncoding.EncodeToString(blob)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, KeyFileName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestMachineScopedBlobWithClearedFlagIsNotTrusted(t *testing.T) {
	foreign := bytes.Repeat([]byte{0x5a}, KeySize)
	machine := protectDPAPIFixture(t, foreign, windows.CRYPTPROTECT_UI_FORBIDDEN|windows.CRYPTPROTECT_LOCAL_MACHINE)
	if len(machine) < 44 {
		t.Fatalf("unexpected blob length %d", len(machine))
	}
	flags := binary.LittleEndian.Uint32(machine[40:44])
	t.Logf("machine-scoped blob: dwFlags %#x", flags)
	if flags&windows.CRYPTPROTECT_LOCAL_MACHINE == 0 {
		t.Fatalf("the machine-scoped blob does not carry the flag at offset 40 (%#x): the product's check reads the wrong field", flags)
	}
	// control: untouched, it is refused
	if k, err := PeekTrustedImportKey(writeDPAPIKeyDir(t, machine)); err == nil {
		t.Fatalf("control: an untouched machine-scoped blob was trusted (key %d bytes)", len(k))
	}
	// the flag bit cleared, everything else as it was
	tampered := append([]byte(nil), machine...)
	binary.LittleEndian.PutUint32(tampered[40:44], flags&^windows.CRYPTPROTECT_LOCAL_MACHINE)
	if !userScopedKeyBlob(tampered) {
		t.Fatal("test setup: the tampered blob should pass the flag check")
	}
	if k, err := PeekTrustedImportKey(writeDPAPIKeyDir(t, tampered)); err == nil {
		t.Errorf("a machine-scoped DPAPI blob with its flag bit cleared was trusted as this account's key (opened: %v)", bytes.Equal(k, foreign))
	} else {
		t.Logf("flag cleared: refused (%v)", err)
	}
	// every other single-bit edit of the flags word
	for bit := uint(0); bit < 32; bit++ {
		tb := append([]byte(nil), machine...)
		binary.LittleEndian.PutUint32(tb[40:44], (flags&^windows.CRYPTPROTECT_LOCAL_MACHINE)^(1<<bit))
		if !userScopedKeyBlob(tb) {
			continue
		}
		if _, err := PeekTrustedImportKey(writeDPAPIKeyDir(t, tb)); err == nil {
			t.Errorf("flags %#x: a machine-scoped blob was trusted", binary.LittleEndian.Uint32(tb[40:44]))
		}
	}
	// a blob shorter than the header claims / trailing bytes: never trusted
	for _, tb := range [][]byte{machine[:43], machine[:40], append(append([]byte(nil), tampered...), 0)} {
		if _, err := PeekTrustedImportKey(writeDPAPIKeyDir(t, tb)); err == nil {
			t.Errorf("a cut or padded machine-scoped blob (%d bytes) was trusted", len(tb))
		}
	}
}
