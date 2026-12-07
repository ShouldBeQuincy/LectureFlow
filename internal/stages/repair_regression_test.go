// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package stages

import (
	"context"
	"strings"
	"testing"

	"lectureflow/internal/ctxbuild"
	"lectureflow/internal/model"
)

func TestRepairPreservesCorrectionsAndIdentifiers(t *testing.T) {
	cases := []struct {
		name, before, after, class, term string
		keep                             bool
	}{
		{"self correction said", "As we said, as I said, the round starts here.", "As I said, as I said, the round starts here.", "absorb", "", false},
		{"self correction noun", "We need a redundant byte, a redundant block for this step.", "We need a redundant block, a redundant block for this step.", "absorb", "", false},
		{"glossary term", "MixColumns is the next operation.", "MixColumn is the next operation.", "auto", "MixColumns", false},
		{"glossary ordinary spelling", "The Feistel network is ready.", "The Feistels network is ready.", "auto", "Feistel", false},
		{"camel identifier", "AddRoundKey follows that step.", "AddRoundKeys follows that step.", "absorb", "", false},
		{"digit identifier", "The SHA256 digest is ready.", "The SHA25 digest is ready.", "auto", "", false},
		{"ordinary absorb", "So, so the block is ready.", "So the block is ready.", "absorb", "", true},
		{"ordinary auto", "This cash is small.", "This cache is small.", "auto", "cache", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			terms := []model.Term{}
			if tc.term != "" {
				terms = append(terms, model.Term{En: tc.term, Enabled: true})
			}
			idx := 0
			ss := []model.Sentence{{Idx: idx, ASRText: tc.before}}
			chunks := []ctxbuild.RepairChunk{{Start: 0, End: 1}}
			answers := [][]repairPatch{{{Idx: &idx, After: tc.after, Class: tc.class}}}
			got := planRepair("sample", ss, chunks, answers, terms)
			if (len(got.Patches) == 1) != tc.keep {
				t.Fatalf("patches: %+v, keep=%v", got.Patches, tc.keep)
			}
		})
	}
}

type reviewRepairCase struct {
	name, before, after, class string
	terms                      []string
	keep                       bool
}

func runReviewRepairCases(t *testing.T, cases []reviewRepairCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var terms []model.Term
			for _, en := range tc.terms {
				terms = append(terms, model.Term{En: en, Enabled: true})
			}
			idx := 0
			ss := []model.Sentence{{Idx: idx, ASRText: tc.before}}
			chunks := []ctxbuild.RepairChunk{{Start: 0, End: 1}}
			answers := [][]repairPatch{{{Idx: &idx, After: tc.after, Class: tc.class, Reason: "r"}}}
			got := planRepair("L", ss, chunks, answers, terms)
			kept := len(got.Patches) == 1
			if kept != tc.keep {
				t.Errorf("kept=%v, want %v: %q => %q", kept, tc.keep, tc.before, tc.after)
			}
			// a dropped patch never leaves a repaired_text behind
			if _, ok := got.Repaired[idx]; ok != kept {
				t.Errorf("Repaired entry %v but patch kept %v", ok, kept)
			}
		})
	}
}

