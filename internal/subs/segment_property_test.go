// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package subs

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"unicode"
)

// The VTT export and the player preserve the stored sentences. For
// random lectures (text equal to or differing from asr_text, with and
// without word times, pauses, degenerate times, overlapping sentences):
//   - the English of a sentence's cues, joined by single spaces, is its text;
//   - the Chinese chunks, in order and without the repeats of P4.4 (a cue
//     showing the previous chunk again, cues sharing a chunk at a pause),
//     are the translation, nothing lost and nothing twice;
//   - cues have StartMS < EndMS and never overlap.
//
// Seeded and bounded: 4000 lectures of at most 6 sentences.
func TestCuesKeepEveryWordAndCharacter(t *testing.T) {
	rng := rand.New(rand.NewSource(20261207))
	enWords := []string{"so", "the", "key", "is", "secret,", "and", "AES-256", "works.", "Okay?", "block", "cipher;", "because", "IND-CCA", "which", "x", "O(n", "log", "n)", "3.14", "—", "plaintext:", "mode"}
	zhPunct := []rune("，。；：？！、")
	nextHan := rune(0x4E00)
	han := func() rune { nextHan++; return nextHan } // a Han character is used once per translation: a repeated chunk is a real repeat
	strip := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return -1
			}
			return r
		}, s)
	}
	for iter := 0; iter < 4000; iter++ {
		var ss []Sentence
		clock := int64(rng.Intn(3000))
		for idx := 0; idx < 1+rng.Intn(6); idx++ {
			n := 1 + rng.Intn(40)
			var asr []string
			var words []Word
			start := clock
			for k := 0; k < n; k++ {
				w := enWords[rng.Intn(len(enWords))]
				asr = append(asr, w)
				if rng.Intn(12) == 0 {
					clock += int64(1500 + rng.Intn(4000)) // a pause
				}
				d := int64(rng.Intn(900))
				if rng.Intn(25) == 0 {
					d = 0
				}
				words = append(words, Word{W: w, S: clock, E: clock + d})
				clock += d + int64(rng.Intn(200))
			}
			s := Sentence{Idx: idx, StartMS: start, EndMS: clock, ASRText: strings.Join(asr, " ")}
			text := append([]string(nil), asr...)
			switch rng.Intn(4) {
			case 0: // unchanged
			case 1: // a word replaced, one inserted, one removed
				text[rng.Intn(len(text))] = "repaired"
				p := rng.Intn(len(text) + 1)
				text = append(text[:p], append([]string{"inserted"}, text[p:]...)...)
				if len(text) > 2 {
					q := rng.Intn(len(text))
					text = append(text[:q], text[q+1:]...)
				}
			case 2: // case and punctuation
				for k := range text {
					if rng.Intn(3) == 0 {
						text[k] = strings.ToUpper(text[k])
					}
				}
			case 3: // a human rewrite
				text = []string{"A", "completely", "different", "sentence", "written", "by", "a", "person."}
			}
			s.Text = strings.Join(text, " ")
			if rng.Intn(5) != 0 {
				s.Words = words
			}
			if rng.Intn(6) != 0 {
				nextHan = 0x4E00 // unique inside one translation
				var zh []rune
				for k := 0; k < 1+rng.Intn(60); k++ {
					switch r := rng.Intn(14); {
					case r == 0:
						zh = append(zh, zhPunct[rng.Intn(len(zhPunct))])
					case r == 1:
						zh = append(zh, []rune(fmt.Sprintf(" AES-%d ", 100+iter%900))...)
					default:
						zh = append(zh, han())
					}
				}
				s.Zh = string(zh)
			}
			if rng.Intn(10) == 0 {
				clock -= int64(rng.Intn(2000)) // the next sentence overlaps this one
				if clock < 0 {
					clock = 0
				}
			} else {
				clock += int64(rng.Intn(4000))
			}
			ss = append(ss, s)
		}
		cues := SegmentLecture(ss)
		en := map[int][]string{}
		zh := map[int][]string{}
		var prevEnd int64 = -1
		for i, c := range cues {
			if c.EndMS <= c.StartMS {
				t.Fatalf("iter %d cue %d: no duration: %+v", iter, i, c)
			}
			if c.StartMS < prevEnd {
				t.Fatalf("iter %d cue %d: starts at %d before the previous cue ended at %d", iter, i, c.StartMS, prevEnd)
			}
			prevEnd = c.EndMS
			if c.En != "" {
				en[c.SentenceIdx] = append(en[c.SentenceIdx], c.En)
			}
			if z := zh[c.SentenceIdx]; c.Zh != "" && (len(z) == 0 || z[len(z)-1] != c.Zh) {
				zh[c.SentenceIdx] = append(z, c.Zh)
			}
		}
		for _, s := range ss {
			if got, want := strings.Join(en[s.Idx], " "), strings.Join(strings.Fields(s.Text), " "); got != want {
				t.Fatalf("iter %d sentence %d: English of the cues\n got %q\nwant %q", iter, s.Idx, got, want)
			}
			if got, want := strip(strings.Join(zh[s.Idx], "")), strip(s.Zh); got != want {
				var own []string
				for _, c := range cues {
					if c.SentenceIdx == s.Idx {
						own = append(own, fmt.Sprintf("[%d-%d en=%q zh=%+q]", c.StartMS, c.EndMS, c.En, c.Zh))
					}
				}
				t.Fatalf("iter %d sentence %d: Chinese of the cues\n got %+q\nwant %+q\ntext %q\nzh %+q\nwords %v\ncues %s", iter, s.Idx, got, want, s.Text, s.Zh, s.Words != nil, strings.Join(own, "\n     "))
			}
		}
	}
}
