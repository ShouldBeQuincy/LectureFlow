// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.

// Package planusage keeps the last known account usage of each subscription
// provider (model.PlanUsage, "账户用量（服务端报告）"; oai-step7, task brief
// oai-brief-6 T7a) in memory: nothing of it is stored in the database.
//
// It is generic: a provider's usage is read by the Source that the provider's
// sign-in kind registers (Options.Sources, keyed by
// model.ProviderCaps.Auth — model.AuthOAuthCodex for "Codex Compatibility",
// model.AuthCLILogin for the Claude Code CLI session's provider once that
// session registers one). A kind without a source has no snapshot: callers
// show what they showed before (resources.PlanUsageOf). It imports neither
// internal/llm, a sign-in package, internal/codexusage nor internal/api.
//
// What it keeps:
//
//   - Refresh asks the provider's Source (an active query). One query runs at
//     a time per provider: concurrent callers share it, and a caller who gives
//     up does not cancel it. Without force a query that ran (succeeded or
//     failed) within MinInterval is not repeated; with force (the user's
//     "重新查询") within ForceMinInterval. A throttled failure returns its
//     recorded error. A failure keeps the previous answer, marked Stale, and
//     records its coded error (LastError). A provider that never answered has
//     no snapshot. FetchedAt is the observation time of the reported data.
//   - Note takes the passive values of an answer's headers (Passive: true).
//     Each window and balance keeps its own observation order. Bound requests
//     can finish out of order, so their start order breaks the dependency on
//     arrival order. Partial window fields combine only for the same reset time.
//     The active snapshot's FetchedAt and Stale stay. A passive value older
//     than the active snapshot is dropped. The change callback runs outside
//     the cache lock and may call Close.
//   - Get and LastError only read the memory: the resource bar's snapshot
//     every two seconds calls nothing else, and so never causes a query.
//   - Forget drops a provider's snapshot and error (sign-out, deletion, the
//     type switched off); the result of a query that was running then is
//     dropped too, and so are passive values until the provider's next
//     successful active query (an answer of the signed-out account that
//     arrives late never brings its usage back). Forget retains the last
//     login's closure channel so a reopened entry expires with that login.
//   - AdoptLogin records the confirmed Codex login. BindForLogin binds a
//     request's passive reports to its admitted login and reset epoch.
//     Closing the login expires its snapshot and receivers. For sources
//     without a login marker, Reset starts a fresh sign-in that accepts
//     passive values immediately. BindNote pins a receiver to the current
//     entry, login and epoch. Bind also reports whether that binding went stale.
//   - ClearPassive ends a passive-only source's observation in one step (the
//     Claude Code CLI checked its sign-in again): snapshot and receivers go,
//     even a receiver still waiting for its first answer, and Forget's seal
//     on a deleted or switched-off provider stays as it was.
//   - Expire marks a snapshot out of date (a reset credit was used). The next
//     Refresh requests one shared query after any older query ends, even if
//     all its waiters leave. The snapshot stays until a current answer replaces it.
//
// The service never queries by itself: when to ask (the settings page opened,
// "重新查询", every five minutes while the provider has running jobs, once
// after they end, after a reset credit was used) is the caller's. It relays
// what the source reports and computes nothing: no window, percentage,
// reset time or balance is ever filled in or derived.
//
// Nothing here logs a snapshot, a token or an account id: a failed query is
// logged with the provider's id and the error's code only.
package planusage