// Legitimate repairs the new rules must not drop. The first three are real
// shapes from the local CSC1003 data (as128/AS128 → AES-128 were applied as
// correct fixes; "cipher text" → "ciphertext" moves TO the glossary spelling)
// and the r10 acceptance report (BKCS7 → PKCS#7 listed as a correct fix).
func TestReviewA19LegitimateRepairsKept(t *testing.T) {
	runReviewRepairCases(t, []reviewRepairCase{
		{"real AS128 to AES-128", "So, for instance, in AS128, which we will see next week.", "So, for instance, in AES-128, which we will see next week.", "auto", []string{"AES", "AES-128"}, true},
		{"real as128 to AES-128", "If you are seeing it here, it is as128.", "If you are seeing it here, it is AES-128.", "auto", []string{"AES-128"}, true},
		{"r10 BKCS7 to PKCS#7", "We pad the last block with BKCS7 padding.", "We pad the last block with PKCS#7 padding.", "auto", []string{"PKCS#7"}, true},
		{"AS128 without glossary to AES-128", "The AS128 mode starts.", "The AES-128 mode starts.", "auto", nil, true},
		{"real cipher text to glossary ciphertext", "You feed it with the cipher text which is in bits.", "You feed it with the ciphertext which is in bits.", "absorb", []string{"cipher", "ciphertext"}, true},
		{"misheard camel term ShiftRow to glossary ShiftRows", "Then we apply ShiftRow to the state.", "Then we apply ShiftRows to the state.", "auto", []string{"ShiftRows"}, true},
		{"misheard camel term MixColumn to glossary MixColumns", "The MixColumn step mixes each column.", "The MixColumns step mixes each column.", "auto", []string{"MixColumns"}, true},
		{"homophone of a common-word term", "You can cache out the cheque at the bank.", "You can cash out the cheque at the bank.", "decide", []string{"cache"}, true},
		{"filler removal that leaves the speaker's own repeat", "In the first round, uh the first round key is added.", "In the first round, the first round key is added.", "absorb", nil, true},
	})
}

// Repairs the new rules must keep, and pass with the author's code (no
// finding): ordinary disfluency, digits that do not start a token, case-only
// term fixes, a glossary term the ASR got wrong.
func TestReviewA19OrdinaryRepairsKept(t *testing.T) {
	runReviewRepairCases(t, []reviewRepairCase{
		{"the the", "So the the block is ready.", "So the block is ready.", "absorb", nil, true},
		{"SHA-265 to SHA-256", "We use SHA-265 for hashing.", "We use SHA-256 for hashing.", "decide", []string{"SHA-256"}, true},
		{"3th to 3rd", "This is the 3th round.", "This is the 3rd round.", "absorb", nil, true},
		{"2042 to 2024", "In 2042 the standard changed.", "In 2024 the standard changed.", "decide", nil, true},
		{"case-only term fix", "aes is a block cipher.", "AES is a block cipher.", "auto", []string{"AES"}, true},
		{"misspelt glossary term", "The Feistal network is ready.", "The Feistel network is ready.", "auto", []string{"Feistel"}, true},
		{"lowercase term run to camel", "Then mix columns is applied.", "Then MixColumns is applied.", "auto", []string{"MixColumns"}, true},
		{"duplicate identifier removed", "MixColumns, MixColumns mixes the columns.", "MixColumns mixes the columns.", "absorb", []string{"MixColumns"}, true},
		{"three-word phrase repeated in source already", "Step by step, step by step we go.", "Step by step, step by step, we go.", "absorb", nil, true},
	})
}

// The errors A19 is about must still be stopped.
func TestReviewA19TargetsRejected(t *testing.T) {
	runReviewRepairCases(t, []reviewRepairCase{
		{"r10 #25 MixColumns to slide singular", "MixColumns is the next operation.", "MixColumn is the next operation.", "auto", []string{"MixColumns"}, false},
		{"r10 #25 with the slide spelling in the glossary", "MixColumns is the next operation.", "MixColumn is the next operation.", "auto", []string{"MixColumn"}, false},
		{"r10 #251 absorb", "As we said, as I said, the round starts here.", "As I said, as I said, the round starts here.", "absorb", nil, false},
		{"r10 #136 absorb", "A redundant byte, a redundant block.", "A redundant block, a redundant block.", "absorb", nil, false},
		{"camel case changed", "MixColumns is next.", "Mixcolumns is next.", "auto", []string{"MixColumns"}, false},
		{"ordinary glossary case degraded", "The Feistel network is next.", "The feistel network is next.", "auto", []string{"Feistel"}, false},
		{"unrelated new term cannot mask damage", "MixColumns is next.", "Mixcolumns is next. AES", "auto", []string{"MixColumns", "AES"}, false},
		{"AS128 changed to wrong AES size", "The AS128 mode starts.", "The AES-192 mode starts.", "auto", nil, false},
	})
}

