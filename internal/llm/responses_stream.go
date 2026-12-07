// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"lectureflow/internal/model"
)

// The stream of a Responses endpoint (text/event-stream; responses.go has
// the dialects). Each event's data is a JSON object whose "type" names it
// (the "event:" line names it too; the data's type wins, and a type that is
// not a string counts as absent, as in stream.go):
//
//   - response.created / response.in_progress: the answer began (the first
//     of them calls streamHooks.start, as message_start does);
//   - response.output_text.delta: "delta" is the next piece of the answer;
//     the deltas, concatenated, are Result.Text;
//   - response.output_text.done: "text" is a whole output text; when no
//     delta came, these texts, concatenated, are Result.Text; when both came
//     they must agree, or the answer is a bad response;
//   - response.refusal.delta / response.refusal.done: the model declined —
//     failRefusal at response.completed. (These names come from the
//     Responses API in general; the Sign in with ChatGPT documentation does
//     not list them: an assumption, to be confirmed in the joint test.)
//   - response.reasoning_text.delta / response.reasoning_summary_text.delta:
//     reasoning (counted, the phase reported; never part of the answer);
//   - response.completed: the only successful end, when its response.status
//     is absent or "completed" (any other status is a bad response) and the
//     answer has text (an empty answer is a bad response, never an empty
//     success); its response.usage is the usage (mapResponsesUsage);
//   - response.incomplete: the answer was cut short — failTruncated (the
//     truncation category of http.go) with the text and usage so far, or
//     failRefusal when incomplete_details.reason is content_filter;
//   - response.failed: response.error's code classifies it (responses.go),
//     response.usage is carried;
//   - error: an error event; its code (at the top or in "error") classifies
//     it;
//   - any other event (output_item.*, content_part.*, response.metadata, a
//     new one): ignored. A "data: [DONE]" is ignored.
//
// A stream that ends without one of the four ending events is a failure
// (failEnvelope, retried like stream.go's stream without message_stop).
//
// The constraints of stream.go's Anthropic parser, each kept here:
//
//   - SEC4 L2: one line, and the data of one event, at most maxStreamLine
//     bytes (readLine); longer fails the attempt for good. Event names are
//     cut at maxEventName when read and pass cleanEventName before any
//     message.
//   - SEC4 L3: the whole stream at most maxResponseBytes (one byte more is
//     read to tell a stream that is too long from one that ends at the cap);
//     longer fails for good.
//   - SEC4 M2: unknown events, unknown fields and fields of events this
//     parser does not read are ignored.
//   - SEC5 N2: a field the answer is read from — an output delta, the text
//     of output_text.done, the response object of an ending event,
//     response.completed's status, incomplete_details and its reason — of
//     another type than the API's fails the stream instead of losing content
//     silently; the other fields are read leniently.
//   - SEC4 M3: nothing of an event's data reaches an error, the call log or
//     a log line: an unreadable event is described by its cleaned name, its
//     size and the kind of decoding error; a failure by its class and cleaned
//     identifiers (code, param, reason) — not even the server's message.
//   - SEC4 M1: a failed attempt that reported usage (response.failed with
//     response.usage, or an ending event whose usage was read before another
//     of its fields failed it) carries it (streamOutcome.failWith); truncated and
//     declined answers carry their text and usage as failTruncated and
//     failRefusal always do.
//   - SEC4 L4: a failed stream is not an empty answer (respMeta.parsed).
//   - SEC4 L9: an ending event ends the read, so a connection that breaks
//     after response.incomplete still gives the truncation, not a transport
//     retry.
//   - SEC4 L6: identifiers from the server (id, status, reason, code) are
//     cleaned before they are kept.
//   - SEC4 L1: response.failed and error events map to the HTTP status the
//     same failure has without a stream (streamFailure), with inStream set.
//   - SEC4 L7 and the call log timings: streamHooks.alive, phase, start and
//     the first_token / first_text / last_event times work as in stream.go.
//   - Idle timeout (send): from the moment the request is sent, the response
//     headers, every prefix-inspection byte, and every event — comment lines
//     included — restart it; when it
//     runs out the request is cancelled and the attempt fails with errIdle.
//     The threshold is the caller's (HTTPClient.idleTimeout raises a set one
//     to MinIdleTimeout; SEC4 L10).
//   - Cancellation: the request runs on the caller's context, so a cancel
//     ends the wait for headers and the read of the stream at once. A stream
//     that stops without an ending event after the request's context ended is
//     that cancel (or idle timeout), whatever the transport's read returned.
//   - SEC4 L5 (drain the rest of a finished stream for the connection's
//     reuse) stays with HTTPClient.attempt when the lead wires the parser in
//     there; send closes the body.

