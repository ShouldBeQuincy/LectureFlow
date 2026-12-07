// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package main

import (
	"regexp"
	"time"

	"lectureflow/internal/claudecli"
	"lectureflow/internal/model"
	"lectureflow/internal/planusage"
	"lectureflow/internal/resources"
)

// The CLI only reports usage in a rate_limit_event on an existing request.
// Both operations are synchronous memory writes; planusage delivers its SSE
// change notification outside its lock. There is no active CLI usage source.
//
// A nil event ends the observation (a new sign-in check, another executable,
// a refused sign-in). planusage.ClearPassive drops the snapshot and every
// receiver bound so far (also one still without an answer) in one step, and
// the next answer's values are taken again at once; a provider that Forget
// sealed (deleted, turned off) stays sealed, even when Forget runs at the
// same time.
func claudeCLIUsageSink(store *planusage.Service) func(string, string, *claudecli.Limits, time.Time) {
	return func(id, plan string, limits *claudecli.Limits, at time.Time) {
		if limits == nil {
			store.ClearPassive(id)
			return
		}
		store.Note(id, claudePlanUsage(plan, limits, at))
	}
}

// Window identifiers, including future ones, are suitable for display.
// Free-form text is never taken as a window's name or status.
var cliWindowID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

func claudePlanUsage(plan string, l *claudecli.Limits, at time.Time) model.PlanUsage {
	u := model.PlanUsage{Plan: plan, ManageURL: resources.ClaudeUsageURL, FetchedAt: at.UTC(), Passive: true}
	switch o := l.Overage; {
	case o.Known && o.InUse:
		u.Overage = model.OverageInUse
	case o.Status == "rejected":
		u.Overage = model.OverageOff
	case o.Status == "allowed" || o.Status == "allowed_warning":
		u.Overage = model.OverageAvailable
	}
	bindingSeen := false
	for _, window := range l.Windows {
		if window.ID != "" && !cliWindowID.MatchString(window.ID) {
			continue
		}
		if window.ID == l.Type {
			bindingSeen = true
			if window.ResetsAt == nil {
				window.ResetsAt = l.ResetsAt
			}
			if window.Status == "" {
				window.Status = l.Status
			}
		}
		u.Windows = append(u.Windows, claudePlanWindow(window))
	}
	// A rejected binding window can have only a type, reset and status,
	// without unifiedWindows or a utilization. Keep its percentage absent.
	canPlaceBinding := cliWindowID.MatchString(l.Type) || (l.Type == "" && len(u.Windows) == 0)
	if !bindingSeen && canPlaceBinding {
		w := claudePlanWindow(claudecli.Window{ID: l.Type, ResetsAt: l.ResetsAt, Status: l.Status})
		if w.ResetsAt != nil || w.Status != "" {
			u.Windows = append(u.Windows, w)
		}
	}
	u.Available = len(u.Windows) > 0 || u.Overage != model.OverageUnknown
	return u
}

func claudePlanWindow(w claudecli.Window) model.PlanWindow {
	v := model.PlanWindow{ID: w.ID, ResetsAt: w.ResetsAt}
	// The CLI names the window but supplies no duration in seconds.
	switch w.Status {
	case "allowed", "allowed_warning", "rejected":
		v.Status = w.Status
	}
	// CLI 2.1.330 reports fractions in [0,1]. A missing or unsupported
	// value is unknown; only the explicitly reported number 0 means 0%.
	if r := w.Utilization; r != nil && *r >= 0 && *r <= 1 {
		percent := *r * 100
		v.UsedPercent = &percent
	}
	return v
}