// The second-round rule covers the correction shape regardless of class and
// also catches two-word phrases.
func TestReviewA19CoverageLimits(t *testing.T) {
	runReviewRepairCases(t, []reviewRepairCase{
		{"same #251 shape labelled auto rejected", "As we said, as I said, the round starts here.", "As I said, as I said, the round starts here.", "auto", nil, false},
		{"two-word correction rejected", "We said, I said, this is it.", "I said, I said, this is it.", "absorb", nil, false},
		{"self-correction of an identifier is dropped", "We hash it with SHA1, sorry, SHA256 here.", "We hash it with SHA256 here.", "absorb", nil, false},
	})
}

// The whole stage: a dropped patch leaves no patch row, no repaired_text and
// text == asr_text (recomputeText), also after leftovers of an earlier run;
// and the glossary reaches planRepair from Run (ld.snap.Terms).
func TestReviewA19StageStateAfterRejection(t *testing.T) {
	e := newEnv(t)
	l := e.lecture("L", "m.mp4")
	asr := []string{
		"MixColumns is the next operation.",             // 0: camel identifier rewritten → dropped
		"The Feistel network is ready.",                 // 1: glossary spelling rewritten → dropped (needs the term from Run)
		"As we said, as I said, the round starts here.", // 2: absorb repeat → dropped
		"This cash is small.",                           // 3: ordinary auto → kept
	}
	ss := make([]model.Sentence, len(asr))
	for i, txt := range asr {
		ss[i] = model.Sentence{LectureID: l.ID, Idx: i, StartMS: int64(i) * 1000, EndMS: int64(i)*1000 + 900, ASRText: txt, RepairedText: txt, ZhStatus: model.ZhNone}
	}
	e.insertSentences(l.ID, ss)
	e.setSummary(l.ID, "Summary.")
	e.addTerm("Feistel", "费斯妥", model.SourceSyllabus, 1)
	e.addTerm("cache", "缓存", model.SourceSyllabus, 1)
	// leftovers of an interrupted earlier attempt on the sentences that will be dropped
	e.must(e.st.InsertPatches(e.ctx, []model.Patch{{LectureID: l.ID, SentenceIdx: 1, Before: asr[1], After: "x", Class: "auto", Review: "none"}}))
	e.must(e.st.SetRepairedText(e.ctx, l.ID, 1, "leftover"))
	e.must(e.st.RecomputeText(e.ctx, l.ID, []int{1}))

	fake := &scriptLLM{fn: func(context.Context, int, llmCall) (string, error) {
		return (`{"patches": [
			{"idx": 0, "after": "MixColumn is the next operation.", "class": "auto", "reason": "slide"},
			{"idx": 1, "after": "The Feistels network is ready.", "class": "auto", "reason": "slide"},
			{"idx": 2, "after": "As I said, as I said, the round starts here.", "class": "absorb", "reason": "repeat"},
			{"idx": 3, "after": "This cache is small.", "class": "auto", "reason": "homophone"}]}`), nil
	}}
	r := e.run(e.stage(e.deps(fake), model.StageRepair), l.ID)
	if r.err != nil {
		t.Fatal(r.err)
	}
	if got := r.job.Stats.RepairRejected; got["glossary"] != 1 || got["identifier"] != 1 || got["repetition"] != 1 || strings.Contains(r.job.Stats.Note, "拒收") {
		t.Errorf("rejection trace: counts=%v note=%q", got, r.job.Stats.Note)
	}
	ps := patchesByIdx(t, e, l.ID)
	if len(ps) != 1 || ps[3].After != "This cache is small." {
		t.Errorf("patches %+v, want only sentence 3", ps)
	}
	for i, s := range e.sentences(l.ID) {
		want := s.ASRText
		if i == 3 {
			want = "This cache is small."
		}
		if s.RepairedText != want || s.Text != want {
			t.Errorf("sentence %d repaired %q text %q, want %q", i, s.RepairedText, s.Text, want)
		}
	}
}