// responsesKnownEvents are the event types the parser reads (an unknown
// event whose data is not JSON is skipped; a known one fails).
var responsesKnownEvents = map[string]bool{
	"response.created": true, "response.in_progress": true, "response.output_text.delta": true,
	"response.output_text.done": true, "response.refusal.delta": true, "response.refusal.done": true,
	"response.reasoning_text.delta": true, "response.reasoning_summary_text.delta": true,
	"response.completed": true, "response.incomplete": true, "response.failed": true, "error": true,
}

// The ending events.
const (
	respEvCompleted  = "response.completed"
	respEvIncomplete = "response.incomplete"
	respEvFailed     = "response.failed"
	respEvError      = "error"
)

// incompleteContentFilter: the incomplete_details.reason of an answer the
// content filter stopped. refusalCategory: the category of an answer that
// was a refusal (response.refusal.* events).
const (
	incompleteContentFilter = "content_filter"
	refusalCategory         = "refusal"
)

// responsesOutcome is what a streamed answer of a Responses endpoint gave:
// streamOutcome as readAnthropicStream fills it (res, aerr, meta, bytes,
// timings, usage / hasUsage), and what Result cannot hold.
type responsesOutcome struct {
	streamOutcome
	// usageInfo: the reasoning tokens, and missing — the answer began
	// (response.created or an ending event arrived) but no readable usage
	// came: its tokens are unknown, not zero. An HTTP error answer is not
	// missing usage (nothing was generated).
	usageInfo responsesUsageInfo
	// fail: the failure's class and identifiers; class respClassNone when the
	// answer succeeded (aerr nil).
	fail responsesFailure
	// end: the ending event that ended the stream (response.completed,
	// response.incomplete, response.failed); "" = none came.
	end string
}

// responsesStream accumulates the events of one streamed answer.
type responsesStream struct {
	d   *responsesDialect
	out *responsesOutcome
	h   streamHooks

	started  bool   // response.created or an ending event arrived
	end      string // the ending event that ended the stream; "" = none yet
	id       string
	status   string
	tier     string
	reason   string          // response.incomplete: incomplete_details.reason, cleaned
	text     strings.Builder // the output_text deltas
	deltas   bool            // an output_text delta came
	done     strings.Builder // the texts of output_text.done
	doneSeen bool
	refusal  bool // a refusal event came
	thinkN   int
	seen     bool // an ending event's usage was read (usage, info)
	usage    Result
	info     responsesUsageInfo
	fail     *attemptErr
	failure  responsesFailure
}

// readResponsesStream reads a text/event-stream answer of d's endpoint. err
// is a read error (the transport failed: network, idle, cancel); out holds
// what arrived until then. A stream that is malformed, too long or ends
// without an ending event is out.aerr. h.since may be nil (no timings).
func readResponsesStream(body io.Reader, d *responsesDialect, h streamHooks) (out responsesOutcome, err error) {
	if h.since == nil {
		h.since = func() time.Duration { return 0 }
	}
	cr := &countingReader{r: io.LimitReader(body, maxResponseBytes+1)}
	var r io.Reader = cr
	if h.keep != nil {
		r = io.TeeReader(cr, h.keep)
	}
	st := &responsesStream{d: d, out: &out, h: h}
	out.firstToken, out.firstText, out.lastEvent = -1, -1, -1
	out.lastContent, out.maxGap, out.maxContentGap = -1, -1, -1
	out.readStart, out.firstEvent, out.firstContent = h.since(), -1, -1
	if h.readStartSet {
		out.readStart = h.readStart
	}
	defer func() { out.bytes = cr.n }()

	tooLong := func(what string, n int) (responsesOutcome, error) {
		st.fail = &attemptErr{kind: failEnvelope, permanent: true, err: fmt.Errorf("%s is longer than %d bytes", what, n)}
		st.failure = responsesFailure{class: respClassBadResponse}
		st.finish()
		return out, nil
	}
	br := bufio.NewReaderSize(r, 64<<10)
	var name string
	var data []byte
	hasData := false
	firstLine := true
	for {
		line, rerr := readLine(br, maxStreamLine)
		if rerr == errLineTooLong {
			return tooLong("a line of the stream", maxStreamLine)
		}
		if rerr == nil {
			line = bytes.TrimRight(line, "\r\n")
			if firstLine {
				line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf"))
				firstLine = false
			}
			switch {
			case len(line) == 0:
				if hasData || name != "" {
					if st.event(name, data) {
						st.finish()
						return out, nil
					}
				}
				name, data, hasData = "", data[:0], false
			case line[0] == ':': // a comment: the server is alive
				st.activity()
			default:
				field, value, _ := bytes.Cut(line, []byte(":"))
				value = bytes.TrimPrefix(value, []byte(" "))
				switch string(field) {
				case "event":
					name = string(value[:min(len(value), maxEventName+1)])
				case "data":
					if len(data)+len(value)+1 > maxStreamLine {
						return tooLong("the data of a stream event", maxStreamLine)
					}
					if hasData {
						data = append(data, '\n')
					}
					data = append(data, value...)
					hasData = true
				}
			}
			continue
		}
		if rerr == io.EOF { // an unterminated last event is dropped (SSE)
			if cr.n > maxResponseBytes {
				return tooLong("the stream", maxResponseBytes)
			}
			st.finish()
			return out, nil
		}
		st.finish()
		return out, rerr
	}
}

