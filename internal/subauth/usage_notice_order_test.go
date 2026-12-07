// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package subauth

import (
	"testing"
	"testing/synctest"
	"time"

	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
)

// Exercise the notification/cache boundary using the same callback dispatcher
// and cache reset as the application. Both notices carry the same provider ID.
// g1 and g2 label the order at the sender, never a field in either notice.
func TestG3rUsageNoticeOrder(t *testing.T) {
	for _, tc := range []struct {
		name string
		late bool
	}{
		{name: "g1_before_g2"},
		{name: "g1_after_g2_sample", late: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const provider = "fixture"
				cache := planusage.New(planusage.Options{})
				defer cache.Close()
				manager := New(Options{OnSignedIn: cache.Reset})
				defer manager.Close()

				publish := func(id string, used float64, at time.Time) {
					if receive := cache.BindNote(id); receive != nil {
						receive(model.PlanUsage{Available: true, FetchedAt: at, Windows: []model.PlanWindow{
							{ID: "primary", UsedPercent: &used},
						}})
					}
				}
				check := func(stage string, u model.PlanUsage, ok bool, used float64, at time.Time) {
					t.Helper()
					if !ok || !u.Available || !u.Passive || u.Stale || !u.FetchedAt.Equal(at) || len(u.Windows) != 1 ||
						u.Windows[0].ID != "primary" || u.Windows[0].UsedPercent == nil {
						t.Errorf("%s: cached=%t, available=%t, windows=%d; want passive %.0f%% at %s", stage, ok, u.Available, len(u.Windows), used, at)
						return
					}
					if got := *u.Windows[0].UsedPercent; got != used {
						t.Errorf("%s: got %.0f%%, want %.0f%%", stage, got, used)
					}
				}
				oldAt := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
				newAt := oldAt.Add(time.Second)
				publish(provider, 17, oldAt)
				old, ok := cache.Get(provider)
				check("g1", old, ok, 17, oldAt)

				// Releasing this gate changes only the order of notification delivery.
				releaseG1 := make(chan struct{})
				manager.call(func(id string) {
					<-releaseG1
					manager.o.OnSignedIn(id)
				}, provider)
				synctest.Wait()
				if !tc.late {
					close(releaseG1)
					synctest.Wait()
				}
				var newSample model.PlanUsage
				var saved bool
				manager.call(func(id string) {
					manager.o.OnSignedIn(id)
					publish(id, 73, newAt)
					newSample, saved = cache.Get(id)
				}, provider)
				synctest.Wait()
				if tc.late {
					close(releaseG1)
					synctest.Wait()
				}
				check("g2 after publishing", newSample, saved, 73, newAt)
				final, ok := cache.Get(provider)
				check("g2 after both notices", final, ok, 73, newAt)
			})
		})
	}
}
