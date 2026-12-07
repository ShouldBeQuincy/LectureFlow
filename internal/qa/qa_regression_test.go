// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package qa

import (
	"slices"
	"testing"
)

func TestLectureLengthAndIdentifierSamples(t *testing.T) {
	cases := []struct {
		name, source, zh string
		want             []string
	}{
		{"Chinese digits retained", "The identifier is 12345678901234567890.", "标识符为 12345678901234567890。", nil},
		{"digits truncated", "The identifier is 12345678901234567890.", "标识符没有写出。", []string{CodeNumberMissing}},
		{"Chinese numeral list", "The digits are 0 to 9.", "这些数字从 0 到 9，依次是零、一、二、三、四、五、六、七、八、九。", nil},
		{"Chinese numeral list truncated", "The digits are 0 to 9.", "这些数字只有 0。", []string{CodeNumberMissing}},
		{"Latin identifiers retained", "Run MixColumns then AddRoundKey with SHA256 for each block.", "对每个分组运行 MixColumns、AddRoundKey 和 SHA256。", nil},
		{"Latin prose untranslated", "Run MixColumns then AddRoundKey with SHA256 for each block.", "Run MixColumns then AddRoundKey with SHA256 for each block.", []string{CodeMostlyEnglish}},
		{"acronyms retained", "Use AES CBC MAC for this operation.", "此操作使用 AES、CBC 和 MAC。", nil},
		{"acronym prose untranslated", "Use AES CBC MAC for this operation.", "Use AES CBC MAC for this operation.", []string{CodeMostlyEnglish}},
		{"long value translated", "The result is 123456789 and its checksum is SHA256.", "结果为 123456789，校验值为 SHA256。", nil},
		{"long value cut off", "The result is 123456789 and its checksum is SHA256.", "123456789 SHA256", []string{CodeLengthRatio}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, f := range Failures(tc.source, tc.zh, nil) {
				got = append(got, f.Code)
			}
			if tc.want == nil && len(got) != 0 {
				t.Fatalf("failures %v, want none", got)
			}
			for _, want := range tc.want {
				if !slices.Contains(got, want) {
					t.Fatalf("failures %v lack %s", got, want)
				}
			}
		})
	}
}

type reviewQACase struct {
	name, source, zh string
	want             []string // nil = must pass
}

func runReviewQACases(t *testing.T, cases []reviewQACase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, f := range Failures(tc.source, tc.zh, nil) {
				got = append(got, f.Code)
			}
			if tc.want == nil && len(got) != 0 {
				t.Errorf("failures %v, want none (units %d, words %d)", got, TranslationUnits(tc.zh), EnglishWords(tc.source))
			}
			for _, w := range tc.want {
				if !slices.Contains(got, w) {
					t.Errorf("failures %v lack %s (units %d, chars %d, words %d, latin %.2f)", got, w,
						TranslationUnits(tc.zh), ZhChars(tc.zh), EnglishWords(tc.source), LatinRatio(tc.zh, technicalIdentifiers(tc.source, false)))
				}
			}
		})
	}
}

// Real misses must still be caught.
func TestReviewA20MissesStillCaught(t *testing.T) {
	runReviewQACases(t, []reviewQACase{
		{"untranslated, source shares identifiers", "The MixColumns step mixes each column of the state.", "The MixColumns step mixes each column of the state.", []string{CodeMostlyEnglish}},
		{"untranslated, mostly acronyms plus prose", "Use AES CBC MAC GCM CTR ECB OFB CFB XTS mode.", "Use AES CBC MAC GCM CTR ECB OFB CFB XTS mode.", []string{CodeMostlyEnglish}},
		{"untranslated, acronyms that are also English words", "We use the OR gate and the AND gate here.", "We use the OR gate and the AND gate here.", []string{CodeMostlyEnglish}},
		{"half translated tail", "The CPU fetches the instruction and the ALU executes it in the next cycle.", "CPU 取指令，and the ALU executes it in the next cycle.", []string{CodeMostlyEnglish}},
		{"cut off, keeps a long number", "The identifier 12345678901234567890 is assigned to the first block of every message we send.", "标识符 12345678901234567890。", []string{CodeLengthRatio}},
		{"cut off, keeps identifiers", "Run MixColumns then AddRoundKey and then SubBytes on every block of the state before the last round.", "运行 MixColumns、AddRoundKey、SubBytes。", []string{CodeLengthRatio}},
		{"cut off, numeral list instead of content", "The digits zero to nine are each mapped to a different entry of the S-box and that mapping must stay secret from everyone.", "零、一、二、三、四、五、六、七、八、九。", []string{CodeLengthRatio}},
		{"one word blown up with Han text", "Okay.", "好的，接下来我们要讲的是分组密码的工作模式以及它们各自的安全性分析和应用场景。", []string{CodeLengthRatio}},
	})
}

