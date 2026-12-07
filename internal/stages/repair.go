// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package stages

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"lectureflow/internal/config"
	"lectureflow/internal/ctxbuild"
	"lectureflow/internal/db"
	"lectureflow/internal/llm"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// repairStage implements SPEC §6.4: chunked AI repair, classification and
// automatic application, written atomically at the end.
type repairStage struct{ apiStage }

func (s *repairStage) Name() string { return model.StageRepair }

// InputHash = all asr_text + summary + enabled glossary (SPEC §4.4).
func (s *repairStage) InputHash(ctx context.Context, lectureID string) (string, error) {
	ld, err := s.d.loadLecture(ctx, lectureID)
	if err != nil {
		return "", err
	}
	return ctxbuild.RepairInputHash(ld.snap), nil
}

type repairPatch struct {
	Idx    *int   `json:"idx"` // nil when the model left it out: the entry is dropped
	After  string `json:"after"`
	Class  string `json:"class"`
	Reason string `json:"reason"`
}

type repairAnswer struct {
	Patches *[]repairPatch `json:"patches"`
}

func checkRepairAnswer(a *repairAnswer) error {
	if a.Patches == nil {
		return errors.New(`answer has no "patches" array`)
	}
	return nil
}

// repairPlan is the outcome of applying the §6.4 rules to the model answers,
// before it is written.
type repairPlan struct {
	Patches  []model.Patch
	Repaired map[int]string // idx → new repaired_text
	Rejected map[string]int // automatic patches rejected by rule
}

var repairIdentifier = regexp.MustCompile(`[A-Za-z][A-Za-z0-9_]*`)

func protectedRepairToken(token string) bool {
	for i, r := range token {
		if unicode.IsDigit(r) || r == '_' || (i > 0 && unicode.IsUpper(r) && unicode.IsLower(rune(token[i-1]))) {
			return true
		}
	}
	return false
}

// Align words in order by maximizing the number of unchanged words. A replacement
// costs as much as deleting one word and inserting another.
// Each source position gets one destination index, or -1 for a deletion.
func repairAlignment(src, dst []string) []int {
	match := make([]int, len(src))
	base := 0
	for len(src) > 0 && len(dst) > 0 && src[0] == dst[0] {
		match[base] = base
		base++
		src, dst = src[1:], dst[1:]
	}
	for len(src) > 0 && len(dst) > 0 && src[len(src)-1] == dst[len(dst)-1] {
		match[base+len(src)-1] = base + len(dst) - 1
		src, dst = src[:len(src)-1], dst[:len(dst)-1]
	}
	steps := make([]byte, len(src)*len(dst))
	row := make([]int, len(dst)+1)
	for j := range row {
		row[j] = len(dst) - j
	}
	for i := len(src) - 1; i >= 0; i-- {
		diag := row[len(dst)]
		row[len(dst)] = len(src) - i
		for j := len(dst) - 1; j >= 0; j-- {
			below := row[j]
			cost := diag
			if src[i] != dst[j] {
				cost += 2
			}
			step := byte('m')
			if below+1 < cost {
				cost, step = below+1, 'd'
			}
			if row[j+1]+1 < cost {
				cost, step = row[j+1]+1, 'i'
			}
			steps[i*len(dst)+j] = step
			row[j], diag = cost, below
		}
	}
	for i, j := 0, 0; i < len(src); {
		if j == len(dst) {
			match[base+i] = -1
			i++
			continue
		}
		switch steps[i*len(dst)+j] {
		case 'd':
			match[base+i] = -1
			i++
		case 'i':
			j++
		default:
			match[base+i] = base + j
			i++
			j++
		}
	}
	return match
}

func wordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}

func spellingAt(text string, pos int, term string) bool {
	end := pos + len(term)
	return (pos == 0 || !wordByte(text[pos-1])) && strings.HasPrefix(text[pos:], term) &&
		(end == len(text) || !wordByte(text[end]))
}

// Keep byte offsets for exact phrase and punctuation checks at a word's location.
var repairLexeme = regexp.MustCompile(`[A-Za-z][A-Za-z0-9_]*|[0-9]+|[^\s]`)