func TestReviewA19DecideAndRejectionCounts(t *testing.T) {
	terms := []model.Term{{En: "MixColumns", Enabled: true}}
	before := []string{"MixColumns is next.", "As we said, as I said, we start.", "MixColumns is next.", "SHA1 is used."}
	after := []string{"Mixcolumns is next.", "As I said, as I said, we start.", "Mixcolumns is next.", "SHA2 is used."}
	classes := []string{"auto", "absorb", "decide", "auto"}
	var ss []model.Sentence
	var answer []repairPatch
	for i := range before {
		ss = append(ss, model.Sentence{Idx: i, ASRText: before[i]})
		idx := i
		answer = append(answer, repairPatch{Idx: &idx, After: after[i], Class: classes[i]})
	}
	plan := planRepair("L", ss, []ctxbuild.RepairChunk{{Start: 0, End: len(ss)}}, [][]repairPatch{answer}, terms)
	if len(plan.Patches) != 1 || plan.Patches[0].SentenceIdx != 2 || plan.Patches[0].Review != model.ReviewPending {
		t.Errorf("decide patch must remain pending: %+v", plan.Patches)
	}
	if plan.Rejected["glossary"] != 1 || plan.Rejected["repetition"] != 1 || plan.Rejected["identifier"] != 1 {
		t.Errorf("rejection counts %+v", plan.Rejected)
	}
}

// Good repairs that must be kept. The first two are the shapes of two real
// patches (local CSC1003 data) the round-2 rules reject: the speaker's own
// repetition is already in the ASR text, only without a comma, and the patch
// just punctuates it.
func TestReviewR2A19GoodRepairsKept(t *testing.T) {
	runReviewRepairCases(t, []reviewRepairCase{
		{"real: existing repeat punctuated", "So that's brute force brute force is where you search everything.", "So that's brute force, brute force is where you search everything.", "absorb", nil, true},
		{"real: existing stutter punctuated", "And then we will see if you If you have a long message.", "And then we will see if you, if you have a long message.", "absorb", nil, true},
		{"sentence-initial capital of a lowercase term", "block ciphers are fast.", "Block ciphers are fast.", "absorb", []string{"block"}, true},
		{"sentence-initial capital of a lowercase term, auto", "cache lines are small.", "Cache lines are small.", "auto", []string{"cache"}, true},
	})
}

// Damage that must still be stopped.
func TestReviewR2A19DamageRejected(t *testing.T) {
	runReviewRepairCases(t, []reviewRepairCase{
		// an unrelated glossary fix in the same sentence must not license
		// damage to an identifier that is not itself a glossary term
		{"new glossary term masks SHA256 damage", "The AS key uses SHA256 here.", "The AES key uses SHA25 here.", "auto", []string{"AES"}, false},
		{"new glossary term masks camel-case damage", "The AS step calls AddRoundKey.", "The AES step calls Addroundkey.", "auto", []string{"AES"}, false},
		{"unlisted numeric stem substitution", "The SHA256 digest is ready.", "The SHB-256 digest is ready.", "auto", nil, false},
		{"#136 with question mark", "Is it a redundant byte, a redundant block?", "Is it a redundant block, a redundant block?", "absorb", nil, false},
		{"#251 labelled auto with exclamation", "As we said, as I said!", "As I said, as I said!", "auto", nil, false},
	})
}

// Documented trade-offs (not asserted as bugs): the current behaviour is
// pinned so a change is visible.
func TestReviewR2A19TradeOffs(t *testing.T) {
	runReviewRepairCases(t, []reviewRepairCase{
		// ASR misheard one copy of a natural repetition; the fix is right but
		// has the #136 shape, so it is rejected
		{"natural repetition with one copy misheard", "This is the key, the kay is secret.", "This is the key, the key is secret.", "auto", nil, false},
		// homophone of a common-word term labelled absorb/auto is rejected;
		// only decide reaches the review queue
		{"homophone of a term labelled absorb", "You can cache out the cheque.", "You can cash out the cheque.", "absorb", []string{"cache"}, false},
		// destructive patch labelled decide is kept for review (and applied
		// until reviewed, SPEC §6.4)
		{"MixColumns damage labelled decide", "MixColumns is next.", "MixColumn is next.", "decide", []string{"MixColumns"}, true},
	})
}

