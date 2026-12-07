# Upstream reference

This package is written from scratch from a protocol description of the
open-source Codex CLI's ChatGPT sign-in. No Codex code was copied or
translated: the author read only the description (URLs, parameter and field
names, constants, the order of steps and the error classification), not the
Rust sources; the description's author read the sources at the commit
below. The generic OAuth parts live in `internal/oauthkit` (RFC-based).

## What it follows

- Upstream: `openai/codex`, commit `06d76ee7` (2026-11-23), Apache-2.0.
- Read through the project's protocol notes (`.claude/research/codex-subscription-protocol.md`,
  sections 0, 1, 8, 9, 10), which cite these upstream files (paths relative to `codex-rs/`):

| Upstream file | Used for |
|---|---|
| `login/src/server.rs` | issuer, authorize / token endpoints, ports 1455 / 1457 and why they are fixed, redirect URI, authorization parameters and their order, callback handling (`access_denied` + `missing_codex_entitlement`), code exchange (form, no answer timeout, never resent), port fallback |
| `login/src/oauth/pkce.rs` | PKCE: 64-byte verifier, S256 challenge |
| `login/src/oauth/authorization.rs` | 32-byte state, query encoding |
| `login/src/oauth/client.rs` | refresh as a JSON body with alphabetically ordered keys, `refresh_reason` values |
| `login/src/oauth/error.rs` | error code from `error`, `error.code` or top-level `code` |
| `login/src/auth/manager.rs` | client id, refresh request and 45 s timeout, the 5-minute refresh window from the access token's `exp`, the refresh failure classes, serialised refreshes and re-reading the store after a rejection |
| `login/src/auth/revoke.rs` | revocation endpoint, JSON body, 10 s timeout, failures only logged |
| `login/src/auth/storage.rs`, `token_data.rs` | what the CLI stores; which ID token claims it reads |
| `login/src/success_page.rs`, `callback_params.rs` | the CLI's local success redirect and state suffix (both deliberately not reproduced; see below) |

## Facts from the source (as described)

1. Issuer `https://auth.openai.com`; authorize `/oauth/authorize`; token
   `/oauth/token`; revoke `/oauth/revoke`.
2. Public client id `app_EMoamEEZ73f0CkXaXp7hrann`. Redirect URI
   `http://127.0.0.1:{port}/auth/callback` with port 1455, falling back to
   1457; both are on the server's redirect allow-list for that client, so no
   other port can work.
3. Authorization parameters, in this order: `response_type=code`,
   `client_id`, `redirect_uri`, `code_challenge`, `code_challenge_method=S256`,
   `state`, `scope=openid profile email offline_access api.connectors.read
   api.connectors.invoke`, `id_token_add_organizations=true`,
   `codex_cli_simplified_flow=true`, `originator`; form-encoded (space as `+`).
   This package sends `originator=lectureflow` and no workspace parameters.
4. PKCE verifier: 64 random bytes, base64url without padding (86 characters);
   challenge `base64url(SHA-256(verifier))`. State: 32 random bytes.
5. Code exchange: form `grant_type=authorization_code`, `client_id`, `code`,
   `redirect_uri`, `code_verifier`; the answer's `id_token`, `access_token`,
   `refresh_token`. No answer timeout upstream, and the code is never sent
   twice.
6. Refresh: JSON `{"client_id","grant_type":"refresh_token","refresh_reason",
   "refresh_token"}` (keys in alphabetical order), with the client's
   originator and User-Agent headers, 45 s timeout. `refresh_reason` is one of
   `proactive_expiry | scheduled | unauthorized_recovery | forced` (diagnostic
   only). All answer fields are optional; refresh tokens rotate and the new
   one must be stored before it is used.
7. Refresh failures: `refresh_token_expired`, `refresh_token_reused`,
   `refresh_token_invalidated` (any case), HTTP 401, and 400 with
   `invalid_grant` are permanent (sign in again); everything else is
   temporary. Upstream serialises refreshes and re-reads its store after a
   rejection before giving up.
8. Proactive refresh when the access token's `exp` is within 5 minutes.
9. Revocation: JSON `{"token": <refresh token>, "token_type_hint":
   "refresh_token", "client_id": …}`, 10 s; failures are only logged and the
   local credential is removed anyway.
10. ID token: only the payload is decoded; the signature is not checked.
    Claims read: `https://api.openai.com/auth`.`chatgpt_account_id` (the
    requests' `chatgpt-account-id` header), `chatgpt_plan_type`,
    `chatgpt_user_id` (else `user_id`), `chatgpt_account_is_fedramp`;
    `email` (else `https://api.openai.com/profile`.`email`).
11. Callback error `access_denied` whose description contains
    `missing_codex_entitlement`: the workspace has Codex turned off.
12. FedRAMP accounts are served from another host (`gov.chatgpt.com`) with
    an extra header.
13. The server may append `.onboarding_entrypoint=life_sciences` to the
    state it sends back; the CLI strips exactly that suffix before
    comparing (`server.rs:372-379`, the constant in `callback_params.rs:1`).

## Assumptions about upstream (inferred, not read in the description)

- The CLI checks neither the ID token's issuer, audience nor expiry (the
  description says it decodes the payload "without verifying"; it lists no
  claim check). This package checks none of them either, and refuses
  nothing on their account; it is not looser than the CLI on what it does
  check.

## Local choices (not upstream behaviour)