// responsesEventBody accepts a missing Content-Type on a 200 answer when its
// bounded prefix looks like SSE. Bytes inspected here are
// replayed unchanged so the parser's size limit and accounting include them.
func responsesEventBody(resp *http.Response, touch func()) (io.Reader, bool, error) {
	if resp.StatusCode != http.StatusOK {
		return resp.Body, false, nil
	}
	if isEventStream(resp.Header) {
		return resp.Body, true, nil
	}
	if resp.Header.Get("Content-Type") != "" {
		return resp.Body, false, nil
	}
	const maxPrefix = 256
	prefix := make([]byte, 0, maxPrefix)
	read := func() (byte, error) {
		if len(prefix) == maxPrefix {
			return 0, io.EOF
		}
		var one [1]byte
		_, err := io.ReadFull(resp.Body, one[:])
		if err == nil {
			prefix = append(prefix, one[0])
			if touch != nil {
				touch()
			}
		}
		return one[0], err
	}
	peek := func() (bool, error) {
		for {
			b, err := read()
			if err != nil {
				return false, err
			}
			if len(prefix) == 1 && b == 0xef {
				for _, want := range []byte{0xbb, 0xbf} {
					got, err := read()
					if err != nil {
						return false, err
					}
					if got != want {
						return false, nil
					}
				}
				continue
			}
			if b == '\r' || b == '\n' {
				continue
			}
			if b == ':' {
				return true, nil
			}
			var suffix string
			switch b {
			case 'e':
				suffix = "vent:"
			case 'd':
				suffix = "ata:"
			case 'i':
				suffix = "d:"
			case 'r':
				suffix = "etry:"
			default:
				return false, nil
			}
			for i := 0; i < len(suffix); i++ {
				got, err := read()
				if err != nil {
					return false, err
				}
				if got != suffix[i] {
					return false, nil
				}
			}
			return true, nil
		}
	}
	ok, err := peek()
	if err == io.EOF {
		err = nil
	}
	return io.MultiReader(bytes.NewReader(prefix), resp.Body), ok, err
}

func (s *responsesStream) activity() {
	now := s.h.since()
	if s.out.lastEvent >= 0 {
		s.out.maxGap = max(s.out.maxGap, now-s.out.lastEvent)
	} else {
		s.out.firstEvent = now - s.out.readStart
	}
	s.out.lastEvent = now
	if s.h.touch != nil {
		s.h.touch()
	}
	if s.h.alive != nil {
		s.h.alive()
	}
}

// content notes that the event activity() just saw carries data.
func (s *responsesStream) content() {
	now := s.out.lastEvent
	if s.out.lastContent >= 0 {
		s.out.maxContentGap = max(s.out.maxContentGap, now-s.out.lastContent)
	} else {
		s.out.firstContent = now - s.out.readStart
	}
	s.out.lastContent = now
}

// unreadable fails the stream for an event that cannot be read: its cleaned
// name, its size and the kind of error, nothing of its data (SEC4 M3).
func (s *responsesStream) unreadable(name string, size int, kind string) bool {
	ev := cleanEventName(name)
	s.fail = &attemptErr{kind: failEnvelope, body: fmt.Sprintf("event %s, %d bytes of data, %s", ev, size, kind),
		err: fmt.Errorf("unreadable stream event %s (%s)", ev, kind)}
	s.failure = responsesFailure{class: respClassBadResponse}
	return true
}

