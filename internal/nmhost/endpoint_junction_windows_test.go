// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

//go:build windows

package nmhost

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A10 review: the fallback directory is checked without following a link.
// A junction needs no privilege on Windows and Lstat does not report it as
// a directory, so following it (os.Stat) would accept it.
func TestShortSocketDirRejectsJunction(t *testing.T) {
	d := t.TempDir()
	target := filepath.Join(d, "real")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(d, "link")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v: %s", err, out)
	}
	t.Cleanup(func() { os.Remove(link) })
	if err := checkShortEndpointDir(target); err != nil {
		t.Fatalf("a real directory was refused: %v", err)
	}
	if err := checkShortEndpointDir(link); err == nil {
		t.Fatal("accepted a junction as the fallback socket directory")
	}
}
