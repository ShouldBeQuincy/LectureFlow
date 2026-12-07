# Upstream reference

This package is the account side of "Codex Compatibility (Experimental)":
the account usage, the rate-limit reset credits, and the usage limits in
an answer's `x-codex-*` headers. It was written from scratch.

## What it is built on

- Upstream: the open-source Codex client, `openai/codex` at commit
  `06d76ee7` (2026-11-23), Apache-2.0.
- Read through: `.claude/research/codex-subscription-protocol.md`, sections
  2.8 (headers), 5 (usage), 6 (reset credits) and 10 (open points),
  written from that commit's sources. No Codex source file was read,
  copied or translated for this package.
- Upstream files the description cites (paths relative to `codex-rs/`):
  - `backend-client/src/client.rs`: the `/wham` path style under `https://chatgpt.com/backend-api`, the request headers, the window mapping;
  - `backend-client/src/client/rate_limit_resets.rs`, `backend-client/src/types.rs`: `/wham/usage`, the credits list, consume;
  - `codex-backend-openapi-models/src/models/*.rs`: the fields of the usage answer (all optional or nullable);
  - `app-server-protocol/src/protocol/v2/account.rs`: the consume result codes and the idempotency of `redeem_request_id`;
  - `tui/src/chatwidget/usage.rs`, `tui/src/chatwidget/reset_credits.rs`: the user's flow (choose a credit, confirm, consume, read the usage again; the same key on retry);
  - `codex-api/src/rate_limits.rs`: the `x-codex-*` headers and when a window counts;
  - `codex-api/src/api_bridge.rs`: the Cloudflare 403.

## Facts (marked [源码] in the description)

| What | Here |
|---|---|
| `GET /wham/usage`, `GET /wham/rate-limit-reset-credits`, `POST /wham/rate-limit-reset-credits/consume` under `https://chatgpt.com/backend-api` | the three methods; nothing else is asked |
| Headers: `Authorization`, `chatgpt-account-id`, `User-Agent` (no `originator` on these) | exactly these, plus `Content-Type` on the POST |
| `x-openai-codex-luna-reserve`: "not for passive account usage readers" | never sent |
| Usage: `plan_type`, `rate_limit.{primary,secondary}_window.{used_percent, limit_window_seconds, reset_at}`, `credits`, `additional_rate_limits[].{limit_name, metered_feature, rate_limit}`; every field may be absent or null | `Usage` → `model.PlanUsage`; absent and null stay empty |
| Credits list: `id, reset_type, status, granted_at, expires_at, title, description`, `available_count`, `total_earned_count`; `expires_at: null` = does not expire; the list may be shorter than the count | `ResetCredits` |
| Consume body `{"redeem_request_id", "credit_id"?}`; result `code ∈ reset, nothing_to_reset, no_credit, already_redeemed`, `credit.id`, `windows_reset` | `ConsumeResetCredit` |
| The key is made when the user opens the confirmation and reused on every retry of that attempt; consume times out after 10 s | the caller makes the key; `consumeTimeout` |
| Headers `x-codex-{primary,secondary}-{used-percent,window-minutes,reset-at}`, `x-codex-credits-*`, `x-<limit>-*` families (limit id: no `x-`, `-` as `_`); a window counts when its percent is there and is not 0, or its length or reset is | `FromHeaders` |
| A 403 whose body names Cloudflare and "blocked" | `KindBlocked` |

## Where LectureFlow deliberately differs

- `User-Agent: LectureFlow/<version> (<os>; <arch>)`. The client sends its own name and version.
- No cookie jar, no redirect followed, no FedRAMP host (`gov.chatgpt.com`) and no `X-OpenAI-Fedramp` header.
- `ConsumeResetCredit` is a plain client method. Nothing in LectureFlow
  calls it except the user's confirmation on the page. After a failure it
  never resends by itself: `MaybeSent` tells the caller that the outcome is
  unknown. The one exception is a resend with the same key after a refused
  token (HTTP 401), which the service answers before it uses anything.
- `reset_after_seconds` is never turned into a reset time. Values are
  relayed, not computed.

## Assumptions, to be confirmed in the joint test

1. `https://chatgpt.com/settings/usage` (OpenAI's page for Sign in with
   ChatGPT) is the right "管理用量" page for this track too.
2. The account id in the answer (`account_id`, `user_id`) is not checked
   against the sign-in: the open-source client gates only its
   "usage allowed" flag and banners on it, which this package does not
   read.
3. Additional limits map to two windows, `<metered_feature>` (primary) and
   `<metered_feature>.secondary`. The front end should treat ids other than
   `primary` and `secondary` as additional limits.
4. `nothing_to_reset` does not use a credit (10.12). The text only relays
   the code.
5. `windows_reset` and `total_earned_count` are 0 when the service does
   not give them; `WindowsResetKnown` and `TotalEarnedKnown` say whether it
   did. `Available` falls back to the number of listed available credits
   when `available_count` is missing; `AvailableExact` is false then, and
   the page shows "at least N" (or "unavailable"), never an exact count.
6. A 429 on consume means the request was not processed (`MaybeSent`
   false). A 5xx, a timeout, a network failure, a redirect, or any 2xx
   whose body has no known result code (a 202 or a 204 without a body
   included) means it may have been (`MaybeSent` true). Every 2xx is read
   as an answer, never taken as a rejection (review R111); a consume's 2xx
   is never `MaybeSent` false.
7. A Cloudflare challenge (not a block) is recognised by
   `cf-mitigated: challenge`: on a non-2xx at once; on a 2xx only when its
   body does not parse (a 2xx that parses is the answer, header or not),
   and a consume's is `MaybeSent` then. For a 403 a body naming Cloudflare
   with "challenge", "just a moment" or "attention required" counts too.
   Nothing tries to pass it.
8. `Overage` is always `""` (unknown). Whether the service reports paid
   overage, and where, is not known yet.
9. The window lengths are whatever the service sends. 5 hours and a week
   are inferences of the description and are never assumed here.
10. Values past generous bounds are taken as not given (never cut to the
    bound): a used percentage above 1000, a window longer than ten years, a
    credit balance beyond 10^12; a header's percentage must be a plain
    decimal (no sign, exponent, hex form, Inf or NaN), and a balance that
    is a number in another form is dropped.
11. Of more than 16 limit families in one answer's headers, the main one
    (`x-codex`) is always read, and the others in the order of their names.
12. Whether a retry with the same `redeem_request_id` really never uses a
    second credit is the service's documented behaviour, not something
    LectureFlow can check; the texts say "should not".