// Untranslated prose and numeric padding remain visible under the new measurement.
func TestReviewA20MeasurementLeaksFixed(t *testing.T) {
	runReviewQACases(t, []reviewQACase{
		// Copied all-caps prose contributes its ordinary Latin letters.
		{"all-caps sentence untranslated", "THIS IS NOT THE RIGHT ANSWER.", "THIS IS NOT THE RIGHT ANSWER.", []string{CodeMostlyEnglish}},
		// A novel long digit run must retain its full length in rule 4.
		{"short target padded with digits", "Okay.", "好的，答案是 1234567890123456789012345678901234567890。", []string{CodeLengthRatio}},
	})
}

// False positives A20 is about: pass now.
func TestReviewA20FalsePositivesCleared(t *testing.T) {
	runReviewQACases(t, []reviewQACase{
		{"real identifier list", "T2 operating on O1, O2, O3, O8, O9, O10, okay?", "T2 操作 O1、O2、O3、O8、O9、O10，好吗？", nil},
		{"identifiers only", "MixColumns AddRoundKey SubBytes ShiftRows.", "MixColumns AddRoundKey SubBytes ShiftRows。", nil},
		{"long hex constant", "The constant is 0x1B.", "常量是 0x1B。", nil},
	})
}

func TestReviewA20MeasurementGuards(t *testing.T) {
	for _, f := range Failures("THIS IS NOT THE RIGHT ANSWER.", "THIS IS NOT THE RIGHT ANSWER.", nil) {
		if f.Code == CodeMostlyEnglish && f.Params["percent"] != 100 {
			t.Errorf("copied English sentence reported as %v%% English", f.Params["percent"])
		}
	}
	if !technicalIdentifier("AES_CBC", true) || technicalIdentifier("X", true) {
		t.Error("underscore identifier and single-letter acronym boundary")
	}
	if got := TranslationUnits("零、一"); got != 2 {
		t.Errorf("numeric list units=%d", got)
	}
	if got := TranslationUnits("零、甲"); got != 3 {
		t.Errorf("right nonnumeric boundary units=%d", got)
	}
	if got := TranslationUnits("甲、一"); got != 3 {
		t.Errorf("left nonnumeric boundary units=%d", got)
	}
	runReviewQACases(t, []reviewQACase{
		{"new identifier only in translation", "The algorithm is running.", "结果 SHA256。", []string{CodeMostlyEnglish}},
		{"source underscore identifier retained", "Run AES_CBC for this block.", "对这个分组运行 AES_CBC。", nil},
		{"fullwidth long digits retained", "The value is 12345678901234567890.", "数值为１２３４５６７８９０１２３４５６７８９０。", nil},
		{"logic operators alone", "AND OR XOR NAND NOR.", "AND OR XOR NAND NOR.", nil},
	})
}

type reviewNumberCase struct {
	name, source, zh string
	missing          bool // true: rule 5 must report the source number missing
}

func runReviewNumberCases(t *testing.T, cases []reviewNumberCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := MissingNumbers(tc.source, tc.zh)
			if (len(got) != 0) != tc.missing {
				t.Errorf("%q => %q: missing %v, want missing=%v", tc.source, tc.zh, got, tc.missing)
			}
		})
	}
}