// Rejection counts belong only in the structured stats and the log. A failed
// chunk may still have its pre-existing coded note.
func TestReviewR2A19RejectionNoteCoded(t *testing.T) {
	for _, withFailedChunk := range []bool{false, true} {
		name := "rejections only"
		if withFailedChunk {
			name = "rejections and a failed chunk"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			l := e.lecture("L", "m.mp4")
			n := 45 // chunks [0,40) [40,45)
			ss := make([]model.Sentence, n)
			for i := range ss {
				txt := "Sentence about the cash."
				if i == 1 {
					txt = "MixColumns is the next operation."
				}
				ss[i] = model.Sentence{LectureID: l.ID, Idx: i, StartMS: int64(i) * 1000, EndMS: int64(i)*1000 + 900, ASRText: txt, RepairedText: txt, ZhStatus: model.ZhNone}
			}
			e.insertSentences(l.ID, ss)
			e.setSummary(l.ID, "Summary.")
			fake := &scriptLLM{fn: func(_ context.Context, _ int, c llmCall) (string, error) {
				first, _ := targetRange(c.User)
				if first == 40 && withFailedChunk {
					return "not json", nil
				}
				if first == 0 {
					return `{"patches": [{"idx": 1, "after": "MixColumn is the next operation.", "class": "auto", "reason": "slide"}]}`, nil
				}
				return `{"patches": []}`, nil
			}}
			r := e.run(e.stage(e.deps(fake), model.StageRepair), l.ID)
			if r.err != nil {
				t.Fatal(r.err)
			}
			st := r.job.Stats
			if st.RepairRejected["identifier"] != 1 {
				t.Fatalf("counts %v", st.RepairRejected)
			}
			mentions := strings.Contains(st.Note, "拒收")
			coded := false
			for _, p := range noteCodes(st.NoteInfo) {
				if strings.Contains(p, "repair.chunks_failed") {
					coded = true
				}
			}
			if mentions || coded != withFailedChunk {
				t.Errorf("unexpected note %q, coded parts %v", st.Note, noteCodes(st.NoteInfo))
			}
		})
	}
}

func noteCodes(info *model.ErrorInfo) []string {
	if info == nil {
		return nil
	}
	out := []string{info.Code}
	if ex, ok := info.Params["extra"].([]model.ErrorInfo); ok {
		for _, x := range ex {
			out = append(out, x.Code)
		}
	}
	return out
}

// Known limitations: good repairs rejected when token positions shift, when
// only a hyphen changes without a glossary entry, or for function-word repeats.
func TestReviewR3A19KnownFalseRejections(t *testing.T) {
	runReviewRepairCases(t, []reviewRepairCase{
		// the identifier check aligns tokens by position: removing a word in
		// front of the fixed identifier shifts the alignment
		{"已知限制：duplicate word removed before AS128 fix", "So the the AS128 mode starts.", "So the AES-128 mode starts.", "auto", []string{"AES-128"}, false},
		{"已知限制：filler removed before AS128 fix", "We use uh AS128 here.", "We use AES-128 here.", "auto", []string{"AES-128"}, false},
		{"已知限制：word inserted before AS128 fix", "Then AS128 starts.", "And then AES-128 starts.", "auto", []string{"AES-128"}, false},
		// hyphen normalisation of a correct identifier, no glossary entry
		{"已知限制：SHA256 to SHA-256 without glossary", "We use SHA256 here.", "We use SHA-256 here.", "auto", nil, false},
		{"已知限制：and so on twice fixed", "And so on and so own.", "And so on and so on.", "absorb", nil, false},
	})
}

// Known limitations in the second and third cases; the remaining damage is rejected.
func TestReviewR3A19DamageAndKnownMisses(t *testing.T) {
	runReviewRepairCases(t, []reviewRepairCase{
		// capitalising the sentence start must not license damage to a
		// second occurrence of the same term
		{"initial capital cannot mask later term damage", "cache and cache lines matter.", "Cache and cash lines matter.", "auto", []string{"cache"}, false},
		// a correct identifier replaced by an unrelated glossary term
		{"已知限制：identifier replaced by unrelated glossary term", "We use SHA256 now.", "We use AES now.", "auto", []string{"AES"}, true},
		// a letter added to a correct stem plus a hyphen passes the
		// single-missing-letter inference
		{"已知限制：correct stem gains a letter", "We use SHA256 here.", "We use SHAA-256 here.", "auto", nil, true},
		{"#136 shape", "A redundant byte, a redundant block.", "A redundant block, a redundant block.", "absorb", nil, false},
		{"#25 shape", "MixColumns is the next operation.", "MixColumn is the next operation.", "auto", []string{"MixColumn"}, false},
		{"#251 shape", "As we said, as I said, the round starts here.", "As I said, as I said, the round starts here.", "absorb", nil, false},
	})
}

