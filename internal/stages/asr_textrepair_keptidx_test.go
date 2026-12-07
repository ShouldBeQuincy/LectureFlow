// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package stages

import (
	"slices"
	"testing"

	"lectureflow/internal/model"
)

// What the Go side does with kept_idx values a worker should never send, and
// with the answer of a worker that does not know kept_idx (from the
// independent review of the kept_idx protocol).

// rvTwoReviewed is textRepairLecture with sentences 1 and 3 reviewed.
func rvTwoReviewed(e *env) (model.Lecture, []model.Sentence) {
	l, ss := e.textRepairLecture()
	h := "With the key, right?"
	ss[3].HumanText = &h
	e.must(e.st.DeleteSentences(e.ctx, l.ID))
	e.must(e.st.InsertSentences(e.ctx, l.ID, ss))
	return l, ss
}

func rvRows(ss []model.Sentence) []any {
	var rows []any
	for _, x := range ss {
		rows = append(rows, resultSentence(x))
	}
	return rows
}

func TestTextRepairKeptIdxEdges(t *testing.T) {
	result := func(rows []any) map[string]any {
		return map[string]any{"prompt_terms_used": 2, "textrepair": trStats, "sentences": rows}
	}
	set := func(row any, key string, v any) any {
		m := row.(map[string]any)
		if v == nil {
			delete(m, key)
		} else {
			m[key] = v
		}
		return m
	}
	cases := []struct {
		name string
		res  func(ss []model.Sentence) any
		ok   bool
	}{
		{"control: both kept in order", func(ss []model.Sentence) any { return result(rvRows(ss)) }, true},
		{"old worker: no kept_idx at all", func(ss []model.Sentence) any {
			rows := rvRows(ss)
			set(rows[1], "kept_idx", nil)
			set(rows[3], "kept_idx", nil)
			return result(rows)
		}, false},
		{"one kept_idx missing", func(ss []model.Sentence) any {
			rows := rvRows(ss)
			set(rows[3], "kept_idx", nil)
			return result(rows)
		}, false},
		{"kept sentences swapped", func(ss []model.Sentence) any {
			rows := rvRows(ss)
			rows[1], rows[3] = rows[3], rows[1]
			return result(rows)
		}, false},
		{"kept_idx values swapped", func(ss []model.Sentence) any {
			rows := rvRows(ss)
			set(rows[1], "kept_idx", 3)
			set(rows[3], "kept_idx", 1)
			return result(rows)
		}, false},
		{"kept_idx on a sentence nobody reviewed", func(ss []model.Sentence) any {
			rows := rvRows(ss)
			set(rows[0], "kept_idx", 0)
			return result(rows)
		}, false},
		{"kept_idx out of range", func(ss []model.Sentence) any {
			rows := rvRows(ss)
			set(rows[3], "kept_idx", 99)
			return result(rows)
		}, false},
		{"kept_idx negative", func(ss []model.Sentence) any {
			rows := rvRows(ss)
			set(rows[1], "kept_idx", -1)
			return result(rows)
		}, false},
		{"kept_idx a string", func(ss []model.Sentence) any {
			rows := rvRows(ss)
			set(rows[1], "kept_idx", "1")
			return result(rows)
		}, false},
		{"kept_idx a fraction", func(ss []model.Sentence) any {
			rows := rvRows(ss)
			set(rows[1], "kept_idx", 1.5)
			return result(rows)
		}, false},
		{"a kept sentence returned a third time at the end", func(ss []model.Sentence) any {
			rows := rvRows(ss)
			return result(append(rows, resultSentence(ss[3])))
		}, false},
		{"a kept sentence with changed text", func(ss []model.Sentence) any {
			rows := rvRows(ss)
			set(rows[1], "text", "So the key is random.")
			return result(rows)
		}, false},
		{"only kept sentences come back", func(ss []model.Sentence) any {
			rows := rvRows(ss)
			return result([]any{rows[1], rows[3]})
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			l, ss := rvTwoReviewed(e)
			e.useFakeTextRepair(c.res(slices.Clone(ss)))
			before := e.sentences(l.ID)
			r := e.run(e.stage(e.deps(nil), model.StageASR), l.ID)
			after := e.sentences(l.ID)
			if c.ok {
				if r.err != nil {
					t.Fatalf("unexpected error %v", r.err)
				}
				var human []string
				for _, x := range after {
					if x.HumanText != nil {
						human = append(human, *x.HumanText)
					}
				}
				if !slices.Equal(human, []string{*ss[1].HumanText, *ss[3].HumanText}) {
					t.Fatalf("human texts after the run: %q", human)
				}
				return
			}
			if r.err == nil {
				t.Fatalf("no error; sentences now %d", len(after))
			}
			if got := codeOf(r.err); got != CodeTextRepairUnparsable {
				t.Errorf("code %q", got)
			}
			if len(after) != len(before) {
				t.Fatalf("%d sentences after, %d before", len(after), len(before))
			}
			for i := range before {
				if before[i].Text != after[i].Text || (before[i].HumanText == nil) != (after[i].HumanText == nil) {
					t.Errorf("sentence %d changed although the run failed", i)
				}
			}
			t.Logf("refused: %v", r.err)
		})
	}
}
