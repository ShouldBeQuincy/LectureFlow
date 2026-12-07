# internal/claudecli: what it relies on upstream

This package runs the user's own Claude Code CLI (`claude -p`, stream-json)
as a single-turn inference executor. Everything it assumes about the CLI is
listed here with its source, so that a new CLI version can be checked
against it.

Labels: **[实测 / verified]** seen in a real run; **[文档 / documented]**
taken from the official documentation only; **[未证实 / unverified]**
neither seen nor documented for the CLI (an inference, or documented for the
Agent SDK only).

## CLI versions

| Version | Where | State | Used for |
|---|---|---|---|
| 2.1.328 | Windows 11, the copy inside the desktop app, run standalone | not signed in | `--version`, `auth status`, `--help`, the not-signed-in stream (`testdata/real/notloggedin-2.1.328.jsonl`) |
| 2.1.330 | Windows 11, native install (`%USERPROFILE%\.local\bin\claude.exe`) | signed in with a Claude subscription (`authMethod` `claude.ai`, `subscriptionType` `team`) | the PoC streams `testdata/real/*-2.1.330.jsonl` (recorded by the lead, 2026-11-23; `i-fable-credits` on 2026-11-24) |
| 2.1.333 | Windows, subscription login, sonnet | a schema request whose model answered with text JSON and did not call StructuredOutput | the sanitized 32-event `testdata/fixtures/schema-text-enforce-2.1.333.jsonl` (recorded 2026-12-01) |

`MinVersion` is 2.1.330: the success whitelist, the stream shapes, the
billing checks and the schema-violation shape below were verified with it
and with nothing older. `--permission-prompts` alone needs 2.1.259
**[文档]**, but an older CLI that accepts the options may still answer in a
shape this package refuses as a loud but puzzling failure; "update Claude
Code" (KindTooOld) is the clearer error.

## Official pages

- https://code.claude.com/docs/en/cli-reference.md, headless.md,
  authentication.md, model-config.md, env-vars.md, errors.md, setup.md,
  legal-and-compliance.md
- https://code.claude.com/docs/en/agent-sdk/overview.md, cost-tracking.md,
  python.md (RateLimitEvent, result subtypes, api_retry)
- https://support.claude.com/en/articles/15036540-use-the-claude-agent-sdk-with-your-plan

## Command line

```
claude -p --output-format stream-json --verbose --include-partial-messages
       --model <model> [--effort <level>] --system-prompt-file <file>
       --tools "" --disallowedTools "mcp__*" --strict-mcp-config
       --safe-mode --disable-slash-commands --no-session-persistence
       --permission-prompts none --max-turns <n> [--json-schema <schema>]
stdin = the user part; cwd = an empty directory
```

- Every option is accepted by 2.1.330 **[实测]**; `--max-turns` and
  `--system-prompt-file` are not in `--help` but accepted **[实测 2.1.328]**.
- `--safe-mode` + `--tools ""`: `init.tools` is `[]`, `mcp_servers` `[]`,
  `skills` `[]`, `slash_commands` `[]` **[实测]**. The user's plugins are
  still *listed* in `init.plugins` (not checked here) **[实测]**.
  `--setting-sources ""` alone does not turn off the user's plugins and
  hooks **[实测 2.1.328]**.
- `--bare` would never read the subscription login **[文档 + help text]**.
- `--json-schema` with `--max-turns 1` works: `init.tools` is
  `["StructuredOutput"]`, the assistant calls the `StructuredOutput` tool
  once, a `user` event carries its tool result, and the result has
  `stop_reason` `"tool_use"`, `num_turns` 2, `structured_output`, and the
  same JSON as text in `result` **[实测]**.
- `--effort low` with `--model sonnet` works; the alias resolves to
  `claude-sonnet-5-5` **[实测]**.
- UTF-8 (Chinese) round-trips through stdin and through the system prompt
  file (UTF-8, LF, no BOM); a system prompt file of 40,000+ tokens works
  **[实测]**.
