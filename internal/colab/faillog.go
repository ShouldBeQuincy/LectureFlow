// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package colab

// What a failure was, for the log (v3.3.x, the lead's gap 3 of
// 2026-11-18): the production log said only "colab.unavailable", which left
// the cause open. The lines of every failure that ends a lecture's run on
// Colab, a release, or a reading of the account or of the runtime now carry
// failFields: the request's endpoint and method, its HTTP status or the
// kind of transport failure, how long it took and whether it timed out.
// Where is the line's own: step, the operation (the retried step's name,
// release, assign_check, account, credential), and on a failed lecture's
// line lecture_step, its hover-card step (doc.go).

import (
	"context"
	"errors"
	"time"
)

// failFields describes the request behind err for a log line: endpoint (a
// fixed name such as api/contents, api/kernels or tun/m/assignments, never
// a URL, a path or a query) and method when known; kind "http" with the
// status, or "net" with the transport failure's kind (timeout, dns, eof,
// dial, read, write, network), or "other" (no request failed: an answer of
// an unexpected shape, a local problem); req_ms, how long the request took,
// when known; timeout, whether it timed out. Nothing of the error's text
// (it may name a host), no token, account or content.
func failFields(err error) []any {
	var he *httpError
	var ne netError
	var pne *netError
	switch {
	case errors.As(err, &he):
		out := endpointFields(he.endpoint, he.method)
		out = append(out, "kind", "http", "status", he.status)
		if he.took > 0 {
			out = append(out, "req_ms", he.took.Milliseconds())
		}
		return append(out, "timeout", false)
	case errors.As(err, &ne):
		return netFields(ne)
	case errors.As(err, &pne) && pne != nil:
		return netFields(*pne)
	case errors.Is(err, context.DeadlineExceeded):
		return []any{"kind", "net", "net", "timeout", "timeout", true}
	}
	return []any{"kind", "other", "timeout", false}
}

// requestTook is how long a request that began at start took, for
// httpError.took and netError.took: never 0, which they read as "not
// measured". Windows' clock moves in steps, so a request that was answered
// at once can measure 0 there; it is still a measured request, and its
// line says req_ms=0.
func requestTook(start time.Time) time.Duration {
	if d := time.Since(start); d > 0 {
		return d
	}
	return time.Nanosecond
}

func netFields(ne netError) []any {
	out := endpointFields(ne.endpoint, ne.method)
	kind := ne.kind
	if kind == "" {
		kind = "network"
	}
	out = append(out, "kind", "net", "net", kind)
	if ne.took > 0 {
		out = append(out, "req_ms", ne.took.Milliseconds())
	}
	return append(out, "timeout", kind == "timeout")
}

func endpointFields(endpoint, method string) []any {
	var out []any
	if endpoint != "" {
		out = append(out, "endpoint", endpoint)
	}
	if method != "" {
		out = append(out, "method", method)
	}
	return out
}

// stepOf is lecture j's last step for a log line (its hover card's:
// wait_accelerator, upload_audio, remote_transcribe, download_result,
// verify; "" before the first).
func (b *Backend) stepOf(j *jobState) string {
	if j == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return j.ev.Step
}

// prefixed puts prefix before every key of the key-value list kv (the
// probe's failure beside the step's: probe_kind, probe_status, ...).
func prefixed(prefix string, kv []any) []any {
	out := make([]any, len(kv))
	for i, v := range kv {
		if k, ok := v.(string); ok && i%2 == 0 {
			v = prefix + k
		}
		out[i] = v
	}
	return out
}
