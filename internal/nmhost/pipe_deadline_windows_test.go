// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package nmhost

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestPipeWriteDeadlineChangedWhileBlocked(t *testing.T) {
	cl, _ := reviewPipePair(t)
	done := reviewWriteChunks(cl)
	time.Sleep(150 * time.Millisecond)
	if err := cl.SetWriteDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("blocked write ended with %v, want deadline exceeded", err)
		}
	case <-time.After(3 * time.Second):
		cl.Close()
		t.Fatal("new deadline did not end the blocked write")
	}
}

func TestPipeWriteDeadlineClearedWhileBlocked(t *testing.T) {
	cl, _ := reviewPipePair(t)
	if err := cl.SetWriteDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	done := reviewWriteChunks(cl)
	time.Sleep(150 * time.Millisecond)
	if err := cl.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		t.Fatalf("write ended after the deadline was cleared: %v", err)
	case <-time.After(700 * time.Millisecond):
	}
	cl.Close()
	if err := <-done; err == nil {
		t.Fatal("blocked write returned no error after Close")
	}
}
