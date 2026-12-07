// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package claudecli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRunAfterPartialText(t *testing.T) {
	// The assistant text is the first (and only) event eligible for OnFirstEvent.
	const prefix = initLine + "\n" + `stdout {"type":"assistant","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"po"}]}}` + "\n"

	// replay writes these bytes verbatim so EOF falls inside the final JSON string.
	cutResult := filepath.Join(t.TempDir(), "cut-result.json")
	if err := os.WriteFile(cutResult, []byte(`{"type":"result","subtype":"success","is_error":false,"result":"pong`), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name         string
		ending       string
		wantKind     Kind
		cancelOnText bool
	}{
		{name: "truncated_final_json", ending: "replay " + cutResult + "\nexit 0", wantKind: KindBadOutput},
		{name: "nonzero_exit", ending: "exit 7", wantKind: KindCrashed},
		{name: "cancel", ending: "hang", cancelOnText: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t, prefix+tc.ending+"\n")
			r := f.request()
			r.Env = f.fakeVars()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			var receivedAt time.Time
			r.OnFirstEvent = func() {
				receivedAt = time.Now()
				if tc.cancelOnText {
					cancel()
				}
			}
			_, err := Run(ctx, r)
			if receivedAt.IsZero() {
				t.Fatalf("Run ended before receiving the assistant text (error %v)", err)
			}
			if !tc.cancelOnText {
				mustKind(t, err, tc.wantKind)
				return
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Run returned %v after cancellation, want context.Canceled", err)
			}
			if elapsed := time.Since(receivedAt); elapsed > 10*time.Second {
				t.Fatalf("Run took %s to return after cancellation, want at most 10 s", elapsed)
			}
		})
	}
}
