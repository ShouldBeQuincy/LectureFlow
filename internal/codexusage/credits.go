// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

package codexusage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

// ResetCredits are the account's rate-limit reset credits
// (codex-subscription-protocol 6.1).
type ResetCredits struct {
	// Login identifies the sign-in used for this list. Keep it with the local
	// confirmation and pass it to WithCreditLogin when consuming.
	Login <-chan struct{} `json:"-"`
	// Available: available_count as the service gives it; when it does not,
	// the number of listed credits whose status is available (the list may
	// be cut short by the service, so this is a lower bound then).
	Available int `json:"available"`
	// AvailableExact: the service gave available_count (a non-negative
	// integer), and Available is it. When false, Available is only the
	// number of available credits listed: the page shows "至少 N" ("at
	// least N") rather than a number, and nothing at all when it is 0 and
	// the list is empty — "不可用", never "0 available".
	AvailableExact bool `json:"available_exact"`
	// TotalEarned: total_earned_count; 0 when the service does not give it.
	TotalEarned int `json:"total_earned"`
	// TotalEarnedKnown: the service gave total_earned_count. When false the
	// page shows "不可用" (not 0) for it, or leaves it out.
	TotalEarnedKnown bool `json:"total_earned_known"`
	// Credits: the credits listed, the soonest to expire first, those that
	// do not expire last. May be fewer than Available.
	Credits []ResetCredit `json:"credits"`
}

