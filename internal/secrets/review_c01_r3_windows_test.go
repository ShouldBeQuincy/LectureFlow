// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

//go:build windows

package secrets

// Independent review of C01, round 3: the DPAPI scope check now sits in
// decodeKeyFile, which Setup also uses for this installation's own key file.
// With real DPAPI blobs (what users have on disk) the protections of sec3 L4
// must hold as before. A failing test here is a review finding.

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// R3-K3: a real DPAPI key file of this account, the store down at the next
// start (DPAPI failing for the account): the key file is kept as it is, no
// new key is made; with the store back, the same key opens again.
func TestReviewC01R3RealBlobStoreDownKeepsKeyFile(t *testing.T) {
	reset(t)
	dir := t.TempDir()
	if _, err := Setup(dir, nil); err != nil {
		t.Fatal(err)
	}
	sealed := sealWithCurrent(t)
	before, err := os.ReadFile(filepath.Join(dir, KeyFileName))
	if err != nil {
		t.Fatal(err)
	}
	reset(t)
	down := &fakeStore{account: "any", down: true}
	op, ou := sysProtect, sysUnprotect
	sysProtect, sysUnprotect = down.protect, down.unprotect
	st, err := Setup(dir, nil)
	sysProtect, sysUnprotect = op, ou
	if !errors.Is(err, ErrUnavailable) || !st.Unavailable || st.Replaced != "" {
		t.Fatalf("store down with a real key file: %+v %v", st, err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, KeyFileName))
	if !bytes.Equal(before, after) || len(backups(t, dir)) > 0 {
		t.Fatal("the real key file was touched while the store was down")
	}
	reset(t)
	if st, err := Setup(dir, nil); err != nil || st.Created || st.Replaced != "" {
		t.Fatalf("store back: %+v %v", st, err)
	}
	if _, _, err := OpenAny(sealed); err != nil {
		t.Fatalf("the value sealed before does not open: %v", err)
	}
}
