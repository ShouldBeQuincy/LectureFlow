// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

//go:build replay

package stages

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lectureflow/internal/model"
	"lectureflow/internal/qa"
)

// Copy this test unchanged to the baseline to compare the same snapshot.
// immutable=1 is for an offline, consistent snapshot. It also avoids
// creating journal or WAL sidecars; any temporary sort is kept in memory.
func replaySnapshot(t *testing.T) (*sql.Tx, map[string][]model.Term) {
	t.Helper()
	path := os.Getenv("LF_REPLAY_DB")
	if path == "" {
		t.Fatal("LF_REPLAY_DB is required")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: filepath.ToSlash(abs)}).EscapedPath()+"?mode=ro&immutable=1&_pragma=temp_store(memory)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback() })

	courses := map[string][]model.Term{}
	terms, err := tx.Query("SELECT course_id,en,zh,enabled,tier FROM term ORDER BY course_id,en_key")
	if err != nil {
		t.Fatal(err)
	}
	defer terms.Close()
	for terms.Next() {
		var course string
		var term model.Term
		if err := terms.Scan(&course, &term.En, &term.Zh, &term.Enabled, &term.Tier); err != nil {
			t.Fatal(err)
		}
		courses[course] = append(courses[course], term)
	}
	if err := terms.Err(); err != nil {
		t.Fatal(err)
	}

	return tx, courses
}

func TestReplayAppliedRepairPatches(t *testing.T) {
	tx, courses := replaySnapshot(t)
	// sentence.text is the effective text, including review decisions.
	rows, err := tx.Query(`SELECT p.id,l.course_id,p.before,p.after FROM patch p
        JOIN lecture l ON l.id=p.lecture_id
        JOIN sentence s ON s.lecture_id=p.lecture_id AND s.idx=p.sentence_idx
        WHERE s.text=p.after ORDER BY p.id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	total, rejected := 0, 0
	for rows.Next() {
		var id, course, before, after string
		if err := rows.Scan(&id, &course, &before, &after); err != nil {
			t.Fatal(err)
		}
		total++
		if protectedRepairReason(before, after, courses[course]) != "" || repeatedCorrection(before, after) {
			rejected++
			t.Logf("rejected_id=%s", id)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	t.Logf("total=%d kept=%d rejected=%d", total, total-rejected, rejected)
}

func TestReplayTranslationQA(t *testing.T) {
	tx, courses := replaySnapshot(t)
	rows, err := tx.Query(`SELECT l.id,s.idx,l.course_id,s.text,s.zh FROM sentence s
        JOIN lecture l ON l.id=s.lecture_id WHERE s.zh <> '' ORDER BY l.id,s.idx`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	// Keep both numeric failure codes under rule 5, and count each sentence
	// only once for rule 2 even when several required terms are missing.
	rules := [...][]string{{qa.CodeEmpty}, {qa.CodeTermMissing}, {qa.CodeMostlyEnglish}, {qa.CodeLengthRatio}, {qa.CodeNumberMissing, qa.CodeNumbersMissing}}
	var counts [len(rules)]int
	total := 0
	for rows.Next() {
		var lecture, course, target, zh string
		var idx int
		if err := rows.Scan(&lecture, &idx, &course, &target, &zh); err != nil {
			t.Fatal(err)
		}
		total++
		failures := qa.Failures(target, strings.TrimSpace(zh), courses[course])
		if len(failures) == 0 {
			continue
		}
		seen := map[string]bool{}
		for _, f := range failures {
			seen[f.Code] = true
		}
		var codes []string
		for i, rule := range rules {
			for _, code := range rule {
				if seen[code] {
					codes = append(codes, code)
					counts[i]++
					break
				}
			}
		}
		t.Logf("lecture_id=%s idx=%d codes=%s", lecture, idx, strings.Join(codes, ","))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	t.Logf("total=%d rule1=%d rule2=%d rule3=%d rule4=%d rule5=%d", total, counts[0], counts[1], counts[2], counts[3], counts[4])
}
