# UPSTREAM: the Responses wire

Scope: `responses_codex.go`, `codex_codes.go` and the Codex parts of
`responses.go`, `responses_probe.go`, `wire_responses.go`,
`llmtest/codex.go` ("Codex Compatibility (Experimental)",
`model.ProviderCodexCompat`; task oai-brief-4 T6b). The official dialect
("Use your ChatGPT plan") is built on OpenAI's Sign in with ChatGPT
documentation; its real-service observations are recorded below.

## What it is built on

- Upstream: the open-source Codex client, `openai/codex` at commit
  `06d76ee7` (2026-11-23), Apache-2.0.
- Read through: the protocol description
  `.claude/research/codex-subscription-protocol.md` (sections 0, 2, 3, 4, 8,
  10), written from that commit's sources. This code was written from that
  description only. No Codex source file was read, copied or translated
  for it.
- Upstream files the description cites, for whoever checks a detail
  (paths relative to `codex-rs/`):
  - `model-provider-info/src/lib.rs`: the base URL
    `https://chatgpt.com/backend-api/codex`;
  - `codex-api/src/endpoint/responses.rs`: `POST {base}/responses`, `Accept: text/event-stream`;
  - `model-provider/src/bearer_auth_provider.rs`: `Authorization`, `chatgpt-account-id`;
  - `app-server-client/src/cloud_backend/thread_title.rs`: the first-party plain-text call (`instructions`, `input`, `stream`, `store`, `tools: []`, `reasoning`, JSON schema);
  - `codex-api/src/sse/responses.rs`: the stream events and `usage`;
  - `codex-api/src/api_bridge.rs`: the error classes, `usage_limit_reached` with `resets_at`, the Cloudflare 403;
  - `codex-api/src/rate_limits.rs`: the `x-codex-*` headers;
  - `codex-api/src/endpoint/models.rs`, `protocol/src/openai_models.rs`: the catalog and `client_version`;
  - `protocol/src/openai_models/reasoning_effort.rs`: `ultra` and `persistent` not on the wire.

## Facts (marked [源码] in the description)

| What | Here |
|---|---|
| `POST https://chatgpt.com/backend-api/codex/responses`, server-sent events | `codexResponsesURL`; the shared parser |
| `Authorization: Bearer <access token>` | from `SubscriptionAuth.Token` |
| `chatgpt-account-id: <id_token chatgpt_account_id>` | from `SubscriptionAccount.AccountID` |
| `Accept: text/event-stream` (marked required for LectureFlow in section 2.2) | sent on the POST |
| `stream: true`, `store: false` (both first-party paths) | always |
| `instructions` + one user `input` message + `tools: []` (the thread-title call) | always |
| `reasoning: {"effort": …}` | when the role names an effort (`per_model`) |
| `ultra` and `persistent` are not wire values | never sent; dropped from the catalog |
| 429 `usage_limit_reached` with `resets_at` (Unix seconds); not retried | `respClassPlanLimit` → `sched.PlanLimit(id, resets_at, "", …)` |
| 429 `usage_not_included`; `insufficient_quota`, `credit_balance_exhausted`, `organization_usage_limit_exceeded`: not retried | not included → permanent `llm.codex.not_included`; the three quotas → plan limit: `llm.codex.quota_exhausted` without a reset time, `llm.codex.usage_limit` with one |
| 403 `invalid_workspace_selected`, `codex_workspace_access_denied` | permanent `llm.codex.workspace_denied` |
| 403 whose body names Cloudflare and "blocked" | `respClassBlocked`, permanent `llm.codex.blocked` |
| The error's kind in `error.type` (`usage_limit_reached`) | when `error.code` is one the dialect does not know and `error.type` is, the type classifies (review R111) |
| 401: refresh, resend once | the shared renewal (`SubscriptionAuth.Rejected`) |
| `x-codex-primary-*`, `-secondary-*`, `x-codex-credits-*`, `x-<limit>-*` | `codexusage.FromHeaders` → the sink of `SetPlanUsageSink` |
| A window counts when its percent is there and is not 0, or its length or reset is | `codexusage.FromHeaders` |
| `GET {base}/models?client_version=<MAJOR.MINOR.PATCH>` → `{"models":[…]}` | `codexModelsURL` |
| `visibility == "list"` only; `priority` ascending | `codexCatalog` |

## Where LectureFlow deliberately differs from the open-source client

These follow the track's rules (oai-brief-4, user 2026-11-23): only
honest identity, no imitation, nothing that gets around a check.

- `originator: lectureflow` (the client sends `codex_cli_rs` or its host's name).
- `User-Agent: LectureFlow/<version> (<os>; <arch>)`, never naming another client.
- `client_version` is LectureFlow's own version as MAJOR.MINOR.PATCH (a
  development build sends `0.0.0`).
- Not sent: the `version` header, `session-id`, `thread-id`,
  `x-client-request-id`, `client_metadata`, `prompt_cache_key`,
  `tool_choice`, `parallel_tool_calls`, `include`, `text.verbosity`,
  `service_tier`, `x-codex-*` request headers, `x-oai-attestation`,
  `x-openai-codex-luna-reserve`, `x-openai-internal-*`. These are marked
  "suggested" or "optional" in section 2.2, or are not part of the
  plain-text call.