// wrongType fails the stream for a field the answer is read from that has
// another type than the API's (SEC5 N2); field is this parser's name of it.
func (s *responsesStream) wrongType(name string, data []byte, field string) bool {
	return s.unreadable(name, len(data), "unexpected type of "+field)
}

// writing records the first text of the answer (first_text, first_token,
// the writing phase).
func (s *responsesStream) writing(text string) {
	if text == "" || s.out.firstText >= 0 {
		return
	}
	s.out.firstText = s.h.since()
	s.firstToken()
	if s.h.phase != nil {
		s.h.phase(model.LLMPhaseWriting)
	}
}

func (s *responsesStream) firstToken() bool {
	if s.out.firstToken >= 0 {
		return false
	}
	s.out.firstToken = s.h.since()
	return true
}

// cleanID keeps a response id or status that is a short lower-case
// identifier (SEC4 L6), else "".
func cleanID(s string) string {
	if lowerIdent(s, 128, "_.-") {
		return s
	}
	return ""
}

// event handles one SSE event; true ends the stream (an ending event, an
// unreadable one).
func (s *responsesStream) event(name string, data []byte) bool {
	s.activity()
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "[DONE]" {
		return false
	}
	s.content()
	var head struct {
		Type json.RawMessage `json:"type"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		if name != "" && !responsesKnownEvents[name] {
			return false // an unknown event whose data is not a JSON object
		}
		return s.unreadable(name, len(data), decodeErrorKind(err))
	}
	typ := rawString(head.Type) // not a string: absent, the name stands (stream.go)
	if typ == "" {
		typ = name
	}
	switch typ {
	case "response.created", "response.in_progress":
		if !s.started && s.h.start != nil {
			s.h.start() // the answer began: the prompt was read (WithFirstEventHook)
		}
		s.started = true
		var ev struct {
			Response json.RawMessage `json:"response"`
		}
		var r struct {
			ID   json.RawMessage `json:"id"`
			Tier json.RawMessage `json:"service_tier"`
		}
		if json.Unmarshal(data, &ev) == nil && object(ev.Response, &r) {
			if s.id == "" {
				s.id = cleanID(rawString(r.ID))
			}
			if tier, ok := stringField(r.Tier); ok && tier != "" {
				s.tier = cleanID(tier)
			}
		}
	case "response.output_text.delta":
		var ev struct {
			Delta json.RawMessage `json:"delta"`
		}
		if json.Unmarshal(data, &ev) != nil {
			return s.unreadable(typ, len(data), "unreadable")
		}
		text, ok := stringField(ev.Delta)
		if !ok {
			return s.wrongType(typ, data, "delta")
		}
		s.text.WriteString(text)
		s.deltas = true
		s.writing(text)
	case "response.output_text.done":
		var ev struct {
			Text json.RawMessage `json:"text"`
		}
		if json.Unmarshal(data, &ev) != nil {
			return s.unreadable(typ, len(data), "unreadable")
		}
		text, ok := stringField(ev.Text)
		if !ok {
			return s.wrongType(typ, data, "text")
		}
		s.done.WriteString(text)
		s.doneSeen = true
		s.writing(text)
	case "response.refusal.delta", "response.refusal.done":
		// The refusal's text is not kept: only that the model declined.
		s.refusal = true
	case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
		var ev struct {
			Delta json.RawMessage `json:"delta"`
		}
		_ = json.Unmarshal(data, &ev)
		s.thinkN += utf8.RuneCountInString(rawString(ev.Delta))
		if s.firstToken() && s.h.phase != nil {
			s.h.phase(model.LLMPhaseThinking)
		}
	case respEvCompleted, respEvIncomplete, respEvFailed:
		return s.ending(typ, data)
	case respEvError:
		f := s.d.failure(0, readResponsesError(data))
		s.failure, s.fail = f, streamFailure(f)
		s.out.errorType = f.code
		return true
	}
	// other events: activity only (SEC4 M2)
	return false
}

// ending handles response.completed, response.incomplete and
// response.failed: the response object is required (SEC5 N2); its usage is
// read first, so a failure below still carries it (SEC4 M1).
func (s *responsesStream) ending(typ string, data []byte) bool {
	var ev struct {
		Response json.RawMessage `json:"response"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return s.unreadable(typ, len(data), "unreadable")
	}
	var r struct {
		ID         json.RawMessage `json:"id"`
		Status     json.RawMessage `json:"status"`
		Tier       json.RawMessage `json:"service_tier"`
		Usage      json.RawMessage `json:"usage"`
		Incomplete json.RawMessage `json:"incomplete_details"`
	}
	decoded, ok := objectField(ev.Response, &r)
	if !ok {
		return s.wrongType(typ, data, "response")
	}
	if !decoded {
		return s.unreadable(typ, len(data), "no response")
	}
	s.started = true
	if id := cleanID(rawString(r.ID)); id != "" {
		s.id = id
	}
	status, statusOK := stringField(r.Status)
	s.status = cleanID(status)
	if tier, ok := stringField(r.Tier); ok && tier != "" {
		s.tier = cleanID(tier)
	}
	s.seen = true
	s.usage, s.info = mapResponsesUsage(r.Usage)
	switch typ {
	case respEvCompleted:
		if !statusOK {
			return s.wrongType(typ, data, "response.status")
		}
		s.end = typ
		if status != "" && status != "completed" {
			// "completed" with another status: not the answer's success.
			s.fail = &attemptErr{kind: failEnvelope, err: fmt.Errorf("response.completed with the status %s", cleanCode(status))}
			s.failure = responsesFailure{class: respClassBadResponse}
		}
	case respEvIncomplete:
		var det struct {
			Reason json.RawMessage `json:"reason"`
		}
		decoded, ok := objectField(r.Incomplete, &det)
		if !ok {
			return s.wrongType(typ, data, "response.incomplete_details")
		}
		if decoded {
			reason, ok := stringField(det.Reason)
			if !ok {
				return s.wrongType(typ, data, "response.incomplete_details.reason")
			}
			s.reason = cleanCode(reason)
		}
		s.end = typ
	case respEvFailed:
		f := s.d.failure(0, readResponsesError(ev.Response))
		s.failure, s.fail = f, streamFailure(f)
		s.out.errorType = f.code
		s.end = typ
	}
	return true
}

