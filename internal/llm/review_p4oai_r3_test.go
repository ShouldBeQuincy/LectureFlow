// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

// Independent review evidence for task p4-oai, round 3 (the lead's rulings:
// R111 restored for a declared 200 event stream, a missing-type 200 with a
// challenge blocked before any read, first-event timing from before the
// peek, the peek skipping only a leading BOM and blank lines and accepting
// event:, data:, id:, retry: and ":"). In-process and loopback only.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"lectureflow/internal/llm/llmtest"
	"lectureflow/internal/model"
	"lectureflow/internal/sched"
)

// The baseline's own R111 assertions (codex_r111_test.go at 33787eae),
// word for word, for a declared 200 event stream with the challenge header.
// Round 3 restores the behaviour "item by item", so these hold unchanged.
func TestReviewP4R3R111BaselineAssertions(t *testing.T) {
	challenge := http.Header{"Cf-Mitigated": {"challenge"}, "Content-Type": {"text/event-stream"}}
	e := newCodexEnv(t)
	e.srv.SetDefault(llmtest.ResponsesAnswer{Header: challenge})
	res, err := e.complete(context.Background(), false)
	u := llmtest.DefaultResponsesUsage
	if err != nil || res.Text != llmtest.ResponsesDefaultText || res.PromptTokens != u.Input || len(e.posts()) != 1 {
		t.Errorf("200 stream with the header: %+v %v", res, err)
	}
	if got := e.usage.all(); len(got) != 1 || got[0].UsageMissing || got[0].PromptTokens != u.Input {
		t.Errorf("200 stream with the header: usage %+v", got)
	}
	e.check()
	cs := llmtest.NewCodex(t)
	hc := &http.Client{Transport: cs.Transport()}
	d0 := codexTestDialect(responsesFields{})
	body, _, _ := d0.buildBody(responsesRequest{model: "gpt-test-codex", input: respUser})
	cs.Next(llmtest.ResponsesAnswer{Header: challenge})
	if out, err := d0.send(context.Background(), hc, body, responsesSendOptions{}); err != nil || out.aerr != nil || !out.hasUsage {
		t.Errorf("send, stream: %v %+v", err, out.aerr)
	}
}

// The challenge header with and without a declared type: the passive usage
// observer, the local usage record and the body reads, on both paths.
func TestReviewP4R3ChallengeObserver(t *testing.T) {
	sse := p4SSE()
	usageHdr := "X-Codex-Primary-Used-Percent"
	for _, tc := range []struct {
		name      string
		h         http.Header
		oneByte   bool
		blocked   bool
		observed  int
		usageRecs int
	}{
		{"declared + challenge (R111)", http.Header{"Content-Type": {"text/event-stream"}, "Cf-Mitigated": {"challenge"}, usageHdr: {"73"}}, false, false, 1, 1},
		{"missing type + challenge", http.Header{"Cf-Mitigated": {"challenge"}, usageHdr: {"73"}}, false, true, 0, 0},
		{"missing type + challenge, 1-byte reads", http.Header{"Cf-Mitigated": {"challenge"}, usageHdr: {"73"}}, true, true, 0, 0},
		{"missing type, no challenge", http.Header{usageHdr: {"73"}}, false, false, 1, 1},
		{"declared, no challenge", http.Header{"Content-Type": {"text/event-stream"}, usageHdr: {"73"}}, false, false, 1, 1},
	} {
		e := newCodexEnv(t)
		deliveries := 0
		e.c.SetPlanUsageSink(func(string, model.PlanUsage) { deliveries++ })
		rt := &p4Transport{c: p4Case{status: 200, header: tc.h, body: sse, oneByte: tc.oneByte}}
		e.c.http.Transport = rt
		_, err := e.complete(context.Background(), false)
		blocked := isCode(err, CodeCodexBlocked) && sched.IsPermanent(err)
		attReads, recs := rt.reads.Load(), len(e.usage.all())
		e.check()
		sendRT := &p4Transport{c: p4Case{status: 200, header: tc.h, body: sse, oneByte: tc.oneByte}}
		out, serr := p4Send(true, sendRT)
		t.Logf("%-40s attempt: %s observer=%d usage_records=%d reads=%d posts=%d | send: %s reads=%d",
			tc.name, p4ErrDescribe(err), deliveries, recs, attReads, rt.posts.Load(), p4Describe(out, serr), sendRT.reads.Load())
		if blocked != tc.blocked || deliveries != tc.observed || recs != tc.usageRecs {
			t.Errorf("%s: blocked %v observer %d usage %d", tc.name, blocked, deliveries, recs)
		}
		if tc.blocked && (attReads != 0 || sendRT.reads.Load() != 0 || rt.posts.Load() != 1 || !strings.HasPrefix(p4Describe(out, serr), "blocked: ")) {
			t.Errorf("%s: a blocked answer's body was read or it was retried", tc.name)
		}
		if !tc.blocked && (err != nil || out.aerr != nil || out.res.Text != p4Text) {
			t.Errorf("%s: %v / %s", tc.name, err, p4Describe(out, serr))
		}
	}
}