- The prompt cache works across processes: the second of two runs with the
  same system prompt reads it from the cache (`cache_read_input_tokens`
  685 and 42,661 in `a2-*` and `c2-*`); the CLI writes the 1-hour cache
  (`cache_creation.ephemeral_1h_input_tokens`) **[实测]**.
- One minimal run takes about 1 s **[实测]**.
- The stdin limit of 10 MB is documented **[文档]**; this package takes it
  as 10,000,000 bytes.
- The working directory is a new, empty `lfclaude-cwd-*` directory inside
  `Request.WorkDir`, removed after every run; `--max-turns` is at most 3,
  and more turns than the request needs (1; 2 with a schema) fail anyway.
  `SweepTemp` removes leftover `lfclaude-cwd-*` directories and
  `lfclaude-sys-*.txt` files only when they were last modified more than
  an hour ago: another LectureFlow may be using the same directories, and
  one request lasts at most 30 minutes.
- An output that does not match `--json-schema`, with `--max-turns 1`
  **[实测 2.1.330, `testdata/real/h-schema-violation-turns1-2.1.330.jsonl`]**:
  `init.tools` `["StructuredOutput"]`; one assistant message, a `tool_use`
  of `StructuredOutput` (`message_delta` stop reason `tool_use`); a `user`
  event whose `tool_result` has `is_error` true and a content starting
  with `Output does not match required schema:` (it quotes the model's
  output); then the result: `subtype` `error_max_turns`, `terminal_reason`
  `max_turns`, `is_error` true, `stop_reason` `tool_use`, `num_turns` 2, no
  `result` text, a billed `usage`; exit code 1. Read as KindBadOutput with
  the usage and a fixed detail (the check's message is never kept). With
  `--max-turns 3` the CLI lets the model try again (a second message, a
  `[structured-output-enforce]` user message), which this package stops as
  a second turn. The rate limit event of that run had `utilization` values of a
  few hundredths: a fraction, as the SDK documentation says (still kept as
  sent; the recorded samples store 0, see the sanitizer below).
- In 2.1.333 **[实测]**, a schema request may produce one text JSON answer
  without any tool call. The CLI then emits a synthetic user event containing
  `[structured-output-enforce]` and ends with `error_max_turns` / `max_turns`,
  `stop_reason` `end_turn`, `num_turns` 2 and no result text. The assistant
  event contains the complete text; the result still reports billed usage.
  Only the exact single-answer, tool-free shape is returned. Before the prompt,
  the fallback accepts one init, status/thinking_tokens, rate limits, the six
  known stream event types and assistant output. After the prompt, only
  status/thinking_tokens, rate limits and the result are accepted. Unknown
  events, malformed nested blocks, non-string stop reasons, non-null parent
  tool IDs and synthetic non-prompt output exclude the fallback while keeping
  their original classification. The assistant
  text is passed unchanged to the shared ParseAnswer and stage checks; an
  unusable answer gets their feedback retry and may leave a sentence pending.
  Empty or whitespace-only text does not qualify and remains UnexpectedAgent,
  matching the baseline classification. The fallback depends on
  the CLI's synthetic prompt being byte-for-byte identical. If a later CLI
  changes the wording, the run silently takes the old `UnexpectedAgent`
  classification (fail closed). The result's usage and cost are retained.

## Environment

The rules v2 (env.go; the lead's decision of 2026-11-23, checked against
the official pages env-vars, network-config, data-usage and authentication
of https://code.claude.com/docs/en/, read 2026-11-23). Names compare
case-insensitively on Windows.

- `KeepVars` (the user's network, certificate, privacy and platform
  settings: `CLAUDE_CONFIG_DIR`, `CLAUDE_CODE_SHELL`, `CLAUDE_CODE_TMPDIR`,
  client certificates, `CLAUDE_CODE_CERT_STORE`, proxy handling,
  `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC`, `CLAUDE_CODE_MAX_RETRIES`, the
  stream watchdog settings, …) are inherited.
- Billing / routing variables (`BillingVars`: credentials, federation and
  profile settings, endpoints, `CLAUDE_CODE_USE_*` provider switches; and
  any other `ANTHROPIC_*` or `CLAUDE_CODE_USE_*` name, counted as billing to
  be safe) are removed with `IgnoreEnvAPIKey`; without it, a non-empty one
  stops the run before the CLI starts (KindWrongBilling, `BillingVarsIn`
  names them). `ANTHROPIC_BASE_URL` set to `https://api.anthropic.com`
  does not count and is removed.
- `StripVars` / `StripVarPrefixes` (model selection such as
  `ANTHROPIC_MODEL`, `ANTHROPIC_DEFAULT_*_MODEL*`,
  `ANTHROPIC_CUSTOM_MODEL_OPTION*`; settings that only work with a cloud
  provider; `ANTHROPIC_BETAS`; `ANTHROPIC_LOG`, which is not on the pages
  but makes the SDK write request bodies to stderr;
  `CLAUDE_CODE_USE_POWERSHELL_TOOL`) and every other `CLAUDE_*` variable
  and `CLAUDECODE` are removed without a refusal. The prefix is `CLAUDE_`
  with its underscore.
- Everything else (`HTTPS_PROXY`, `NO_PROXY`, `NODE_EXTRA_CA_CERTS`,
  `DISABLE_TELEMETRY`, `DO_NOT_TRACK`, `API_TIMEOUT_MS`, …) is inherited;
  `DISABLE_AUTOUPDATER=1` is added unless set.

Known limit: a subscription user who must go through a company gateway (a
non-default `ANTHROPIC_BASE_URL`) is refused without `IgnoreEnvAPIKey` and
connects directly with it.

Why the variables are refused rather than trusted to show in init:

- `ANTHROPIC_API_KEY` is used by the CLI: `auth status` turns into
  `authMethod` `api_key`, `apiKeySource` `ANTHROPIC_API_KEY`
  **[实测 2.1.328]**, and init's `apiKeySource` names it.
- With `ANTHROPIC_AUTH_TOKEN` or `CLAUDE_CODE_OAUTH_TOKEN`, init's
  `apiKeySource` is still `"none"`; `auth status` reports `authMethod`
  `oauth_token` **[实测 2.1.330]**. A made-up token fails with exit code 1,
  `api_error_status` 401 and the text
  `Failed to authenticate. API Error: 401 Invalid bearer token`
  **[实测 2.1.330]**.
- With `CLAUDE_CODE_USE_BEDROCK=1`, init's `apiKeySource` is still `"none"`,
  but `served_by_anthropic` is `false` and `model` is a `us.anthropic.…` ID;
  `auth status` reports `authMethod` `third_party`, `apiProvider` `bedrock`
  **[实测 2.1.330]**. Otherwise `served_by_anthropic` is `true` and a
  successful result's `modelUsage.*.provider` is `"firstParty"`
  **[实测 2.1.330]**; both are checked (KindWrongBilling).
- `ANTHROPIC_BASE_URL=https://api.anthropic.com` alone changes nothing
  **[实测 2.1.330]**.
- `CLAUDE_CODE_EFFORT_LEVEL` wins over `--effort` **[文档]**. The other
  `CLAUDE*` variables of a host session (session, messaging, account,
  tool switches) are removed as a precaution; their exact effect is
  **[未证实]**.

## stream-json events

| Event | Shape | Source |
|---|---|---|
| `system/init` | `tools`, `mcp_servers`, `model`, `apiKeySource`, `served_by_anthropic`, `claude_code_version`, `plugins`, `agents`, … | **[实测]** |
| `system/status` (`status: "requesting"`), `system/thinking_tokens` | ignored | **[实测]** |
| `system/hook_started` | a hook ran although `--safe-mode` was given (most likely a managed hook of the organization's settings; a hook may change the prompt) → KindHooksActive, the detail naming `hook_event` when it is enum-like (seen in the 2.1.328 recording made without `--safe-mode`; with `--safe-mode` no hook ran **[实测 2.1.328]**) | **[实测]** |
| `system/hook_response`, `ui_status` | ignored | **[实测 2.1.328]** |
| `stream_event` | `event.type`: `message_start` first (one per message: a second message ID is a second turn → KindUnexpectedAgent), content block events, `message_delta` with `delta.stop_reason` (the stop reason that counts), `message_stop` | **[实测]** |
| `assistant` | one content block per event (`text`, `thinking` with an empty text and a signature, `tool_use`); `parent_tool_use_id` null | **[实测]** |
| `assistant` (synthetic error) | `message.model` `<synthetic>`, `error` (`authentication_failed`, `model_not_found`, `rate_limit`), `is_api_error_message` true, `api_error_status`; with a model that needs usage credits also `api_error` `model_requires_usage_credits`, `api_error_code` `credits_required`, `api_error_type` `rate_limit_error`, `api_error_params.rate_limit_info` | **[实测]** |
| `user` | either the StructuredOutput tool result (only its error flag and tool ID are read, never quoted content), or the exact one-block synthetic `[structured-output-enforce]` prompt used by the narrow text fallback | **[实测 2.1.330/2.1.333]** |
| `rate_limit_event` | one per request, before the result; `rate_limit_info.{status, resetsAt (Unix s), rateLimitType, overageStatus, overageDisabledReason, isUsingOverage, unifiedWindows.{five_hour, seven_day}.{utilization, resetsAt, status}}` | **[实测]** (`status` `allowed`; `rejected` only in the shape below) |
| `rate_limit_event` of a model that needs usage credits | `rate_limit_info.{status "rejected", resetsAt (about a week ahead), overageDisabledReason, isUsingOverage false, errorCode "credits_required", canUserPurchaseCredits, hasChargeableSavedPaymentMethod}`: no `rateLimitType`, no `unifiedWindows`. `errorCode` is kept as `Limits.ErrorCode`; it decides ModelNeedsCredits only in this shape (see below) | **[实测 2.1.330]** (`i-fable-credits`) |
| `rate_limit_event` snake_case (`resets_at`, `rate_limit_type`, `utilization`, `overage_status`, `is_using_overage`) | accepted as well | **[文档 SDK]**, not what the CLI writes |
| `system/api_retry` | `attempt`, `max_retries`, `retry_delay_ms`, `error_status`, `error`; the CLI sends the request again, with a new message ID, so a message that never completed (no `message_delta` / `message_stop`) is forgiven; a complete one stays counted, and a `refusal` / `max_tokens` / `model_context_window_exceeded` seen before stays seen | **[文档 SDK]** **[未证实 CLI]** |
| `result` | `is_error`, `terminal_reason` (`completed` / `api_error`), `subtype` (`success` even on errors), `result`, `structured_output`, `usage` (with `cache_creation.ephemeral_1h/5m_input_tokens`, `output_tokens_details.thinking_tokens`), `total_cost_usd`, `modelUsage` (keys: full model IDs; more than one key sets `MultiModel`: the tokens cannot be priced by one model), `stop_reason`, `num_turns`, `api_error_status`, `api_error`, `api_error_code`, `api_error_type`, `permission_denials` | **[实测]** |
| `result.subtype` `error_max_turns` | with a schema and a StructuredOutput call: KindBadOutput; with the exact single-text enforcement shape: the text answer is passed upward; otherwise KindUnexpectedAgent | **[实测 2.1.330/2.1.333]** |
| `result.subtype` `error_max_structured_output_retries`; `errors` | KindBadOutput | **[文档 SDK]** **[未证实 CLI]** |

Exit code 0 on success, 1 for an error result (not signed in, unknown
model, a bad token) **[实测]**.

A failure with a result names the model that answered (`Error.Model`, as
`Response.Model`: the first key of `modelUsage`), so that a billed failure
can be priced. A run that times out says whether the answer had begun and
how long before the timeout the last line of the answer came
(`Error.Answering`, `Error.SinceOutput`), so that the caller can tell an
answer still coming (longer than a run may take: not sent again) from one
that stalled. Only `stream_event` lines and the model's own `assistant`
messages count as the answer (`system/*`, `rate_limit_event`, the CLI's
synthetic messages do not), and an `api_retry` starts it over (the answer
has not begun until the retried request sends one).

Success is a whitelist (stream.go, `outcome`): `is_error` false,
`terminal_reason` `completed` (or missing), the stop reason (the
`message_delta`'s, else the result's) `end_turn` — `tool_use` with a
schema — a `subtype` not starting with `error`, no more turns than the
request needs, the init checks passed, every `modelUsage.*.provider`
`firstParty`, and a `result` text or `structured_output`. Any other stop
reason is KindBadOutput. All of these hold in every real successful
sample **[实测]**. Before that, the stop reasons are taken together: when
any of the `message_delta`'s, the result's or the assistant message's is
`refusal`, `max_tokens` or `model_context_window_exceeded`, the run is
KindRefusal, KindTruncated or KindRejected (in that order).

## Classification sources

In this order (stream.go, `failure`): a model that needs usage credits, a
rejecting binding rate limit, an unknown model, "Not logged in", an
authentication failure, the other messages, the assistant's other error
names, HTTP statuses.

| Kind | Evidence | Source |
|---|---|---|
| ModelNeedsCredits | `api_error` `model_requires_usage_credits` of the synthetic assistant message or of the result; or the code `credits_required` (`rate_limit_event` `errorCode`, `api_error_code`) with a rate limit event that names no `rateLimitType` and no window. Decided with the result, not at the event (the event comes first; in the real stream the three lines come together and the CLI exits). The event also says `rejected` with a reset time about a week ahead, but waiting does not help: the model needs paid usage credits on this plan (`claude-fable-5-2` on a Team plan: text `Fable 5.2 requires usage credits. Switch to another model, or manage usage credits at …, to continue.`, HTTP 429, usage all 0, exit 1). No `ResetsAt` | the shape **[实测 2.1.330]** (`testdata/real/i-fable-credits-2.1.330.jsonl`: all the signals at once) |
| PlanLimit, not ModelNeedsCredits | `credits_required` alone with a `rateLimitType` or a window (and no `model_requires_usage_credits`): the usual plan-limit rule (reset time as below). `credits_required` and `canUserPurchaseCredits` look like general fields; that a used-up plan which more credits would extend never sends them is **[未证实]**, and taking such a plan limit for the permanent "choose another model" would fail every queued request instead of waiting, so only the verified shape counts. The code without any rate limit event counts as nothing | **[推断]**, the cautious side |
| PlanLimit | `rate_limit_event` whose binding limit rejects: the top-level `status`, or the window whose ID is `rateLimitType`; "rejects" = set and not starting with `allowed` | shape **[实测]**, a rejecting value **[未证实]** |
| BadModel | assistant `error` `model_not_found`, `api_error_status` 404, text `There's an issue with the selected model (…)`, stderr `[claude-code:unrecognized_model] {…}` | **[实测]** |
| BadModel | text `is not a recognized model id` | **[文档 errors.md]** |
| SignedOut | text `Not logged in · Please run /login` (with assistant `error` `authentication_failed`) | **[实测 2.1.328]** |
| LoginExpired | assistant `error` `authentication_failed` or HTTP 401 without "Not logged in": with `apiKeySource` `none` and no billing variable that is the subscription's sign-in (`Failed to authenticate. API Error: 401 Invalid bearer token`) | shape **[实测 2.1.330]** |
| LoginExpired | text `Login expired` | **[文档]** |
| PlanLimit | texts `You've hit your session limit` / `weekly limit` / `Opus limit` / `Sonnet limit`, `Usage credits ran out`; a reset time only when the binding limit of the rate limit event rejects (an allowed window's time is not this limit's) | **[文档]** |
| Throttled | `Server is temporarily limiting requests`, `Request rejected (429)` | **[文档]**; statuses 429 / 529 / 5xx **[未证实]** |
| Truncated / WrongBilling / Rejected / Throttled | assistant `error` `max_output_tokens` / `billing_error` / `invalid_request`, `model_context_window_exceeded` / `server_error`, `rate_limit` | names **[文档 SDK]** **[未证实 CLI]** |
| Rejected | stop reason `model_context_window_exceeded` (sending it again repeats it) | **[文档 Messages API]** **[未证实 CLI]** |
| BadOutput | with a schema: a StructuredOutput call answered by an error tool result, or `error_max_turns` / `terminal_reason` `max_turns` after one. Empty or whitespace-only text is excluded from the fallback and retains the old UnexpectedAgent result | **[实测 2.1.330/2.1.333]** |
| HooksActive | `system/hook_started` | **[实测 2.1.328]** |
| WrongBilling | init `apiKeySource` ≠ `none`, `served_by_anthropic` false, a `modelUsage` provider other than `firstParty`, a billing variable in the environment | **[实测 2.1.330]** |
| (none) | `Invalid API key`, `API Error: 401` in the text only: no longer wrong billing (see LoginExpired) | **[文档]** |
| Refusal / Truncated | stop reason `refusal` / `max_tokens` | **[文档 Messages API]** **[未证实 CLI]** |
| UnexpectedAgent | init tools / MCP servers, a tool call, a sub-agent, a second message (not after an `api_retry`) or result, too many turns, `error_max_turns` outside the exact schema text fallback and StructuredOutput rejection, permission denials | tools / StructuredOutput **[实测]**, the rest **[未证实]** |
| Incompatible | stderr `unknown option '…'` (commander) | **[未证实]** |
| StartFailed | the CLI exists but cannot be started (not a program, access denied) | — |

Public prices checked against the CLI (2026-11-24, the lead, the Team
plan above): one cache write and one cache read each with
`claude-sonnet-5-5` and with `claude-opus-5-5`; the CLI's own
`total_cost_usd` and the hand computation from
`internal/tariff/public_prices.json` (the 1-hour cache-write price for the
writes) agree to the last digit — sonnet 0.044304 (write) / 0.0035178
(read), opus 0.088576 / 0.0070036. `claude-fable-5-2` is not available on
that account without usage credits (ModelNeedsCredits above), so its
prices could not be checked with a real request.

Unverified and worth re-checking with a real CLI: the `utilization` scale
(only small fractions seen; the SDK says 0.0–1.0; kept as sent), the exact text and
status of a plan limit and of an expired login, whether `isUsingOverage`
ever turns true for a subscription with usage credits, and whether a
cancelled request still counts against the plan (not observable).

`auth status` under a subscription: `loggedIn`, `authMethod` `claude.ai`,
`apiProvider` `firstParty`, `loginExpiresAt` (RFC 3339), `subscriptionType`,
`planTier`, `storedClaudeAiLogin`, and account fields (`email`, `orgId`,
`orgName`) that this package never reads **[实测]**. Exit code 0 signed in,
1 signed out **[实测]**. `Status.Subscription` needs `loggedIn` true,
`authMethod` `claude.ai` and `apiProvider` empty or `firstParty`. With
`ANTHROPIC_AUTH_TOKEN` / `CLAUDE_CODE_OAUTH_TOKEN` it reports `oauth_token`,
with `CLAUDE_CODE_USE_BEDROCK=1` `third_party` / `bedrock` **[实测 2.1.330]**.
Version and auth status run in a new, empty `lfclaude-probe-*` directory
of their own, removed afterwards.

## Recording samples again

Only the lead records, with a signed-in CLI, on a machine where using the
subscription is allowed:

1. Run the CLI with exactly the command line above (the 2.1.330 samples
   came from a small recording script of the lead's, which is not part of
   the published tree) and save stdout of each run as a `.jsonl` file. Or
   run the `realclaude` test, which prints the facts (event types, init
   fields, rate limit events, usage) without saving:

   ```
   go test -tags realclaude -run TestRealClaude -count=1 -v -timeout 900s ./internal/claudecli/
   ```

2. Write a list of `<name in testdata/real>\t<recorded file>` lines and run
   the sanitizer (it replaces UUIDs, message / request / tool-use IDs,
   paths, the pipe name, plugins, agents, timestamps, reset times and
   thinking signatures with placeholders, and sets the window utilization,
   the account's real usage, to 0):

   ```
   LFCLAUDE_SAMPLE_PAIRS=<list> go test -tags claudecli_samples -run TestGenerateRealSamples -count=1 ./internal/claudecli/
   ```

3. `go test ./internal/claudecli/` checks that every sample in
   `testdata/real` is sanitized (TestRealSamplesAreSanitized) and replays
   them against Run. Read every new sample once before committing it.