- No cookie jar (the client replays Cloudflare cookies) and no redirect
  followed.
- No retry of a 429 without a plan-limit code beyond the wire's usual
  backoff (the client retries one only when there is a `Retry-After`).
- No WebSocket transport and no Responses-lite header.

## Assumptions, to be confirmed in the joint test

1. The service accepts `originator: lectureflow`, LectureFlow's User-Agent
   and its `client_version` (section 10.5). If it refuses them, or hides
   models, the requests fail with the coded errors as they are. Nothing is
   changed to pass as another client.
2. `instructions` is accepted for a third-party client and every model
   (10.2). If it is not, the fix is the developer message of 2.3, not
   another identity.
3. Models with `use_responses_lite` work without
   `x-openai-internal-codex-responses-lite` or `reasoning.context` (10.3).
4. Not sending `session-id` / `thread-id` costs nothing but cache hits (10.6).
5. A used-up plan may also come as `response.failed` in the stream (10.9).
   It is classified the same way, and `resets_at` is read from
   `response.error` when present.
6. A Cloudflare challenge (not a block) is recognised by the
   `cf-mitigated: challenge` header before reading the body. R111's sole
   Responses POST exception is a 200 declared as `text/event-stream`: it
   remains an answer, with local usage and passive usage observation. The
   second-round task wording mistakenly withdrew this exception; the third
   round restores it. A 200 missing Content-Type with this header is newly
   treated conservatively as blocked, without inspecting the body. Other
   challenged statuses and explicit non-SSE types remain blocked. A 429 or
   503 with the header is not the service being busy. A
   403 can also be recognised by a body naming Cloudflare with
   "challenge", "just a moment" or "attention required" (the client checks
   only "Cloudflare" and "blocked"). The catalog likewise: a 200 that
   parses is the catalog, one that does not with the header is blocked.
   Either way it is permanent and nothing is retried or worked around
   (10.13).
7. `insufficient_quota`, `credit_balance_exhausted` and
   `organization_usage_limit_exceeded` are waits for the plan limit (one
   trial request now and then) rather than permanent failures. Without a
   reset time they have their own code, `llm.codex.quota_exhausted`, whose
   text says the service gave no time and the user may have to add credits
   or ask the workspace admin. `insufficient_quota` is in this group
   because section 2.7 lists it with the other two ("配额 / credits 用尽",
   not retried), apart from `usage_limit_reached`.
8. Structured output (`text.format`) stays off, as on the official track,
   until confirmed. JSON mode appends `JSONInstruction` instead.
9. The `x-codex-*` values of an answer and of `/wham/usage` describe the
   same windows (10.8). Additional limit families take the ids
   `codex_<name>` (primary) and `codex_<name>.secondary`.
10. `chatgpt-account-id` is needed for personal accounts too (10.7). It is
    always sent.
11. When `error.code` and `error.type` are both known to the dialect, the
    code classifies. The open-source client looks at `type` first on a 429;
    if real answers carry both and they disagree, the type must win
    instead (only the order of two lookups in `failure`).
12. `resets_at` may come as an integral number written as a float
    (`1764000000.0`); the Codex dialect takes it (a string or a fraction is
    no time), as `codexusage` reads the times of `/wham/usage`. The official
    dialect reads it as before.

## Official dialect: real-service observation (2026-12-01)

During the first user-signed-in integration with `api.openai.com`, login,
client registration and the model catalog succeeded. The first
`POST /v1/responses` with `stream: true` returned HTTP 200 with **no
Content-Type**, no Content-Encoding and unknown Content-Length (chunked).
Its body began with `event: response.created` followed by a `data:` JSON
line, a valid SSE answer. Thus the earlier assumption that a successful
official stream would always declare `text/event-stream` is disproved.

The official request still sends only Authorization and JSON Content-Type;
adding `Accept: text/event-stream` has no demonstrated effect on this
service's response headers and would change the pinned official request.
For an official HTTP 200 with missing Content-Type, the client checks a
bounded body prefix for SSE fields and replays every inspected byte to the
stream parser. An explicit other Content-Type remains a bad response.
On the same date, the user-signed-in `codex_compat` POST to chatgpt.com,
despite sending `Accept: text/event-stream`, also returned HTTP 200 with
no Content-Type or Content-Encoding and a valid chunked SSE body beginning
`event: response.created`. Five attempts failed before a diagnostic build
treated the empty type as SSE; the full lecture then succeeded (roughly 70
requests). This overturns the first-round assumption that only the official
dialect needed the fallback. Both dialects now share the bounded prefix
check, after Codex challenge detection; HTML, JSON and empty bodies remain
bad responses, as do explicit non-SSE content types. The missing header's
origin (server or local HTTPS inspection) is unknown. The Codex passive
`x-codex-*` usage observer now accepts headers after the response is
confirmed to be an event stream, rather than relying on Content-Type.
The declared 200 challenge exception also reaches the observer. A missing
type with challenge is blocked before inspection. This observation concerns
only the Responses POST; the model catalog and OAuth
JSON endpoints parse bounded JSON bodies without requiring response
Content-Type.