// p4R3Accepts is the round-3 rule written independently of the code: one
// BOM at byte 0, then CR / LF only, then event:, data:, id:, retry: or ":"
// starting a line, the whole of it within the first 256 bytes.
func p4R3Accepts(b string) bool {
	i := 0
	if strings.HasPrefix(b, "\xef\xbb\xbf") {
		i = 3
	}
	for i < len(b) && i < 256 && (b[i] == '\r' || b[i] == '\n') {
		i++
	}
	for _, f := range []string{"event:", "data:", "id:", "retry:", ":"} {
		if strings.HasPrefix(b[i:], f) && i+len(f) <= 256 {
			return true
		}
	}
	return false
}

// Every body, with and without Content-Type: accepted exactly when the rule
// says so, and then parsed field for field as the declared answer is. The
// rows where the two differ are listed (all must be bodies the rule rejects).
func TestReviewP4R3DeclaredVsMissing(t *testing.T) {
	sse, dataFirst := p4SSE(), p4DataFirst()
	nl := func(n int) string { return strings.Repeat("\n", n) }
	sp := func(n int) string { return strings.Repeat(" ", n) }
	bodies := []struct{ name, body string }{
		{"event:", sse}, {"data:", dataFirst}, {"data:{ no space", strings.Replace(dataFirst, "data: ", "data:", 1)},
		{": comment", ": keep-alive\n\n" + sse}, {":comment no space", ":x\n" + sse},
		{"id: first", "id: 1\n" + sse}, {"id:1 no space", "id:1\n" + sse}, {"retry: first", "retry: 1000\n" + sse},
		{"BOM event:", "\xef\xbb\xbf" + sse}, {"BOM + CRLF CRLF + data:", "\xef\xbb\xbf\r\n\r\n" + dataFirst},
		{"lone CR + event:", "\r" + sse}, {"CRLF line ends", strings.ReplaceAll(sse, "\n", "\r\n")},
		{"BOM + space + data:", "\xef\xbb\xbf \r\n\t" + dataFirst}, {"space + data:", " " + dataFirst}, {"tab + data:", "\t" + dataFirst},
		{"blank line + BOM + event:", "\n\xef\xbb\xbf" + sse}, {"space + BOM + event:", " \xef\xbb\xbf" + sse}, {"two BOMs", "\xef\xbb\xbf\xef\xbb\xbf" + sse},
		{"Event: capital", strings.Replace(sse, "event:", "Event:", 1)}, {"ID: capital", "ID: 1\n" + sse}, {"eventx:", "eventx: y\n" + sse},
		{"data no colon", "data\n\n" + sse}, {"unknown field", "foo: bar\n" + sse},
		{"250 NL + event: (256)", nl(250) + sse}, {"251 NL + event: (257)", nl(251) + sse},
		{"251 NL + data: (256)", nl(251) + dataFirst}, {"252 NL + data: (257)", nl(252) + dataFirst},
		{"255 NL + : (256)", nl(255) + ": x\n" + sse}, {"256 NL + : (257)", nl(256) + ": x\n" + sse},
		{"BOM + 247 NL + event: (256)", "\xef\xbb\xbf" + nl(247) + sse}, {"BOM + 248 NL + event: (257)", "\xef\xbb\xbf" + nl(248) + sse},
		{"BOM + 252 NL + : (256)", "\xef\xbb\xbf" + nl(252) + ": x\n" + sse}, {"BOM + 253 NL + : (257)", "\xef\xbb\xbf" + nl(253) + ": x\n" + sse},
		{"250 spaces + event:", sp(250) + sse}, {"html after blank line", "\n<html>blocked</html>"}, {"json", `{"error":"x"}`},
		{"empty", ""}, {"only CRLF", "\r\n\r\n"}, {"one ':'", ":"}, {"truncated BOM", "\xef\xbb"},
	}
	var differ []string
	for _, codex := range []bool{false, true} {
		for _, b := range bodies {
			d, derr := p4Send(codex, &p4Transport{c: p4Case{status: 200, header: http.Header{"Content-Type": {"text/event-stream"}}, body: b.body}})
			m, merr := p4Send(codex, &p4Transport{c: p4Case{status: 200, header: http.Header{}, body: b.body}})
			m1, m1err := p4Send(codex, &p4Transport{c: p4Case{status: 200, header: http.Header{}, body: b.body, oneByte: true}})
			pd, pm, pm1 := p4Project(d, derr, true), p4Project(m, merr, true), p4Project(m1, m1err, true)
			rule := p4R3Accepts(b.body)
			notStream := merr == nil && m.aerr != nil && m.aerr.err.Error() == "the answer is not an event stream"
			same := pd == pm && pm == pm1
			if !same && !codex {
				differ = append(differ, fmt.Sprintf("%s (declared %q, missing %q)", b.name, p4Describe(d, derr), p4Describe(m, merr)))
			}
			switch {
			case rule && !same:
				t.Errorf("codex=%v %s: accepted by the rule but parsed differently\n declared %s\n missing  %s\n 1-byte   %s", codex, b.name, pd, pm, pm1)
			case !rule && (!notStream || pm != pm1):
				t.Errorf("codex=%v %s: rejected by the rule but %s / %s", codex, b.name, p4Describe(m, merr), p4Describe(m1, m1err))
			}
		}
	}
	for _, s := range differ {
		t.Logf("differs from the declared answer (rule rejects): %s", s)
	}
}