// finish sets the outcome from what arrived.
func (s *responsesStream) finish() {
	o := s.out
	o.started, o.end = s.started, s.end
	// The text: the deltas; the output_text.done texts when no delta came;
	// both must agree when both came.
	text, differ := s.text.String(), false
	if s.doneSeen {
		if !s.deltas {
			text = s.done.String()
		} else {
			differ = s.done.String() != text
		}
	}
	o.meta = respMeta{id: s.id, stopReason: s.status, serviceTier: s.tier, textChars: utf8.RuneCountInString(text), thinkingChars: s.thinkN}
	if s.reason != "" {
		o.meta.stopCategory = s.reason
	}
	if s.seen && !s.info.missing {
		o.usage, o.hasUsage = s.usage, true
		o.meta.usage = s.info.logUsage(s.usage)
		o.meta.reasoningTokens = s.info.reasoningTokens
		o.usageInfo = s.info
	}
	o.usageInfo.missing = s.started && !o.hasUsage
	res := o.usage
	res.Text = text
	switch {
	case s.fail != nil:
		o.aerr, o.fail = s.fail, s.failure
	case s.end == "":
		o.aerr = &attemptErr{kind: failEnvelope, err: errors.New("the stream ended before response.completed")}
		o.fail = responsesFailure{class: respClassBadResponse}
	case s.end == respEvIncomplete && s.reason == incompleteContentFilter:
		o.aerr = &attemptErr{kind: failRefusal, res: res, err: errors.New("response.incomplete: content_filter"), category: s.reason}
		o.fail = responsesFailure{class: respClassRefusal, reason: s.reason}
	case s.end == respEvIncomplete:
		o.aerr = &attemptErr{kind: failTruncated, res: res, err: fmt.Errorf("response.incomplete (%s)", orNone(s.reason))}
		o.fail = responsesFailure{class: respClassTruncated, reason: s.reason}
	case s.refusal:
		o.aerr = &attemptErr{kind: failRefusal, res: res, err: errors.New("the model declined (refusal)"), category: refusalCategory}
		o.fail = responsesFailure{class: respClassRefusal}
	case differ:
		o.aerr = &attemptErr{kind: failEnvelope, err: errors.New("the output_text deltas and output_text.done differ")}
		o.fail = responsesFailure{class: respClassBadResponse}
	case text == "":
		o.aerr = &attemptErr{kind: failEnvelope, err: errors.New("response.completed without any output text")}
		o.fail = responsesFailure{class: respClassBadResponse}
	default:
		o.res = res
	}
	if o.aerr != nil {
		o.aerr = o.failWith(o.aerr)
	}
	o.meta.parsed = o.aerr == nil || o.aerr.kind == failTruncated || o.aerr.kind == failRefusal
}