type repairWords struct {
	text  string
	spans [][]int
}

func (w repairWords) token(i int) string {
	return w.text[w.spans[i][0]:w.spans[i][1]]
}

// Label the start of every valid occurrence alike for alignment. Punctuation
// outside spellings does not affect word order or disfluency removal.
func (w repairWords) labels(match func(int) bool) []string {
	var words []string
	for i := range w.spans {
		if match(i) {
			words = append(words, protectedLabel)
			continue
		}
		token := w.token(i)
		r, _ := utf8.DecodeRuneInString(token)
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			token = strings.ToLower(token)
			if !repairFiller(token) {
				words = append(words, token)
			}
		}
	}
	return words
}

const protectedLabel = "\x00"

func allowedDeletion(src, dst []string, aligned []int, i int, intact bool) bool {
	lo, hi := i, i+1
	for lo > 0 && aligned[lo-1] < 0 {
		lo--
	}
	for hi < len(src) && aligned[hi] < 0 {
		hi++
	}
	// A restart can be deleted even if its surviving spelling is far away.
	// Require an empty destination gap between unchanged anchors: "red
	// cipher" -> "safer" is not a pure deletion of "cipher".
	leftAnchor, rightAnchor := -1, len(dst)
	if lo > 0 {
		leftAnchor = aligned[lo-1]
	}
	if hi < len(src) {
		rightAnchor = aligned[hi]
	}
	if intact && rightAnchor == leftAnchor+1 &&
		(lo == 0 || src[lo-1] == dst[leftAnchor]) && (hi == len(src) || src[hi] == dst[rightAnchor]) {
		return true
	}

	// Keep previously allowed adjacent folds, including when the
	// surviving copy itself received a permitted spelling correction.
	// Any number of adjacent repetitions of the same protected word can
	// be removed, including repetitions separated only by punctuation/fillers.
	left, right := i, i+1
	for left > 0 && src[left-1] == protectedLabel {
		left--
	}
	for right < len(src) && src[right] == protectedLabel {
		right++
	}
	for _, j := range aligned[left:right] {
		if j >= 0 && dst[j] == protectedLabel {
			return true
		}
	}
	n := hi - lo
	for _, start := range []int{lo - n, hi} {
		if start < 0 || start+n > len(src) || !slices.Equal(src[lo:hi], src[start:start+n]) {
			continue
		}
		j := aligned[start]
		if j >= 0 && j+n <= len(dst) && slices.Equal(src[lo:hi], dst[j:j+n]) {
			return true
		}
	}
	return false
}

func retainsOccurrences(src, dst []string, intact bool) bool {
	aligned := repairAlignment(src, dst)
	for i, w := range src {
		if w != protectedLabel {
			continue
		}
		j := aligned[i]
		if j >= 0 && dst[j] == protectedLabel {
			continue
		}
		if j < 0 && allowedDeletion(src, dst, aligned, i, intact) {
			continue
		}
		return false
	}
	return true
}

func initialCapital(word string) string {
	first, size := utf8.DecodeRuneInString(word)
	return string(unicode.ToUpper(first)) + word[size:]
}