// Under the baseline Arabic-digit comparison, these source numbers are missing.
func TestReviewR2A20NumbersWrongOrMissing(t *testing.T) {
	runReviewNumberCases(t, []reviewNumberCase{
		{"15 vs wushi", "15 years.", "五十年。", true},
		{"50 vs shiwu", "50 years.", "十五年。", true},
		{"5 inside shiwu", "5 years.", "十五年。", true},
		{"20 inside ershiwu", "20 years.", "二十五年。", true},
		{"2 inside 2024", "2 keys.", "二〇二四年的密钥。", true},
		{"whole sentence untranslated number", "The block is 128 bits.", "这个分组很大。", true},
		{"decimal 3.5 vs 3", "It is 3.5 here.", "这里是三。", true},
		// a number written with an Arabic multiplier: 3万 is 30000, not 10000
		{"3wan is not 10000", "About 10,000 keys.", "大约 3万 个密钥。", true},
		{"5qian is not 1000", "About 1000 keys.", "大约 5千 个密钥。", true},
		// approximate quantifiers are not the exact value
		{"jibai is not 100", "There are 100 entries.", "有几百个条目。", true},
		{"jishi is not 10", "There are 10 entries.", "有几十个条目。", true},
		{"shangwan is not 10000", "There are 10000 entries.", "有上万个条目。", true},
		{"liangsan is not 23", "Take 23 bytes.", "取两三个字节。", true},
		{"sansi is not 34", "Take 34 bytes.", "取三四个字节。", true},
		{"ershi duo is not 20", "Take 20 bytes.", "取二十多个字节。", true},
		{"shiji is not 10", "Take 10 bytes.", "取十几个字节。", true},
		{"unrelated once cannot mask identifier", "Use T1 here.", "这里使用一次。", true},
		{"mixed qianwan does not mask ten million", "10000000 keys.", "3千万个密钥。", true},
	})
}

// Common words containing numeral characters must not make a missing 1, 10,
// 100, 1000, 10000000, 2 or 3 look present.
func TestReviewR2A20NumeralWordsDoNotMask(t *testing.T) {
	runReviewNumberCases(t, []reviewNumberCase{
		{"yixia", "Step 1 matters.", "这一步要看一下。", true}, // baseline Arabic-digit comparison reports 1 missing
		{"yizhi (real shape)", "If both T1 hold.", "如果两者都满足，一致性成立。", true},
		{"yiyang", "Use key 1.", "密钥用法一样。", true},
		{"yiqi", "Use key 1.", "把密钥放在一起。", true},
		{"yizhi2", "Use key 1.", "密钥一直有效。", true},
		{"yiding", "Use key 1.", "密钥一定有效。", true},
		{"yiban", "Use key 1.", "密钥一般有效。", true},
		{"tongyi", "Use key 1.", "统一使用密钥。", true},
		{"weiyi", "Use key 1.", "唯一的密钥。", true},
		{"yizhong", "Use key 1.", "这是一种密钥。", true},
		{"jinyibu", "Use key 1.", "进一步使用密钥。", true},
		{"zhiyi", "Use key 1.", "这是方法之一。", true},
		{"yixia2", "Use key 1.", "看一下密钥。", true},
		{"yidian", "Use key 1.", "密钥长一点。", true},
		{"jiuniuyimao", "Use 9 or 1.", "九牛一毛。", true},
		{"sanxinyiyi", "Use 3 or 2.", "三心二意。", true},
		{"shizu", "Use 10 keys.", "十足的密钥。", true},
		{"shizilukou", "Use 10 keys.", "在十字路口用密钥。", true},
		{"baifenbi", "Use 100 keys.", "密钥的百分比。", true},
		{"baike", "Use 100 keys.", "查百科。", true},
		{"qianwanyao", "Use 10000000 keys.", "千万要小心密钥。", true},
		{"qianzhao", "Use 1000 keys.", "千兆网络的密钥。", true},
		{"wanyi excluded", "Use key 1.", "万一密钥丢了。", true},
		{"shifen excluded", "Use 10 keys.", "十分重要的密钥。", true},
		{"baifenzhibai excluded", "Use 100 keys.", "百分之百的密钥。", true},
		{"yixie excluded", "Use key 1.", "一些密钥。", true},
	})
}