func orNone(s string) string {
	if s == "" {
		return "no reason given"
	}
	return s
}

// ---------- sending ----------

// responsesSendOptions are the caller's settings of one send.
type responsesSendOptions struct {
	// idle: the idle timeout (0 = none); see the file's comment.
	idle time.Duration
	// hooks: alive, phase, start and keep are passed on to the parser;
	// since and touch are send's own.
	hooks streamHooks
}

// send posts body (buildBody's) to d's endpoint with hc and reads the
// answer: a 200 event stream through readResponsesStream, any other status
// through httpFailure (out.aerr and out.fail). err is a failure of the
// request itself: the caller's header function, the transport, the idle
// timeout (errors.Is(err, errIdle)) or the caller's context (its error).
// What a stream gave before such a failure is in out (its usage included).
//
// This is the stand-alone path (tests, a caller without the API pool); in
// HTTPClient the lead may call readResponsesStream from attempt instead, to
// keep the pool, the call log, the debug log and the drain.
func (d *responsesDialect) send(ctx context.Context, hc *http.Client, body []byte, opt responsesSendOptions) (responsesOutcome, error) {
	var out responsesOutcome
	hdr, err := d.requestHeaders(ctx, true)
	if err != nil {
		return out, err
	}
	rctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, d.url, bytes.NewReader(body))
	if err != nil {
		return out, fmt.Errorf("responses: %w", err)
	}
	req.Header = hdr
	start := time.Now()
	h := opt.hooks
	h.since = func() time.Duration { return time.Since(start) }
	h.touch = nil
	if opt.idle > 0 {
		t := time.AfterFunc(opt.idle, func() { cancel(errIdle) })
		defer t.Stop()
		h.touch = func() { t.Reset(opt.idle) }
	}
	failed := func(err error) error {
		if errors.Is(context.Cause(rctx), errIdle) {
			return fmt.Errorf("responses: %w (%s)", errIdle, opt.idle)
		}
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return err
	}
	resp, err := d.do(hc, req)
	if err != nil {
		return out, failed(err)
	}
	defer resp.Body.Close()
	if h.touch != nil {
		h.touch()
	}
	if d.challenged(resp.Header) && !(resp.StatusCode == http.StatusOK && isEventStream(resp.Header)) {
		// The bot protection answered; do not inspect or parse its body.
		out.aerr, out.fail = blockedFailure(resp.StatusCode)
		return out, nil
	}
	if resp.StatusCode != http.StatusOK {
		b, rerr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		if rerr == nil && rctx.Err() != nil {
			rerr = rctx.Err() // a body cut by the cancel is not the server's error
		}
		if rerr != nil {
			return out, failed(rerr)
		}
		out.aerr, out.fail = d.httpFailure(resp.StatusCode, resp.Header, b)
		d.observeEndpoint(resp.StatusCode, resp.Header, out.fail.class, false)
		return out, nil
	}
	h.readStart, h.readStartSet = h.since(), true
	streamBody, streamOK, err := responsesEventBody(resp, h.touch)
	if err != nil {
		return out, failed(err)
	}
	if !streamOK {
		if rctx.Err() != nil {
			return out, failed(rctx.Err())
		}
		out.aerr = &attemptErr{kind: failEnvelope, err: errors.New("the answer is not an event stream")}
		out.fail = responsesFailure{class: respClassBadResponse, status: resp.StatusCode}
		return out, nil
	}
	d.observeEndpoint(resp.StatusCode, resp.Header, respClassNone, true)
	out, err = readResponsesStream(streamBody, d, h)
	if err == nil && out.end == "" && out.fail.class == respClassBadResponse && rctx.Err() != nil {
		// The stream stopped without an ending event after the request was
		// cancelled (or timed out idle): that, not a malformed answer, even
		// when the transport's read ended cleanly.
		err = rctx.Err()
	}
	if err != nil {
		return out, failed(err)
	}
	return out, nil
}