func protectedRepairReason(before, after string, terms []model.Term) string {
	src := repairWords{before, repairLexeme.FindAllStringIndex(before, -1)}
	dst := repairWords{after, repairLexeme.FindAllStringIndex(after, -1)}
	for _, term := range terms {
		spelling := term.En
		if !term.Enabled || strings.TrimSpace(spelling) == "" || !strings.Contains(before, spelling) {
			continue
		}
		old := src.labels(func(i int) bool { return spellingAt(before, src.spans[i][0], spelling) })
		if !slices.Contains(old, protectedLabel) {
			continue
		}
		initial := initialCapital(spelling)
		intact := false
		next := dst.labels(func(i int) bool {
			pos := dst.spans[i][0]
			if spellingAt(after, pos, spelling) {
				intact = true
				return true
			}
			if pos == 0 && spellingAt(before, 0, spelling) && spellingAt(after, 0, initial) {
				return true
			}
			for _, other := range terms {
				if other.Enabled && strings.HasPrefix(other.En, spelling) && spellingAt(after, pos, other.En) {
					return true
				}
			}
			return false
		})
		if !retainsOccurrences(old, next, intact) {
			return "glossary"
		}
	}
	oldIDs := repairIdentifier.FindAllStringIndex(before, -1)
	newIDs := repairIdentifier.FindAllStringIndex(after, -1)
	counts, newCounts := map[string]int{}, map[string]int{}
	for _, span := range oldIDs {
		counts[before[span[0]:span[1]]]++
	}
	for _, span := range newIDs {
		newCounts[after[span[0]:span[1]]]++
	}
	seen := map[string]bool{}
	for ordinal, span := range oldIDs {
		token := before[span[0]:span[1]]
		if seen[token] || !protectedRepairToken(token) {
			continue
		}
		seen[token] = true
		old := src.labels(func(i int) bool { return src.token(i) == token })
		intact := false
		next := dst.labels(func(i int) bool {
			candidate := dst.token(i)
			if candidate == token {
				intact = true
				return true
			}
			if span[0] == 0 && dst.spans[i][0] == 0 && candidate == initialCapital(token) {
				return true
			}
			// Preserve the existing ordinal check for correcting a unique
			// identifier. Repeated identifiers need occurrence alignment.
			pos := dst.spans[i][0]
			if counts[token] == 1 && (ordinal >= len(newIDs) || pos != newIDs[ordinal][0]) {
				return false
			}
			// A repeated identifier has no ordinal to check. When no copy
			// of it is left, a word the sentence already had as often
			// ("x1 x1 cache" -> "cache") is not what it was corrected to.
			if counts[token] > 1 && newCounts[token] == 0 && newCounts[candidate] <= counts[candidate] {
				return false
			}
			return ((candidate[0] >= 'a' && candidate[0] <= 'z') || (candidate[0] >= 'A' && candidate[0] <= 'Z')) && identifierCorrection(token, candidate, after, pos, terms)
		})
		if !retainsOccurrences(old, next, intact) {
			return "identifier"
		}
	}
	return ""
}

func identifierCorrection(old, candidate, text string, pos int, terms []model.Term) bool {
	digits := strings.TrimLeftFunc(old, func(r rune) bool { return !unicode.IsDigit(r) })
	for _, term := range terms {
		if !term.Enabled || !spellingAt(text, pos, term.En) {
			continue
		}
		if candidate == term.En && (strings.HasPrefix(term.En, old) || !protectedRepairToken(candidate)) {
			return true
		}
		if digits != "" && strings.HasSuffix(term.En, digits) && strings.HasPrefix(term.En, candidate) {
			return true
		}
	}
	return numericSpellingCorrection(old, candidate, text[pos:])
}

// numericSpellingCorrection handles a close ASR spelling corrected to a
// hyphenated or hash-separated technical name with the same numeric suffix.
// It does not depend on a particular product name or key size.
func numericSpellingCorrection(old, candidate, after string) bool {
	i := strings.IndexFunc(old, unicode.IsDigit)
	if i < 1 || candidate == "" || !strings.ContainsAny(after, "-#") {
		return false
	}
	digits := old[i:]
	if strings.Trim(digits, "0123456789") != "" {
		return false
	}
	if !spellingAt(after, 0, candidate+"-"+digits) && !spellingAt(after, 0, candidate+"#"+digits) {
		return false
	}
	a, b := old[:i], candidate
	// Without a glossary, only a single missing letter in the ASR stem is
	// safe enough to infer. A substitution or deletion needs a glossary term.
	if len(b) != len(a)+1 {
		return false
	}
	for j := range b {
		if a == b[:j]+b[j+1:] {
			return true
		}
	}
	return false
}

func repairFiller(word string) bool {
	return word == "uh" || word == "um" || word == "er"
}

