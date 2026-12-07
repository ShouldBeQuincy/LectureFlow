// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Package codexusage is the account side of "Codex Compatibility
// (Experimental)" (model.ProviderCodexCompat): the account usage the service
// reports and the rate-limit reset credits. It talks to
// https://chatgpt.com/backend-api only, with three requests:
//
//	Usage               GET  /wham/usage
//	ResetCredits        GET  /wham/rate-limit-reset-credits
//	ConsumeResetCredit  POST /wham/rate-limit-reset-credits/consume
//
// and reads the usage limits of an answer's x-codex-* headers (FromHeaders,
// for internal/llm). It imports neither internal/llm nor a sign-in package:
// the caller adapts the sign-in manager to Auth.
//
// The rules of the track (task brief oai-brief-4, user 2026-11-23):
//
//   - only the user's own sign-in: Authorization: Bearer <access token>,
//     the chatgpt-account-id header of the same sign-in, and LectureFlow's
//     own User-Agent (UserAgent) — no other client's name or version, no
//     x-openai-codex-luna-reserve, no attestation, no cookie (no jar), no
//     redirect followed;
//   - the account id is sensitive: it goes into its header and nowhere else
//     (not into an error, a log line or a test's data);
//   - values are relayed as the service gives them; a field that is absent
//     or null stays empty, never 0 (Usage, FromHeaders); no reset time is
//     ever computed;
//   - ConsumeResetCredit spends a credit of the user's: it is only ever
//     called because the user confirmed it on the page, never by any
//     automatic path, and it is never sent again by itself after a failure
//     (the caller retries with the same redeem request id, if the user
//     asks);
//   - an answer of the service's bot protection is an error of its own
//     (KindBlocked); nothing tries to get around it.
//
// Errors are *Error (Kind, HTTP status, cleaned code; Info for the API).
// Their text never holds a token, an account id or an answer's body.
// UPSTREAM.md lists what this is built on and what is still an assumption.
package codexusage