// Leaks left by the round-2 fixes of rule 3 and rule 4.
func TestReviewR2A20MeasurementLeaks(t *testing.T) {
	runReviewQACases(t, []reviewQACase{
		{"all-caps untranslated, Chinese full stop", "THIS IS NOT THE RIGHT ANSWER.", "THIS IS NOT THE RIGHT ANSWER。", []string{CodeMostlyEnglish}},
		{"all-caps untranslated, no cue words", "AND THEN IT RETURNS FALSE ON ERROR.", "AND THEN IT RETURNS FALSE ON ERROR.", []string{CodeMostlyEnglish}},
		{"short target padded with 8-digit runs", "Okay.", "好的，答案是 12345678 12345678 12345678 12345678 12345678。", []string{CodeLengthRatio}},
	})
}

// Round-1 false positives stay cleared.
func TestReviewR2A20Round1FixesHold(t *testing.T) {
	runReviewQACases(t, []reviewQACase{
		{"real identifier list", "T2 operating on O1, O2, O3, O8, O9, O10, okay?", "T2 操作 O1、O2、O3、O8、O9、O10，好吗？", nil},
		{"identifiers only", "MixColumns AddRoundKey SubBytes ShiftRows.", "MixColumns AddRoundKey SubBytes ShiftRows。", nil},
		{"long hex constant", "The constant is 0x1B.", "常量是 0x1B。", nil},
		{"Latin identifiers retained", "Run MixColumns then AddRoundKey with SHA256 for each block.", "对每个分组运行 MixColumns、AddRoundKey 和 SHA256。", nil},
		{"long value translated", "The result is 123456789 and its checksum is SHA256.", "结果为 123456789，校验值为 SHA256。", nil},
	})
}

// Rule 3 and rule 4 cases, including known limitations left for later work.
func TestReviewR3A20MeasurementAndKnownLimits(t *testing.T) {
	runReviewQACases(t, []reviewQACase{
		{"已知限制：five-word all-caps untranslated", "THIS IS NOT RIGHT NOW.", "THIS IS NOT RIGHT NOW.", nil},
		{"all-caps untranslated with one word changed", "THIS IS NOT THE RIGHT ANSWER.", "THIS IS NOT THE CORRECT ANSWER.", []string{CodeMostlyEnglish}},
		{"已知限制：short target padded with 7-digit runs", "Okay.", "好的，答案是 1234567 1234567 1234567 1234567 1234567。", nil},
	})
}

// The plural reason text of the restored TestCheck case.
func TestReviewR3A20RestoredReasonText(t *testing.T) {
	ok, reason := Check("From 5 to 3 percent.", "从五降到三个百分点。", nil)
	if ok || reason != "the numbers 5, 3 from the source sentence are missing" {
		t.Errorf("ok=%v reason=%q", ok, reason)
	}
}

func TestQualityMeasurementBoundaries(t *testing.T) {
	t.Run("code symbols still exempt", func(t *testing.T) {
		got := failureCodes(Failures("AA() BB() CC() DD() EE() FF()", "AA() BB(), CC() DD() EE() FF()", nil))
		if !slices.Equal(got, []string{CodeLengthRatio}) {
			t.Fatalf("failures %v, want only length ratio", got)
		}
	})
	runReviewQACases(t, []reviewQACase{
		{"copied six-word prose with internal punctuation",
			"FIRST CHECK THE INPUT THEN CONTINUE.",
			"FIRST CHECK THE INPUT, THEN CONTINUE.", []string{CodeMostlyEnglish}},
		{"proper substring is an added long number",
			"Check 123456789.",
			"查 123456789，另有 12345678 和 12345678。", []string{CodeLengthRatio}},
		{"spaces and full width punctuation", "FIRST CHECK THE INPUT THEN CONTINUE.", "FIRST  CHECK THE INPUT，THEN CONTINUE！", []string{CodeMostlyEnglish}},
		{"full length source number in either width", "Check １２３４５６７８９.", "查 123456789，另有 １２３４５６７８９ 和 123456789。", nil},
	})
}