func repeatedCorrection(before, after string) bool {
	words := func(s string) []string {
		ws := repairIdentifier.FindAllString(strings.ToLower(s), -1)
		return slices.DeleteFunc(ws, repairFiller)
	}
	src, dst := words(before), words(after)
	var aligned []int
	for n := 2; 2*n <= len(dst); n++ {
		minimum := 0 // distinct runs of the same period need distinct source occurrences
		for start := 0; start+2*n <= len(dst); start++ {
			if !slices.Equal(dst[start:start+n], dst[start+n:start+2*n]) {
				continue
			}
			end := start + 2*n
			for end < len(dst) && dst[end] == dst[end-n] {
				end++
			}
			if shortestRepeatUnit(dst[start : start+n]) {
				if aligned == nil {
					aligned = repairAlignment(dst, src)
				}
				pos := sourceRepeat(src, dst, aligned, start, end, n, minimum)
				if pos < 0 {
					return true
				}
				minimum = pos + 1
			}
			// All shifted windows of this period belong to this one run.
			start = end - n
		}
	}
	return false
}

// "la di la di" is already covered by checking "la di". For identical
// words, the shortest phrase the baseline checks is a pair ("go go").
func shortestRepeatUnit(phrase []string) bool {
	for n := 1; n <= len(phrase)/2; n++ {
		if len(phrase)%n == 0 && slices.Equal(phrase[n:], phrase[:len(phrase)-n]) {
			return len(phrase) == 2
		}
	}
	return true
}

func alignedSpan(indices []int) (lo, hi int) {
	lo, hi = -1, -1
	for _, j := range indices {
		if j < 0 {
			continue
		}
		if lo < 0 {
			lo = j
		}
		hi = j + 1
	}
	return
}

func sourceRepeat(src, dst []string, aligned []int, start, end, n, minimum int) int {
	// A consistent correction to both halves can preserve the original
	// repetition, including split or joined words. Account for each window
	// here: extra beats need the same original phrase, checked below.
	next := minimum
	for i := start; i+2*n <= end; i++ {
		a, b := alignedSpan(aligned[i : i+n])
		c, d := alignedSpan(aligned[i+n : i+2*n])
		if a < next || b != c || b-a < 2 || !slices.Equal(src[a:b], src[c:d]) {
			break
		}
		if i+2*n == end {
			return a
		}
		next = a + 1
	}

	// Find the original repeat at the edit site. An existing cycle may
	// start on a different beat ("la di la di" / "di la di la").
	// Words already mapped outside this run belong to their own context.
	// In particular, an earlier clause may have lost a copy of this phrase.
	limit := len(src)
	for k := start - 1; k >= 0; k-- {
		if aligned[k] >= 0 {
			minimum = max(minimum, aligned[k]+1)
			break
		}
	}
	for _, j := range aligned[end:] {
		if j >= 0 {
			limit = j
			break
		}
	}
	lo, hi := alignedSpan(aligned[start:end])
	last := limit - 2*n
	if hi >= 0 {
		// The start of a supporting source run cannot be beyond the edit.
		last = min(hi, last)
	}
	for pos := minimum; pos <= last; pos++ {
		stop := pos + 2*n
		if stop < lo || !slices.Equal(src[pos:pos+n], src[pos+n:stop]) {
			continue
		}
		for beat := 0; beat < n; beat++ {
			if slices.Equal(src[pos:pos+n], dst[start+beat:start+beat+n]) {
				return pos
			}
		}
	}
	// A single sentence alignment can cross copy boundaries when both
	// copies lose a word. Try aligning corresponding copies independently
	// within this edit, keeping the same number of unchanged words.
	run := dst[start:end]
	copies := len(run) / n
	matches := unchangedWords(run, src, aligned[start:end])
	for pos := minimum; pos < hi; pos++ {
		for width := 2; width <= (limit-pos)/copies; width++ {
			if pos+copies*width > lo && sameRepeatEdit(src[pos:limit], run, width, n, matches) {
				return pos
			}
		}
	}
	return -1
}

