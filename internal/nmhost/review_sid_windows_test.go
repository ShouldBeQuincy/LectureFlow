// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package nmhost

import (
	"errors"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Review of readPipeServerToken's direct reading of the mandatory label
// (race fix 2026-12-01): for every label Windows lets us put on a token,
// the integrity read equals the last sub-authority Windows itself reports
// (ConvertSidToStringSid), and the trust decision follows it.

// reviewLabelSID is S-1-16-rids... (or any authority), freed at cleanup.
func reviewLabelSID(t *testing.T, auth windows.SidIdentifierAuthority, rids ...uint32) *windows.SID {
	t.Helper()
	var r [8]uint32
	copy(r[:], rids)
	var sid *windows.SID
	if err := windows.AllocateAndInitializeSid(&auth, uint8(len(rids)), r[0], r[1], r[2], r[3], r[4], r[5], r[6], r[7], &sid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { windows.FreeSid(sid) })
	return sid
}

// reviewLabeledToken is a primary token like ours whose mandatory label is
// sid, or Windows' refusal to set it.
func reviewLabeledToken(t *testing.T, sid *windows.SID) (windows.Token, error) {
	t.Helper()
	var cur windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(),
		windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ADJUST_DEFAULT|windows.TOKEN_ASSIGN_PRIMARY, &cur); err != nil {
		t.Fatal(err)
	}
	defer cur.Close()
	var tok windows.Token
	if err := windows.DuplicateTokenEx(cur, 0, nil, windows.SecurityImpersonation, windows.TokenPrimary, &tok); err != nil {
		t.Fatal(err)
	}
	tml := windows.Tokenmandatorylabel{Label: windows.SIDAndAttributes{Sid: sid, Attributes: windows.SE_GROUP_INTEGRITY}}
	if err := windows.SetTokenInformation(tok, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&tml)), tml.Size()); err != nil {
		tok.Close()
		return 0, err
	}
	t.Cleanup(func() { tok.Close() })
	return tok, nil
}

// reviewWindowsLabel is the token's label as Windows formats it
// (ConvertSidToStringSid) and its sub-authorities parsed from that text.
func reviewWindowsLabel(t *testing.T, tok windows.Token) (string, []uint32) {
	t.Helper()
	b, err := tokenInformation(tok, windows.TokenIntegrityLevel, 64)
	if err != nil {
		t.Fatal(err)
	}
	label := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&b[0]))
	s := label.Label.Sid.String()
	runtime.KeepAlive(b)
	parts := strings.Split(s, "-")
	if len(parts) < 3 || parts[0] != "S" {
		t.Fatalf("label %q", s)
	}
	var rids []uint32
	for _, p := range parts[3:] {
		v, err := strconv.ParseUint(p, 10, 32)
		if err != nil {
			t.Fatalf("label %q: %v", s, err)
		}
		rids = append(rids, uint32(v))
	}
	return s, rids
}

func TestReviewIntegrityMatchesWindows(t *testing.T) {
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	var cur windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &cur); err != nil {
		t.Fatal(err)
	}
	defer cur.Close()
	own, err := readPipeServerToken(cur)
	if err != nil {
		t.Fatal(err)
	}
	str, rids := reviewWindowsLabel(t, cur)
	if len(rids) != 1 || own.integrity != rids[0] {
		t.Fatalf("own token: read %#x, Windows says %s", own.integrity, str)
	}
	compared := 0
	for _, rid := range []uint32{0, 1, 0x0fff, mandatoryLowRID, mandatoryLowRID + 1, 0x1800, mandatoryMediumRID - 1,
		mandatoryMediumRID, mandatoryMediumRID + 0x100, mandatoryHighRID - 1, mandatoryHighRID} {
		if rid > own.integrity {
			continue // raising needs a privilege
		}
		tok, err := reviewLabeledToken(t, reviewLabelSID(t, windows.SECURITY_MANDATORY_LABEL_AUTHORITY, rid))
		if err != nil {
			t.Errorf("label S-1-16-%d refused: %v", rid, err)
			continue
		}
		got, err := readPipeServerToken(tok)
		if err != nil {
			t.Errorf("S-1-16-%d: %v", rid, err)
			continue
		}
		str, rids := reviewWindowsLabel(t, tok)
		if len(rids) != 1 || rids[0] != rid || got.integrity != rid {
			t.Errorf("label %s: read %#x, set %#x", str, got.integrity, rid)
		}
		terr := trustPipeServer(got, me.User.Sid)
		if trusted := terr == nil; trusted != (rid >= mandatoryMediumRID) {
			t.Errorf("label %s: trusted %v (%v)", str, trusted, terr)
		}
		compared++
	}
	t.Logf("own label %s; %d labels compared", str, compared)
	if compared < 6 {
		t.Errorf("only %d labels could be compared", compared)
	}
}

// Labels outside the S-1-16-X form: whatever Windows accepts is read as its
// last sub-authority (or refused), never as something higher.
func TestReviewCraftedLabels(t *testing.T) {
	world := windows.SidIdentifierAuthority{Value: [6]byte{0, 0, 0, 0, 0, 1}}
	nt := windows.SECURITY_NT_AUTHORITY
	cases := []struct {
		name string
		sid  *windows.SID
	}{
		{"two sub-authorities, low last", reviewLabelSID(t, windows.SECURITY_MANDATORY_LABEL_AUTHORITY, mandatoryLowRID, 0)},
		{"two sub-authorities, untrusted first", reviewLabelSID(t, windows.SECURITY_MANDATORY_LABEL_AUTHORITY, 0, mandatoryLowRID)},
		{"no sub-authority", reviewLabelSID(t, windows.SECURITY_MANDATORY_LABEL_AUTHORITY)},
		{"Administrators (S-1-5-32-544)", reviewLabelSID(t, nt, 32, 544)},
		{"Everyone (S-1-1-0)", reviewLabelSID(t, world, 0)},
		{"system label (S-1-16-16384)", reviewLabelSID(t, windows.SECURITY_MANDATORY_LABEL_AUTHORITY, 0x4000)},
	}
	accepted := 0
	for _, c := range cases {
		tok, err := reviewLabeledToken(t, c.sid)
		if err != nil {
			t.Logf("%s (%s): refused by Windows: %v", c.name, c.sid, err)
			continue
		}
		accepted++
		got, rerr := readPipeServerToken(tok)
		str, rids := reviewWindowsLabel(t, tok)
		t.Logf("%s: Windows stored %s; read integrity %#x, err %v", c.name, str, got.integrity, rerr)
		switch {
		case len(rids) == 0:
			if rerr == nil {
				t.Errorf("%s: a label without sub-authorities read as %#x", c.name, got.integrity)
			}
		case rerr != nil:
			t.Errorf("%s: %v", c.name, rerr)
		case got.integrity != rids[len(rids)-1]:
			t.Errorf("%s: read %#x, Windows' last sub-authority is %#x", c.name, got.integrity, rids[len(rids)-1])
		}
		if !errors.Is(trustPipeServer(got, nil), ErrForeign) {
			t.Errorf("%s: trusted without our user", c.name)
		}
	}
	t.Logf("%d of %d crafted labels accepted by Windows", accepted, len(cases))
}
