// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package qa

import (
	"slices"
	"testing"

	"lectureflow/internal/model"
)

func failureCodes(fails []Failure) []string {
	out := make([]string, len(fails))
	for i, f := range fails {
		out[i] = f.Code
	}
	return out
}

func TestAdjacentChineseIdentifiers(t *testing.T) {
	lru := []model.Term{{En: "LRU", Enabled: true}} // enforce, no zh: stays in English (§13.5)
	for _, c := range []struct {
		name, en, spaced, unspaced string
		terms                      []model.Term
	}{
		{"A20 sample: acronyms retained", "Use AES CBC MAC for this operation.",
			"此操作使用 AES、CBC 和 MAC。", "此操作使用AES、CBC和MAC。", nil},
		{"A20 sample: Latin identifiers retained", "Run MixColumns then AddRoundKey with SHA256 for each block.",
			"对每个分组运行 MixColumns、AddRoundKey 和 SHA256。", "对每个分组运行MixColumns、AddRoundKey和SHA256。", nil},
		{"two acronyms", "So TCP and UDP.", "所以是 TCP 和 UDP。", "所以是TCP和UDP。", nil},
		{"NOTES Phase 1 example: the term that stays in English", "LRU replacement.", "LRU 替换。", "LRU替换。", lru},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := Failures(c.en, c.spaced, c.terms); len(got) != 0 {
				t.Fatalf("control: the spaced translation %q fails: %v", c.spaced, failureCodes(got))
			}
			if got := Failures(c.en, c.unspaced, c.terms); len(got) != 0 {
				t.Errorf("the same translation without spaces %q fails: %v %v", c.unspaced, failureCodes(got), got)
			}
		})
	}
}

func TestAllCapsProseResidue(t *testing.T) {
	for _, c := range []struct{ name, en, zh string }{
		{"copy without the comma", "SO, THIS IS NOT THE RIGHT ANSWER.", "SO THIS IS NOT THE RIGHT ANSWER."},
		{"copy with a double space", "THIS IS NOT THE RIGHT ANSWER.", "THIS IS NOT  THE RIGHT ANSWER."},
		{"copy in quotes", "WE'RE GOING TO LOOK AT BLOCK CIPHERS TODAY.", "“WE'RE GOING TO LOOK AT BLOCK CIPHERS TODAY.”"},
		{"copy with a word repeated", "THIS IS NOT THE RIGHT ANSWER.", "THIS IS NOT THE RIGHT ANSWER, RIGHT."},
		{"clauses swapped", "THE KEY IS SECRET AND THE ALGORITHM IS PUBLIC.", "THE ALGORITHM IS PUBLIC AND THE KEY IS SECRET."},
		{"half translated", "THIS IS NOT THE RIGHT ANSWER.", "这不是 THE RIGHT ANSWER。"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if legacy := LatinRatio(c.zh, nil); legacy <= MaxLatinRatio {
				t.Fatalf("control: the pre-A20 Latin share of %q is %.2f, not over %.1f", c.zh, legacy, MaxLatinRatio)
			}
			if got := Failures(c.en, c.zh, nil); !slices.Contains(failureCodes(got), CodeMostlyEnglish) {
				t.Errorf("QA accepts %q as the translation of %q: failures %v, want %s", c.zh, c.en, failureCodes(got), CodeMostlyEnglish)
			}
		})
	}
}

func TestNumbersOnlySentence(t *testing.T) {
	for _, c := range []struct{ name, en, zh string }{
		{"bit string", "1 0 1 1 0 1 0 0.", "1 0 1 1 0 1 0 0。"},
		{"count", "1, 2, 3, 4, 5, 6.", "1, 2, 3, 4, 5, 6."},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := Failures(c.en, c.zh, nil); len(got) != 0 {
				t.Errorf("%q -> %q fails: %v (Latin share of the translation: %.2f)", c.en, c.zh, got, LatinRatio(c.zh, nil))
			}
		})
	}
}

func TestSpelledOutNumberLength(t *testing.T) {
	en, zh := "two thousand and forty eight bits", "2048位"
	if legacy := float64(ZhChars(zh)) / float64(EnglishWords(en)); legacy < MinLengthRatio {
		t.Fatalf("control: the pre-A20 ratio is %.2f", legacy)
	}
	if got := Failures(en, zh, nil); len(got) != 0 {
		t.Errorf("%q -> %q fails: %v", en, zh, got)
	}
}

func TestEnglishTermBoundaries(t *testing.T) {
	for _, s := range []string{"preAES", "AES2", "_AES", "AES_suffix", "2AES"} {
		if LatinRatio(s, []string{"AES"}) != 1 {
			t.Errorf("removed part of %q", s)
		}
	}
	if LatinRatio("读PAGE　 fault，存储。", []string{"page fault"}) != 0 {
		t.Error("multi-word term not recognized")
	}
}

func TestAllCapsAcronymsAndLength(t *testing.T) {
	const acronyms = "AND OR XOR NAND NOR XNOR."
	if got := failureCodes(Failures(acronyms, acronyms, nil)); !slices.Equal(got, []string{CodeMostlyEnglish}) {
		t.Fatalf("six acronyms: %v, want only English residue", got)
	}
	runReviewQACases(t, []reviewQACase{
		{"source identifiers with digits or underscores", "USE THIS SHA256 AND AES_CBC HERE.", "这里使用SHA256和AES_CBC。", nil},
		{"all caps words count towards length", "DO THIS IN THE LAB NOW.", "显然这是一次 ABCDEFGHIJKLMNOPQRSTUVWXYZ 的实验。", []string{CodeLengthRatio}},
	})
	term := []model.Term{{En: "ABCDEFGHIJKLMNOPQRSTUVWXYZ", Enabled: true}}
	if fails := Failures("USE ABCDEFGHIJKLMNOPQRSTUVWXYZ IN THE LAB NOW.", "在实验室使用ABCDEFGHIJKLMNOPQRSTUVWXYZ。", term); len(fails) != 0 {
		t.Fatalf("English-only term: %v", fails)
	}
}

func TestDigitRunsUseSeparateLengthBounds(t *testing.T) {
	for _, c := range []struct {
		zh, source string
		low, high  int
	}{
		{"１２３４位", "", 5, 2},
		{"12345678", "123456789", 8, 8},
		{"12345678", "１２３４５６７８", 1, 1},
		{"１２３", "123", 1, 1},
		{"１２３", "0123", 3, 1},
		{"SHA256", "SHA256", 1, 1},
	} {
		low, high := translationUnits(c.zh, c.source, false, nil)
		if low != c.low || high != c.high {
			t.Errorf("%q bounds=(%d,%d), want (%d,%d)", c.zh, low, high, c.low, c.high)
		}
	}
}

func TestTruncatedTranslationWithCopiedAndNewNumber(t *testing.T) {
	const source = "Copy 123456789 before moving the buffer into memory."
	// Eight source words: the lower bound requires four units. The copied
	// number supplies one; a new two- or three-digit number supplies the rest.
	for _, tc := range []struct {
		zh   string
		want []string
	}{
		{"123456789 42", []string{CodeLengthRatio}},
		{"123456789 042", nil},
	} {
		if got := failureCodes(Failures(source, tc.zh, nil)); !slices.Equal(got, tc.want) {
			t.Errorf("%q: failures %v, want %v", tc.zh, got, tc.want)
		}
	}
}