func sameRepeatEdit(src, dst []string, width, n, matches int) bool {
	copies, tail := len(dst)/n, len(dst)%n
	end := copies * width
	if !slices.Equal(src[:end-width], src[width:end]) {
		return false
	}
	old, next := src[:width], dst[:n]
	aligned := repairAlignment(next, old)
	if tail > 0 {
		// A partial final copy must have its own source prefix. Two old
		// copies of a different phrase cannot account for an extra beat.
		_, prefix := alignedSpan(aligned[:tail])
		if prefix < 0 {
			prefix = width
		}
		if end+prefix > len(src) || !slices.Equal(src[end:end+prefix], old[:prefix]) {
			return false
		}
	}
	return copies*unchangedWords(next, old, aligned)+unchangedWords(next[:tail], old, aligned[:tail]) == matches
}

func unchangedWords(words, original []string, aligned []int) int {
	count := 0
	for i, j := range aligned {
		if j >= 0 && words[i] == original[j] {
			count++
		}
	}
	return count
}

// planRepair applies the rules of SPEC §6.4 to the answers of every chunk
// (answers[i] belongs to chunks[i]; nil = failed chunk):
//   - a patch without idx, or whose idx is not a TARGET sentence of its
//     chunk, is dropped;
//   - per sentence only the last patch of its own chunk is kept;
//   - before is always asr_text; ⟦ ⟧ marks are removed from after; an empty
//     after or one equal to asr_text (no change) is dropped;
//   - auto/absorb → review none; decide → review pending; an unknown class
//     counts as decide; an edit distance above 50% of the sentence length
//     downgrades to decide;
//   - a sentence with human_text keeps its class but gets review none (the
//     human decision wins; repaired_text is still updated).
func planRepair(lectureID string, sentences []model.Sentence, chunks []ctxbuild.RepairChunk, answers [][]repairPatch, terms []model.Term) repairPlan {
	byIdx := make(map[int]model.Sentence, len(sentences))
	for _, s := range sentences {
		byIdx[s.Idx] = s
	}
	final := map[int]repairPatch{}
	for i, c := range chunks {
		if i >= len(answers) {
			break
		}
		for _, p := range answers[i] {
			if p.Idx == nil {
				// the length only: "after" is a sentence of the lecture (SEC1 L4)
				slog.Warn("repair: patch without idx dropped", "lecture", lectureID, "chunk", i, "after_chars", utf8.RuneCountInString(p.After))
				continue
			}
			if c.Contains(*p.Idx) {
				final[*p.Idx] = p
			}
		}
	}
	idxs := make([]int, 0, len(final))
	for idx := range final {
		idxs = append(idxs, idx)
	}
	sort.Ints(idxs)
	plan := repairPlan{Repaired: map[int]string{}, Rejected: map[string]int{}}
	for _, idx := range idxs {
		p := final[idx]
		s, ok := byIdx[idx]
		if !ok {
			continue
		}
		after := strings.TrimSpace(ctxbuild.StripMarks(p.After))
		if after == "" || after == s.ASRText {
			continue
		}
		class := strings.ToLower(strings.TrimSpace(p.Class))
		if class != model.ClassAuto && class != model.ClassAbsorb {
			class = model.ClassDecide
		}
		if ctxbuild.EditExceedsHalf(s.ASRText, after) {
			class = model.ClassDecide
		}
		if class != model.ClassDecide {
			reason := protectedRepairReason(s.ASRText, after, terms)
			if reason == "" && repeatedCorrection(s.ASRText, after) {
				reason = "repetition"
			}
			if reason != "" {
				plan.Rejected[reason]++
				continue
			}
		}
		review := model.ReviewNone
		if class == model.ClassDecide {
			review = model.ReviewPending
		}
		if s.HumanText != nil {
			review = model.ReviewNone
		}
		plan.Patches = append(plan.Patches, model.Patch{
			ID: db.NewID(), LectureID: lectureID, SentenceIdx: idx, Before: s.ASRText, After: after,
			Class: class, Reason: strings.TrimSpace(p.Reason), Review: review, CreatedAt: db.Now(),
		})
		plan.Repaired[idx] = after
	}
	return plan
}