// ResetCredit is one credit.
type ResetCredit struct {
	ID string `json:"id"` // what ConsumeResetCredit takes
	// Type: reset_type (known: "codex_rate_limits"); "" when not an
	// identifier.
	Type string `json:"type,omitempty"`
	// Status: "available", "redeeming", "redeemed", or "unknown" for any
	// other value.
	Status      string `json:"status"`
	Title       string `json:"title,omitempty"`       // the service's text, for display
	Description string `json:"description,omitempty"` // the service's text, for display
	// GrantedAt: granted_at; zero when absent or not RFC 3339.
	GrantedAt time.Time `json:"granted_at"`
	// ExpiresAt: expires_at; nil = it does not expire (null). A credit whose
	// expires_at is there but not a time is left out of the list.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// Credit statuses (ResetCredit.Status).
const (
	CreditAvailable = "available"
	CreditRedeeming = "redeeming"
	CreditRedeemed  = "redeemed"
	CreditUnknown   = "unknown"
)

// ConsumeResult is the answer of ConsumeResetCredit.
type ConsumeResult struct {
	// Code: ConsumeReset, ConsumeNothingToReset, ConsumeNoCredit or
	// ConsumeAlreadyRedeemed — never another value (an unknown one is an
	// Error).
	Code string `json:"code"`
	// CreditID: the credit used (credit.id); "" when not given.
	CreditID string `json:"credit_id,omitempty"`
	// WindowsReset: windows_reset, how many usage windows were reset; 0
	// when not given.
	WindowsReset int `json:"windows_reset"`
	// WindowsResetKnown: the service gave windows_reset. When false the
	// page does not say how many windows were reset (not "0"); it reads
	// the usage again either way.
	WindowsResetKnown bool `json:"windows_reset_known"`
}

// The result codes of ConsumeResetCredit.
const (
	// ConsumeReset: a credit was used and the eligible windows were reset.
	ConsumeReset = "reset"
	// ConsumeNothingToReset: no window needs a reset now. (Whether a credit
	// is used then is not known: to be confirmed in the joint test.)
	ConsumeNothingToReset = "nothing_to_reset"
	// ConsumeNoCredit: no credit is available (or the one named is not).
	ConsumeNoCredit = "no_credit"
	// ConsumeAlreadyRedeemed: the same redeem request id was used before
	// and succeeded; nothing more was used.
	ConsumeAlreadyRedeemed = "already_redeemed"
)

// maxCredits bounds the credits read from one answer.
const maxCredits = 100

// ResetCredits lists the credits (GET /wham/rate-limit-reset-credits).
func (c *Client) ResetCredits(ctx context.Context) (ResetCredits, error) {
	start := time.Now()
	r := request{op: OpResetCredits, method: http.MethodGet, url: creditsURL, limit: maxCreditsBody, timeout: creditsTimeout}
	rp, err := c.do(ctx, r)
	if err != nil {
		return ResetCredits{}, err
	}
	rc, skipped, err := parseCredits(rp.body)
	if err != nil {
		return ResetCredits{}, c.badAnswer(r, rp, err, start)
	}
	if skipped > 0 {
		c.log.Info("codexusage: reset credits that cannot be used were left out", "skipped", skipped)
	}
	rc.Login = rp.login
	return rc, nil
}

// parseCredits maps the answer of the credits list; skipped counts the
// credits left out (not an object, no usable id, an expires_at that is not
// a time).
func parseCredits(b []byte) (rc ResetCredits, skipped int, err error) {
	var top struct {
		Credits     json.RawMessage `json:"credits"`
		Available   json.RawMessage `json:"available_count"`
		TotalEarned json.RawMessage `json:"total_earned_count"`
	}
	if !object(b, &top) {
		return ResetCredits{}, 0, errors.New("the reset credits are not a JSON object")
	}
	rc.Credits = []ResetCredit{}
	var items []json.RawMessage
	if isArray(top.Credits) && json.Unmarshal(top.Credits, &items) == nil {
		for _, it := range items {
			if len(rc.Credits) == maxCredits {
				break
			}
			cr, ok := parseCredit(it)
			if !ok {
				skipped++
				continue
			}
			rc.Credits = append(rc.Credits, cr)
		}
	}
	sortCredits(rc.Credits)
	if n, ok := wholeNumber(top.Available); ok && n <= maxCountValue {
		rc.Available, rc.AvailableExact = int(n), true
	} else {
		for _, cr := range rc.Credits {
			if cr.Status == CreditAvailable {
				rc.Available++
			}
		}
	}
	if n, ok := wholeNumber(top.TotalEarned); ok && n <= maxCountValue {
		rc.TotalEarned, rc.TotalEarnedKnown = int(n), true
	}
	return rc, skipped, nil
}

// maxCountValue bounds a count the service gives.
const maxCountValue = 1 << 30

func parseCredit(raw json.RawMessage) (ResetCredit, bool) {
	var e struct {
		ID          json.RawMessage `json:"id"`
		Type        json.RawMessage `json:"reset_type"`
		Status      json.RawMessage `json:"status"`
		Title       json.RawMessage `json:"title"`
		Description json.RawMessage `json:"description"`
		GrantedAt   json.RawMessage `json:"granted_at"`
		ExpiresAt   json.RawMessage `json:"expires_at"`
	}
	if !object(raw, &e) {
		return ResetCredit{}, false
	}
	id := rawString(e.ID)
	if !validID(id) {
		return ResetCredit{}, false
	}
	cr := ResetCredit{ID: id, Type: lowerIdent(rawString(e.Type), 64), Status: CreditUnknown,
		Title: cleanText(rawString(e.Title), 200), Description: cleanText(rawString(e.Description), 500)}
	switch s := rawString(e.Status); s {
	case CreditAvailable, CreditRedeeming, CreditRedeemed:
		cr.Status = s
	}
	if t, ok := rfc3339(e.GrantedAt); ok {
		cr.GrantedAt = t
	}
	exp := bytes.TrimSpace(e.ExpiresAt)
	if len(exp) > 0 && string(exp) != "null" {
		t, ok := rfc3339(exp)
		if !ok {
			return ResetCredit{}, false // an expiry we cannot read is not "does not expire"
		}
		cr.ExpiresAt = &t
	}
	return cr, true
}

// rfc3339 reads an RFC 3339 time string.
func rfc3339(raw json.RawMessage) (time.Time, bool) {
	s := rawString(raw)
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// validID: an id the service gives and takes back (a credit id, a redeem
// request id): 1..128 bytes of ASCII letters, digits, ".", "_", ":", "-".
func validID(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == ':' || c == '-') {
			return false
		}
	}
	return true
}

