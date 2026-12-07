// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

//go:build windows

package relocate

// Independent review of C01, round 2: the source data key that claims DPAPI.
// A failing test here is a review finding, not a flaky test.

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"

	"lectureflow/internal/secrets"
)

// r2DPAPI protects plain the way internal/secrets does (the same entropy,
// protect_windows.go dpapiEntropy), with flags.
func r2DPAPI(t *testing.T, plain []byte, flags uint32) []byte {
	t.Helper()
	entropy := []byte("LectureFlow data key v1")
	in := windows.DataBlob{Size: uint32(len(plain)), Data: &plain[0]}
	ent := windows.DataBlob{Size: uint32(len(entropy)), Data: &entropy[0]}
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, &ent, 0, nil, flags, &out); err != nil {
		t.Fatal(err)
	}
	b := append([]byte(nil), unsafe.Slice(out.Data, out.Size)...)
	windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	return b
}

// R2-K2 (P1-1, lead ruling (a): "受系统保护且本账户能解开"): a DPAPI blob made
// with CRYPTPROTECT_LOCAL_MACHINE opens for every account of this computer,
// and every account can make one. Such a key file is any local account's,
// not this account's: its credentials must not be trusted. The user-scoped
// blob of this account (the user's own export) stays trusted (control).
func TestReviewC01R2MachineScopeDPAPIKeyIsNotThisAccounts(t *testing.T) {
	foreign := bytes.Repeat([]byte{0x5a}, secrets.KeySize)
	keyFile := func(blob []byte) []byte {
		return r2KeyFile(map[string]any{"format": "lectureflow-datakey", "version": 1, "protection": "dpapi", "key": base64.StdEncoding.EncodeToString(blob)})
	}
	user := r2DPAPI(t, foreign, windows.CRYPTPROTECT_UI_FORBIDDEN)
	machine := r2DPAPI(t, foreign, windows.CRYPTPROTECT_UI_FORBIDDEN|windows.CRYPTPROTECT_LOCAL_MACHINE)
	if len(user) > 44 && len(machine) > 44 {
		t.Logf("DPAPI blob dwFlags (offset 40): user-scoped %#x, machine-scoped %#x", binary.LittleEndian.Uint32(user[40:44]), binary.LittleEndian.Uint32(machine[40:44]))
	}
	if got := r2ImportWithKeyFile(t, foreign, keyFile(user)); len(got) != 3 {
		t.Fatalf("control: a key DPAPI-protected for this account is not trusted: %v", got)
	}
	if got := r2ImportWithKeyFile(t, foreign, keyFile(machine)); len(got) != 0 {
		t.Errorf("a machine-scoped DPAPI key (any local account can make one) made foreign credentials usable here: %v", got)
	}
}