- **Identity and honesty** (task rules): only the client id and its
  registered redirect URIs are the CLI's. `originator=lectureflow`, the
  User-Agent is LectureFlow's (`New` refuses one containing "codex"); no
  attestation, no other client's version, no cookies. The local Codex CLI's
  `auth.json` is never touched.
- **Ports**: 1455, then 1457, each tried once; both taken is
  `KindPortUnavailable`. Upstream first sends `GET /cancel` to the taken port
  (to stop another Codex login server) and retries for 2 s per port; this
  package does neither (it must not stop another program's sign-in).
- **Callback page**: the oauthkit page ("received / failed") right at the
  callback, instead of upstream's redirect to a local `/success?id_token=…`.
- **State**: accepted when it is exactly the sign-in's, or exactly the
  sign-in's followed by the suffix of fact 13 (oauthkit
  `ListenConfig.StateSuffixes`, constant-time compares); nothing else. Every
  ignored callback is logged without any of its content, and a sign-in that
  times out says how many it ignored (`oauthkit.IgnoredCallbacks`; the
  sign-in manager then reports `subauth.timeout_ignored` with `ignored`).
- **Redirects**: none is followed (a 3xx is `KindProtocol` /
  `redirect_refused`): a 307 / 308 would send the one-time code or the
  refresh token again. Upstream's behaviour is not described.
- **The ID token** is decoded as upstream does (not looser), and the
  sign-in **requires** a usable `chatgpt_account_id` (upstream treats it as
  optional): without it no request can be made. A FedRAMP account is refused
  (`KindNotEntitled` / `fedramp_account`): its host is not one LectureFlow
  reaches.
- **Access tokens live in memory only** (upstream stores them): every start
  of the app refreshes once. Lifetime: the access token's `exp`, else
  `expires_in`, else one hour with a warning; capped at 24 hours (refreshed
  at least daily). Upstream's fallback without `exp` (refresh after 8 days
  since the last refresh) is not used.
- **`refresh_reason`**: `unauthorized_recovery` for the refresh after a 401
  (`Invalidate`), `proactive_expiry` for every other one — including the
  first refresh after the app starts, when no access token is in memory yet
  (upstream would not refresh then, having its stored access token).
- **What is stored**: refresh token, client id, account id, user id, plan,
  email, sign-in and issue times (sealed by the caller). The raw ID token is
  not kept.
- **Refresh answer with an ID token**: plan, email and user id are updated
  only when it names the same account (account id, and user id when both are
  known); another account's or an unreadable ID token is ignored.
- **Failure classes**: an `invalid_client` / `unauthorized_client` answer is
  `KindConfig` (the client is refused; the credential is kept) even with a
  401; other 4xx answers are `KindProtocol` (upstream: temporary); the
  credential is kept in both cases.
- **Cooldown**: after a temporary failure **or an answer this package does
  not understand** (`KindProtocol`, e.g. a 403 without a code), and after a
  200 without a usable access token, no refresh is sent for 15 s and a still
  valid access token keeps being handed out (review R112 S2; the official
  track cools only on temporary failures).
- **Store recovery, Close, sign-out**: the same rules as the official
  track's package (`internal/chatgptauth/UPSTREAM.md`, local policies): a
  rejected refresh token clears the credential only when the store still
  holds that token (a newer stored one is adopted, of any account: lead
  decision D2); once `Close` begins, no request and no store access; a
  sign-out cancels a sign-in in progress first, and refuses (nothing cleared
  or revoked) when its ctx ended before the store could be read;
  revocations retried on 5xx / 429 / network (3 attempts).
- **Revocation at a sign-in** (local policy, as on the official track): an
  unused new refresh token is revoked when not signed in or signed in to
  another account; a replaced credential of another account is revoked; same
  or unknown account: nothing is revoked.
- Any 2xx answer to a revocation counts as success.

## Not implemented

The device-code sign-in, the "exchange for an API key" step, forced
workspaces (`allowed_workspace_id`), the FedRAMP host, upstream's
`/cancel` of another login server, its local success redirect.

## To confirm against the real server

1. Whether a sign-in with this client id from LectureFlow is accepted at all
   (and stays accepted), with `originator=lectureflow` and LectureFlow's
   User-Agent.
2. Whether `codex_cli_simplified_flow=true` and `id_token_add_organizations=true`
   are needed (both are kept for now as flow switches, not identity claims:
   lead decision D1). In the real trial, drop them one at a time and see
   whether the sign-in still works — `id_token_add_organizations` first —
   and whether the scope must stay exactly as the CLI's.
3. Whether the server appends a state suffix for ordinary accounts, and
   whether it is ever another one than fact 13's (another one would be
   ignored here: the log then shows one line per ignored callback, and the
   timeout error their number).
4. Whether personal accounts' ID tokens always carry `chatgpt_account_id`
   (this package refuses a sign-in without one).
5. The real lifetimes: whether access tokens are JWTs with `exp`, whether
   answers carry `expires_in`, how long refresh tokens live; whether the
   24-hour cap causes refreshes the server objects to.
6. Whether a refresh answer ever carries an `id_token`, and with what.
7. The real shapes of refresh errors (status and body) for the three
   `refresh_token_*` codes; whether a 401 can mean anything else.
8. Whether the revocation endpoint answers 200, 204 or something else, and
   whether it accepts the refresh token of this client from LectureFlow.
9. Whether a reused refresh token ends the whole token family (then a second
   client's adoption fails too; handled, but unverified).
10. The `chatgpt_plan_type` values actually sent, and whether
    `chatgpt_account_is_fedramp` is a boolean.
11. Whether a FedRAMP account could use `chatgpt.com` after all (refused
    here).