func (s *repairStage) Run(ctx context.Context, lectureID string, progress func(float64)) error {
	d := s.d
	ctx, _, target, err := s.llmTarget(ctx, lectureID, model.StageRepair)
	if err != nil {
		return err
	}
	ld, err := d.loadLecture(ctx, lectureID)
	if err != nil {
		return err
	}
	if !ld.hasSum {
		return sched.Permanent(model.Errorf(CodeRepairNoSummary, nil, errors.New("找不到本讲座的摘要（summary 的产物），请重跑 summary 阶段")))
	}
	recordGlossaryVersion(ctx, ld.glossaryVersion)
	chunks := ctxbuild.BuildRepairRequest(ld.snap)
	answers := make([][]repairPatch, len(chunks))
	var (
		mu     sync.Mutex
		failed []int
		// refused: chunks the provider declined (llm.ErrRefusal); asking
		// again gives the same, so like an unusable chunk they are skipped
		// with a warning (review fix of v3.2.x P1). firstRefusal is the
		// stage's error when every chunk was declined.
		refused      []int
		firstRefusal error
	)
	pc := &progressCounter{total: len(chunks), report: progress}
	// The first chunk gets a head start to warm the prompt cache (perf-llm,
	// warmup.go; on Anthropic with a streamed model until its answer begins,
	// v3.2.x r2 N46).
	err = parallelWarm(ctx, len(chunks), d.concurrency(config.RoleRepair, target.ProviderID), d.repairWarmupFor(target), func(ctx context.Context, i int) (bool, error) {
		c := chunks[i]
		a, err := askJSON(llm.WithJSONSchema(ctx, ctxbuild.SchemaRepair), d.LLM, config.RoleRepair, c.System, c.User, checkRepairAnswer)
		if err != nil {
			if isUnusable(err) {
				// No error text: it quotes the model's answer (lecture content).
				slog.Warn("repair chunk unusable", "lecture", lectureID, "chunk", i, "problem", unusableKind(err))
				mu.Lock()
				failed = append(failed, i)
				mu.Unlock()
				pc.inc()
				return false, nil
			}
			if errors.Is(err, llm.ErrRefusal) && ctx.Err() == nil {
				slog.Warn("repair chunk refused by the provider", "lecture", lectureID, "chunk", i, "category", refusalCategory(err))
				mu.Lock()
				refused = append(refused, i)
				if firstRefusal == nil {
					firstRefusal = err
				}
				mu.Unlock()
				pc.inc()
				return false, nil
			}
			return true, err // transport, permanent or cancel: the whole stage stops
		}
		answers[i] = *a.Patches
		pc.inc()
		return false, nil
	})
	if ctx.Err() != nil {
		return ctx.Err() // nothing written (SPEC §6.4 atomicity)
	}
	if err != nil {
		return err
	}
	sort.Ints(failed)
	sort.Ints(refused)
	if len(chunks) > 0 && len(refused) == len(chunks) {
		return firstRefusal // llm.refusal, permanent: every chunk was declined
	}
	// SPEC §6.4: a chunk without patches is recorded in job.error. The
	// warning goes through stats.warning; the scheduler writes it into
	// job.error when the job becomes done (Gate B ruling, NOTES.md).
	// Sentence numbers are 1-based, as people count them.
	note, warning := "", ""
	var noteI, warningI *model.ErrorInfo
	if len(failed) > 0 {
		parts := make([]string, len(failed))
		ranges := make([]string, len(failed))
		nums, spans := make([]int, len(failed)), make([]string, len(failed))
		for k, i := range failed {
			ranges[k] = fmt.Sprintf("第 %d–%d 句", chunks[i].Start+1, chunks[i].End)
			parts[k] = fmt.Sprintf("第 %d 块（%s）", i+1, ranges[k])
			nums[k], spans[k] = i+1, fmt.Sprintf("%d–%d", chunks[i].Start+1, chunks[i].End)
		}
		note = fmt.Sprintf("共 %d 块，其中%s的模型输出连续 %d 次无法解析，这些句子未做修复", len(chunks), strings.Join(parts, "、"), businessRetries+1)
		warning = fmt.Sprintf("%s的修复请求 %d 次都无法解析，这些句子保留原始识别结果", strings.Join(ranges, "、"), businessRetries+1)
		attempts := businessRetries + 1
		noteI = noteInfo(part(NoteRepairChunksFailed, map[string]any{
			"total": len(chunks), "chunks": numList(nums), "ranges": strings.Join(spans, ", "), "attempts": attempts}))
		warningI = &model.ErrorInfo{Code: WarnRepairUnrepaired, Params: map[string]any{"ranges": strings.Join(spans, ", "), "attempts": attempts}}
	}
	if len(refused) > 0 {
		ranges := make([]string, len(refused))
		nums, spans := make([]int, len(refused)), make([]string, len(refused))
		for k, i := range refused {
			ranges[k] = fmt.Sprintf("第 %d–%d 句", chunks[i].Start+1, chunks[i].End)
			nums[k], spans[k] = i+1, fmt.Sprintf("%d–%d", chunks[i].Start+1, chunks[i].End)
		}
		rnote := fmt.Sprintf("共 %d 块，其中第 %s 块（%s）被服务商的安全策略拒绝，这些句子未做修复", len(chunks), numList(nums), strings.Join(ranges, "、"))
		rwarn := fmt.Sprintf("%s的修复请求被服务商的安全策略拒绝，这些句子保留原始识别结果", strings.Join(ranges, "、"))
		rnoteI := part(NoteRepairChunksRefused, map[string]any{"total": len(chunks), "chunks": numList(nums), "ranges": strings.Join(spans, ", ")})
		rwarnI := model.ErrorInfo{Code: WarnRepairRefused, Params: map[string]any{"ranges": strings.Join(spans, ", ")}}
		if note == "" {
			note, warning = rnote, rwarn
			noteI, warningI = noteInfo(rnoteI), noteInfo(rwarnI)
		} else {
			note, warning = note+"；"+rnote, warning+"；"+rwarn
			noteI, warningI = noteInfo(*noteI, rnoteI), noteInfo(*warningI, rwarnI)
		}
	}
	if len(failed) > 0 && len(failed)+len(refused) == len(chunks) {
		// No chunk got an answer (all declined is the refusal error above).
		return model.Errorf(CodeRepairAllFailed, map[string]any{"n": len(chunks), "attempts": businessRetries + 1}, fmt.Errorf("修复失败：%s", note))
	}

	plan := planRepair(lectureID, ld.sentences, chunks, answers, ld.snap.Terms)
	if len(plan.Rejected) > 0 {
		slog.Info("repair patches rejected", "lecture", lectureID, "glossary", plan.Rejected["glossary"], "identifier", plan.Rejected["identifier"], "repetition", plan.Rejected["repetition"])
	}
	// Everything in one transaction (SPEC §6.4): leftovers of an interrupted
	// earlier attempt are cleared first.
	wctx := context.WithoutCancel(ctx)
	err = d.Store.Tx(wctx, func(tx db.Store) error {
		if err := tx.DeletePatches(wctx, lectureID); err != nil {
			return err
		}
		if err := tx.ResetRepairedText(wctx, lectureID); err != nil {
			return err
		}
		if len(plan.Patches) > 0 {
			if err := tx.InsertPatches(wctx, plan.Patches); err != nil {
				return err
			}
		}
		for idx, after := range plan.Repaired {
			if err := tx.SetRepairedText(wctx, lectureID, idx, after); err != nil {
				return err
			}
		}
		return tx.RecomputeText(wctx, lectureID, nil)
	})
	if err != nil {
		return err
	}
	sched.UpdateStats(ctx, func(st *model.JobStats) {
		st.Note, st.NoteInfo = note, noteI
		st.RepairRejected = plan.Rejected
		st.Warning, st.WarningInfo = warning, warningI // cleared on a clean run (e.g. a retry)
	})
	ev := d.events()
	ev.Changed("patches", lectureID)
	ev.Changed("sentences", lectureID)
	ev.Changed("lecture", lectureID)
	progress(1)
	return nil
}