func TestRepairProtectedOccurrences(t *testing.T) {
	runReviewRepairCases(t, []reviewRepairCase{
		{"two occurrences of the same identifier",
			"Check SHA256 here and compare the second SHA256 digest.",
			"Check SHA256 here and compare the second SHA25 digest.", "auto", nil, false},
		{"two occurrences of the same glossary spelling",
			"First flush the cache and then read from the cache.",
			"First flush the cache and then read from the cash.", "absorb", []string{"cache"}, false},
		{"existing repeat elsewhere in the sentence",
			"We should we should compare the first block and the next byte.",
			"We should we should compare the first block the first block.", "absorb", nil, false},
		{"capitalization only exemption requires a whole word",
			"cache misses slow down this particular workload.",
			"Cachet misses slow down this particular workload.", "auto", []string{"cache"}, false},
		{"both identifier corrections are local", "We hash AS128 here and check AS128 there.", "We hash AES-128 here and check AS128 there.", "auto", nil, true},
		{"shift before both copies", "We check SHA256 here and compare SHA256 there.", "We also check SHA256 here and compare SHA256 there.", "auto", nil, true},
		{"extension at first occurrence", "Use cipher text here and cipher there.", "Use ciphertext here and cipher there.", "auto", []string{"cipher", "ciphertext"}, true},
		{"extension elsewhere cannot cover damage", "Use cipher here and cipher there.", "Use cash here and ciphertext there.", "auto", []string{"cipher", "ciphertext"}, false},
		{"same repeat moved to a different clause", "We go we go east then we go west at noon.", "We go east then we go we go west at noon.", "absorb", nil, false},
		{"existing repeat after insertion", "Then we go we go east at noon.", "And then we go, we go east at noon.", "absorb", nil, true},
		{"capitalized first of two", "cache misses hurt the cache.", "Cache misses hurt the cache.", "auto", []string{"cache"}, true},
		{"capitalized whole phrase", "cache line reads are slow.", "Cache line reads are slow.", "auto", []string{"cache line"}, true},
		{"incorrect numeric suffix at one occurrence", "We use AS128 here and AES-128 there.", "We use AES-1280 here and AES-128 there.", "auto", nil, false},
		{"several spoken copies removed", "Use SHA256, uh SHA256, SHA256 here for the message.", "Use SHA256 here for the message.", "absorb", nil, true},
		{"existing repeat corrected consistently", "We cash out cash out before the lecture.", "We cash in cash in before the lecture.", "auto", nil, true},
		{"deleted lead-in before an intact repeat", "At noon we go and we go we go east from there.", "At noon we go we go east from there.", "absorb", nil, true},
		{"existing repeat with split words", "Use the ciphertext the ciphertext for this lecture.", "Use the cipher text the cipher text for this lecture.", "auto", nil, true},
		{"case at first identifier only", "as128 then as128 in the example.", "As128 then as128 in the example.", "auto", nil, true},
	})
}