// First event and first content times of the production attempt's call
// log, with and without Content-Type, both dialects: the server sends the
// headers, a ping after 300 ms, the answer 200 ms later.
func TestReviewP4R3FirstTimesParity(t *testing.T) {
	chunks := []p4Chunk{{300 * time.Millisecond, ": ping\n\n"}, {200 * time.Millisecond, p4SSE()}}
	for _, codex := range []bool{false, true} {
		var fe, fc [2]int64
		for i, ctype := range []string{"text/event-stream", ""} {
			srv, _ := p4Server(t, ctype, chunks, false)
			e := p4Env(t, codex)
			e.c.http.Transport = newP4Loopback(t, srv)
			if _, err := e.complete(context.Background(), false); err != nil {
				t.Fatal(err)
			}
			ends := e.ends()
			if len(ends) != 1 || ends[0].FirstEventMS == nil || ends[0].FirstContentMS == nil {
				t.Fatalf("ends %+v", ends)
			}
			fe[i], fc[i] = *ends[0].FirstEventMS, *ends[0].FirstContentMS
		}
		t.Logf("codex=%v first_event_ms declared %d / missing %d; first_content_ms declared %d / missing %d", codex, fe[0], fe[1], fc[0], fc[1])
		abs := func(x int64) int64 {
			if x < 0 {
				return -x
			}
			return x
		}
		if abs(fe[0]-fe[1]) > 100 || abs(fc[0]-fc[1]) > 100 || fe[1] < 200 || fc[1] < 400 {
			t.Errorf("codex=%v: first_event %d/%d, first_content %d/%d", codex, fe[0], fe[1], fc[0], fc[1])
		}
	}
}
