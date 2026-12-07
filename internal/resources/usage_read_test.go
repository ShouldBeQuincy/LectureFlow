// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package resources

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

type failingLedgerStore struct {
	db.Store
	fail bool
}

func (s *failingLedgerStore) Tx(ctx context.Context, fn func(db.Store) error) error {
	if s.fail {
		return errors.New("fixture: usage ledger temporarily unavailable")
	}
	return s.Store.Tx(ctx, fn)
}

func TestResourceUsageReadFailure(t *testing.T) {
	ctx := context.Background()
	st, err := db.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	store := &failingLedgerStore{Store: st}
	clock := newClock()
	p := model.Provider{ID: "plan", Type: model.ProviderChatGPTPlan}
	s := New(Deps{Store: store, Now: clock.Now, RunCmd: (&fakeSMI{}).Run, Providers: func() []model.Provider { return []model.Provider{p} }})
	rowJSON := func() string {
		t.Helper()
		raw, err := json.Marshal(s.Snapshot(ctx).Providers[0])
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	empty := rowJSON()
	var first Provider
	if err := json.Unmarshal([]byte(empty), &first); err != nil || first.UsageTodayAvailable == nil || !*first.UsageTodayAvailable || first.Today.Requests != 0 {
		t.Fatalf("empty ledger: %s", empty)
	}
	if err := st.AddUsageDaily(ctx, model.UsageDaily{ProviderID: p.ID, Day: clock.Now().Format(time.DateOnly), Requests: 1, PromptTokens: 71}); err != nil {
		t.Fatal(err)
	}
	if got := s.Snapshot(ctx).Providers[0].Today; got.Requests != 1 || got.PromptTokens != 71 {
		t.Fatalf("control: %+v", got)
	}
	store.fail = true
	if got := rowJSON(); got == empty {
		t.Fatalf("ledger failure returned the same provider JSON as a confirmed empty ledger: %s", got)
	}
	failed := s.Snapshot(ctx).Providers[0]
	if failed.UsageTodayAvailable == nil || *failed.UsageTodayAvailable {
		t.Fatalf("read failure: %+v", failed)
	}
	store.fail = false
	recovered := s.Snapshot(ctx).Providers[0]
	if recovered.UsageTodayAvailable == nil || !*recovered.UsageTodayAvailable || recovered.Today.PromptTokens != 71 {
		t.Fatalf("recovered ledger: %+v", recovered)
	}
}