// ConsumeResetCredit uses one reset credit (POST
// /wham/rate-limit-reset-credits/consume, {"redeem_request_id",
// "credit_id"?}; codex-subscription-protocol 6.2). It is the only request
// of this package that spends anything of the user's, and nothing in
// LectureFlow calls it but the user's own confirmation on the page.
//
// redeemRequestID is the idempotency key of one logical reset attempt: the
// caller makes it (a UUID) when the user opens the confirmation and reuses
// it for every retry of that attempt — the service is then expected to
// answer already_redeemed instead of using a second credit (its documented
// behaviour; not something LectureFlow can guarantee). creditID names the
// credit to use ("" = the service picks one; leave it out when only the
// count is known). Both are sent as given; an empty or malformed
// redeemRequestID or a malformed creditID is KindInvalid, and nothing is
// sent.
//
// It never sends the request again by itself, except once after a refused
// token (HTTP 401, which the service answers before it uses anything), with
// the same key. A failure after the request may have reached the service
// (the network, a timeout, HTTP 5xx, a redirect, any 2xx — 202 and 204
// included — without a result code it knows) has MaybeSent
// set: whether to retry, with the same key, is the caller's — the user's —
// decision.
func (c *Client) ConsumeResetCredit(ctx context.Context, redeemRequestID, creditID string) (ConsumeResult, error) {
	if !validID(redeemRequestID) || creditID != "" && !validID(creditID) {
		return ConsumeResult{}, &Error{Op: OpConsume, Kind: KindInvalid, err: errors.New("the redeem request id or the credit id is not an id")}
	}
	body := struct {
		RedeemRequestID string `json:"redeem_request_id"`
		CreditID        string `json:"credit_id,omitempty"`
	}{redeemRequestID, creditID}
	rb, err := json.Marshal(body)
	if err != nil {
		return ConsumeResult{}, &Error{Op: OpConsume, Kind: KindInvalid, err: err}
	}
	start := time.Now()
	r := request{op: OpConsume, method: http.MethodPost, url: consumeURL, body: rb, limit: maxConsumeBody,
		timeout: consumeTimeout, consume: true}
	rp, err := c.do(ctx, r)
	if err != nil {
		return ConsumeResult{}, err
	}
	res, err := parseConsume(rp.body)
	if err != nil {
		// A 2xx without a result code we know (a 202 or 204 included): the
		// request reached the service and may have been acted on.
		return ConsumeResult{}, c.badAnswer(r, rp, err, start)
	}
	return res, nil
}

// parseConsume maps the answer of a consume request.
func parseConsume(b []byte) (ConsumeResult, error) {
	var top struct {
		Code    json.RawMessage `json:"code"`
		Credit  json.RawMessage `json:"credit"`
		Windows json.RawMessage `json:"windows_reset"`
	}
	if !object(b, &top) {
		return ConsumeResult{}, errors.New("the answer is not a JSON object")
	}
	res := ConsumeResult{Code: rawString(top.Code)}
	switch res.Code {
	case ConsumeReset, ConsumeNothingToReset, ConsumeNoCredit, ConsumeAlreadyRedeemed:
	default:
		return ConsumeResult{}, errors.New("an unknown result code")
	}
	var cr struct {
		ID json.RawMessage `json:"id"`
	}
	if object(top.Credit, &cr) {
		if id := rawString(cr.ID); validID(id) {
			res.CreditID = id
		}
	}
	if n, ok := wholeNumber(top.Windows); ok && n <= maxCountValue {
		res.WindowsReset, res.WindowsResetKnown = int(n), true
	}
	return res, nil
}