func TestRepairDisfluenciesAtProtectedOccurrences(t *testing.T) {
	runReviewRepairCases(t, []reviewRepairCase{
		{"deleted restart after a longer glossary term",
			"One kind of block cipher The cipher is called the toy one, which people used Before.",
			"One kind of block cipher is called the toy one, which people used before.", "absorb", []string{"block cipher", "cipher"}, true},
		{"deleted separated duplicate",
			"So a codec is a routine to do encoding decoding and decoding.",
			"So a codec is a routine to do encoding and decoding.", "absorb", []string{"decoding", "encoding", "codec"}, true},
		{"extended repeated phrase at the tail",
			"week okay so they are not very safe right la di la di them.",
			"Okay so they are not very safe right la di la di la.", "absorb", nil, true},
		{"replacement with an intact copy elsewhere",
			"the cipher uses a key and the cipher is fast",
			"the cipher uses a key and the safer is fast", "auto", []string{"cipher"}, false},
		{"only occurrence deleted", "the cipher is fast", "the is fast", "absorb", []string{"cipher"}, false},
		{"new single-word repeat elsewhere", "la di la di them and we go on", "la di la di them and we go go on", "absorb", nil, true},
		{"new two-word repeat elsewhere", "la di la di them and we go on", "la di la di them and we go on go on", "absorb", nil, false},
		{"enumerated pairs with repeated words",
			"You will get four pairs because low high high low high high.",
			"You will get four pairs: low low, low high, high low, high high.", "absorb", nil, true},
		{"one pair of words needs two copies", "We say go at the end of the lesson.", "We say go go go at the end of the lesson.", "auto", nil, true},
		{"two copies of the pair go go", "We say go at the end of the lesson.", "We say go go go go at the end of the lesson.", "auto", nil, false},
		{"same leading word removed from both copies",
			"We sing the old song the old song for the whole class.",
			"We sing old song old song for the whole class.", "absorb", nil, true},
		{"lead-in removed and both copies shortened",
			"We sing first the old song the old song for the whole class.",
			"We sing old song old song for the whole class.", "absorb", nil, true},
		{"same shortening in a partial final copy",
			"We sing the old song the old song the old for the whole class.",
			"We sing old song old song old for the whole class.", "absorb", nil, true},
		{"different phrase cannot license one extra beat",
			"We sing fa sol fa sol together at the end of the long song.",
			"We sing la di la di la together at the end of the long song.", "absorb", nil, false},
		{"deleted repeat cannot cover a doubled following phrase",
			"We sing old song old song then go on for the whole class.",
			"We sing go on go on for the whole class.", "absorb", nil, false},
		{"replacement inside a shortened phrase",
			"the cipher uses a key and the red cipher is fast",
			"the cipher uses a key and the safer is fast", "auto", []string{"cipher"}, false},
		{"deleted restart with repeated identifier",
			"Use SHA256 that old SHA256 for each digest here.", "Use SHA256 for each digest here.", "absorb", nil, true},
		{"longer periodic run with the same words",
			"We say la di la di together at the end of the sentence.",
			"We say la di la di la di la di together at the end of the sentence.", "absorb", nil, true},
		{"extended repeated phrase at the head",
			"We say them la di la di together at the end.", "We say di la di la di together at the end.", "absorb", nil, true},
		{"same cycle starting on the next beat",
			"We sing la di la di together at the end.", "We sing di la di la together at the end.", "absorb", nil, true},
		{"different phrase cannot license extra beats",
			"We sing fa sol fa sol together at the end of the long song.",
			"We sing la di la di la di together at the end of the long song.", "absorb", nil, false},
		{"same single word repeated in a different clause",
			"We go go east today and then we go west.", "We go east today and then we go go west.", "absorb", nil, true},
		{"both copies of a spoken compound joined",
			"Use cipher text cipher text for this example.",
			"Use ciphertext ciphertext for this example.", "auto", nil, true},
	})
}

// An identifier said twice and dropped altogether is not "corrected" to a
// glossary word the sentence already had (the baseline rejected these through
// its ordinal check of every occurrence).
func TestRepairRepeatedIdentifierDroppedBesideGlossaryWord(t *testing.T) {
	runReviewRepairCases(t, []reviewRepairCase{
		{"stuttered identifier dropped before a glossary word",
			"So the L1 uh L1 cache is small and fast today.",
			"So the cache is small and fast today.", "auto", []string{"cache"}, false},
		{"repeated identifier dropped before a glossary word",
			"so we use SHA256 uh SHA256 hash here and then move on",
			"So we use hash here and then move on.", "absorb", []string{"hash"}, false},
		{"one copy of the stuttered identifier stays",
			"So the L1 uh L1 cache is small and fast today.",
			"So the L1 cache is small and fast today.", "auto", []string{"cache"}, true},
		{"both copies corrected to a glossary word that is new",
			"we use x1 here and x1 there and then move on",
			"we use cache here and cache there and then move on", "auto", []string{"cache"}, true},
	})
}
