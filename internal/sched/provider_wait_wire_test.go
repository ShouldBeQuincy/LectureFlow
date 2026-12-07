// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package sched

import (
	"errors"
	"testing"

	"lectureflow/internal/model"
)

func TestProviderWaitForNoteOneDelivery(t *testing.T) {
	st, set := poolSettings(t)
	sub := insertSubProvider(t, st, set, "sub1", model.ProviderChatGPTPlan)
	pool := NewPoolWithSettings(st, set, PoolOptions{})
	plain := ProviderAuth(sub.ID, errors.New("sign-in needed"))
	marked := ProviderWaitForNote(plain)
	if errors.Unwrap(marked) != plain || fromHold(marked) {
		t.Fatalf("wait was marked as delivered before notification: %T", marked)
	}
	if !pool.NoteProviderWait(marked) {
		t.Fatal("first wire notification was refused")
	}
	if !fromHold(marked) || pool.NoteProviderWait(marked) || ProviderWaitForNote(marked) != marked {
		t.Fatal("returned wait could be notified twice or changed identity")
	}
	if got := pool.holdReason(sub.ID); got != model.WaitProviderAuth {
		t.Fatalf("hold reason %q", got)
	}
}
