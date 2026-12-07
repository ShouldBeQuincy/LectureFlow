// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

// Review evidence for task p4-oai, round 3: the parser of a DECLARED event
// stream, before and after. This file uses only what the baseline
// (33787eae) has, so it runs unchanged on both; the logged "P4P" lines are
// compared (the only difference allowed by the lead's ruling: a BOM at the
// very start of the stream is stripped).

import (
	"strings"
	"testing"

	"lectureflow/internal/llm/llmtest"
)

func TestReviewP4R3ParserVsBaseline(t *testing.T) {
	sse := llmtest.ResponsesSSE("review answer", nil)
	dataFirst := strings.Replace(sse, "event: response.created\n", "", 1)
	created := "event: response.created\n" + `data: {"type":"response.created","response":{"id":"resp_rev","status":"in_progress"}}` + "\n\n"
	delta := func(s string) string {
		return `data: {"type":"response.output_text.delta","delta":"` + s + `"}` + "\n\n"
	}
	completed := `data: {"type":"response.completed","response":{"id":"resp_rev","status":"completed","usage":{"input_tokens":5,"output_tokens":3}}}` + "\n\n"
	ab := delta("A") + created + delta("B") + completed
	for _, b := range []struct{ name, body string }{
		{"plain", sse}, {"data first", dataFirst}, {"comment first", ": c\n\n" + sse}, {"CRLF", strings.ReplaceAll(sse, "\n", "\r\n")},
		{"lone CR first", "\r" + sse}, {"id first", "id: 1\n" + sse}, {"retry first", "retry: 9\n" + sse}, {"unknown first", "foo: x\n" + sse},
		{"A-delta first", ab}, {"space + A", " " + ab}, {"tab + A", "\t" + ab}, {"blank + A", "\n" + ab}, {"CRLF blank + A", "\r\n" + ab},
		{"BOM + A", "\xef\xbb\xbf" + ab}, {"BOM + blank + A", "\xef\xbb\xbf\n" + ab}, {"BOM + space + A", "\xef\xbb\xbf " + ab},
		{"blank + BOM + A", "\n\xef\xbb\xbf" + ab}, {"two BOMs + A", "\xef\xbb\xbf\xef\xbb\xbf" + ab}, {"space + BOM + A", " \xef\xbb\xbf" + ab},
		{"BOM + event", "\xef\xbb\xbf" + sse}, {"BOM in a later line", created + "\xef\xbb\xbf" + delta("A") + delta("B") + completed},
		{"BOM only", "\xef\xbb\xbf"}, {"BOM + LF only", "\xef\xbb\xbf\n"}, {"empty", ""}, {"html", "<html></html>\n"},
	} {
		out := respRead(t, b.body)
		aerr := "nil"
		if out.aerr != nil {
			aerr = out.aerr.err.Error()
		}
		t.Logf("P4P %-22s => text=%q end=%q id=%q usage=%v/%d class=%s aerr=%q bytes=%d",
			b.name, out.res.Text, out.end, out.meta.id, out.hasUsage, out.res.PromptTokens, out.fail.class, aerr, out.bytes)
	}
}
