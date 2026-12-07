// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package state

import (
	"context"
	"errors"
	"strconv"

	"lectureflow/internal/db"
	"lectureflow/internal/model"
)

func glossaryCheckKey(courseID, kind string) string {
	if kind == StaleJanitor {
		return model.KVPendingJanitorPrefix + courseID
	}
	return model.KVPendingGlossaryPrefix + courseID
}

// BumpGlossaryForCheck records the owed check in the term writer's transaction.
func BumpGlossaryForCheck(ctx context.Context, tx db.Store, courseID, kind string) (int, error) {
	version, err := tx.BumpGlossaryVersion(ctx, courseID)
	if err != nil {
		return 0, err
	}
	return version, tx.SetKV(ctx, glossaryCheckKey(courseID, kind), strconv.Itoa(version))
}

type pendingGlossaryCheck struct{}

// CheckPendingGlossary clears only the version observed before the check.
// A concurrent merge or an incomplete check leaves a marker for recovery.
func CheckPendingGlossary(ctx context.Context, st db.Store, courseID, kind string, check func(context.Context, string, StaleCause) error) error {
	key := glossaryCheckKey(courseID, kind)
	v, _, err := st.GetKV(ctx, key)
	if err != nil || v == "" || check == nil {
		return err
	}
	if err := check(context.WithValue(ctx, pendingGlossaryCheck{}, true), courseID, StaleCause{Kind: kind}); err != nil {
		return err
	}
	return st.Tx(ctx, func(tx db.Store) error {
		current, _, err := tx.GetKV(ctx, key)
		if err != nil || current != v {
			return err
		}
		return tx.SetKV(ctx, key, "")
	})
}

// ResumeGlossaryChecks runs before the scheduler's first scan, once stage
// hashers are available. One course's failure does not block the others.
func ResumeGlossaryChecks(ctx context.Context, st db.Store, check func(context.Context, string, StaleCause) error) error {
	courses, err := st.ListCourses(ctx)
	if err != nil {
		return err
	}
	errs := []error{db.PruneOrphanGlossaryChecks(ctx, st)}
	for _, c := range courses {
		for _, kind := range []string{StaleGlossary, StaleJanitor} {
			if err := CheckPendingGlossary(ctx, st, c.ID, kind, check); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
