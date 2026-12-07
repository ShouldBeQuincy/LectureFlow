// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

// Review findings for task p4-oai, retained in the default suite.

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// first_event_ms (R17 S7) is "the time from when reading the stream began
// (about headers_ms) to the first event"; it is meant to show the wait a
// buffering gateway or proxy causes. Without Content-Type the peek waits for
// the first byte before readResponsesStream starts its clock, so that wait
// disappears from first_event_ms (and from first_content_ms).
func TestReviewP4RedFirstEventIncludesWaitBeforeFirstByte(t *testing.T) {
	const wait = 400 * time.Millisecond
	for _, codex := range []bool{false, true} {
		var fe, rs [2]time.Duration
		for i, ctype := range []string{"text/event-stream", ""} {
			srv, _ := p4Server(t, ctype, []p4Chunk{{wait, p4SSE()}}, false)
			d, body := p4Dialect(codex)
			out, err := d.send(context.Background(), &http.Client{Transport: newP4Loopback(t, srv)}, body, responsesSendOptions{idle: 5 * time.Second})
			if err != nil || out.aerr != nil {
				t.Fatalf("codex=%v ctype=%q: %s", codex, ctype, p4Describe(out, err))
			}
			fe[i], rs[i] = out.firstEvent, out.readStart
		}
		t.Logf("codex=%v send: first_event declared %s (read start %s) | without type %s (read start %s)",
			codex, fe[0].Round(time.Millisecond), rs[0].Round(time.Millisecond), fe[1].Round(time.Millisecond), rs[1].Round(time.Millisecond))
		if fe[1] < wait-100*time.Millisecond {
			t.Errorf("codex=%v: first_event %s without Content-Type, %s with it: the %s before the first byte is not in first_event_ms", codex, fe[1], fe[0], wait)
		}
		// The production attempt's call log.
		var ms [2]int64
		for i, ctype := range []string{"text/event-stream", ""} {
			srv, _ := p4Server(t, ctype, []p4Chunk{{wait, p4SSE()}}, false)
			e := p4Env(t, codex)
			e.c.http.Transport = newP4Loopback(t, srv)
			if _, err := e.complete(context.Background(), false); err != nil {
				t.Fatal(err)
			}
			ends := e.ends()
			if len(ends) != 1 || ends[0].FirstEventMS == nil {
				t.Fatalf("ends %+v", ends)
			}
			ms[i] = *ends[0].FirstEventMS
		}
		t.Logf("codex=%v call log first_event_ms: declared %d | without type %d", codex, ms[0], ms[1])
		if ms[1] < (wait - 100*time.Millisecond).Milliseconds() {
			t.Errorf("codex=%v call log: first_event_ms %d without Content-Type, %d with it", codex, ms[1], ms[0])
		}
	}
}
